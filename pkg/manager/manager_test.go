package manager

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/coldthunder11/lockaway/pkg/runtime"
	"github.com/coldthunder11/lockaway/pkg/types"
)

type fakeImageProvider struct {
	mu     sync.Mutex
	images map[string]*types.ImageInfo
}

func newFakeImageProvider() *fakeImageProvider {
	img := &types.ImageInfo{
		Reference:     types.DefaultImage,
		Digest:        "sha256:mock",
		LayerPaths:    []string{`C:\layers\top`, `C:\layers\base`},
		UtilityVMPath: `C:\layers\base\UtilityVM`,
		PulledAt:      time.Now().UTC(),
	}
	return &fakeImageProvider{
		images: map[string]*types.ImageInfo{types.DefaultImage: img},
	}
}

func (f *fakeImageProvider) Ensure(_ context.Context, ref string) (*types.ImageInfo, error) {
	return f.Pull(context.Background(), ref, false)
}

func (f *fakeImageProvider) Pull(_ context.Context, ref string, _ bool) (*types.ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if img, ok := f.images[ref]; ok {
		return img, nil
	}
	img := &types.ImageInfo{
		Reference:     ref,
		Digest:        "sha256:pulled",
		LayerPaths:    []string{`C:\layers\base`},
		UtilityVMPath: `C:\layers\base\UtilityVM`,
		PulledAt:      time.Now().UTC(),
	}
	f.images[ref] = img
	return img, nil
}

func (f *fakeImageProvider) List() ([]types.ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]types.ImageInfo, 0, len(f.images))
	for _, img := range f.images {
		out = append(out, *img)
	}
	return out, nil
}

func (f *fakeImageProvider) Get(ref string) (*types.ImageInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	img, ok := f.images[ref]
	if !ok {
		return nil, errors.New("not found")
	}
	return img, nil
}

type fakeHandle struct {
	id         string
	isolation  types.IsolationMode
	createOpts runtime.CreateOptions
	mu         sync.Mutex
	destroyed  bool
	files      map[string][]byte
	execs      []runtime.ExecOptions
	execFn     func(ctx context.Context, opts runtime.ExecOptions) (*runtime.ExecOutput, error)
	destroyFn  func(ctx context.Context) error
}

func (h *fakeHandle) ID() string                    { return h.id }
func (h *fakeHandle) Isolation() types.IsolationMode { return h.isolation }
func (h *fakeHandle) Exec(ctx context.Context, opts runtime.ExecOptions) (*runtime.ExecOutput, error) {
	h.mu.Lock()
	h.execs = append(h.execs, opts)
	fn := h.execFn
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, opts)
	}
	return &runtime.ExecOutput{
		Stdout:     fmt.Sprintf("[%s:%s] %s", h.id, h.isolation, opts.Command),
		ExitCode:   0,
		DurationMS: 5,
	}, nil
}
func (h *fakeHandle) ReadFile(_ context.Context, p string, offset, maxBytes int64) (*runtime.FileData, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	data, ok := h.files[p]
	if !ok {
		return nil, fmt.Errorf("file not found in container: %s", p)
	}
	total := int64(len(data))
	if offset >= total {
		return &runtime.FileData{Path: p, Data: []byte{}, TotalSize: total}, nil
	}
	slice := data[offset:]
	trunc := false
	if maxBytes > 0 && int64(len(slice)) > maxBytes {
		slice = slice[:maxBytes]
		trunc = true
	}
	cp := append([]byte(nil), slice...)
	return &runtime.FileData{Path: p, Data: cp, TotalSize: total, Truncated: trunc}, nil
}

func (h *fakeHandle) WriteFile(_ context.Context, p string, data []byte, appendMode bool) (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.files == nil {
		h.files = make(map[string][]byte)
	}
	if appendMode {
		h.files[p] = append(h.files[p], data...)
	} else {
		h.files[p] = append([]byte(nil), data...)
	}
	return int64(len(data)), nil
}

func (h *fakeHandle) Destroy(ctx context.Context) error {
	h.mu.Lock()
	fn := h.destroyFn
	h.mu.Unlock()
	if fn != nil {
		if err := fn(ctx); err != nil {
			return err
		}
	}
	h.mu.Lock()
	h.destroyed = true
	h.mu.Unlock()
	return nil
}

type fakeRuntime struct {
	mu        sync.Mutex
	handles   map[string]*fakeHandle
	execFn    func(ctx context.Context, opts runtime.ExecOptions) (*runtime.ExecOutput, error)
	destroyFn func(ctx context.Context) error
}

func newFakeRuntime() *fakeRuntime {
	return &fakeRuntime{handles: make(map[string]*fakeHandle)}
}

