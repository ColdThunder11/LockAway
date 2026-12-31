package sdk

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coldthunder11/lockaway/pkg/types"
)

// Client is a Go SDK for interacting with a LockAway HTTP API server (over TCP or Windows Named Pipe).
type Client struct {
	baseURL     string
	bearerToken string
	httpClient  *http.Client
	dialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

// ClientOption configures a Client instance.
type ClientOption func(*Client)

// WithBearerToken configures Authorization: Bearer <token> on all requests.
func WithBearerToken(token string) ClientOption {
	return func(c *Client) {
		c.bearerToken = token
	}
}

// WithHTTPClient provides a custom *http.Client (timeouts, TLS, transport).
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(c *Client) {
		if hc != nil {
			c.httpClient = hc
		}
	}
}

// NewClient creates a LockAway HTTP SDK client targeting baseURL
// (e.g. "http://127.0.0.1:8080" or Windows Named Pipe `\\.\pipe\lockaway` / `npipe:////./pipe/lockaway`).
func NewClient(baseURL string, opts ...ClientOption) *Client {
	resolvedURL, dialCtx, isPipe := resolveEndpointTransport(baseURL)
	hc := &http.Client{
		Timeout: 5 * time.Minute,
	}
	if isPipe && dialCtx != nil {
		hc.Transport = &http.Transport{DialContext: dialCtx}
	}
	c := &Client{
		baseURL:     strings.TrimRight(strings.TrimSpace(resolvedURL), "/"),
		httpClient:  hc,
		dialContext: dialCtx,
	}
	for _, opt := range opts {
		opt(c)
	}
	if isPipe && dialCtx != nil && c.httpClient != nil && c.httpClient.Transport == nil {
		c.httpClient.Transport = &http.Transport{DialContext: dialCtx}
	}
	return c
}

type sdkBearerRoundTripper struct {
	base  http.RoundTripper
	token string
}

func (rt *sdkBearerRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	base := rt.base
	if base == nil {
		base = http.DefaultTransport
	}
	cloned := req.Clone(req.Context())
	cloned.Header.Set("Authorization", "Bearer "+rt.token)
	return base.RoundTrip(cloned)
}

// NewEndpointHTTPClient returns a normalized HTTP base URL and *http.Client capable of
// dialing either standard HTTP URLs or Windows Named Pipes (\\.\pipe\... / npipe://...),
// optionally attaching Authorization: Bearer <token>.
func NewEndpointHTTPClient(endpoint, bearerToken string) (string, *http.Client) {
	resolvedURL, dialCtx, isPipe := resolveEndpointTransport(endpoint)
	var baseRT http.RoundTripper = http.DefaultTransport
	if isPipe && dialCtx != nil {
		baseRT = &http.Transport{DialContext: dialCtx}
	}
	if bearerToken != "" {
		baseRT = &sdkBearerRoundTripper{base: baseRT, token: bearerToken}
	}
	return strings.TrimRight(strings.TrimSpace(resolvedURL), "/"), &http.Client{
		Transport: baseRT,
	}
}

// HealthResponse represents the server's /health payload.
type HealthResponse struct {
	Status             string              `json:"status"`
	ActiveEnvs         int                 `json:"active_envs"`
	MCPEnabled         bool                `json:"mcp_enabled"`
	DefaultImage       string              `json:"default_image"`
	DefaultIsolation   types.IsolationMode `json:"default_isolation"`
	DefaultShell       types.ShellType     `json:"default_shell,omitempty"`
	DefaultNetworkMode types.NetworkMode   `json:"default_network_mode,omitempty"`
	WarmPoolSize       int                 `json:"warm_pool_size"`
	WarmPoolReady      int                 `json:"warm_pool_ready"`
	AsyncDestroy       bool                `json:"async_destroy"`
}

// APIError is returned when the server responds with a non-2xx HTTP status.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("lockaway api error (HTTP %d): %s", e.StatusCode, e.Message)
}

