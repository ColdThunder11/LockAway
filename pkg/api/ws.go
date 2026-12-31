package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/coldthunder11/lockaway/pkg/manager"
	"github.com/coldthunder11/lockaway/pkg/types"
)

var wsUpgrader = websocket.Upgrader{
	ReadBufferSize:  8192,
	WriteBufferSize: 8192,
	CheckOrigin:     func(_ *http.Request) bool { return true },
}

type wsConnWriter struct {
	mu   sync.Mutex
	conn *websocket.Conn
}

func (w *wsConnWriter) send(msg types.WSServerMessage) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
	return w.conn.WriteJSON(msg)
}

func (w *wsConnWriter) closeNormal() {
	w.mu.Lock()
	defer w.mu.Unlock()
	_ = w.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_ = w.conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
}

// handleProcessStdin writes interactive stdin data (and optional EOF) to a running background process via REST.
func (s *Server) handleProcessStdin(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	procID := r.PathValue("proc_id")
	var req types.ProcessStdinRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.mgr.WriteProcessStdin(r.Context(), id, procID, req)
	if err != nil {
		writeManagerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// handleExecWS upgrades to WebSocket for interactive exec (pipe or ConPTY TTY).
// Supports starting immediately via query parameters (?command=...&shell=...&tty=true&cols=120&rows=30)
// OR via the first JSON frame {"type":"start", ...} when no command/tty/shell query parameters are provided.
func (s *Server) handleExecWS(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.mgr.GetEnv(id); err != nil {
		writeManagerError(w, err)
		return
	}

	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	writer := &wsConnWriter{conn: conn}
	q := r.URL.Query()

	var execReq manager.InteractiveExecRequest
	hasQueryStart := q.Get("command") != "" ||
		parseBoolQuery(q, "tty") ||
		parseBoolQuery(q, "auto_start")

	if hasQueryStart {
		timeoutSec, _ := strconv.Atoi(q.Get("timeout_seconds"))
		cols, _ := strconv.Atoi(q.Get("cols"))
		rows, _ := strconv.Atoi(q.Get("rows"))
		execReq = manager.InteractiveExecRequest{
			Command:        q.Get("command"),
			Shell:          types.ShellType(q.Get("shell")),
			WorkDir:        q.Get("workdir"),
			User:           q.Get("user"),
			TimeoutSeconds: timeoutSec,
			DestroyAfter:   parseBoolQuery(q, "destroy_after"),
			TTY:            parseBoolQuery(q, "tty"),
			Cols:           uint16(cols),
			Rows:           uint16(rows),
		}
	} else {
		// Wait for the client's first {"type": "start", ...} JSON frame.
		_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		mt, payload, readErr := conn.ReadMessage()
		_ = conn.SetReadDeadline(time.Time{})
		if readErr != nil {
			return
		}
		if mt != websocket.TextMessage {
			_ = writer.send(types.WSServerMessage{Type: "error", Error: "first WebSocket frame must be a JSON 'start' message"})
			return
		}
		var startMsg types.WSClientMessage
		if err := json.Unmarshal(payload, &startMsg); err != nil || !strings.EqualFold(startMsg.Type, "start") {
			_ = writer.send(types.WSServerMessage{Type: "error", Error: "expected initial JSON frame with type='start'"})
			return
		}
		execReq = manager.InteractiveExecRequest{
			Command:        startMsg.Command,
			Shell:          startMsg.Shell,
			WorkDir:        startMsg.WorkDir,
			Env:            startMsg.Env,
			User:           startMsg.User,
			TimeoutSeconds: startMsg.TimeoutSeconds,
			DestroyAfter:   startMsg.DestroyAfter,
			TTY:            startMsg.TTY,
			Cols:           startMsg.Cols,
			Rows:           startMsg.Rows,
		}
	}

	sessCtx, sessCancel := context.WithCancel(r.Context())
	defer sessCancel()

	var outOff, errOff int64
	var offMu sync.Mutex

	sess, err := s.mgr.StartInteractiveExec(sessCtx, id, execReq, func(streamName, data string) error {
		offMu.Lock()
		var off int64
		if streamName == "stderr" {
			errOff += int64(len(data))
			off = errOff
		} else {
			outOff += int64(len(data))
			off = outOff
		}
		offMu.Unlock()
		return writer.send(types.WSServerMessage{
			Type:   streamName,
			Data:   data,
			Offset: off,
		})
	})
	if err != nil {
		_ = writer.send(types.WSServerMessage{Type: "error", Error: err.Error()})
		return
	}
	defer sess.Close()

	_ = writer.send(types.WSServerMessage{
		Type: "started",
		Process: &types.ProcessInfo{
			EnvID:     sess.EnvID(),
			EnvName:   sess.EnvName(),
			PID:       sess.PID(),
			Command:   execReq.Command,
			Shell:     execReq.Shell,
			WorkDir:   execReq.WorkDir,
			Status:    types.ProcessRunning,
			StartedAt: time.Now().UTC(),
		},
	})

	// Wait for process completion in background so we can read client WS frames concurrently.
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		res, waitErr := sess.Wait(sessCtx)
		if waitErr != nil && sessCtx.Err() == nil {
			_ = writer.send(types.WSServerMessage{Type: "error", Error: waitErr.Error()})
		} else if res != nil {
			_ = writer.send(types.WSServerMessage{Type: "result", Result: res})
		}
		writer.closeNormal()
		_ = conn.Close()
	}()

	wsClientLoop(conn, writer, wsClientHandlers{
		onBinary: func(p []byte) error {
			_, err := sess.WriteStdin(p)
			return err
		},
		onStdin: func(data string) error {
			_, err := sess.WriteStdin([]byte(data))
			return err
		},
		onStdinBase64: func(b64 string) error {
			decoded, derr := base64.StdEncoding.DecodeString(b64)
			if derr != nil {
				return fmt.Errorf("invalid stdin_base64: %w", derr)
			}
			_, err := sess.WriteStdin(decoded)
			return err
		},
		onEOF:    sess.CloseStdin,
		onResize: sess.Resize,
		onKill: func() error {
			_ = sess.Kill(context.Background())
			return nil
		},
		onDisconnect: func() {
			// Client disconnected: cancel & kill ephemeral interactive exec so it does not leak.
			sessCancel()
			_ = sess.Kill(context.Background())
			<-waitDone
		},
	})
}

type wsClientHandlers struct {
	onBinary      func([]byte) error
	onStdin       func(string) error
	onStdinBase64 func(string) error
	onEOF         func() error
	onResize      func(cols, rows uint16) error
	onKill        func() error
	onDisconnect  func()
}

func wsClientLoop(conn *websocket.Conn, writer *wsConnWriter, h wsClientHandlers) {
	for {
		mt, payload, readErr := conn.ReadMessage()
		if readErr != nil {
			h.onDisconnect()
			return
		}
		if mt == websocket.BinaryMessage {
			if err := h.onBinary(payload); err != nil {
				_ = writer.send(types.WSServerMessage{Type: "error", Error: err.Error()})
			}
			continue
		}
		if mt != websocket.TextMessage {
			continue
		}

		var msg types.WSClientMessage
		if err := json.Unmarshal(payload, &msg); err != nil {
			_ = writer.send(types.WSServerMessage{Type: "error", Error: "invalid JSON message: " + err.Error()})
			continue
		}

		var err error
		switch strings.ToLower(strings.TrimSpace(msg.Type)) {
		case "stdin":
			err = h.onStdin(msg.Data)
		case "stdin_base64":
			err = h.onStdinBase64(msg.Data)
		case "eof":
			err = h.onEOF()
		case "resize":
			err = h.onResize(msg.Cols, msg.Rows)
		case "kill":
			err = h.onKill()
		case "ping":
			_ = writer.send(types.WSServerMessage{Type: "pong"})
		default:
			_ = writer.send(types.WSServerMessage{Type: "error", Error: "unsupported message type: " + msg.Type})
		}
		if err != nil {
			_ = writer.send(types.WSServerMessage{Type: "error", Error: err.Error()})
		}
	}
}

// handleProcessWS upgrades to WebSocket and attaches bidirectionally to a managed background process.
// Replays buffered logs from stdout_offset/stderr_offset, pushes live output, and accepts interactive
// stdin, eof, resize, kill, and ping frames. Closing the WebSocket detaches without killing the daemon.
func (s *Server) handleProcessWS(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	procID := r.PathValue("proc_id")
	q := r.URL.Query()
	stdoutOff, _ := strconv.ParseInt(q.Get("stdout_offset"), 10, 64)
	stderrOff, _ := strconv.ParseInt(q.Get("stderr_offset"), 10, 64)

	// Pre-validate env & process existence before upgrading to WebSocket.
	initial, err := s.mgr.GetProcessLogs(r.Context(), id, procID, types.ProcessLogsRequest{})
	if err != nil {
		writeManagerError(w, err)
		return
	}

	conn, err := wsUpgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	writer := &wsConnWriter{conn: conn}
	_ = writer.send(types.WSServerMessage{
		Type:    "started",
		Process: &initial.Process,
	})

	streamCtx, streamCancel := context.WithCancel(r.Context())
	defer streamCancel()

	streamDone := make(chan struct{})
	go func() {
		defer close(streamDone)
		serr := s.mgr.StreamProcessLogs(streamCtx, id, procID, stdoutOff, stderrOff, func(ev types.StreamEvent) error {
			return writer.send(types.WSServerMessage{
				Type:    ev.Type,
				Data:    ev.Data,
				Offset:  ev.Offset,
				Process: ev.Process,
				Error:   ev.Error,
			})
		})
		if serr != nil && streamCtx.Err() == nil {
			_ = writer.send(types.WSServerMessage{Type: "error", Error: serr.Error()})
		}
		writer.closeNormal()
		_ = conn.Close()
	}()

	wsClientLoop(conn, writer, wsClientHandlers{
		onBinary: func(p []byte) error {
			_, err := s.mgr.WriteProcessStdin(r.Context(), id, procID, types.ProcessStdinRequest{
				DataBase64: base64.StdEncoding.EncodeToString(p),
			})
			return err
		},
		onStdin: func(data string) error {
			_, err := s.mgr.WriteProcessStdin(r.Context(), id, procID, types.ProcessStdinRequest{Data: data})
			return err
		},
		onStdinBase64: func(b64 string) error {
			_, err := s.mgr.WriteProcessStdin(r.Context(), id, procID, types.ProcessStdinRequest{DataBase64: b64})
			return err
		},
		onEOF: func() error {
			_, err := s.mgr.WriteProcessStdin(r.Context(), id, procID, types.ProcessStdinRequest{CloseStdin: true})
			return err
		},
		onResize: func(cols, rows uint16) error {
			return s.mgr.ResizeProcessConsole(id, procID, cols, rows)
		},
		onKill: func() error {
			_, err := s.mgr.KillProcess(context.Background(), id, procID)
			return err
		},
		onDisconnect: func() {
			// Detach cleanly WITHOUT killing the background daemon!
			streamCancel()
			<-streamDone
		},
	})
}