func (r *fakeRuntime) Create(_ context.Context, opts runtime.CreateOptions) (runtime.ContainerHandle, error) {
	h := &fakeHandle{id: opts.ID, isolation: opts.Isolation, createOpts: opts, execFn: r.execFn, destroyFn: r.destroyFn}
	r.mu.Lock()
	r.handles[opts.ID] = h
	r.mu.Unlock()
	return h, nil
}

func (r *fakeRuntime) getHandle(id string) *fakeHandle {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.handles[id]
}

func (h *fakeHandle) isDestroyed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.destroyed
}

func (r *fakeRuntime) CleanupOrphans(_ context.Context) (int, error) { return 0, nil }

func TestPersistentAndEphemeralLifecycles(t *testing.T) {
	rt := newFakeRuntime()
	mgr, err := New(rt, newFakeImageProvider(), Config{
		DefaultIsolation: types.IsolationProcess,
		ReapInterval:     50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer mgr.Close(context.Background())

	// 1. Create two isolated persistent environments with different isolation modes.
	envProc, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{
		Name:      "proc-env",
		Isolation: types.IsolationProcess,
		Lifecycle: types.LifecyclePersistent,
		Env:       map[string]string{"ROLE": "builder"},
	})
	if err != nil {
		t.Fatalf("create process env: %v", err)
	}
	envHV, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{
		Name:      "hv-env",
		Isolation: types.IsolationHyperV,
		Lifecycle: types.LifecyclePersistent,
	})
	if err != nil {
		t.Fatalf("create hyperv env: %v", err)
	}

	if len(mgr.ListEnvs()) != 2 {
		t.Fatalf("expected 2 active envs, got %d", len(mgr.ListEnvs()))
	}

	// Execute multiple commands in persistent env; it stays alive.
	res1, err := mgr.Exec(context.Background(), envProc.ID, types.ExecRequest{
		Command: "echo step1",
		Env:     map[string]string{"STEP": "1"},
	})
	if err != nil {
		t.Fatalf("exec 1: %v", err)
	}
	if res1.Destroyed {
		t.Fatal("persistent env should not be destroyed after normal exec")
	}

	// Verify env var merging.
	hProc := rt.getHandle(envProc.ID)
	if hProc.execs[0].Env["ROLE"] != "builder" || hProc.execs[0].Env["STEP"] != "1" {
		t.Fatalf("unexpected merged env: %#v", hProc.execs[0].Env)
	}

	// DestroyAfter tears down persistent env after exec.
	res2, err := mgr.Exec(context.Background(), envProc.ID, types.ExecRequest{
		Command:      "echo final",
		DestroyAfter: true,
	})
	if err != nil {
		t.Fatalf("exec 2: %v", err)
	}
	if !res2.Destroyed || !hProc.isDestroyed() {
		t.Fatal("expected envProc to be destroyed after DestroyAfter=true")
	}

	// 2. RunEphemeral creates, executes, and destroys automatically.
	ephRes, err := mgr.RunEphemeral(context.Background(), types.RunEphemeralRequest{
		Isolation: types.IsolationHyperV,
		Command:   "hostname",
	})
	if err != nil {
		t.Fatalf("RunEphemeral: %v", err)
	}
	if !ephRes.Destroyed {
		t.Fatal("expected ephemeral result to report Destroyed=true")
	}
	if !rt.getHandle(ephRes.EnvID).isDestroyed() {
		t.Fatal("expected ephemeral container handle to be destroyed")
	}

	// Only envHV should remain active.
	if envs := mgr.ListEnvs(); len(envs) != 1 || envs[0].ID != envHV.ID {
		t.Fatalf("unexpected remaining envs: %#v", envs)
	}
}

func TestIdleTTLReaping(t *testing.T) {
	rt := newFakeRuntime()
	mgr, err := New(rt, newFakeImageProvider(), Config{
		ReapInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer mgr.Close(context.Background())

	env, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{
		Lifecycle:  types.LifecyclePersistent,
		TTLSeconds: 1,
	})
	if err != nil {
		t.Fatalf("CreateEnv: %v", err)
	}

	// Fast-forward expiration in test via reapExpired directly.
	mgr.reapExpired(time.Now().UTC().Add(5 * time.Second))

	if _, err := mgr.GetEnv(env.ID); !errors.Is(err, ErrEnvNotFound) {
		t.Fatalf("expected expired env to be reaped, got err=%v", err)
	}
	if !rt.getHandle(env.ID).isDestroyed() {
		t.Fatal("expected handle Destroy to be invoked by reaper")
	}
}

func TestMaxEnvsGuardrail(t *testing.T) {
	rt := newFakeRuntime()
	mgr, err := New(rt, newFakeImageProvider(), Config{MaxEnvs: 1})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer mgr.Close(context.Background())

	if _, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{}); err != nil {
		t.Fatalf("first create failed: %v", err)
	}
	if _, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{}); !errors.Is(err, ErrMaxEnvs) {
		t.Fatalf("expected ErrMaxEnvs, got %v", err)
	}
}

