//go:build windows

package manager

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coldthunder11/lockaway/pkg/image"
	"github.com/coldthunder11/lockaway/pkg/runtime"
	"github.com/coldthunder11/lockaway/pkg/types"
)

func TestWarmPoolDefaultNetworkPolicyIntegration(t *testing.T) {
	if os.Getenv("LOCKAWAY_INTEGRATION") != "1" {
		t.Skip("set LOCKAWAY_INTEGRATION=1 to run live HCS warm pool network policy integration test")
	}

	dataDir := filepath.Join("..", "..", ".lockaway")
	store, err := image.NewStore(dataDir)
	if err != nil {
		t.Fatalf("image.NewStore: %v", err)
	}
	imgRef := types.DefaultDevImage
	if _, err := store.Get(imgRef); err != nil {
		imgRef, err = runtime.SelectBaseImage(runtime.DetectHostOS(), types.IsolationProcess)
		if err != nil {
			t.Fatalf("SelectBaseImage: %v", err)
		}
	}

	rt, err := runtime.NewHCSRuntime(dataDir)
	if err != nil {
		t.Fatalf("NewHCSRuntime: %v", err)
	}

	mgr, err := New(rt, &image.Provider{Store: store}, Config{
		DefaultImage:     imgRef,
		DefaultIsolation: types.IsolationProcess,
		DefaultNetworkPolicy: &types.NetworkPolicy{
			Mode:            types.NetworkModeAllowlist,
			AllowDomains:    []string{"baidu.com"},
			BlockPrivateNet: true,
		},
		WarmPoolSize: 1,
		AsyncDestroy: false,
	})
	if err != nil {
		t.Fatalf("manager.New: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := mgr.Close(ctx); err != nil {
			t.Errorf("mgr.Close: %v", err)
		}
	}()

	// Wait for warm pool to pre-warm 1 container with the default allowlist policy.
	deadline := time.Now().Add(45 * time.Second)
	for {
		_, ready := mgr.WarmPoolStats()
		if ready >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for live warm pool container")
		}
		time.Sleep(100 * time.Millisecond)
	}

	ctx := context.Background()

	// 1. Explicit semantically matching policy (different casing + trailing dot) should hit the warm pool instantly.
	t0 := time.Now()
	env1, err := mgr.CreateEnv(ctx, types.CreateEnvRequest{
		Name: "warm-allowlist-hit",
		NetworkPolicy: &types.NetworkPolicy{
			Mode:            types.NetworkModeAllowlist,
			AllowDomains:    []string{"BAIDU.COM."},
			BlockPrivateNet: true,
		},
	})
	allocDur := time.Since(t0)
	if err != nil {
		t.Fatalf("CreateEnv matching policy: %v", err)
	}
	if !env1.FromWarmPool {
		t.Fatalf("expected FromWarmPool=true for matching default allowlist policy")
	}
	if env1.ContainerIP == "" {
		t.Fatalf("expected non-empty ContainerIP on warm-pooled allowlist container")
	}
	t.Logf("warm pool hit in %v (env=%s ip=%s mode=%s)", allocDur, env1.ID, env1.ContainerIP, env1.NetworkPolicy.Mode)

	// 2. Verify live DNS allowlist enforcement inside the warm-pooled container.
	execRes, err := mgr.Exec(ctx, env1.ID, types.ExecRequest{
		Command: `
try { $a = [System.Net.Dns]::GetHostAddresses("baidu.com") | Select-Object -First 1; Write-Output "ALLOW=$a" } catch { Write-Output "ALLOW_ERR=$_" }
try { $b = [System.Net.Dns]::GetHostAddresses("example.com"); Write-Output "BLOCK_LEAK=$b" } catch { Write-Output "BLOCKED_OK" }
`,
		TimeoutSeconds: 30,
	})
	if err != nil {
		t.Fatalf("Exec in warm-pooled container: %v", err)
	}
	t.Logf("exec stdout: %s", strings.TrimSpace(execRes.Stdout))
	if !strings.Contains(execRes.Stdout, "ALLOW=") || strings.Contains(execRes.Stdout, "ALLOW_ERR=") {
		t.Fatalf("expected baidu.com to resolve in warm-pooled allowlist container, got: %s (stderr: %s)", execRes.Stdout, execRes.Stderr)
	}
	if !strings.Contains(execRes.Stdout, "BLOCKED_OK") {
		t.Fatalf("expected example.com to be blocked in warm-pooled allowlist container, got: %s", execRes.Stdout)
	}

	// 3. Requesting a different policy (mode=none) must bypass the warm pool.
	envNone, err := mgr.CreateEnv(ctx, types.CreateEnvRequest{
		Name:          "warm-allowlist-miss-none",
		NetworkPolicy: &types.NetworkPolicy{Mode: types.NetworkModeNone},
	})
	if err != nil {
		t.Fatalf("CreateEnv mode=none: %v", err)
	}
	if envNone.FromWarmPool {
		t.Fatalf("expected FromWarmPool=false for mode=none against allowlist warm pool")
	}
	if envNone.ContainerIP != "" {
		t.Fatalf("expected empty ContainerIP for mode=none container, got %q", envNone.ContainerIP)
	}
}

