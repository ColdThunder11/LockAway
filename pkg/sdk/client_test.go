package sdk_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/coldthunder11/lockaway/pkg/api"
	"github.com/coldthunder11/lockaway/pkg/manager"
	"github.com/coldthunder11/lockaway/pkg/runtime"
	"github.com/coldthunder11/lockaway/pkg/sdk"
	"github.com/coldthunder11/lockaway/pkg/types"
)

type mockImg struct{}

func (mockImg) Ensure(_ context.Context, ref string) (*types.ImageInfo, error) {
	return &types.ImageInfo{Reference: ref, LayerPaths: []string{`C:\base`}, UtilityVMPath: `C:\base\UtilityVM`}, nil
}
func (mockImg) Pull(_ context.Context, ref string, _ bool) (*types.ImageInfo, error) {
	return &types.ImageInfo{Reference: ref, LayerPaths: []string{`C:\base`}, UtilityVMPath: `C:\base\UtilityVM`}, nil
}
func (mockImg) List() ([]types.ImageInfo, error) {
	return []types.ImageInfo{{Reference: types.DefaultImage}}, nil
}
func (mockImg) Get(ref string) (*types.ImageInfo, error) {
	return &types.ImageInfo{Reference: ref}, nil
}

type mockHandle struct {
	id        string
	isolation types.IsolationMode
	files     map[string][]byte
}

func (h *mockHandle) ID() string                    { return h.id }
func (h *mockHandle) Isolation() types.IsolationMode { return h.isolation }
func (h *mockHandle) Exec(_ context.Context, opts runtime.ExecOptions) (*runtime.ExecOutput, error) {
	return &runtime.ExecOutput{Stdout: string(h.isolation) + ":" + opts.Command, ExitCode: 0, DurationMS: 2}, nil
}
func (h *mockHandle) ReadFile(_ context.Context, p string, _, _ int64) (*runtime.FileData, error) {
	b, ok := h.files[p]
	if !ok {
		return nil, errors.New("file not found")
	}
	return &runtime.FileData{Path: p, Data: append([]byte(nil), b...), TotalSize: int64(len(b))}, nil
}
func (h *mockHandle) WriteFile(_ context.Context, p string, data []byte, _ bool) (int64, error) {
	if h.files == nil {
		h.files = make(map[string][]byte)
	}
	h.files[p] = append([]byte(nil), data...)
	return int64(len(data)), nil
}
func (h *mockHandle) Destroy(_ context.Context) error { return nil }

type mockRT struct{}

func (mockRT) Create(_ context.Context, opts runtime.CreateOptions) (runtime.ContainerHandle, error) {
	return &mockHandle{id: opts.ID, isolation: opts.Isolation}, nil
}
func (mockRT) CleanupOrphans(_ context.Context) (int, error) { return 0, nil }

type mockBaker struct{}

func (mockBaker) ListTools() []types.ToolRecipeInfo {
	return []types.ToolRecipeInfo{
		{Name: "python", DefaultVersion: "3.12.10"},
		{Name: "node", DefaultVersion: "22.14.0"},
		{Name: "dotnet", DefaultVersion: "8.0.406"},
	}
}
func (mockBaker) Bake(_ context.Context, req types.BakeImageRequest) (*types.BakeImageResult, error) {
	return &types.BakeImageResult{
		Image:        types.ImageInfo{Reference: req.TargetImage, BaseImage: req.BaseImage, Tools: req.Tools},
		ToolVersions: map[string]string{"python": "Python 3.12.10", "node": "v22.14.0", "dotnet": "8.0.406"},
	}, nil
}