func TestCustomEnvNameLookupAndUniqueness(t *testing.T) {
	rt := newFakeRuntime()
	mgr, err := New(rt, newFakeImageProvider(), Config{
		DefaultIsolation: types.IsolationHyperV,
		LockIsolation:    true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer mgr.Close(context.Background())

	// Invalid name should be rejected.
	if _, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{Name: "bad name/1"}); err == nil {
		t.Fatal("expected invalid name error")
	}

	env, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{
		Name:      "py-workspace",
		Isolation: types.IsolationProcess, // should be locked to HyperV
	})
	if err != nil {
		t.Fatalf("CreateEnv: %v", err)
	}
	if env.Isolation != types.IsolationHyperV {
		t.Fatalf("expected locked isolation hyperv, got %s", env.Isolation)
	}

	// Duplicate name (case-insensitive) should fail with ErrEnvNameExists.
	if _, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{Name: "PY-WORKSPACE"}); !errors.Is(err, ErrEnvNameExists) {
		t.Fatalf("expected ErrEnvNameExists, got %v", err)
	}

	// Lookup, exec, and destroy by custom name.
	got, err := mgr.GetEnv("py-workspace")
	if err != nil || got.ID != env.ID {
		t.Fatalf("GetEnv by name failed: got=%+v err=%v", got, err)
	}
	res, err := mgr.Exec(context.Background(), "py-workspace", types.ExecRequest{Command: "echo ok"})
	if err != nil || res.EnvID != env.ID || res.EnvName != "py-workspace" {
		t.Fatalf("Exec by name failed: res=%+v err=%v", res, err)
	}
	if err := mgr.DestroyEnv(context.Background(), "py-workspace"); err != nil {
		t.Fatalf("DestroyEnv by name failed: %v", err)
	}
	if _, err := mgr.GetEnv("py-workspace"); !errors.Is(err, ErrEnvNotFound) {
		t.Fatalf("expected ErrEnvNotFound after destroy, got %v", err)
	}
}

func TestWarmPoolAndAsyncDestroy(t *testing.T) {
	rt := newFakeRuntime()
	destroyStarted := make(chan struct{}, 8)
	releaseDestroy := make(chan struct{})
	rt.destroyFn = func(_ context.Context) error {
		destroyStarted <- struct{}{}
		<-releaseDestroy
		return nil
	}

	mgr, err := New(rt, newFakeImageProvider(), Config{
		DefaultIsolation: types.IsolationHyperV,
		LockIsolation:    true,
		WarmPoolSize:     1,
		AsyncDestroy:     true,
		ReapInterval:     time.Second,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	// Wait until the warm pool pre-warms 1 container.
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, ready := mgr.WarmPoolStats()
		if ready == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for warm pool to populate")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Claiming a named default env should hit the warm pool instantly.
	env1, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{Name: "fast-box"})
	if err != nil {
		t.Fatalf("CreateEnv: %v", err)
	}
	if !env1.FromWarmPool {
		t.Fatal("expected env1 to be served from warm pool")
	}

	// Pool should automatically refill back to 1 in the background.
	deadline = time.Now().Add(2 * time.Second)
	for {
		_, ready := mgr.WarmPoolStats()
		if ready == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for warm pool to refill")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Custom memory limit bypasses warm pool.
	envCustom, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{MemoryMB: 1024})
	if err != nil {
		t.Fatalf("CreateEnv custom: %v", err)
	}
	if envCustom.FromWarmPool {
		t.Fatal("expected custom resource env to bypass warm pool")
	}

	// Async destroy returns immediately even though destroyFn is blocked on releaseDestroy,
	// AND immediately frees the custom name "fast-box" for reuse!
	if err := mgr.DestroyEnv(context.Background(), "fast-box"); err != nil {
		t.Fatalf("DestroyEnv async: %v", err)
	}
	select {
	case <-destroyStarted:
	case <-time.After(time.Second):
		t.Fatal("expected async destroy goroutine to start")
	}

	// Reuse the freed name immediately (hits the refilled warm pool!).
	env2, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{Name: "fast-box"})
	if err != nil {
		t.Fatalf("recreate fast-box failed: %v", err)
	}
	if !env2.FromWarmPool {
		t.Fatal("expected recreated fast-box to hit refilled warm pool")
	}

	// Unblock destroys and verify Close() cleanly destroys all active, pooled, and async handles.
	close(releaseDestroy)
	if err := mgr.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	rt.mu.Lock()
	defer rt.mu.Unlock()
	for id, h := range rt.handles {
		h.mu.Lock()
		d := h.destroyed
		h.mu.Unlock()
		if !d {
			t.Fatalf("handle %s was leaked and not destroyed on Close()", id)
		}
	}
}

