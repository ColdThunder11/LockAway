package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/coldthunder11/lockaway/pkg/manager"
	"github.com/coldthunder11/lockaway/pkg/mcpserver"
	"github.com/coldthunder11/lockaway/pkg/runtime"
	"github.com/coldthunder11/lockaway/pkg/types"
)

// ServerConfig configures the LockAway HTTP API and optional Streamable HTTP MCP endpoint.
type ServerConfig struct {
	// BearerToken optionally protects all /api/* and /mcp endpoints with Authorization: Bearer <token>.
	BearerToken string
	// EnableMCP mounts the Streamable HTTP MCP server at /mcp when true.
	EnableMCP bool
}

// Server exposes LockAway's HTTP REST API (and optionally /mcp).
type Server struct {
	mgr *manager.Manager
	cfg ServerConfig
	mux *http.ServeMux
}

// NewServer constructs an HTTP handler backed by mgr.
func NewServer(mgr *manager.Manager, cfg ServerConfig) *Server {
	s := &Server{
		mgr: mgr,
		cfg: cfg,
		mux: http.NewServeMux(),
	}
	s.routes()
	return s
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /health", s.handleHealth)

	s.mux.Handle("POST /api/v1/envs", s.auth(http.HandlerFunc(s.handleCreateEnv)))
	s.mux.Handle("GET /api/v1/envs", s.auth(http.HandlerFunc(s.handleListEnvs)))
	s.mux.Handle("GET /api/v1/envs/{id}", s.auth(http.HandlerFunc(s.handleGetEnv)))
	s.mux.Handle("GET /api/v1/envs/{id}/stats", s.auth(http.HandlerFunc(s.handleGetEnvStats)))
	s.mux.Handle("POST /api/v1/envs/{id}/pause", s.auth(http.HandlerFunc(s.handlePauseEnv)))
	s.mux.Handle("POST /api/v1/envs/{id}/resume", s.auth(http.HandlerFunc(s.handleResumeEnv)))
	s.mux.Handle("PATCH /api/v1/envs/{id}/network", s.auth(http.HandlerFunc(s.handleUpdateNetworkPolicy)))
	s.mux.Handle("DELETE /api/v1/envs/{id}", s.auth(http.HandlerFunc(s.handleDestroyEnv)))
	s.mux.Handle("POST /api/v1/envs/{id}/exec", s.auth(http.HandlerFunc(s.handleExec)))
	s.mux.Handle("POST /api/v1/envs/{id}/exec/stream", s.auth(http.HandlerFunc(s.handleExecStream)))
	s.mux.Handle("GET /api/v1/envs/{id}/exec/ws", s.auth(http.HandlerFunc(s.handleExecWS)))
	s.mux.Handle("POST /api/v1/envs/{id}/processes", s.auth(http.HandlerFunc(s.handleStartProcess)))
	s.mux.Handle("GET /api/v1/envs/{id}/processes", s.auth(http.HandlerFunc(s.handleListProcesses)))
	s.mux.Handle("GET /api/v1/envs/{id}/processes/{proc_id}", s.auth(http.HandlerFunc(s.handleGetProcessLogs)))
	s.mux.Handle("GET /api/v1/envs/{id}/processes/{proc_id}/stream", s.auth(http.HandlerFunc(s.handleStreamProcessLogs)))
	s.mux.Handle("GET /api/v1/envs/{id}/processes/{proc_id}/ws", s.auth(http.HandlerFunc(s.handleProcessWS)))
	s.mux.Handle("POST /api/v1/envs/{id}/processes/{proc_id}/stdin", s.auth(http.HandlerFunc(s.handleProcessStdin)))
	s.mux.Handle("DELETE /api/v1/envs/{id}/processes/{proc_id}", s.auth(http.HandlerFunc(s.handleKillProcess)))
	s.mux.Handle("POST /api/v1/envs/{id}/ports", s.auth(http.HandlerFunc(s.handleForwardPort)))
	s.mux.Handle("GET /api/v1/envs/{id}/ports", s.auth(http.HandlerFunc(s.handleListPortForwards)))
	s.mux.Handle("DELETE /api/v1/envs/{id}/ports/{port_id}", s.auth(http.HandlerFunc(s.handleUnforwardPort)))
	s.mux.Handle("POST /api/v1/envs/{id}/files/read", s.auth(http.HandlerFunc(s.handleReadFile)))
	s.mux.Handle("POST /api/v1/envs/{id}/files/write", s.auth(http.HandlerFunc(s.handleWriteFile)))
	s.mux.Handle("POST /api/v1/envs/{id}/copy", s.auth(http.HandlerFunc(s.handleCopyToEnv)))
	s.mux.Handle("POST /api/v1/envs/{id}/copy-out", s.auth(http.HandlerFunc(s.handleCopyFromEnv)))
	s.mux.Handle("GET /api/v1/envs/{id}/files", s.auth(http.HandlerFunc(s.handleGetFileRaw)))
	s.mux.Handle("PUT /api/v1/envs/{id}/files", s.auth(http.HandlerFunc(s.handlePutFileRaw)))
	s.mux.Handle("POST /api/v1/envs/{id}/mounts", s.auth(http.HandlerFunc(s.handleMountDir)))
	s.mux.Handle("DELETE /api/v1/envs/{id}/mounts", s.auth(http.HandlerFunc(s.handleUnmountDir)))
	s.mux.Handle("POST /api/v1/run", s.auth(http.HandlerFunc(s.handleRunEphemeral)))

	s.mux.Handle("GET /api/v1/images", s.auth(http.HandlerFunc(s.handleListImages)))
	s.mux.Handle("POST /api/v1/images/pull", s.auth(http.HandlerFunc(s.handlePullImage)))
	s.mux.Handle("POST /api/v1/images/bake", s.auth(http.HandlerFunc(s.handleBakeImage)))
	s.mux.Handle("GET /api/v1/tools", s.auth(http.HandlerFunc(s.handleListTools)))

	if s.cfg.EnableMCP {
		s.mux.Handle("/mcp", s.auth(mcpserver.NewHTTPHandler(s.mgr)))
	}
}

