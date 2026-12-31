package mcpserver_test

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/coldthunder11/lockaway/pkg/api"
	"github.com/coldthunder11/lockaway/pkg/manager"
	"github.com/coldthunder11/lockaway/pkg/mcpserver"
	"github.com/coldthunder11/lockaway/pkg/runtime"
	"github.com/coldthunder11/lockaway/pkg/types"
)

type proxyFakeHandle struct {
	id string
}

func (h *proxyFakeHandle) ID() string                    { return h.id }
func (h *proxyFakeHandle) Isolation() types.IsolationMode { return types.IsolationProcess }
func (h *proxyFakeHandle) Exec(_ context.Context, opts runtime.ExecOptions) (*runtime.ExecOutput, error) {
	return &runtime.ExecOutput{Stdout: "proxied:" + opts.Command, ExitCode: 0}, nil
}
func (h *proxyFakeHandle) ReadFile(_ context.Context, p string, _, _ int64) (*runtime.FileData, error) {
	return &runtime.FileData{Path: p, Data: []byte("ok"), TotalSize: 2}, nil
}
func (h *proxyFakeHandle) WriteFile(_ context.Context, _ string, d []byte, _ bool) (int64, error) {
	return int64(len(d)), nil
}
func (h *proxyFakeHandle) Destroy(_ context.Context) error { return nil }

type proxyFakeRT struct{}

func (proxyFakeRT) Create(_ context.Context, opts runtime.CreateOptions) (runtime.ContainerHandle, error) {
	return &proxyFakeHandle{id: opts.ID}, nil
}
func (proxyFakeRT) CleanupOrphans(_ context.Context) (int, error) { return 0, nil }

type proxyFakeImg struct{}

func (proxyFakeImg) Ensure(_ context.Context, ref string) (*types.ImageInfo, error) {
	return &types.ImageInfo{Reference: ref, LayerPaths: []string{`C:\base`}}, nil
}
func (p proxyFakeImg) Pull(ctx context.Context, ref string, _ bool) (*types.ImageInfo, error) {
	return p.Ensure(ctx, ref)
}
func (proxyFakeImg) List() ([]types.ImageInfo, error)              { return nil, nil }
func (p proxyFakeImg) Get(ref string) (*types.ImageInfo, error)    { return p.Ensure(context.Background(), ref) }

func TestBridgeTransportsToRemoteService(t *testing.T) {
	mgr, err := manager.New(proxyFakeRT{}, proxyFakeImg{}, manager.Config{
		DefaultIsolation: types.IsolationProcess,
		ReapInterval:     time.Minute,
	})
	if err != nil {
		t.Fatalf("manager.New: %v", err)
	}
	defer mgr.Close(context.Background())

	const secret = "svc-secret-token"
	httpSrv := httptest.NewServer(api.NewServer(mgr, api.ServerConfig{
		BearerToken: secret,
		EnableMCP:   true,
	}))
	defer httpSrv.Close()

	clientSide, proxyLocalSide := mcp.NewInMemoryTransports()
	remoteSide := mcpserver.NewRemoteTransport(httpSrv.URL, secret)

	bridgeCtx, bridgeCancel := context.WithCancel(context.Background())
	defer bridgeCancel()
	bridgeDone := make(chan error, 1)
	go func() {
		bridgeDone <- mcpserver.BridgeTransports(bridgeCtx, proxyLocalSide, remoteSide)
	}()

	mcpClient := mcp.NewClient(&mcp.Implementation{Name: "test-ide", Version: "1.0.0"}, nil)
	sess, err := mcpClient.Connect(context.Background(), clientSide, nil)
	if err != nil {
		t.Fatalf("mcpClient.Connect through proxy: %v", err)
	}

	toolsRes, err := sess.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools through proxy: %v", err)
	}
	if len(toolsRes.Tools) < 25 {
		t.Fatalf("expected >= 25 MCP tools through proxy, got %d", len(toolsRes.Tools))
	}

	callRes, err := sess.CallTool(context.Background(), &mcp.CallToolParams{
		Name: "env_run",
		Arguments: map[string]any{
			"command": "hello-service-mode",
		},
	})
	if err != nil {
		t.Fatalf("CallTool env_run through proxy: %v", err)
	}
	raw := fmt.Sprintf("%+v", callRes)
	if !strings.Contains(raw, "proxied:hello-service-mode") {
		t.Fatalf("unexpected proxied tool result: %s", raw)
	}

	_ = sess.Close()
	bridgeCancel()
	select {
	case <-bridgeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for MCP bridge to exit")
	}
}
