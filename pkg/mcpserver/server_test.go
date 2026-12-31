package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/coldthunder11/lockaway/pkg/manager"
	"github.com/coldthunder11/lockaway/pkg/runtime"
	"github.com/coldthunder11/lockaway/pkg/types"
)

type stubImages struct{}

func (stubImages) Ensure(_ context.Context, ref string) (*types.ImageInfo, error) {
	return &types.ImageInfo{Reference: ref, LayerPaths: []string{`C:\base`}, UtilityVMPath: `C:\base\UtilityVM`}, nil
}
func (stubImages) Pull(_ context.Context, ref string, _ bool) (*types.ImageInfo, error) {
	return &types.ImageInfo{Reference: ref, LayerPaths: []string{`C:\base`}, UtilityVMPath: `C:\base\UtilityVM`}, nil
}
func (stubImages) List() ([]types.ImageInfo, error) {
	return []types.ImageInfo{{Reference: types.DefaultImage}}, nil
}
func (stubImages) Get(ref string) (*types.ImageInfo, error) {
	return &types.ImageInfo{Reference: ref}, nil
}

type stubHandle struct {
	id        string
	isolation types.IsolationMode
	files     map[string][]byte
}

func (h *stubHandle) ID() string                    { return h.id }
func (h *stubHandle) Isolation() types.IsolationMode { return h.isolation }
func (h *stubHandle) Exec(_ context.Context, opts runtime.ExecOptions) (*runtime.ExecOutput, error) {
	return &runtime.ExecOutput{Stdout: "ok:" + opts.Command, ExitCode: 0, DurationMS: 3}, nil
}
func (h *stubHandle) ReadFile(_ context.Context, p string, _, _ int64) (*runtime.FileData, error) {
	b, ok := h.files[p]
	if !ok {
		return nil, errors.New("file not found")
	}
	return &runtime.FileData{Path: p, Data: append([]byte(nil), b...), TotalSize: int64(len(b))}, nil
}
func (h *stubHandle) WriteFile(_ context.Context, p string, data []byte, _ bool) (int64, error) {
	if h.files == nil {
		h.files = make(map[string][]byte)
	}
	h.files[p] = append([]byte(nil), data...)
	return int64(len(data)), nil
}
func (h *stubHandle) Destroy(_ context.Context) error { return nil }

type stubRuntime struct{}

func (stubRuntime) Create(_ context.Context, opts runtime.CreateOptions) (runtime.ContainerHandle, error) {
	return &stubHandle{id: opts.ID, isolation: opts.Isolation}, nil
}
func (stubRuntime) CleanupOrphans(_ context.Context) (int, error) { return 0, nil }

type stubBaker struct{}

func (stubBaker) ListTools() []types.ToolRecipeInfo {
	return []types.ToolRecipeInfo{{Name: "python", DefaultVersion: "3.12.10"}}
}
func (stubBaker) Bake(_ context.Context, req types.BakeImageRequest) (*types.BakeImageResult, error) {
	return &types.BakeImageResult{
		Image: types.ImageInfo{
			Reference: req.TargetImage,
			BaseImage: req.BaseImage,
			Tools:     req.Tools,
		},
		ToolVersions: map[string]string{"python": "Python 3.12.10"},
	}, nil
}