func (s *Server) auth(next http.Handler) http.Handler {
	if s.cfg.BearerToken == "" {
		return next
	}
	expected := "Bearer " + s.cfg.BearerToken
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("Authorization")
		if subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1 {
			next.ServeHTTP(w, r)
			return
		}
		// Allow ?token=<secret> on WebSocket upgrade requests for browser WebSocket clients.
		if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			if qtok := r.URL.Query().Get("token"); subtle.ConstantTimeCompare([]byte(qtok), []byte(s.cfg.BearerToken)) == 1 {
				next.ServeHTTP(w, r)
				return
			}
		}
		writeError(w, http.StatusUnauthorized, "unauthorized")
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	poolSize, poolReady := s.mgr.WarmPoolStats()
	writeJSON(w, http.StatusOK, map[string]any{
		"status":               "ok",
		"active_envs":          len(s.mgr.ListEnvs()),
		"mcp_enabled":          s.cfg.EnableMCP,
		"default_image":        s.mgr.DefaultImage(),
		"default_isolation":    s.mgr.DefaultIsolation(),
		"default_shell":        s.mgr.DefaultShell(),
		"default_network_mode": s.mgr.DefaultNetworkMode(),
		"warm_pool_size":       poolSize,
		"warm_pool_ready":      poolReady,
		"async_destroy":        s.mgr.AsyncDestroyEnabled(),
	})
}

func respondJSON(w http.ResponseWriter, status int, payload any, err error) {
	if err != nil {
		writeManagerError(w, err)
		return
	}
	writeJSON(w, status, payload)
}

func handleEnvJSON[Req any, Resp any](w http.ResponseWriter, r *http.Request, status int, fn func(context.Context, string, Req) (Resp, error)) {
	var req Req
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := fn(r.Context(), r.PathValue("id"), req)
	respondJSON(w, status, res, err)
}

func (s *Server) handleCreateEnv(w http.ResponseWriter, r *http.Request) {
	var req types.CreateEnvRequest
	if err := decodeJSON(r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Isolation is governed by the server's startup configuration.
	req.Isolation = ""
	info, err := s.mgr.CreateEnv(r.Context(), req)
	respondJSON(w, http.StatusCreated, info, err)
}

func (s *Server) handleListEnvs(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"environments": s.mgr.ListEnvs()})
}