func waitForWarmPoolReady(t *testing.T, mgr *Manager, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, ready := mgr.WarmPoolStats()
		if ready >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for warm pool ready=%d (got %d)", want, ready)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestWarmPoolMatchesDefaultNetworkPolicy(t *testing.T) {
	t.Run("default_allowlist", func(t *testing.T) {
		rt := newFakeRuntime()
		mgr, err := New(rt, newFakeImageProvider(), Config{
			DefaultIsolation: types.IsolationProcess,
			DefaultNetworkPolicy: &types.NetworkPolicy{
				Mode:            types.NetworkModeAllowlist,
				AllowDomains:    []string{"github.com", "*.pypi.org"},
				AllowCIDRs:      []string{"1.1.1.1"},
				AllowPorts:      []uint16{80, 443},
				BlockPrivateNet: true,
			},
			DefaultNetworkBandwidthMax: 10_485_760,
			WarmPoolSize:               1,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer mgr.Close(context.Background())

		waitForWarmPoolReady(t, mgr, 1)

		// 1. Implicit default request hits warm pool and gets pre-configured network policy + QoS.
		env1, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{})
		if err != nil {
			t.Fatalf("CreateEnv default: %v", err)
		}
		if !env1.FromWarmPool {
			t.Fatal("expected default request to hit warm pool")
		}
		h1 := rt.getHandle(env1.ID)
		if !h1.createOpts.EnableNetwork || h1.createOpts.NetworkPolicy == nil || h1.createOpts.NetworkPolicy.Mode != types.NetworkModeAllowlist {
			t.Fatalf("expected warm container to be created with allowlist policy, got %+v", h1.createOpts)
		}
		if h1.createOpts.NetworkBandwidthMax != 10_485_760 || h1.createOpts.NetworkPolicy.MaxOutboundBandwidthBytes != 10_485_760 {
			t.Fatalf("expected warm container bandwidth cap 10485760, got opt=%d policy=%d", h1.createOpts.NetworkBandwidthMax, h1.createOpts.NetworkPolicy.MaxOutboundBandwidthBytes)
		}

		waitForWarmPoolReady(t, mgr, 1)

		// 2. Explicit semantically equivalent NetworkPolicy (reordered, different case, trailing dot, /32) hits warm pool.
		env2, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{
			NetworkPolicy: &types.NetworkPolicy{
				Mode:            types.NetworkModeAllowlist,
				AllowDomains:    []string{"*.PYPI.ORG.", "GitHub.com", "github.com"},
				AllowCIDRs:      []string{"1.1.1.1/32"},
				AllowPorts:      []uint16{443, 80},
				BlockPrivateNet: true,
			},
		})
		if err != nil {
			t.Fatalf("CreateEnv matching explicit policy: %v", err)
		}
		if !env2.FromWarmPool {
			t.Fatal("expected semantically matching explicit network_policy to hit warm pool")
		}

		waitForWarmPoolReady(t, mgr, 1)

		// 3. Explicit enable_network=true (resolves to allow_all) must bypass warm pool.
		envAllowAll, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{EnableNetwork: true})
		if err != nil {
			t.Fatalf("CreateEnv enable_network=true: %v", err)
		}
		if envAllowAll.FromWarmPool {
			t.Fatal("expected enable_network=true (allow_all) to bypass allowlist warm pool")
		}

		// 4. Explicit mode=none must bypass allowlist warm pool.
		envNone, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{
			NetworkPolicy: &types.NetworkPolicy{Mode: types.NetworkModeNone},
		})
		if err != nil {
			t.Fatalf("CreateEnv none: %v", err)
		}
		if envNone.FromWarmPool {
			t.Fatal("expected mode=none to bypass allowlist warm pool")
		}

		// 5. Different bandwidth cap must bypass warm pool.
		envDiffBW, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{
			NetworkBandwidthMax: 2_097_152,
		})
		if err != nil {
			t.Fatalf("CreateEnv diff bandwidth: %v", err)
		}
		if envDiffBW.FromWarmPool {
			t.Fatal("expected different network_bandwidth_max to bypass warm pool")
		}

		// 6. Different allow_domains must bypass warm pool.
		envDiffDomain, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{
			NetworkPolicy: &types.NetworkPolicy{
				Mode:            types.NetworkModeAllowlist,
				AllowDomains:    []string{"example.com"},
				BlockPrivateNet: true,
			},
		})
		if err != nil {
			t.Fatalf("CreateEnv diff domains: %v", err)
		}
		if envDiffDomain.FromWarmPool {
			t.Fatal("expected different allow_domains to bypass warm pool")
		}
	})

	t.Run("default_allow_all", func(t *testing.T) {
		rt := newFakeRuntime()
		mgr, err := New(rt, newFakeImageProvider(), Config{
			DefaultIsolation: types.IsolationProcess,
			WarmPoolSize:     1,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer mgr.Close(context.Background())

		if mgr.DefaultNetworkMode() != types.NetworkModeAllowAll {
			t.Fatalf("expected omitted DefaultNetworkPolicy to default to allow_all, got %q", mgr.DefaultNetworkMode())
		}
		waitForWarmPoolReady(t, mgr, 1)

		// Legacy enable_network=true resolves to allow_all, matching default allow_all warm pool.
		env1, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{EnableNetwork: true})
		if err != nil {
			t.Fatalf("CreateEnv enable_network=true: %v", err)
		}
		if !env1.FromWarmPool {
			t.Fatal("expected enable_network=true to hit default allow_all warm pool")
		}

		waitForWarmPoolReady(t, mgr, 1)

		// Explicit network_policy={mode: allow_all} also hits warm pool.
		env2, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{
			NetworkPolicy: &types.NetworkPolicy{Mode: types.NetworkModeAllowAll},
		})
		if err != nil {
			t.Fatalf("CreateEnv allow_all: %v", err)
		}
		if !env2.FromWarmPool {
			t.Fatal("expected explicit allow_all to hit default allow_all warm pool")
		}

		waitForWarmPoolReady(t, mgr, 1)

		// allow_all + block_private_net=true differs from plain allow_all and must bypass warm pool.
		envPriv, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{
			NetworkPolicy: &types.NetworkPolicy{Mode: types.NetworkModeAllowAll, BlockPrivateNet: true},
		})
		if err != nil {
			t.Fatalf("CreateEnv allow_all+block_private: %v", err)
		}
		if envPriv.FromWarmPool {
			t.Fatal("expected allow_all with block_private_net=true to bypass plain allow_all warm pool")
		}
	})

	t.Run("default_none", func(t *testing.T) {
		rt := newFakeRuntime()
		mgr, err := New(rt, newFakeImageProvider(), Config{
			DefaultIsolation:     types.IsolationProcess,
			DefaultNetworkPolicy: &types.NetworkPolicy{Mode: types.NetworkModeNone},
			WarmPoolSize:         1,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer mgr.Close(context.Background())

		waitForWarmPoolReady(t, mgr, 1)

		// Explicit mode=none matches default none warm pool.
		env1, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{
			NetworkPolicy: &types.NetworkPolicy{Mode: types.NetworkModeNone},
		})
		if err != nil {
			t.Fatalf("CreateEnv none: %v", err)
		}
		if !env1.FromWarmPool {
			t.Fatal("expected explicit mode=none to hit default none warm pool")
		}

		waitForWarmPoolReady(t, mgr, 1)

		// enable_network=true bypasses default none warm pool.
		env2, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{EnableNetwork: true})
		if err != nil {
			t.Fatalf("CreateEnv enable_network=true: %v", err)
		}
		if env2.FromWarmPool {
			t.Fatal("expected enable_network=true to bypass default none warm pool")
		}
	})
}