func TestMCPToolRoundTrip(t *testing.T) {
	mgr, err := manager.New(stubRuntime{}, stubImages{}, manager.Config{
		DefaultImage:     types.DefaultDevImage,
		DefaultIsolation: types.IsolationHyperV,
		LockIsolation:    true,
		ReapInterval:     time.Second,
		Baker:            stubBaker{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close(context.Background())

	srv := New(mgr)
	srvTransport, clientTransport := mcp.NewInMemoryTransports()

	ctx := context.Background()
	srvSession, err := srv.Connect(ctx, srvTransport, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer srvSession.Close()

	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "0.1.0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer clientSession.Close()

	// Verify all tools are registered.
	toolsRes, err := clientSession.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(toolsRes.Tools) < 10 {
		t.Fatalf("expected >=10 tools, got %d", len(toolsRes.Tools))
	}

	// Verify image_bake MCP tool.
	bakeRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "image_bake",
		Arguments: map[string]any{
			"target_image": "lockaway/servercore-dev:latest",
			"tools":        []string{"python", "node", "dotnet"},
		},
	})
	if err != nil || bakeRes.IsError {
		t.Fatalf("image_bake failed: err=%v res=%+v", err, bakeRes)
	}

	// 1. Create a persistent environment via MCP (without specifying isolation or image).
	createRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "env_create",
		Arguments: map[string]any{
			"name":      "ai-sandbox",
			"lifecycle": "persistent",
		},
	})
	if err != nil || createRes.IsError {
		t.Fatalf("env_create failed: err=%v res=%+v", err, createRes)
	}
	var envInfo types.EnvInfo
	raw, _ := json.Marshal(createRes.StructuredContent)
	if err := json.Unmarshal(raw, &envInfo); err != nil {
		t.Fatalf("decode envInfo: %v", err)
	}
	if envInfo.ID == "" || envInfo.Isolation != types.IsolationHyperV || envInfo.Image != types.DefaultDevImage {
		t.Fatalf("unexpected envInfo: %+v", envInfo)
	}

	// 2. Execute shell command inside it via MCP using its custom name directly.
	execRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "env_exec",
		Arguments: map[string]any{
			"env_id":  "ai-sandbox",
			"command": "Write-Output 42",
		},
	})
	if err != nil || execRes.IsError {
		t.Fatalf("env_exec failed: err=%v res=%+v", err, execRes)
	}
	var execOut types.ExecResult
	raw, _ = json.Marshal(execRes.StructuredContent)
	_ = json.Unmarshal(raw, &execOut)
	if execOut.Stdout != "ok:Write-Output 42" || execOut.Destroyed || execOut.EnvName != "ai-sandbox" {
		t.Fatalf("unexpected execOut: %+v", execOut)
	}

	// 2b. Write and read file inside it via MCP by custom name.
	wfRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "env_write_file",
		Arguments: map[string]any{
			"env_id":  "ai-sandbox",
			"path":    `C:\work\hello.txt`,
			"content": "hello-mcp",
		},
	})
	if err != nil || wfRes.IsError {
		t.Fatalf("env_write_file failed: err=%v res=%+v", err, wfRes)
	}
	rfRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "env_read_file",
		Arguments: map[string]any{
			"env_id": "ai-sandbox",
			"path":   `C:\work\hello.txt`,
		},
	})
	if err != nil || rfRes.IsError {
		t.Fatalf("env_read_file failed: err=%v res=%+v", err, rfRes)
	}
	var rfOut types.ReadFileResult
	raw, _ = json.Marshal(rfRes.StructuredContent)
	_ = json.Unmarshal(raw, &rfOut)
	if rfOut.Content != "hello-mcp" || rfOut.Encoding != "utf8" {
		t.Fatalf("unexpected rfOut: %+v", rfOut)
	}

	// 3. One-shot ephemeral run via MCP (without specifying isolation or image).
	runRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name: "env_run",
		Arguments: map[string]any{
			"command": "whoami",
		},
	})
	if err != nil || runRes.IsError {
		t.Fatalf("env_run failed: err=%v res=%+v", err, runRes)
	}
	var runOut types.ExecResult
	raw, _ = json.Marshal(runRes.StructuredContent)
	_ = json.Unmarshal(raw, &runOut)
	if !runOut.Destroyed || runOut.Stdout != "ok:whoami" {
		t.Fatalf("unexpected runOut: %+v", runOut)
	}

	// 4. Destroy persistent env via MCP by custom name.
	destroyRes, err := clientSession.CallTool(ctx, &mcp.CallToolParams{
		Name:      "env_destroy",
		Arguments: map[string]any{"env_id": "ai-sandbox"},
	})
	if err != nil || destroyRes.IsError {
		t.Fatalf("env_destroy failed: err=%v res=%+v", err, destroyRes)
	}
}