func (s *Server) handleGetEnv(w http.ResponseWriter, r *http.Request) {
	info, err := s.mgr.GetEnv(r.PathValue("id"))
	respondJSON(w, http.StatusOK, info, err)
}

func (s *Server) handleGetEnvStats(w http.ResponseWriter, r *http.Request) {
	stats, err := s.mgr.GetEnvStats(r.Context(), r.PathValue("id"))
	respondJSON(w, http.StatusOK, stats, err)
}

func (s *Server) handlePauseEnv(w http.ResponseWriter, r *http.Request) {
	info, err := s.mgr.PauseEnv(r.Context(), r.PathValue("id"))
	respondJSON(w, http.StatusOK, info, err)
}

func (s *Server) handleResumeEnv(w http.ResponseWriter, r *http.Request) {
	info, err := s.mgr.ResumeEnv(r.Context(), r.PathValue("id"))
	respondJSON(w, http.StatusOK, info, err)
}

func (s *Server) handleUpdateNetworkPolicy(w http.ResponseWriter, r *http.Request) {
	handleEnvJSON(w, r, http.StatusOK, func(ctx context.Context, id string, policy types.NetworkPolicy) (*types.EnvInfo, error) {
		return s.mgr.UpdateNetworkPolicy(ctx, id, &policy)
	})
}

func (s *Server) handleDestroyEnv(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	respondJSON(w, http.StatusOK, map[string]any{"env_id": id, "destroyed": true}, s.mgr.DestroyEnv(r.Context(), id))
}

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	handleEnvJSON(w, r, http.StatusOK, s.mgr.Exec)
}

func (s *Server) handleExecStream(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req types.ExecRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Command) == "" {
		writeError(w, http.StatusBadRequest, "command cannot be empty")
		return
	}
	if _, err := types.NormalizeShellWithDefault(req.Shell, s.mgr.DefaultShell()); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, err := s.mgr.GetEnv(id); err != nil {
		writeManagerError(w, err)
		return
	}

	sse := newSSEWriter(w)
	_, err := s.mgr.ExecStream(r.Context(), id, req, func(ev types.StreamEvent) error {
		return sse.send(ev)
	})
	if err != nil && r.Context().Err() == nil {
		_ = sse.send(types.StreamEvent{Type: "error", Error: err.Error()})
	}
}

func (s *Server) handleStreamProcessLogs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	procID := r.PathValue("proc_id")
	q := r.URL.Query()
	stdoutOff, _ := strconv.ParseInt(q.Get("stdout_offset"), 10, 64)
	stderrOff, _ := strconv.ParseInt(q.Get("stderr_offset"), 10, 64)

	// Pre-validate env & process existence before committing 200 SSE headers.
	if _, err := s.mgr.GetProcessLogs(r.Context(), id, procID, types.ProcessLogsRequest{}); err != nil {
		writeManagerError(w, err)
		return
	}

	sse := newSSEWriter(w)
	err := s.mgr.StreamProcessLogs(r.Context(), id, procID, stdoutOff, stderrOff, func(ev types.StreamEvent) error {
		return sse.send(ev)
	})
	if err != nil && r.Context().Err() == nil {
		_ = sse.send(types.StreamEvent{Type: "error", Error: err.Error()})
	}
}

type sseWriter struct {
	mu      sync.Mutex
	w       http.ResponseWriter
	flusher http.Flusher
}

func newSSEWriter(w http.ResponseWriter) *sseWriter {
	flusher, _ := w.(http.Flusher)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}
	return &sseWriter{w: w, flusher: flusher}
}

func (sw *sseWriter) send(ev types.StreamEvent) error {
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	sw.mu.Lock()
	defer sw.mu.Unlock()
	if _, err := fmt.Fprintf(sw.w, "event: %s\ndata: %s\n\n", ev.Type, raw); err != nil {
		return err
	}
	if sw.flusher != nil {
		sw.flusher.Flush()
	}
	return nil
}

func parseBoolQuery(q url.Values, key string) bool {
	v := q.Get(key)
	return strings.EqualFold(v, "true") || v == "1"
}