func doJSONResult[T any](c *Client, ctx context.Context, method, path string, reqBody any) (*T, error) {
	var out T
	if err := c.doJSON(ctx, method, path, reqBody, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func envPath(envID, suffix string) string {
	return "/api/v1/envs/" + url.PathEscape(envID) + suffix
}

func (c *Client) Health(ctx context.Context) (*HealthResponse, error) {
	return doJSONResult[HealthResponse](c, ctx, http.MethodGet, "/health", nil)
}

func (c *Client) CreateEnv(ctx context.Context, req types.CreateEnvRequest) (*types.EnvInfo, error) {
	return doJSONResult[types.EnvInfo](c, ctx, http.MethodPost, "/api/v1/envs", req)
}

func (c *Client) ListEnvs(ctx context.Context) ([]types.EnvInfo, error) {
	out, err := doJSONResult[struct {
		Environments []types.EnvInfo `json:"environments"`
	}](c, ctx, http.MethodGet, "/api/v1/envs", nil)
	if err != nil {
		return nil, err
	}
	return out.Environments, nil
}

func (c *Client) GetEnv(ctx context.Context, envID string) (*types.EnvInfo, error) {
	return doJSONResult[types.EnvInfo](c, ctx, http.MethodGet, envPath(envID, ""), nil)
}

func (c *Client) Exec(ctx context.Context, envID string, req types.ExecRequest) (*types.ExecResult, error) {
	return doJSONResult[types.ExecResult](c, ctx, http.MethodPost, envPath(envID, "/exec"), req)
}

// ExecStream executes a command via POST /api/v1/envs/{id}/exec/stream (SSE), invoking onEvent
// for every real-time stdout/stderr chunk and returning the final ExecResult.
func (c *Client) ExecStream(ctx context.Context, envID string, req types.ExecRequest, onEvent func(types.StreamEvent) error) (*types.ExecResult, error) {
	bodyBytes, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	var finalResult *types.ExecResult
	err = c.doSSE(ctx, http.MethodPost, "/api/v1/envs/"+url.PathEscape(envID)+"/exec/stream", bytes.NewReader(bodyBytes), "application/json", func(ev types.StreamEvent) error {
		if ev.Type == "result" && ev.Result != nil {
			cp := *ev.Result
			finalResult = &cp
		}
		if onEvent != nil {
			return onEvent(ev)
		}
		return nil
	})
	return finalResult, err
}

// StreamProcessLogs subscribes to real-time stdout/stderr chunks and exit events via
// GET /api/v1/envs/{id}/processes/{proc_id}/stream (SSE).
func (c *Client) StreamProcessLogs(ctx context.Context, envID, procID string, stdoutOffset, stderrOffset int64, onEvent func(types.StreamEvent) error) error {
	u := fmt.Sprintf("/api/v1/envs/%s/processes/%s/stream?stdout_offset=%d&stderr_offset=%d",
		url.PathEscape(envID), url.PathEscape(procID), stdoutOffset, stderrOffset)
	return c.doSSE(ctx, http.MethodGet, u, nil, "", onEvent)
}

func (c *Client) doSSE(ctx context.Context, method, path string, body io.Reader, contentType string, onEvent func(types.StreamEvent) error) error {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "text/event-stream")
	c.applyAuthHeader(req)

	// Copy client without an overall request timeout so long-lived streams are controlled solely by ctx.
	streamClient := *c.httpClient
	streamClient.Timeout = 0

	resp, err := streamClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(resp.Body)
		return parseAPIError(resp.StatusCode, raw)
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		var ev types.StreamEvent
		if err := json.Unmarshal([]byte(payload), &ev); err != nil {
			return fmt.Errorf("decode SSE event: %w", err)
		}
		if onEvent != nil {
			if err := onEvent(ev); err != nil {
				return err
			}
		}
		if ev.Type == "error" {
			return fmt.Errorf("stream error: %s", ev.Error)
		}
	}
	if err := scanner.Err(); err != nil && ctx.Err() == nil {
		return err
	}
	return ctx.Err()
}

// StartProcess launches an async command or background daemon inside an environment.
func (c *Client) StartProcess(ctx context.Context, envID string, req types.StartProcessRequest) (*types.ProcessInfo, error) {
	return doJSONResult[types.ProcessInfo](c, ctx, http.MethodPost, envPath(envID, "/processes"), req)
}

// ListProcesses lists all async/background processes tracked for an environment.
func (c *Client) ListProcesses(ctx context.Context, envID string) ([]types.ProcessInfo, error) {
	out, err := doJSONResult[struct {
		Processes []types.ProcessInfo `json:"processes"`
	}](c, ctx, http.MethodGet, envPath(envID, "/processes"), nil)
	if err != nil {
		return nil, err
	}
	return out.Processes, nil
}

// GetProcessLogs queries status and incremental stdout/stderr logs for a managed process.
func (c *Client) GetProcessLogs(ctx context.Context, envID, procID string, req types.ProcessLogsRequest) (*types.ProcessLogsResult, error) {
	u := fmt.Sprintf("%s/%s?stdout_offset=%d&stderr_offset=%d&wait_seconds=%d",
		envPath(envID, "/processes"), url.PathEscape(procID), req.StdoutOffset, req.StderrOffset, req.WaitSeconds)
	return doJSONResult[types.ProcessLogsResult](c, ctx, http.MethodGet, u, nil)
}