func TestHTTPAPIAndSDKRoundTrip(t *testing.T) {
	mgr, err := manager.New(mockRT{}, mockImg{}, manager.Config{
		DefaultImage:     types.DefaultDevImage,
		DefaultIsolation: types.IsolationHyperV,
		LockIsolation:    true,
		ReapInterval:     time.Second,
		Baker:            mockBaker{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer mgr.Close(context.Background())

	srv := api.NewServer(mgr, api.ServerConfig{
		BearerToken: "secret-token",
		EnableMCP:   true,
	})
	ts := httptest.NewServer(srv)
	defer ts.Close()

	// Unauthenticated request should fail with 401.
	unauthClient := sdk.NewClient(ts.URL)
	if _, err := unauthClient.ListEnvs(context.Background()); err == nil {
		t.Fatal("expected unauthorized error")
	} else {
		var apiErr *sdk.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected HTTP 401, got %v", err)
		}
	}

	client := sdk.NewClient(ts.URL, sdk.WithBearerToken("secret-token"))
	ctx := context.Background()

	health, err := client.Health(ctx)
	if err != nil || health.Status != "ok" || !health.MCPEnabled || health.DefaultImage != types.DefaultDevImage || health.DefaultIsolation != types.IsolationHyperV {
		t.Fatalf("unexpected health: %+v err=%v", health, err)
	}

	// List built-in dev tools and bake a derived image via SDK.
	tools, err := client.ListTools(ctx)
	if err != nil || len(tools) != 3 {
		t.Fatalf("unexpected ListTools: %+v err=%v", tools, err)
	}
	baked, err := client.BakeImage(ctx, types.BakeImageRequest{
		TargetImage: "lockaway/servercore-dev:latest",
		Tools:       []string{"python", "node", "dotnet"},
	})
	if err != nil || baked.Image.Reference != "lockaway/servercore-dev:latest" {
		t.Fatalf("unexpected BakeImage: %+v err=%v", baked, err)
	}

	// Create persistent environment with custom name, without specifying isolation or image.
	env, err := client.CreateEnv(ctx, types.CreateEnvRequest{
		Name:      "sdk-test",
		Lifecycle: types.LifecyclePersistent,
	})
	if err != nil {
		t.Fatalf("CreateEnv: %v", err)
	}
	if env.Isolation != types.IsolationHyperV || env.Image != types.DefaultDevImage {
		t.Fatalf("expected startup defaults, got %+v", env)
	}

	// Duplicate name returns HTTP 409 Conflict.
	if _, err := client.CreateEnv(ctx, types.CreateEnvRequest{Name: "sdk-test"}); err == nil {
		t.Fatal("expected 409 for duplicate env name")
	} else {
		var apiErr *sdk.APIError
		if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusConflict {
			t.Fatalf("expected HTTP 409, got %v", err)
		}
	}

	// Exec directly using the custom name instead of the generated ID.
	execRes, err := client.Exec(ctx, "sdk-test", types.ExecRequest{
		Command: "Get-Date",
		Shell:   types.ShellPowerShell,
	})
	if err != nil {
		t.Fatalf("Exec by name: %v", err)
	}
	if execRes.Stdout != "hyperv:Get-Date" || execRes.Destroyed || execRes.EnvName != "sdk-test" {
		t.Fatalf("unexpected execRes: %+v", execRes)
	}

	// Write & read text file via JSON API, and upload & download binary bytes via raw HTTP API.
	if wRes, err := client.WriteFile(ctx, "sdk-test", types.WriteFileRequest{
		Path:    `C:\work\note.txt`,
		Content: "hello lockaway",
	}); err != nil || wRes.BytesWritten != 14 {
		t.Fatalf("WriteFile: res=%+v err=%v", wRes, err)
	}
	if rRes, err := client.ReadFile(ctx, "sdk-test", types.ReadFileRequest{
		Path: `C:\work\note.txt`,
	}); err != nil || rRes.Content != "hello lockaway" || rRes.IsBinary {
		t.Fatalf("ReadFile: res=%+v err=%v", rRes, err)
	}
	binData := []byte{0x89, 'P', 'N', 'G', 0x00, 0x01, 0x02}
	if _, err := client.UploadFileBytes(ctx, "sdk-test", `C:\work\img.png`, binData, false); err != nil {
		t.Fatalf("UploadFileBytes: %v", err)
	}
	gotBin, err := client.DownloadFileBytes(ctx, "sdk-test", `C:\work\img.png`)
	if err != nil || string(gotBin) != string(binData) {
		t.Fatalf("DownloadFileBytes: got=%v err=%v", gotBin, err)
	}
	if rBin, err := client.ReadFile(ctx, "sdk-test", types.ReadFileRequest{
		Path: `C:\work\img.png`,
	}); err != nil || !rBin.IsBinary || rBin.Encoding != "base64" {
		t.Fatalf("ReadFile binary auto-detect: res=%+v err=%v", rBin, err)
	}

	// Run one-shot ephemeral command; server enforces startup isolation (hyperv) even if request passes process.
	ephRes, err := client.RunEphemeral(ctx, types.RunEphemeralRequest{
		Isolation: types.IsolationProcess,
		Command:   "hostname",
	})
	if err != nil {
		t.Fatalf("RunEphemeral: %v", err)
	}
	if ephRes.Stdout != "hyperv:hostname" || !ephRes.Destroyed {
		t.Fatalf("unexpected ephRes: %+v", ephRes)
	}

	// Destroy persistent env by custom name.
	if err := client.DestroyEnv(ctx, "sdk-test"); err != nil {
		t.Fatalf("DestroyEnv by name: %v", err)
	}

	// Verify 404 after destroy.
	if _, err := client.GetEnv(ctx, env.ID); err == nil {
		t.Fatal("expected 404 after destroy")
	}
}