func (s *Server) handleStartProcess(w http.ResponseWriter, r *http.Request) {
	handleEnvJSON(w, r, http.StatusCreated, s.mgr.StartProcess)
}

func (s *Server) handleListProcesses(w http.ResponseWriter, r *http.Request) {
	procs, err := s.mgr.ListProcesses(r.PathValue("id"))
	respondJSON(w, http.StatusOK, map[string]any{"processes": procs}, err)
}

func (s *Server) handleGetProcessLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	stdoutOff, _ := strconv.ParseInt(q.Get("stdout_offset"), 10, 64)
	stderrOff, _ := strconv.ParseInt(q.Get("stderr_offset"), 10, 64)
	waitSec, _ := strconv.Atoi(q.Get("wait_seconds"))
	res, err := s.mgr.GetProcessLogs(r.Context(), r.PathValue("id"), r.PathValue("proc_id"), types.ProcessLogsRequest{
		StdoutOffset: stdoutOff,
		StderrOffset: stderrOff,
		WaitSeconds:  waitSec,
	})
	respondJSON(w, http.StatusOK, res, err)
}

func (s *Server) handleKillProcess(w http.ResponseWriter, r *http.Request) {
	info, err := s.mgr.KillProcess(r.Context(), r.PathValue("id"), r.PathValue("proc_id"))
	respondJSON(w, http.StatusOK, info, err)
}

func (s *Server) handleForwardPort(w http.ResponseWriter, r *http.Request) {
	handleEnvJSON(w, r, http.StatusCreated, s.mgr.ForwardPort)
}

func (s *Server) handleListPortForwards(w http.ResponseWriter, r *http.Request) {
	fwds, err := s.mgr.ListPortForwards(r.PathValue("id"))
	respondJSON(w, http.StatusOK, map[string]any{"port_forwards": fwds}, err)
}

func (s *Server) handleUnforwardPort(w http.ResponseWriter, r *http.Request) {
	id, portID := r.PathValue("id"), r.PathValue("port_id")
	respondJSON(w, http.StatusOK, map[string]any{"env_id": id, "port_id": portID, "removed": true}, s.mgr.UnforwardPort(r.Context(), id, portID))
}

func (s *Server) handleReadFile(w http.ResponseWriter, r *http.Request) {
	handleEnvJSON(w, r, http.StatusOK, s.mgr.ReadFile)
}

func (s *Server) handleWriteFile(w http.ResponseWriter, r *http.Request) {
	var req types.WriteFileRequest
	if err := decodeJSONLimit(r, &req, false, runtime.MaxTransferFileBytes*2); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.mgr.WriteFile(r.Context(), r.PathValue("id"), req)
	respondJSON(w, http.StatusOK, res, err)
}

func (s *Server) handleCopyToEnv(w http.ResponseWriter, r *http.Request) {
	handleEnvJSON(w, r, http.StatusOK, s.mgr.CopyToEnv)
}

func (s *Server) handleCopyFromEnv(w http.ResponseWriter, r *http.Request) {
	handleEnvJSON(w, r, http.StatusOK, s.mgr.CopyFromEnv)
}