// KillProcess terminates a running async or background process and its child process tree.
func (c *Client) KillProcess(ctx context.Context, envID, procID string) (*types.ProcessInfo, error) {
	return doJSONResult[types.ProcessInfo](c, ctx, http.MethodDelete, envPath(envID, "/processes/")+url.PathEscape(procID), nil)
}

// ForwardPort exposes a container TCP port on the host (default 127.0.0.1:<ephemeral>).
func (c *Client) ForwardPort(ctx context.Context, envID string, req types.PortForwardRequest) (*types.PortForwardInfo, error) {
	return doJSONResult[types.PortForwardInfo](c, ctx, http.MethodPost, envPath(envID, "/ports"), req)
}

// ListPortForwards lists all active port forwards for an environment.
func (c *Client) ListPortForwards(ctx context.Context, envID string) ([]types.PortForwardInfo, error) {
	out, err := doJSONResult[struct {
		PortForwards []types.PortForwardInfo `json:"port_forwards"`
	}](c, ctx, http.MethodGet, envPath(envID, "/ports"), nil)
	if err != nil {
		return nil, err
	}
	return out.PortForwards, nil
}

// UnforwardPort closes and removes an active port forward by ID or container port number.
func (c *Client) UnforwardPort(ctx context.Context, envID, idOrContainerPort string) error {
	return c.doJSON(ctx, http.MethodDelete, envPath(envID, "/ports/")+url.PathEscape(idOrContainerPort), nil, nil)
}

// GetEnvStats fetches live HCS v2 + HNS resource utilization metrics for an environment.
func (c *Client) GetEnvStats(ctx context.Context, envID string) (*types.EnvStats, error) {
	return doJSONResult[types.EnvStats](c, ctx, http.MethodGet, envPath(envID, "/stats"), nil)
}

// PauseEnv suspends compute system execution (CPU scheduling) for an active environment.
func (c *Client) PauseEnv(ctx context.Context, envID string) (*types.EnvInfo, error) {
	return doJSONResult[types.EnvInfo](c, ctx, http.MethodPost, envPath(envID, "/pause"), nil)
}

// ResumeEnv resumes execution of a previously paused environment.
func (c *Client) ResumeEnv(ctx context.Context, envID string) (*types.EnvInfo, error) {
	return doJSONResult[types.EnvInfo](c, ctx, http.MethodPost, envPath(envID, "/resume"), nil)
}

// UpdateNetworkPolicy hot-updates the active network policy on a running networked environment.
func (c *Client) UpdateNetworkPolicy(ctx context.Context, envID string, policy types.NetworkPolicy) (*types.EnvInfo, error) {
	return doJSONResult[types.EnvInfo](c, ctx, http.MethodPatch, envPath(envID, "/network"), policy)
}

func (c *Client) ReadFile(ctx context.Context, envID string, req types.ReadFileRequest) (*types.ReadFileResult, error) {
	return doJSONResult[types.ReadFileResult](c, ctx, http.MethodPost, envPath(envID, "/files/read"), req)
}

func (c *Client) WriteFile(ctx context.Context, envID string, req types.WriteFileRequest) (*types.WriteFileResult, error) {
	return doJSONResult[types.WriteFileResult](c, ctx, http.MethodPost, envPath(envID, "/files/write"), req)
}

// CopyToEnv performs a one-time copy of a host file or directory into a running container
// without creating a persistent bind mount or two-way sync.
func (c *Client) CopyToEnv(ctx context.Context, envID string, req types.CopyToEnvRequest) (*types.CopyToEnvResult, error) {
	return doJSONResult[types.CopyToEnvResult](c, ctx, http.MethodPost, envPath(envID, "/copy"), req)
}

// CopyFromEnv performs a one-time copy of a container file or directory out to the host
// without creating a persistent bind mount or two-way sync.
func (c *Client) CopyFromEnv(ctx context.Context, envID string, req types.CopyFromEnvRequest) (*types.CopyFromEnvResult, error) {
	return doJSONResult[types.CopyFromEnvResult](c, ctx, http.MethodPost, envPath(envID, "/copy-out"), req)
}

// DownloadFileBytes streams raw bytes of a file from inside a container via GET /api/v1/envs/{id}/files.
func (c *Client) DownloadFileBytes(ctx context.Context, envID, containerPath string) ([]byte, error) {
	u := fmt.Sprintf("%s/api/v1/envs/%s/files?path=%s", c.baseURL, url.PathEscape(envID), url.QueryEscape(containerPath))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	c.applyAuthHeader(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parseAPIError(resp.StatusCode, raw)
	}
	return raw, nil
}