type fakeFullHandle struct {
	*fakeHandle
	mounts        []types.MountSpec
	mountErr      error
	paused        bool
	updatedPolicy *types.NetworkPolicy
	stats         *types.EnvStats
}

func (h *fakeFullHandle) MountDir(_ context.Context, spec types.MountSpec) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.mountErr != nil {
		return h.mountErr
	}
	h.mounts = append(h.mounts, spec)
	return nil
}

func (h *fakeFullHandle) UnmountDir(_ context.Context, containerPath string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []types.MountSpec
	for _, m := range h.mounts {
		if m.ContainerPath != containerPath {
			out = append(out, m)
		}
	}
	h.mounts = out
	return nil
}

func (h *fakeFullHandle) Pause(_ context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.paused = true
	return nil
}

func (h *fakeFullHandle) Resume(_ context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.paused = false
	return nil
}

func (h *fakeFullHandle) UpdateNetworkPolicy(_ context.Context, policy *types.NetworkPolicy) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.updatedPolicy = policy
	return nil
}

func (h *fakeFullHandle) Stats(_ context.Context) (*types.EnvStats, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stats != nil {
		cp := *h.stats
		return &cp, nil
	}
	return &types.EnvStats{
		HCSState: "Running",
		CPU:      &types.EnvCPUStats{TotalRuntimeMS: 123},
		Memory:   &types.EnvMemoryStats{CommitBytes: 4096},
	}, nil
}