func TestPerfAndUXFeaturesIntegration(t *testing.T) {
	if os.Getenv("LOCKAWAY_INTEGRATION") != "1" {
		t.Skip("set LOCKAWAY_INTEGRATION=1 to run live HCS Perf+UX integration tests")
	}

	dataDir := filepath.Join("..", "..", ".lockaway")
	store, err := image.NewStore(dataDir)
	if err != nil {
		t.Fatalf("image.NewStore: %v", err)
	}

	resolveImg := func(iso types.IsolationMode) string {
		// Prefer a CimFS-backed image when available so shared CimFS refcounting is exercised live.
		if imgs, err := store.List(); err == nil {
			for _, img := range imgs {
				if img.CimPath != "" {
					return img.Reference
				}
			}
		}
		if _, err := store.Get(types.DefaultDevImage); err == nil {
			return types.DefaultDevImage
		}
		ref, err := runtime.SelectBaseImage(runtime.DetectHostOS(), iso)
		if err != nil {
			t.Fatalf("SelectBaseImage(%s): %v", iso, err)
		}
		return ref
	}

	t.Run("Process_WarmHotMount_SharedCim_Stats_LiveNetUpdate", func(t *testing.T) {
		rt, err := runtime.NewHCSRuntime(dataDir)
		if err != nil {
			t.Fatalf("NewHCSRuntime: %v", err)
		}
		mgr, err := New(rt, &image.Provider{Store: store}, Config{
			DefaultImage:     resolveImg(types.IsolationProcess),
			DefaultIsolation: types.IsolationProcess,
			DefaultNetworkPolicy: &types.NetworkPolicy{
				Mode:            types.NetworkModeAllowlist,
				AllowDomains:    []string{"baidu.com"},
				BlockPrivateNet: true,
			},
			WarmPoolSize: 1,
			AsyncDestroy: false,
		})
		if err != nil {
			t.Fatalf("manager.New: %v", err)
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if err := mgr.Close(ctx); err != nil {
				t.Errorf("mgr.Close: %v", err)
			}
		}()

		// Wait for warm pool to populate.
		deadline := time.Now().Add(45 * time.Second)
		for {
			_, ready := mgr.WarmPoolStats()
			if ready >= 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for warm pool")
			}
			time.Sleep(100 * time.Millisecond)
		}

		// Create a temporary host directory with a marker file for warm-pool hot-mount verification.
		hostDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(hostDir, "hello.txt"), []byte("WARM_HOT_MOUNT_OK"), 0o644); err != nil {
			t.Fatalf("write marker: %v", err)
		}

		ctx := context.Background()
		t0 := time.Now()
		env1, err := mgr.CreateEnv(ctx, types.CreateEnvRequest{
			Name: "proc-warm-mount",
			Mounts: []types.MountSpec{
				{HostPath: hostDir, ContainerPath: `C:\hostdata`, ReadOnly: true},
			},
		})
		if err != nil {
			t.Fatalf("CreateEnv warm+mount: %v", err)
		}
		t.Logf("[process] warm+mount allocated in %v (from_warm_pool=%v ip=%s)", time.Since(t0), env1.FromWarmPool, env1.ContainerIP)
		if !env1.FromWarmPool {
			t.Fatal("expected FromWarmPool=true for request with mounts")
		}

		// Verify mounted file is readable inside container.
		resMount, err := mgr.Exec(ctx, env1.ID, types.ExecRequest{Command: `Get-Content C:\hostdata\hello.txt`})
		if err != nil || !strings.Contains(resMount.Stdout, "WARM_HOT_MOUNT_OK") {
			t.Fatalf("hot-mounted file read failed: res=%+v err=%v", resMount, err)
		}

		// Wait for warm pool to refill so 2 Process containers run concurrently sharing 1 CimFS volume!
		deadline = time.Now().Add(45 * time.Second)
		for {
			_, ready := mgr.WarmPoolStats()
			if ready >= 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("timed out waiting for warm pool refill")
			}
			time.Sleep(100 * time.Millisecond)
		}
		vols, refs := rt.SharedCimMountCount()
		t.Logf("[process] shared CimFS stats with 2 live containers: volumes=%d totalRefs=%d", vols, refs)
		if vols > 0 && (vols != 1 || refs != 2) {
			t.Fatalf("expected 1 shared CimFS volume with 2 refs, got vols=%d refs=%d", vols, refs)
		}

		// Live Stats verification.
		stats, err := mgr.GetEnvStats(ctx, env1.ID)
		if err != nil {
			t.Fatalf("GetEnvStats (process): %v", err)
		}
		t.Logf("[process] stats: state=%s uptime=%dms cpu=%+v mem=%+v net=%+v", stats.HCSState, stats.UptimeMS, stats.CPU, stats.Memory, stats.Network)
		if stats.CPU == nil || stats.Memory == nil || stats.Memory.CommitBytes == 0 {
			t.Fatalf("expected non-zero CPU/Memory stats on Process container, got %+v", stats)
		}

		// Live Network Policy hot-update: example.com is initially blocked -> add example.com -> resolves!
		before, err := mgr.Exec(ctx, env1.ID, types.ExecRequest{
			Command: `try { [System.Net.Dns]::GetHostAddresses("example.com") | Out-Null; Write-Output "LEAK" } catch { Write-Output "BLOCKED_BEFORE" }`,
		})
		if err != nil || !strings.Contains(before.Stdout, "BLOCKED_BEFORE") {
			t.Fatalf("expected example.com blocked before hot update, got %+v err=%v", before, err)
		}

		if _, err := mgr.UpdateNetworkPolicy(ctx, env1.ID, &types.NetworkPolicy{
			Mode:            types.NetworkModeAllowlist,
			AllowDomains:    []string{"baidu.com", "example.com"},
			BlockPrivateNet: true,
		}); err != nil {
			t.Fatalf("UpdateNetworkPolicy (process): %v", err)
		}

		after, err := mgr.Exec(ctx, env1.ID, types.ExecRequest{
			Command: `ipconfig /flushdns | Out-Null; try { $ip = [System.Net.Dns]::GetHostAddresses("example.com") | Select-Object -First 1; Write-Output "ALLOWED_AFTER=$ip" } catch { Write-Output "ERR_AFTER=$_" }`,
		})
		if err != nil || !strings.Contains(after.Stdout, "ALLOWED_AFTER=") {
			t.Fatalf("expected example.com allowed after hot update, got %+v err=%v", after, err)
		}
		t.Logf("[process] hot network update verified: %s", strings.TrimSpace(after.Stdout))
	})

	t.Run("HyperV_Stats_PauseResume_LiveNetUpdate", func(t *testing.T) {
		rt, err := runtime.NewHCSRuntime(dataDir)
		if err != nil {
			t.Fatalf("NewHCSRuntime: %v", err)
		}
		mgr, err := New(rt, &image.Provider{Store: store}, Config{
			DefaultImage:     resolveImg(types.IsolationHyperV),
			DefaultIsolation: types.IsolationHyperV,
			WarmPoolSize:     0,
			AsyncDestroy:     false,
		})
		if err != nil {
			t.Fatalf("manager.New: %v", err)
		}
		defer func() {
			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			if err := mgr.Close(ctx); err != nil {
				t.Errorf("mgr.Close: %v", err)
			}
		}()

		ctx := context.Background()
		env, err := mgr.CreateEnv(ctx, types.CreateEnvRequest{
			Name: "hv-ux-test",
			NetworkPolicy: &types.NetworkPolicy{
				Mode:            types.NetworkModeAllowlist,
				AllowDomains:    []string{"baidu.com"},
				BlockPrivateNet: true,
			},
		})
		if err != nil {
			t.Fatalf("CreateEnv (hyperv): %v", err)
		}

		// 1. Live Stats on Hyper-V.
		stats, err := mgr.GetEnvStats(ctx, env.ID)
		if err != nil {
			t.Fatalf("GetEnvStats (hyperv): %v", err)
		}
		t.Logf("[hyperv] stats: state=%s uptime=%dms cpu=%+v mem=%+v storage=%+v net=%+v", stats.HCSState, stats.UptimeMS, stats.CPU, stats.Memory, stats.Storage, stats.Network)
		if stats.Memory == nil && stats.CPU == nil {
			t.Fatalf("expected Hyper-V stats to populate CPU or Memory, got %+v", stats)
		}

		// 2. Live Network Policy hot-update on Hyper-V (WMI RemoveFeatureSettings + AddFeatureSettings).
		before, err := mgr.Exec(ctx, env.ID, types.ExecRequest{
			Command: `try { [System.Net.Dns]::GetHostAddresses("example.com") | Out-Null; Write-Output "LEAK" } catch { Write-Output "BLOCKED_BEFORE" }`,
		})
		if err != nil || !strings.Contains(before.Stdout, "BLOCKED_BEFORE") {
			t.Fatalf("expected example.com blocked before hot update (hyperv), got %+v err=%v", before, err)
		}

		tUpd := time.Now()
		if _, err := mgr.UpdateNetworkPolicy(ctx, env.ID, &types.NetworkPolicy{
			Mode:            types.NetworkModeAllowlist,
			AllowDomains:    []string{"baidu.com", "example.com"},
			BlockPrivateNet: true,
		}); err != nil {
			t.Fatalf("UpdateNetworkPolicy (hyperv): %v", err)
		}
		t.Logf("[hyperv] live network policy hot-update completed in %v", time.Since(tUpd))

		after, err := mgr.Exec(ctx, env.ID, types.ExecRequest{
			Command: `ipconfig /flushdns | Out-Null; try { $ip = [System.Net.Dns]::GetHostAddresses("example.com") | Select-Object -First 1; Write-Output "ALLOWED_AFTER=$ip" } catch { Write-Output "ERR_AFTER=$_" }`,
		})
		if err != nil || !strings.Contains(after.Stdout, "ALLOWED_AFTER=") {
			t.Fatalf("expected example.com allowed after hot update (hyperv), got %+v err=%v", after, err)
		}
		t.Logf("[hyperv] hot network update verified: %s", strings.TrimSpace(after.Stdout))

		// 3. Pause & Resume on Hyper-V UVM.
		pausedInfo, err := mgr.PauseEnv(ctx, env.ID)
		if err != nil {
			t.Fatalf("PauseEnv (hyperv): %v", err)
		}
		if pausedInfo.Status != types.StatusPaused {
			t.Fatalf("expected StatusPaused, got %s", pausedInfo.Status)
		}
		if _, err := mgr.Exec(ctx, env.ID, types.ExecRequest{Command: "echo blocked"}); err == nil {
			t.Fatal("expected Exec while paused to fail")
		}
		resumedInfo, err := mgr.ResumeEnv(ctx, env.ID)
		if err != nil {
			t.Fatalf("ResumeEnv (hyperv): %v", err)
		}
		if resumedInfo.Status != types.StatusRunning {
			t.Fatalf("expected StatusRunning after resume, got %s", resumedInfo.Status)
		}
		resAfter, err := mgr.Exec(ctx, env.ID, types.ExecRequest{Command: `Write-Output "RESUMED_OK"`})
		if err != nil || !strings.Contains(resAfter.Stdout, "RESUMED_OK") {
			t.Fatalf("Exec after resume failed: res=%+v err=%v", resAfter, err)
		}
		t.Logf("[hyperv] Pause/Resume verified cleanly!")
	})
}