func (s *Server) handleGetFileRaw(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	q := r.URL.Query()
	containerPath := q.Get("path")
	offset, _ := strconv.ParseInt(q.Get("offset"), 10, 64)
	maxBytes, _ := strconv.ParseInt(q.Get("max_bytes"), 10, 64)

	fd, _, _, err := s.mgr.ReadFileRaw(r.Context(), id, containerPath, offset, maxBytes)
	if err != nil {
		writeManagerError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-LockAway-Path", fd.Path)
	w.Header().Set("X-LockAway-Total-Size", strconv.FormatInt(fd.TotalSize, 10))
	if fd.Truncated {
		w.Header().Set("X-LockAway-Truncated", "true")
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(fd.Data)
}

func (s *Server) handlePutFileRaw(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()
	id := r.PathValue("id")
	q := r.URL.Query()
	containerPath := q.Get("path")
	appendMode := parseBoolQuery(q, "append")

	data, err := io.ReadAll(io.LimitReader(r.Body, runtime.MaxTransferFileBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if int64(len(data)) > runtime.MaxTransferFileBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "file payload exceeds maximum transfer size")
		return
	}

	res, err := s.mgr.WriteFileRaw(r.Context(), id, containerPath, data, appendMode)
	if err != nil {
		writeManagerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleRunEphemeral(w http.ResponseWriter, r *http.Request) {
	var req types.RunEphemeralRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// Isolation is governed by the server's startup configuration.
	req.Isolation = ""
	res, err := s.mgr.RunEphemeral(r.Context(), req)
	if err != nil {
		writeManagerError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleListImages(w http.ResponseWriter, _ *http.Request) {
	imgs, err := s.mgr.ListImages()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"images": imgs,
	})
}

func (s *Server) handlePullImage(w http.ResponseWriter, r *http.Request) {
	var req types.PullImageRequest
	if err := decodeJSON(r, &req, true); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	img, err := s.mgr.PullImage(r.Context(), req.Reference, req.Force)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, img)
}

func (s *Server) handleBakeImage(w http.ResponseWriter, r *http.Request) {
	var req types.BakeImageRequest
	if err := decodeJSON(r, &req, false); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	req.Isolation = ""
	res, err := s.mgr.BakeImage(r.Context(), req)
	if err != nil {
		writeManagerError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, res)
}

func (s *Server) handleListTools(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"tools": s.mgr.ListTools(),
	})
}

func (s *Server) handleMountDir(w http.ResponseWriter, r *http.Request) {
	handleEnvJSON(w, r, http.StatusOK, s.mgr.MountDir)
}

func (s *Server) handleUnmountDir(w http.ResponseWriter, r *http.Request) {
	containerPath := strings.TrimSpace(r.URL.Query().Get("path"))
	if containerPath == "" {
		var req types.UnmountDirRequest
		if err := decodeJSON(r, &req, true); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		containerPath = req.ContainerPath
	}
	res, err := s.mgr.UnmountDir(r.Context(), r.PathValue("id"), containerPath)
	respondJSON(w, http.StatusOK, res, err)
}

func decodeJSON(r *http.Request, dst any, allowEmpty bool) error {
	return decodeJSONLimit(r, dst, allowEmpty, 4<<20)
}

func decodeJSONLimit(r *http.Request, dst any, allowEmpty bool, limit int64) error {
	defer r.Body.Close()
	body, err := io.ReadAll(io.LimitReader(r.Body, limit))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(body))) == 0 {
		if allowEmpty {
			return nil
		}
		return errors.New("request body cannot be empty")
	}
	return json.Unmarshal(body, dst)
}

func writeManagerError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, manager.ErrEnvNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, manager.ErrEnvDestroyed), errors.Is(err, manager.ErrEnvNameExists), errors.Is(err, manager.ErrEnvPaused):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, manager.ErrHostPathForbidden):
		writeError(w, http.StatusForbidden, err.Error())
	case errors.Is(err, manager.ErrMaxEnvs):
		writeError(w, http.StatusTooManyRequests, err.Error())
	default:
		msg := err.Error()
		switch {
		case strings.Contains(msg, "file not found") || strings.Contains(msg, "mount not found") ||
			strings.Contains(msg, "host_path not found") || strings.Contains(msg, "container path not found") ||
			strings.Contains(msg, "process not found") || strings.Contains(msg, "port forward not found"):
			writeError(w, http.StatusNotFound, msg)
		case strings.Contains(msg, "already mounted"):
			writeError(w, http.StatusConflict, msg)
		case strings.Contains(msg, "read-only mount"):
			writeError(w, http.StatusForbidden, msg)
		case strings.Contains(msg, "unsupported ") || strings.Contains(msg, "cannot be empty") ||
			strings.Contains(msg, "invalid ") || strings.Contains(msg, "container path must") ||
			strings.Contains(msg, "container_port must") || strings.Contains(msg, "requires container networking") ||
			strings.Contains(msg, "no longer running") || strings.Contains(msg, "stdin is closed") ||
			strings.Contains(msg, "is a directory"):
			writeError(w, http.StatusBadRequest, msg)
		default:
			writeError(w, http.StatusInternalServerError, msg)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}