type fakeFullRuntime struct {
	mu           sync.Mutex
	handles      map[string]*fakeFullHandle
	failHotMount bool
}

func (r *fakeFullRuntime) Create(_ context.Context, opts runtime.CreateOptions) (runtime.ContainerHandle, error) {
	h := &fakeFullHandle{
		fakeHandle: &fakeHandle{id: opts.ID, isolation: opts.Isolation, createOpts: opts},
		mounts:     append([]types.MountSpec(nil), opts.Mounts...),
	}
	r.mu.Lock()
	if r.failHotMount && len(opts.Mounts) == 0 {
		h.mountErr = errors.New("simulated hot mount failure")
	}
	r.handles[opts.ID] = h
	r.mu.Unlock()
	return h, nil
}

func (r *fakeFullRuntime) getHandle(id string) *fakeFullHandle {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.handles[id]
}

func (r *fakeFullRuntime) CleanupOrphans(_ context.Context) (int, error) { return 0, nil }

func TestWarmPoolHotMountAndLifecycleFeatures(t *testing.T) {
	rt := &fakeFullRuntime{handles: make(map[string]*fakeFullHandle)}
	mgr, err := New(rt, newFakeImageProvider(), Config{
		DefaultIsolation: types.IsolationHyperV,
		DefaultNetworkPolicy: &types.NetworkPolicy{
			Mode:         types.NetworkModeAllowlist,
			AllowDomains: []string{"github.com"},
		},
		WarmPoolSize: 1,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer mgr.Close(context.Background())

	waitForWarmPoolReady(t, mgr, 1)

	// 1. CreateEnv with mounts hits warm pool and hot-mounts directories!
	env1, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{
		Name: "warm-with-mount",
		Mounts: []types.MountSpec{
			{HostPath: `D:\Code`, ContainerPath: `C:\Code`, ReadOnly: true},
		},
	})
	if err != nil {
		t.Fatalf("CreateEnv with mount: %v", err)
	}
	if !env1.FromWarmPool {
		t.Fatal("expected request with mounts to hit warm pool via hot-mount")
	}
	h1 := rt.getHandle(env1.ID)
	h1.mu.Lock()
	mounts1 := append([]types.MountSpec(nil), h1.mounts...)
	h1.mu.Unlock()
	if len(mounts1) != 1 || mounts1[0].ContainerPath != `C:\Code` || !mounts1[0].ReadOnly {
		t.Fatalf("expected hot-mounted C:\\Code (ro=true), got %+v", mounts1)
	}

	// 2. Stats returns live metrics populated with env metadata.
	stats, err := mgr.GetEnvStats(context.Background(), "warm-with-mount")
	if err != nil {
		t.Fatalf("GetEnvStats: %v", err)
	}
	if stats.EnvID != env1.ID || stats.EnvName != "warm-with-mount" || stats.CPU == nil || stats.CPU.TotalRuntimeMS != 123 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	// 3. Pause blocks Exec with ErrEnvPaused; Resume restores Running and Exec succeeds.
	pausedInfo, err := mgr.PauseEnv(context.Background(), "warm-with-mount")
	h1.mu.Lock()
	pausedAfterPause := h1.paused
	h1.mu.Unlock()
	if err != nil || pausedInfo.Status != types.StatusPaused || !pausedAfterPause {
		t.Fatalf("PauseEnv failed: info=%+v err=%v paused=%v", pausedInfo, err, pausedAfterPause)
	}
	if _, err := mgr.Exec(context.Background(), "warm-with-mount", types.ExecRequest{Command: "echo hi"}); !errors.Is(err, ErrEnvPaused) {
		t.Fatalf("expected ErrEnvPaused on Exec while paused, got %v", err)
	}
	resumedInfo, err := mgr.ResumeEnv(context.Background(), "warm-with-mount")
	h1.mu.Lock()
	pausedAfterResume := h1.paused
	h1.mu.Unlock()
	if err != nil || resumedInfo.Status != types.StatusRunning || pausedAfterResume {
		t.Fatalf("ResumeEnv failed: info=%+v err=%v paused=%v", resumedInfo, err, pausedAfterResume)
	}
	if _, err := mgr.Exec(context.Background(), "warm-with-mount", types.ExecRequest{Command: "echo ok"}); err != nil {
		t.Fatalf("Exec after resume failed: %v", err)
	}

	// 4. Hot-update network policy succeeds and updates EnvInfo; switching to mode=none is rejected.
	updated, err := mgr.UpdateNetworkPolicy(context.Background(), "warm-with-mount", &types.NetworkPolicy{
		Mode:                      types.NetworkModeAllowlist,
		AllowDomains:              []string{"github.com", "pypi.org"},
		MaxOutboundBandwidthBytes: 5_000_000,
	})
	if err != nil {
		t.Fatalf("UpdateNetworkPolicy: %v", err)
	}
	if updated.NetworkPolicy == nil || len(updated.NetworkPolicy.AllowDomains) != 2 || updated.NetworkBandwidthMax != 5_000_000 {
		t.Fatalf("unexpected updated env network policy: %+v", updated)
	}
	if _, err := mgr.UpdateNetworkPolicy(context.Background(), "warm-with-mount", &types.NetworkPolicy{Mode: types.NetworkModeNone}); err == nil {
		t.Fatal("expected hot-switch to mode=none to be rejected")
	}

	// 5. If hot-mount fails on a claimed warm container, manager destroys it and falls back cleanly to cold create!
	rt.mu.Lock()
	rt.failHotMount = true
	rt.mu.Unlock()
	waitForWarmPoolReady(t, mgr, 1)
	// Replace pooled handle's mountErr to simulate failure on the already-pooled entry.
	mgr.mu.Lock()
	pooledID := mgr.pool[0].id
	mgr.mu.Unlock()
	pooledHandle := rt.getHandle(pooledID)
	pooledHandle.mu.Lock()
	pooledHandle.mountErr = errors.New("simulated hot mount failure")
	pooledHandle.mu.Unlock()

	envFallback, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{
		Name: "fallback-cold",
		Mounts: []types.MountSpec{
			{HostPath: `D:\Code`, ContainerPath: `C:\Code`},
		},
	})
	if err != nil {
		t.Fatalf("CreateEnv fallback: %v", err)
	}
	if envFallback.FromWarmPool {
		t.Fatal("expected failed hot-mount to fall back to cold create (FromWarmPool=false)")
	}
	if !pooledHandle.isDestroyed() {
		t.Fatal("expected failed warm pool container to be destroyed on fallback")
	}
}