func TestDefaultShellGitBashIntegration(t *testing.T) {
	if os.Getenv("LOCKAWAY_INTEGRATION") != "1" {
		t.Skip("set LOCKAWAY_INTEGRATION=1 to run live Git Bash container test")
	}

	hostGitDir := `C:\Program Files\Git`
	if _, err := os.Stat(filepath.Join(hostGitDir, "bin", "bash.exe")); err != nil {
		t.Skipf("host Git for Windows not found at %s: %v", hostGitDir, err)
	}

	dataDir := filepath.Join("..", "..", ".lockaway")
	store, err := image.NewStore(dataDir)
	if err != nil {
		t.Fatalf("image.NewStore: %v", err)
	}
	imgRef := types.DefaultDevImage
	if _, err := store.Get(imgRef); err != nil {
		imgRef, err = runtime.SelectBaseImage(runtime.DetectHostOS(), types.IsolationProcess)
		if err != nil {
			t.Fatalf("SelectBaseImage: %v", err)
		}
	}

	rt, err := runtime.NewHCSRuntime(dataDir)
	if err != nil {
		t.Fatalf("NewHCSRuntime: %v", err)
	}
	mgr, err := New(rt, &image.Provider{Store: store}, Config{
		DefaultImage:     imgRef,
		DefaultIsolation: types.IsolationProcess,
		DefaultShell:     types.ShellGitBash,
		WarmPoolSize:     0,
		AsyncDestroy:     false,
	})
	if err != nil {
		t.Fatalf("manager.New: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = mgr.Close(ctx)
	}()

	ctx := context.Background()
	env, err := mgr.CreateEnv(ctx, types.CreateEnvRequest{
		Name: "gitbash-live-test",
		Mounts: []types.MountSpec{
			{HostPath: hostGitDir, ContainerPath: `C:\gitbash`, ReadOnly: true},
		},
		Env: map[string]string{
			"PATH": `C:\gitbash\bin;C:\gitbash\cmd;C:\Windows\System32;C:\Windows`,
		},
	})
	if err != nil {
		t.Fatalf("CreateEnv: %v", err)
	}

	// Omit Shell -> must default to Git Bash; verify multi-line, quotes, UTF-8, stdin, exit code, and pwd.
	res, err := mgr.Exec(ctx, env.ID, types.ExecRequest{
		WorkDir: `C:\Windows`,
		Stdin:   "from-stdin-line\n",
		Command: "echo \"BASH_VER=$BASH_VERSION\"\r\necho \"PWD=$(pwd)\"\nread -r line\necho \"STDIN=$line\"\necho \"UTF8=你好GitBash\"\nexit 7",
	})
	if err != nil {
		t.Fatalf("Exec gitbash: %v", err)
	}
	t.Logf("gitbash exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	if res.ExitCode != 7 {
		t.Fatalf("expected exit code 7, got %d (stderr=%q)", res.ExitCode, res.Stderr)
	}
	for _, want := range []string{"BASH_VER=", "PWD=/c/Windows", "STDIN=from-stdin-line", "UTF8=你好GitBash"} {
		if !strings.Contains(res.Stdout, want) {
			t.Fatalf("expected %q in gitbash stdout, got: %q", want, res.Stdout)
		}
	}
}