// UploadFileBytes writes raw bytes directly to a container path via PUT /api/v1/envs/{id}/files.
func (c *Client) UploadFileBytes(ctx context.Context, envID, containerPath string, data []byte, appendMode bool) (*types.WriteFileResult, error) {
	u := fmt.Sprintf("%s/api/v1/envs/%s/files?path=%s&append=%v", c.baseURL, url.PathEscape(envID), url.QueryEscape(containerPath), appendMode)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Accept", "application/json")
	c.applyAuthHeader(req)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parseAPIError(resp.StatusCode, raw)
	}
	var out types.WriteFileResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return &out, nil
}

// UploadLocalFile copies a local host file into a container path.
func (c *Client) UploadLocalFile(ctx context.Context, envID, hostPath, containerPath string) (*types.WriteFileResult, error) {
	data, err := os.ReadFile(hostPath)
	if err != nil {
		return nil, err
	}
	return c.UploadFileBytes(ctx, envID, containerPath, data, false)
}

// DownloadToLocalFile downloads a file from a container onto the local host filesystem.
func (c *Client) DownloadToLocalFile(ctx context.Context, envID, containerPath, hostPath string) (int64, error) {
	data, err := c.DownloadFileBytes(ctx, envID, containerPath)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(hostPath), 0o755); err != nil {
		return 0, err
	}
	if err := os.WriteFile(hostPath, data, 0o644); err != nil {
		return 0, err
	}
	return int64(len(data)), nil
}

func (c *Client) RunEphemeral(ctx context.Context, req types.RunEphemeralRequest) (*types.ExecResult, error) {
	return doJSONResult[types.ExecResult](c, ctx, http.MethodPost, "/api/v1/run", req)
}

func (c *Client) DestroyEnv(ctx context.Context, envID string) error {
	return c.doJSON(ctx, http.MethodDelete, envPath(envID, ""), nil, nil)
}

// MountDir dynamically mounts a host directory into an active container environment.
func (c *Client) MountDir(ctx context.Context, envID string, req types.MountDirRequest) (*types.MountDirResult, error) {
	return doJSONResult[types.MountDirResult](c, ctx, http.MethodPost, envPath(envID, "/mounts"), req)
}

// UnmountDir dynamically removes a mounted host directory from an active container environment.
func (c *Client) UnmountDir(ctx context.Context, envID, containerPath string) (*types.MountDirResult, error) {
	return doJSONResult[types.MountDirResult](c, ctx, http.MethodDelete, envPath(envID, "/mounts?path=")+url.QueryEscape(containerPath), nil)
}

func (c *Client) ListImages(ctx context.Context) ([]types.ImageInfo, error) {
	out, err := doJSONResult[struct {
		Images []types.ImageInfo `json:"images"`
	}](c, ctx, http.MethodGet, "/api/v1/images", nil)
	if err != nil {
		return nil, err
	}
	return out.Images, nil
}

func (c *Client) PullImage(ctx context.Context, req types.PullImageRequest) (*types.ImageInfo, error) {
	return doJSONResult[types.ImageInfo](c, ctx, http.MethodPost, "/api/v1/images/pull", req)
}

func (c *Client) BakeImage(ctx context.Context, req types.BakeImageRequest) (*types.BakeImageResult, error) {
	return doJSONResult[types.BakeImageResult](c, ctx, http.MethodPost, "/api/v1/images/bake", req)
}

func (c *Client) ListTools(ctx context.Context) ([]types.ToolRecipeInfo, error) {
	out, err := doJSONResult[struct {
		Tools []types.ToolRecipeInfo `json:"tools"`
	}](c, ctx, http.MethodGet, "/api/v1/tools", nil)
	if err != nil {
		return nil, err
	}
	return out.Tools, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody any, respBody any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		data, err := json.Marshal(reqBody)
		if err != nil {
			return fmt.Errorf("marshal request: %w", err)
		}
		bodyReader = bytes.NewReader(data)
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, bodyReader)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	c.applyAuthHeader(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseAPIError(resp.StatusCode, raw)
	}

	if respBody != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, respBody); err != nil {
			return fmt.Errorf("decode response: %w", err)
		}
	}
	return nil
}

func (c *Client) applyAuthHeader(req *http.Request) {
	if c.bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearerToken)
	}
}

func parseAPIError(statusCode int, raw []byte) error {
	var errPayload struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(raw, &errPayload)
	msg := errPayload.Error
	if msg == "" {
		msg = strings.TrimSpace(string(raw))
	}
	return &APIError{StatusCode: statusCode, Message: msg}
}