func TestDefaultShellGitBash(t *testing.T) {
	rt := newFakeRuntime()
	mgr, err := New(rt, newFakeImageProvider(), Config{
		DefaultIsolation: types.IsolationProcess,
		DefaultShell:     "git-bash", // alias should normalize to ShellGitBash
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer mgr.Close(context.Background())

	if mgr.DefaultShell() != types.ShellGitBash {
		t.Fatalf("expected DefaultShell=%q, got %q", types.ShellGitBash, mgr.DefaultShell())
	}

	env, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{Name: "bash-box"})
	if err != nil {
		t.Fatalf("CreateEnv: %v", err)
	}

	// Omitting shell uses DefaultShell (gitbash).
	if _, err := mgr.Exec(context.Background(), env.ID, types.ExecRequest{Command: "echo hi"}); err != nil {
		t.Fatalf("Exec default shell: %v", err)
	}
	// Explicit shell overrides DefaultShell per call.
	if _, err := mgr.Exec(context.Background(), env.ID, types.ExecRequest{Command: "Write-Output hi", Shell: types.ShellPowerShell}); err != nil {
		t.Fatalf("Exec override shell: %v", err)
	}

	h := rt.getHandle(env.ID)
	if len(h.execs) != 2 {
		t.Fatalf("expected 2 execs, got %d", len(h.execs))
	}
	if h.execs[0].Shell != types.ShellGitBash {
		t.Fatalf("expected first exec to inherit DefaultShell=%q, got %q", types.ShellGitBash, h.execs[0].Shell)
	}
	if h.execs[1].Shell != types.ShellPowerShell {
		t.Fatalf("expected second exec to use override shell=%q, got %q", types.ShellPowerShell, h.execs[1].Shell)
	}
}

func TestHostPathAccessControl(t *testing.T) {
	allowedDir := t.TempDir()
	outsideDir := t.TempDir()

	rt := &fakeFullRuntime{handles: make(map[string]*fakeFullHandle)}
	mgr, err := New(rt, newFakeImageProvider(), Config{
		DefaultIsolation: types.IsolationProcess,
		AllowedHostRoots: []string{allowedDir},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer mgr.Close(context.Background())

	// Mount inside allowed_host_roots succeeds.
	env, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{
		Mounts: []types.MountSpec{
			{HostPath: allowedDir, ContainerPath: `C:\work`},
		},
	})
	if err != nil {
		t.Fatalf("expected allowed host path to succeed: %v", err)
	}

	// Mount outside allowed_host_roots fails with ErrHostPathForbidden.
	if _, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{
		Mounts: []types.MountSpec{
			{HostPath: outsideDir, ContainerPath: `C:\forbidden`},
		},
	}); !errors.Is(err, ErrHostPathForbidden) {
		t.Fatalf("expected ErrHostPathForbidden for outside mount, got %v", err)
	}
	if _, err := mgr.MountDir(context.Background(), env.ID, types.MountDirRequest{
		HostPath: outsideDir, ContainerPath: `C:\forbidden`,
	}); !errors.Is(err, ErrHostPathForbidden) {
		t.Fatalf("expected ErrHostPathForbidden on MountDir, got %v", err)
	}
	if _, err := mgr.CopyToEnv(context.Background(), env.ID, types.CopyToEnvRequest{
		HostPath: outsideDir, ContainerPath: `C:\forbidden`,
	}); !errors.Is(err, ErrHostPathForbidden) {
		t.Fatalf("expected ErrHostPathForbidden on CopyToEnv, got %v", err)
	}
	if _, err := mgr.CopyFromEnv(context.Background(), env.ID, types.CopyFromEnvRequest{
		ContainerPath: `C:\work`, HostPath: outsideDir,
	}); !errors.Is(err, ErrHostPathForbidden) {
		t.Fatalf("expected ErrHostPathForbidden on CopyFromEnv, got %v", err)
	}
}

type slowConcurrentRuntime struct {
	fakeRuntime
	delay       time.Duration
	inFlight    int
	maxInFlight int
}

func (r *slowConcurrentRuntime) Create(ctx context.Context, opts runtime.CreateOptions) (runtime.ContainerHandle, error) {
	r.mu.Lock()
	r.inFlight++
	if r.inFlight > r.maxInFlight {
		r.maxInFlight = r.inFlight
	}
	r.mu.Unlock()

	select {
	case <-time.After(r.delay):
	case <-ctx.Done():
		r.mu.Lock()
		r.inFlight--
		r.mu.Unlock()
		return nil, ctx.Err()
	}

	r.mu.Lock()
	r.inFlight--
	r.mu.Unlock()
	return r.fakeRuntime.Create(ctx, opts)
}

func TestWarmPoolConcurrentRefill(t *testing.T) {
	rt := &slowConcurrentRuntime{
		fakeRuntime: fakeRuntime{handles: make(map[string]*fakeHandle)},
		delay:       120 * time.Millisecond,
	}
	start := time.Now()
	mgr, err := New(rt, newFakeImageProvider(), Config{
		DefaultIsolation: types.IsolationProcess,
		WarmPoolSize:     4,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer mgr.Close(context.Background())

	deadline := time.Now().Add(2 * time.Second)
	for {
		_, ready := mgr.WarmPoolStats()
		if ready >= 4 || time.Now().After(deadline) {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	elapsed := time.Since(start)
	if _, ready := mgr.WarmPoolStats(); ready != 4 {
		t.Fatalf("expected warm pool to fill to 4, got %d", ready)
	}
	rt.mu.Lock()
	peak := rt.maxInFlight
	rt.mu.Unlock()
	if peak < 2 {
		t.Fatalf("expected concurrent warm pool refill (peak >= 2), got %d", peak)
	}
	if elapsed >= 420*time.Millisecond {
		t.Fatalf("expected parallel warm refill faster than serial 480ms, took %v (peak=%d)", elapsed, peak)
	}
}

func TestDefaultReuseShellForwarding(t *testing.T) {
	rt := newFakeRuntime()
	mgr, err := New(rt, newFakeImageProvider(), Config{
		DefaultIsolation:  types.IsolationProcess,
		DefaultReuseShell: true,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer mgr.Close(context.Background())

	env, err := mgr.CreateEnv(context.Background(), types.CreateEnvRequest{Name: "reuse-box"})
	if err != nil {
		t.Fatalf("CreateEnv: %v", err)
	}
	if _, err := mgr.Exec(context.Background(), env.ID, types.ExecRequest{Command: "echo fast"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	h := rt.getHandle(env.ID)
	if len(h.execs) != 1 || !h.execs[0].ReuseShell {
		t.Fatalf("expected ReuseShell=true inherited from Config.DefaultReuseShell, got %+v", h.execs)
	}
}
