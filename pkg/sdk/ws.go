package sdk

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/gorilla/websocket"

	"github.com/coldthunder11/lockaway/pkg/types"
)

// WSSession represents an active bidirectional WebSocket connection to an interactive exec
// session (/exec/ws) or a background container process (/processes/{proc_id}/ws).
type WSSession struct {
	mu   sync.Mutex
	conn *websocket.Conn
}

// SendStdin writes UTF-8 text input to the remote process stdin.
func (s *WSSession) SendStdin(data string) error {
	return s.writeJSON(types.WSClientMessage{Type: "stdin", Data: data})
}

// SendStdinBase64 writes Base64-encoded binary input via a JSON stdin_base64 frame.
func (s *WSSession) SendStdinBase64(raw []byte) error {
	return s.writeJSON(types.WSClientMessage{
		Type: "stdin_base64",
		Data: base64.StdEncoding.EncodeToString(raw),
	})
}

// SendBinary writes raw bytes directly to the remote process stdin as a WebSocket binary frame.
func (s *WSSession) SendBinary(raw []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.WriteMessage(websocket.BinaryMessage, raw)
}

// SendEOF closes the remote process stdin handle so readers observe EOF.
func (s *WSSession) SendEOF() error {
	return s.writeJSON(types.WSClientMessage{Type: "eof"})
}

// Resize updates the emulated console dimensions (columns x rows) of a TTY session.
func (s *WSSession) Resize(cols, rows uint16) error {
	return s.writeJSON(types.WSClientMessage{Type: "resize", Cols: cols, Rows: rows})
}

// Kill requests forceful termination of the remote process tree.
func (s *WSSession) Kill() error {
	return s.writeJSON(types.WSClientMessage{Type: "kill"})
}

// Ping sends an application-level ping frame (server replies with type="pong").
func (s *WSSession) Ping() error {
	return s.writeJSON(types.WSClientMessage{Type: "ping"})
}

// ReadMessage blocks until the next JSON server message arrives.
func (s *WSSession) ReadMessage() (*types.WSServerMessage, error) {
	var msg types.WSServerMessage
	if err := s.conn.ReadJSON(&msg); err != nil {
		return nil, err
	}
	return &msg, nil
}

// Close closes the underlying WebSocket connection.
// On /exec/ws this terminates the ephemeral interactive process; on /processes/{proc_id}/ws
// it detaches cleanly without stopping the background daemon.
func (s *WSSession) Close() error {
	return s.conn.Close()
}

func (s *WSSession) writeJSON(msg types.WSClientMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conn.WriteJSON(msg)
}

// WriteProcessStdin writes interactive stdin bytes (and optional EOF) to a running background process via REST.
func (c *Client) WriteProcessStdin(ctx context.Context, envID, procID string, req types.ProcessStdinRequest) (*types.ProcessStdinResult, error) {
	var out types.ProcessStdinResult
	u := "/api/v1/envs/" + url.PathEscape(envID) + "/processes/" + url.PathEscape(procID) + "/stdin"
	if err := c.doJSON(ctx, http.MethodPost, u, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// DialExecWS connects to GET /api/v1/envs/{id}/exec/ws and immediately sends startMsg (type="start")
// when non-nil to launch an interactive exec session (pipe or ConPTY TTY).
func (c *Client) DialExecWS(ctx context.Context, envID string, startMsg *types.WSClientMessage) (*WSSession, error) {
	wsURL, err := c.wsURL("/api/v1/envs/" + url.PathEscape(envID) + "/exec/ws")
	if err != nil {
		return nil, err
	}
	sess, err := c.dialWS(ctx, wsURL)
	if err != nil {
		return nil, err
	}
	if startMsg != nil {
		cp := *startMsg
		cp.Type = "start"
		if err := sess.writeJSON(cp); err != nil {
			_ = sess.Close()
			return nil, err
		}
	}
	return sess, nil
}

// DialProcessWS connects to GET /api/v1/envs/{id}/processes/{proc_id}/ws to stream logs from
// (stdoutOffset, stderrOffset) and send interactive stdin/eof/resize/kill frames to a background process.
func (c *Client) DialProcessWS(ctx context.Context, envID, procID string, stdoutOffset, stderrOffset int64) (*WSSession, error) {
	path := fmt.Sprintf("/api/v1/envs/%s/processes/%s/ws?stdout_offset=%d&stderr_offset=%d",
		url.PathEscape(envID), url.PathEscape(procID), stdoutOffset, stderrOffset)
	wsURL, err := c.wsURL(path)
	if err != nil {
		return nil, err
	}
	return c.dialWS(ctx, wsURL)
}

func (c *Client) wsURL(path string) (string, error) {
	u, err := url.Parse(c.baseURL)
	if err != nil {
		return "", err
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		u.Scheme = "wss"
	case "http", "":
		u.Scheme = "ws"
	}
	return strings.TrimRight(u.String(), "/") + path, nil
}

func (c *Client) dialWS(ctx context.Context, wsURL string) (*WSSession, error) {
	headers := http.Header{}
	if c.bearerToken != "" {
		headers.Set("Authorization", "Bearer "+c.bearerToken)
	}
	dialer := websocket.DefaultDialer
	if c.dialContext != nil {
		dialer = &websocket.Dialer{
			NetDialContext:   c.dialContext,
			HandshakeTimeout: websocket.DefaultDialer.HandshakeTimeout,
		}
	}
	conn, resp, err := dialer.DialContext(ctx, wsURL, headers)
	if err != nil {
		if resp != nil {
			return nil, &APIError{StatusCode: resp.StatusCode, Message: err.Error()}
		}
		return nil, err
	}
	return &WSSession{conn: conn}, nil
}
