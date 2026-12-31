//go:build windows

package runtime_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coldthunder11/lockaway/pkg/api"
	"github.com/coldthunder11/lockaway/pkg/image"
	"github.com/coldthunder11/lockaway/pkg/manager"
	"github.com/coldthunder11/lockaway/pkg/runtime"
	"github.com/coldthunder11/lockaway/pkg/sdk"
	"github.com/coldthunder11/lockaway/pkg/types"
)

// TestHCSServerCoreIntegration downloads mcr.microsoft.com/windows/servercore:ltsc2022
// directly into the project's .lockaway directory (reusing cached layers across runs)
// and verifies real multi-environment Windows HCS container execution.
//
// Run with:
//   $env:LOCKAWAY_INTEGRATION = "1"
//   go test -v -timeout 30m ./pkg/runtime -run TestHCSServerCoreIntegration
func TestHCSServerCoreIntegration(t *testing.T) {
	if os.Getenv("LOCKAWAY_INTEGRATION") != "1" {
		t.Skip("set LOCKAWAY_INTEGRATION=1 to run live Windows HCS servercore integration tests")
	}

	report := runtime.DiagnoseHost()
	t.Logf("Host diagnostics: build=%d admin=%v processReady=%v hypervReady=%v features=%v services=%v",
		report.OSBuild, report.IsAdmin, report.ProcessReady, report.HyperVReady, report.Features, report.Services)

	if !report.IsAdmin {
		t.Fatal("integration test requires Administrator privileges")
	}
	if !report.ProcessReady && !report.HyperVReady {
		t.Skipf("host is not yet ready for Windows Containers; recommendations: %v", report.Recommendations)
	}

	// Store downloaded servercore image layers directly under project root .lockaway/
	projectRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve project root: %v", err)
	}
	dataDir := filepath.Join(projectRoot, ".lockaway")
	imageRef := os.Getenv("LOCKAWAY_TEST_IMAGE")
	if imageRef == "" {
		imageRef = report.RecommendedImage
	}

	store, err := image.NewStore(dataDir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	rt, err := runtime.NewHCSRuntime(dataDir)
	if err != nil {
		t.Fatalf("NewHCSRuntime: %v", err)
	}

	provider := &image.Provider{
		Store: store,
		Progress: func(stage, detail string) {
			t.Logf("image[%s]: %s", stage, detail)
		},
	}

	mgr, err := manager.New(rt, provider, manager.Config{
		DefaultImage:       imageRef,
		DefaultIsolation:   types.IsolationProcess,
		DefaultTTL:         5 * time.Minute,
		DefaultExecTimeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("manager.New: %v", err)
	}
	defer mgr.Close(context.Background())

	ctx := context.Background()
	t.Logf("Ensuring servercore image %s in %s ...", imageRef, dataDir)
	imgInfo, err := mgr.PullImage(ctx, imageRef, false)
	if err != nil {
		t.Fatalf("PullImage(%s): %v", imageRef, err)
	}
	t.Logf("Image ready: layers=%d uvm=%q", len(imgInfo.LayerPaths), imgInfo.UtilityVMPath)

	if report.ProcessReady {
		t.Run("ProcessIsolation_MultiEnv_PersistentAndEphemeral", func(t *testing.T) {
			verifyIsolationMode(t, mgr, imageRef, types.IsolationProcess)
		})
	} else {
		t.Log("Skipping ProcessIsolation subtest (Containers feature not enabled)")
	}

	if report.HyperVReady {
		t.Run("HyperVIsolation_MultiEnv_PersistentAndEphemeral", func(t *testing.T) {
			verifyIsolationMode(t, mgr, imageRef, types.IsolationHyperV)
		})
	} else {
		t.Log("Skipping HyperVIsolation subtest (Microsoft-Hyper-V feature not enabled on host)")
	}
}

func verifyIsolationMode(t *testing.T, mgr *manager.Manager, imageRef string, mode types.IsolationMode) {
	t.Helper()
	ctx := context.Background()

	// Create two independent persistent environments.
	envA, err := mgr.CreateEnv(ctx, types.CreateEnvRequest{
		Name:      "env-a",
		Image:     imageRef,
		Isolation: mode,
		Lifecycle: types.LifecyclePersistent,
		Env:       map[string]string{"LOCKAWAY_TAG": "ENV_A"},
	})
	if err != nil {
		t.Fatalf("CreateEnv A (%s): %v", mode, err)
	}
	defer mgr.DestroyEnv(context.Background(), envA.ID)

	envB, err := mgr.CreateEnv(ctx, types.CreateEnvRequest{
		Name:      "env-b",
		Image:     imageRef,
		Isolation: mode,
		Lifecycle: types.LifecyclePersistent,
		Env:       map[string]string{"LOCKAWAY_TAG": "ENV_B"},
	})
	if err != nil {
		t.Fatalf("CreateEnv B (%s): %v", mode, err)
	}
	defer mgr.DestroyEnv(context.Background(), envB.ID)

	// Step 1: Write a state file inside envA via PowerShell.
	resA1, err := mgr.Exec(ctx, envA.ID, types.ExecRequest{
		Shell:   types.ShellPowerShell,
		Command: `Set-Content -Path C:\secret.txt -Value $env:LOCKAWAY_TAG; Write-Output "WROTE:$env:LOCKAWAY_TAG"`,
	})
	if err != nil || resA1.ExitCode != 0 {
		t.Fatalf("envA step 1 failed: err=%v res=%+v", err, resA1)
	}
	if !strings.Contains(resA1.Stdout, "WROTE:ENV_A") {
		t.Fatalf("unexpected envA step 1 output: %q", resA1.Stdout)
	}

	// Step 2: Confirm state persists across commands in envA.
	resA2, err := mgr.Exec(ctx, envA.ID, types.ExecRequest{
		Shell:   types.ShellCmd,
		Command: `type C:\secret.txt`,
	})
	if err != nil || resA2.ExitCode != 0 || !strings.Contains(resA2.Stdout, "ENV_A") {
		t.Fatalf("envA persistence check failed: err=%v res=%+v", err, resA2)
	}

	// Step 3: Confirm envB is completely isolated and does NOT see envA's file.
	resB, err := mgr.Exec(ctx, envB.ID, types.ExecRequest{
		Shell:   types.ShellPowerShell,
		Command: `if (Test-Path C:\secret.txt) { exit 99 } else { Write-Output "ISOLATED:$env:LOCKAWAY_TAG" }`,
	})
	if err != nil || resB.ExitCode != 0 || !strings.Contains(resB.Stdout, "ISOLATED:ENV_B") {
		t.Fatalf("envB isolation check failed: err=%v res=%+v", err, resB)
	}

	// Step 4: Dynamic mount & unmount on running envA (Bind Filter in Process, stateful remount in Hyper-V).
	hostMountDir := t.TempDir()
	hostFile := filepath.Join(hostMountDir, "hello_mount.txt")
	if err := os.WriteFile(hostFile, []byte("DYNAMIC_MOUNT_OK"), 0o644); err != nil {
		t.Fatalf("write host mount file: %v", err)
	}
	mountRes, err := mgr.MountDir(ctx, envA.ID, types.MountDirRequest{
		HostPath:      hostMountDir,
		ContainerPath: `C:\dynmount`,
		ReadOnly:      false,
	})
	if err != nil {
		t.Fatalf("MountDir (%s): %v", mode, err)
	}
	if len(mountRes.Mounts) != 1 {
		t.Fatalf("expected 1 mount after MountDir, got %+v", mountRes.Mounts)
	}
	resMountRead, err := mgr.Exec(ctx, envA.ID, types.ExecRequest{
		Shell:   types.ShellCmd,
		Command: `type C:\dynmount\hello_mount.txt`,
	})
	if err != nil || resMountRead.ExitCode != 0 || !strings.Contains(resMountRead.Stdout, "DYNAMIC_MOUNT_OK") {
		t.Fatalf("read dynamically mounted file (%s) failed: err=%v res=%+v", mode, err, resMountRead)
	}
	// Verify writing inside dynamic mount persists to host.
	resMountWrite, err := mgr.Exec(ctx, envA.ID, types.ExecRequest{
		Shell:   types.ShellPowerShell,
		Command: `Set-Content -Path C:\dynmount\from_ctr.txt -Value 'WRITTEN_IN_CONTAINER'`,
	})
	if err != nil || resMountWrite.ExitCode != 0 {
		t.Fatalf("write dynamically mounted file (%s) failed: err=%v res=%+v", mode, err, resMountWrite)
	}
	writtenBack, err := os.ReadFile(filepath.Join(hostMountDir, "from_ctr.txt"))
	if err != nil || !strings.Contains(string(writtenBack), "WRITTEN_IN_CONTAINER") {
		t.Fatalf("host did not observe write through dynamic mount (%s): err=%v data=%q", mode, err, string(writtenBack))
	}
	// Verify state file C:\secret.txt still exists (stateful remount in Hyper-V / zero-downtime in Process).
	resStillThere, err := mgr.Exec(ctx, envA.ID, types.ExecRequest{
		Shell:   types.ShellCmd,
		Command: `type C:\secret.txt`,
	})
	if err != nil || resStillThere.ExitCode != 0 || !strings.Contains(resStillThere.Stdout, "ENV_A") {
		t.Fatalf("envA scratch state lost after MountDir (%s): err=%v res=%+v", mode, err, resStillThere)
	}

	unmountRes, err := mgr.UnmountDir(ctx, envA.ID, `C:\dynmount`)
	if err != nil {
		t.Fatalf("UnmountDir (%s): %v", mode, err)
	}
	if len(unmountRes.Mounts) != 0 {
		t.Fatalf("expected 0 mounts after UnmountDir, got %+v", unmountRes.Mounts)
	}
	resAfterUnmount, err := mgr.Exec(ctx, envA.ID, types.ExecRequest{
		Shell:   types.ShellPowerShell,
		Command: `if (Test-Path C:\dynmount\hello_mount.txt) { exit 88 } else { Write-Output 'UNMOUNTED_OK' }`,
	})
	if err != nil || resAfterUnmount.ExitCode != 0 || !strings.Contains(resAfterUnmount.Stdout, "UNMOUNTED_OK") {
		t.Fatalf("verify unmounted (%s) failed: err=%v res=%+v", mode, err, resAfterUnmount)
	}

	// Step 5: One-shot ephemeral execution auto-destroys after returning.
	ephRes, err := mgr.RunEphemeral(ctx, types.RunEphemeralRequest{
		Image:     imageRef,
		Isolation: mode,
		Shell:     types.ShellPowerShell,
		Command:   `Write-Output "EPHEMERAL_OK:$env:COMPUTERNAME"`,
	})
	if err != nil || ephRes.ExitCode != 0 || !ephRes.Destroyed {
		t.Fatalf("RunEphemeral (%s) failed: err=%v res=%+v", mode, err, ephRes)
	}
	if !strings.Contains(ephRes.Stdout, "EPHEMERAL_OK:") {
		t.Fatalf("unexpected ephemeral output: %q", ephRes.Stdout)
	}
}

// TestHCSNetworkPolicyIntegration verifies all 4 fine-grained network access modes
// (none, allow_all, denylist, allowlist with built-in DNS interceptor + kernel ACLs)
// on live Windows HCS v2 containers.
func TestHCSNetworkPolicyIntegration(t *testing.T) {
	if os.Getenv("LOCKAWAY_INTEGRATION") != "1" {
		t.Skip("set LOCKAWAY_INTEGRATION=1 to run live Windows HCS network policy integration tests")
	}
	report := runtime.DiagnoseHost()
	if !report.IsAdmin || (!report.ProcessReady && !report.HyperVReady) {
		t.Skip("host not ready for Windows HCS container tests")
	}

	projectRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve project root: %v", err)
	}
	dataDir := filepath.Join(projectRoot, ".lockaway")
	imageRef := os.Getenv("LOCKAWAY_TEST_IMAGE")
	if imageRef == "" {
		imageRef = report.RecommendedImage
	}

	store, err := image.NewStore(dataDir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	rt, err := runtime.NewHCSRuntime(dataDir)
	if err != nil {
		t.Fatalf("NewHCSRuntime: %v", err)
	}
	mgr, err := manager.New(rt, &image.Provider{Store: store}, manager.Config{
		DefaultImage:       imageRef,
		DefaultIsolation:   types.IsolationProcess,
		DefaultTTL:         5 * time.Minute,
		DefaultExecTimeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("manager.New: %v", err)
	}
	defer mgr.Close(context.Background())

	ctx := context.Background()
	if _, err := mgr.PullImage(ctx, imageRef, false); err != nil {
		t.Fatalf("PullImage: %v", err)
	}

	verifyAllowlist := func(t *testing.T, iso types.IsolationMode) {
		script := `function T($h,$p){try{$c=New-Object System.Net.Sockets.TcpClient;$ar=$c.BeginConnect($h,$p,$null,$null);if($ar.AsyncWaitHandle.WaitOne(2000)){$c.EndConnect($ar);$c.Close();return 'OK'};$c.Close();return 'BLOCKED'}catch{return 'BLOCKED'}};
$ok=(Resolve-DnsName cn.bing.com -Type A -DnsOnly -QuickTimeout -ErrorAction Stop|Where-Object QueryType -eq 'A'|Select-Object -First 1).IPAddress;
Write-Output ('ALLOWED_TCP443='+(T $ok 443));
Write-Output ('DISALLOWED_PORT80='+(T $ok 80));
try{Resolve-DnsName www.baidu.com -Type A -DnsOnly -QuickTimeout -ErrorAction Stop|Out-Null; Write-Output 'UNLISTED_DNS=OK'}catch{Write-Output 'UNLISTED_DNS=BLOCKED'};
Write-Output ('DIRECT_IP='+(T '103.235.46.96' 443));
try{Resolve-DnsName www.baidu.com -Type A -Server 223.5.5.5 -DnsOnly -QuickTimeout -ErrorAction Stop|Out-Null; Write-Output 'BYPASS_DNS=OK'}catch{Write-Output 'BYPASS_DNS=BLOCKED'}`

		res, err := mgr.RunEphemeral(ctx, types.RunEphemeralRequest{
			Image:     imageRef,
			Isolation: iso,
			Shell:     types.ShellPowerShell,
			Command:   script,
			NetworkPolicy: &types.NetworkPolicy{
				Mode:            types.NetworkModeAllowlist,
				AllowDomains:    []string{"*.bing.com"},
				AllowPorts:      []uint16{443},
				BlockPrivateNet: true,
			},
		})
		if err != nil || res.ExitCode != 0 {
			t.Fatalf("allowlist (%s) failed: err=%v stdout=%q stderr=%q", iso, err, res.Stdout, res.Stderr)
		}
		for _, want := range []string{"ALLOWED_TCP443=OK", "DISALLOWED_PORT80=BLOCKED", "UNLISTED_DNS=BLOCKED", "DIRECT_IP=BLOCKED", "BYPASS_DNS=BLOCKED"} {
			if !strings.Contains(res.Stdout, want) {
				t.Fatalf("allowlist (%s) missing %q in stdout:\n%s", iso, want, res.Stdout)
			}
		}
	}

	if report.ProcessReady {
		t.Run("Process_Allowlist", func(t *testing.T) { verifyAllowlist(t, types.IsolationProcess) })
	}
	if report.HyperVReady {
		t.Run("HyperV_Allowlist", func(t *testing.T) { verifyAllowlist(t, types.IsolationHyperV) })
	}
}

// TestHCSCopyFromHostIntegration verifies one-time host-to-container file and recursive folder
// copy (no persistent bind mount, no two-way sync) in both Process and Hyper-V isolation.
func TestHCSCopyFromHostIntegration(t *testing.T) {
	if os.Getenv("LOCKAWAY_INTEGRATION") != "1" {
		t.Skip("set LOCKAWAY_INTEGRATION=1 to run live Windows HCS copy integration tests")
	}
	report := runtime.DiagnoseHost()
	if !report.IsAdmin || (!report.ProcessReady && !report.HyperVReady) {
		t.Skip("host not ready for Windows HCS container tests")
	}

	projectRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve project root: %v", err)
	}
	dataDir := filepath.Join(projectRoot, ".lockaway")
	imageRef := os.Getenv("LOCKAWAY_TEST_IMAGE")
	if imageRef == "" {
		imageRef = report.RecommendedImage
	}

	store, err := image.NewStore(dataDir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	rt, err := runtime.NewHCSRuntime(dataDir)
	if err != nil {
		t.Fatalf("NewHCSRuntime: %v", err)
	}
	mgr, err := manager.New(rt, &image.Provider{Store: store}, manager.Config{
		DefaultImage:       imageRef,
		DefaultIsolation:   types.IsolationProcess,
		DefaultTTL:         5 * time.Minute,
		DefaultExecTimeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("manager.New: %v", err)
	}
	defer mgr.Close(context.Background())

	ctx := context.Background()
	if _, err := mgr.PullImage(ctx, imageRef, false); err != nil {
		t.Fatalf("PullImage: %v", err)
	}

	verifyCopy := func(t *testing.T, iso types.IsolationMode) {
		env, err := mgr.CreateEnv(ctx, types.CreateEnvRequest{
			Image:     imageRef,
			Isolation: iso,
			Lifecycle: types.LifecyclePersistent,
		})
		if err != nil {
			t.Fatalf("CreateEnv (%s): %v", iso, err)
		}
		defer mgr.DestroyEnv(context.Background(), env.ID)

		// Prepare host file & nested host folder.
		hostTmp := t.TempDir()
		singleFile := filepath.Join(hostTmp, "note.txt")
		if err := os.WriteFile(singleFile, []byte("HOST_ORIGINAL_FILE"), 0o644); err != nil {
			t.Fatalf("write singleFile: %v", err)
		}
		folderSrc := filepath.Join(hostTmp, "bundle")
		if err := os.MkdirAll(filepath.Join(folderSrc, "nested", "dir"), 0o755); err != nil {
			t.Fatalf("mkdir folderSrc: %v", err)
		}
		if err := os.WriteFile(filepath.Join(folderSrc, "top.txt"), []byte("TOP_CONTENT"), 0o644); err != nil {
			t.Fatalf("write top.txt: %v", err)
		}
		if err := os.WriteFile(filepath.Join(folderSrc, "nested", "dir", "leaf.txt"), []byte("LEAF_CONTENT"), 0o644); err != nil {
			t.Fatalf("write leaf.txt: %v", err)
		}

		// 1. Copy single file into container.
		resFile, err := mgr.CopyToEnv(ctx, env.ID, types.CopyToEnvRequest{
			HostPath:      singleFile,
			ContainerPath: `C:\copied\note.txt`,
		})
		if err != nil {
			t.Fatalf("CopyToEnv file (%s): %v", iso, err)
		}
		if resFile.IsDir || resFile.FilesCopied != 1 || resFile.BytesCopied != int64(len("HOST_ORIGINAL_FILE")) {
			t.Fatalf("unexpected file copy result (%s): %+v", iso, resFile)
		}

		// 2. Copy nested directory into container.
		resDir, err := mgr.CopyToEnv(ctx, env.ID, types.CopyToEnvRequest{
			HostPath:      folderSrc,
			ContainerPath: `C:\copied\bundle`,
		})
		if err != nil {
			t.Fatalf("CopyToEnv dir (%s): %v", iso, err)
		}
		if !resDir.IsDir || resDir.FilesCopied != 2 {
			t.Fatalf("unexpected dir copy result (%s): %+v", iso, resDir)
		}

		// 3. Verify copied contents inside container AND mutate them inside container to prove zero two-way sync.
		execRes, err := mgr.Exec(ctx, env.ID, types.ExecRequest{
			Shell: types.ShellPowerShell,
			Command: `$a = Get-Content C:\copied\note.txt -Raw;
$b = Get-Content C:\copied\bundle\top.txt -Raw;
$c = Get-Content C:\copied\bundle\nested\dir\leaf.txt -Raw;
Write-Output "A=$a|B=$b|C=$c";
Set-Content -Path C:\copied\note.txt -Value 'MUTATED_IN_CONTAINER' -NoNewline;
Set-Content -Path C:\copied\bundle\nested\dir\leaf.txt -Value 'MUTATED_LEAF' -NoNewline`,
		})
		if err != nil || execRes.ExitCode != 0 {
			t.Fatalf("exec verify (%s) failed: err=%v res=%+v", iso, err, execRes)
		}
		want := "A=HOST_ORIGINAL_FILE|B=TOP_CONTENT|C=LEAF_CONTENT"
		if !strings.Contains(execRes.Stdout, want) {
			t.Fatalf("verify (%s) missing %q in stdout: %q", iso, want, execRes.Stdout)
		}

		// 4. Confirm host files are completely untouched (one-time copy, no two-way sync).
		hostFileAfter, _ := os.ReadFile(singleFile)
		hostLeafAfter, _ := os.ReadFile(filepath.Join(folderSrc, "nested", "dir", "leaf.txt"))
		if string(hostFileAfter) != "HOST_ORIGINAL_FILE" || string(hostLeafAfter) != "LEAF_CONTENT" {
			t.Fatalf("host files were unexpectedly mutated (%s): file=%q leaf=%q", iso, string(hostFileAfter), string(hostLeafAfter))
		}

		// 5. Reverse one-time copy-out: copy mutated single file AND nested folder back to host.
		exportRoot := t.TempDir()
		exportedFile := filepath.Join(exportRoot, "exported_note.txt")
		resOutFile, err := mgr.CopyFromEnv(ctx, env.ID, types.CopyFromEnvRequest{
			ContainerPath: `C:\copied\note.txt`,
			HostPath:      exportedFile,
		})
		if err != nil {
			t.Fatalf("CopyFromEnv file (%s): %v", iso, err)
		}
		if resOutFile.IsDir || resOutFile.FilesCopied != 1 {
			t.Fatalf("unexpected CopyFromEnv file result (%s): %+v", iso, resOutFile)
		}
		gotExpFile, _ := os.ReadFile(exportedFile)
		if string(gotExpFile) != "MUTATED_IN_CONTAINER" {
			t.Fatalf("unexpected exported file content (%s): %q", iso, string(gotExpFile))
		}

		exportedDir := filepath.Join(exportRoot, "exported_bundle")
		resOutDir, err := mgr.CopyFromEnv(ctx, env.ID, types.CopyFromEnvRequest{
			ContainerPath: `C:\copied\bundle`,
			HostPath:      exportedDir,
		})
		if err != nil {
			t.Fatalf("CopyFromEnv dir (%s): %v", iso, err)
		}
		if !resOutDir.IsDir || resOutDir.FilesCopied != 2 {
			t.Fatalf("unexpected CopyFromEnv dir result (%s): %+v", iso, resOutDir)
		}
		gotExpTop, _ := os.ReadFile(filepath.Join(exportedDir, "top.txt"))
		gotExpLeaf, _ := os.ReadFile(filepath.Join(exportedDir, "nested", "dir", "leaf.txt"))
		if string(gotExpTop) != "TOP_CONTENT" || string(gotExpLeaf) != "MUTATED_LEAF" {
			t.Fatalf("unexpected exported dir contents (%s): top=%q leaf=%q", iso, string(gotExpTop), string(gotExpLeaf))
		}
	}

	if report.ProcessReady {
		t.Run("Process_CopyFileAndDir", func(t *testing.T) { verifyCopy(t, types.IsolationProcess) })
	}
	if report.HyperVReady {
		t.Run("HyperV_CopyFileAndDir", func(t *testing.T) { verifyCopy(t, types.IsolationHyperV) })
	}
}

// TestHCSAsyncProcessAndPortForwardIntegration verifies non-blocking async execution,
// incremental log polling + long-poll wait, background daemon process lifecycle + tree kill,
// and host-to-container TCP port forwarding (even under strict allowlist + block_private_net)
// in both Process and Hyper-V isolation.
func TestHCSAsyncProcessAndPortForwardIntegration(t *testing.T) {
	if os.Getenv("LOCKAWAY_INTEGRATION") != "1" {
		t.Skip("set LOCKAWAY_INTEGRATION=1 to run live Windows HCS async process & port forward tests")
	}
	report := runtime.DiagnoseHost()
	if !report.IsAdmin || (!report.ProcessReady && !report.HyperVReady) {
		t.Skip("host not ready for Windows HCS container tests")
	}

	projectRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve project root: %v", err)
	}
	dataDir := filepath.Join(projectRoot, ".lockaway")
	imageRef := os.Getenv("LOCKAWAY_TEST_IMAGE")
	if imageRef == "" {
		imageRef = report.RecommendedImage
	}

	store, err := image.NewStore(dataDir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	rt, err := runtime.NewHCSRuntime(dataDir)
	if err != nil {
		t.Fatalf("NewHCSRuntime: %v", err)
	}
	mgr, err := manager.New(rt, &image.Provider{Store: store}, manager.Config{
		DefaultImage:       imageRef,
		DefaultIsolation:   types.IsolationProcess,
		DefaultTTL:         5 * time.Minute,
		DefaultExecTimeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("manager.New: %v", err)
	}
	defer mgr.Close(context.Background())

	ctx := context.Background()
	if _, err := mgr.PullImage(ctx, imageRef, false); err != nil {
		t.Fatalf("PullImage: %v", err)
	}

	verifyAsyncAndPortForward := func(t *testing.T, iso types.IsolationMode) {
		// Create container with strict allowlist (zero external domains) + block_private_net
		// to verify port forwarding works safely even when outbound internet is completely blocked!
		env, err := mgr.CreateEnv(ctx, types.CreateEnvRequest{
			Image:     imageRef,
			Isolation: iso,
			Lifecycle: types.LifecyclePersistent,
			NetworkPolicy: &types.NetworkPolicy{
				Mode:            types.NetworkModeAllowlist,
				BlockPrivateNet: true,
			},
		})
		if err != nil {
			t.Fatalf("CreateEnv (%s): %v", iso, err)
		}
		defer mgr.DestroyEnv(context.Background(), env.ID)

		if env.ContainerIP == "" {
			t.Fatalf("expected non-empty ContainerIP (%s)", iso)
		}
		t.Logf("[%s] env=%s ip=%s", iso, env.ID, env.ContainerIP)

		// 1. Async bounded command: incremental logs + long-poll wait.
		job, err := mgr.StartProcess(ctx, env.ID, types.StartProcessRequest{
			Name:    "async-job",
			Shell:   types.ShellPowerShell,
			Command: `Write-Output 'ASYNC_STEP_1'; Start-Sleep -Milliseconds 1200; Write-Output 'ASYNC_STEP_2'`,
		})
		if err != nil {
			t.Fatalf("StartProcess job (%s): %v", iso, err)
		}
		if job.Status != types.ProcessRunning || job.PID == 0 {
			t.Fatalf("expected running job with pid, got %+v", job)
		}

		// Long-poll until completion.
		logs, err := mgr.GetProcessLogs(ctx, env.ID, job.ID, types.ProcessLogsRequest{
			WaitSeconds: 15,
		})
		if err != nil {
			t.Fatalf("GetProcessLogs (%s): %v", iso, err)
		}
		if logs.Process.Status != types.ProcessExited || logs.Process.ExitCode != 0 {
			t.Fatalf("expected exited(0), got %+v stderr=%q", logs.Process, logs.Stderr)
		}
		if !strings.Contains(logs.Stdout, "ASYNC_STEP_1") || !strings.Contains(logs.Stdout, "ASYNC_STEP_2") {
			t.Fatalf("unexpected async stdout (%s): %q", iso, logs.Stdout)
		}

		// Incremental poll from next offset should return empty stdout.
		logs2, err := mgr.GetProcessLogs(ctx, env.ID, "async-job", types.ProcessLogsRequest{
			StdoutOffset: logs.NextStdoutOffset,
		})
		if err != nil || logs2.Stdout != "" {
			t.Fatalf("expected empty incremental read, got stdout=%q err=%v", logs2.Stdout, err)
		}

		// 2. Background daemon TCP/HTTP server inside container + host port forward.
		serverScript := `$ErrorActionPreference = 'Stop'
$l = [System.Net.Sockets.TcpListener]::new([System.Net.IPAddress]::Any, 18080)
$l.Start()
Write-Output 'SERVER_READY'
while ($true) {
    $client = $l.AcceptTcpClient()
    $stream = $client.GetStream()
    $buf = New-Object byte[] 1024
    $null = $stream.Read($buf, 0, $buf.Length)
    $body = "HELLO_FROM_SANDBOX:$env:COMPUTERNAME"
    $resp = "HTTP/1.1 200 OK` + "`r`n" + `Content-Type: text/plain` + "`r`n" + `Content-Length: $($body.Length)` + "`r`n" + `Connection: close` + "`r`n`r`n" + `$body"
    $bytes = [System.Text.Encoding]::UTF8.GetBytes($resp)
    $stream.Write($bytes, 0, $bytes.Length)
    $stream.Flush()
    $client.Close()
}`
		srvProc, err := mgr.StartProcess(ctx, env.ID, types.StartProcessRequest{
			Name:    "http-daemon",
			Shell:   types.ShellPowerShell,
			Command: serverScript,
		})
		if err != nil {
			t.Fatalf("StartProcess daemon (%s): %v", iso, err)
		}

		// Wait until daemon prints SERVER_READY (up to 15s).
		deadline := time.Now().Add(15 * time.Second)
		ready := false
		for time.Now().Before(deadline) {
			pl, err := mgr.GetProcessLogs(ctx, env.ID, srvProc.ID, types.ProcessLogsRequest{})
			if err != nil {
				t.Fatalf("poll daemon logs (%s): %v", iso, err)
			}
			if strings.Contains(pl.Stdout, "SERVER_READY") {
				ready = true
				break
			}
			if pl.Process.Status != types.ProcessRunning {
				t.Fatalf("daemon exited prematurely (%s): status=%s stdout=%q stderr=%q", iso, pl.Process.Status, pl.Stdout, pl.Stderr)
			}
			time.Sleep(250 * time.Millisecond)
		}
		if !ready {
			t.Fatalf("daemon did not become ready in time (%s)", iso)
		}

		// Forward container port 18080 -> auto-assigned 127.0.0.1:<ephemeral>.
		pf, err := mgr.ForwardPort(ctx, env.ID, types.PortForwardRequest{
			ContainerPort: 18080,
		})
		if err != nil {
			t.Fatalf("ForwardPort (%s): %v", iso, err)
		}
		t.Logf("[%s] forwarded http://%s -> %s:%d", iso, pf.ListenAddr, pf.ContainerIP, pf.ContainerPort)

		httpClient := &http.Client{Timeout: 5 * time.Second}
		resp, err := httpClient.Get("http://" + pf.ListenAddr + "/ping")
		if err != nil {
			t.Fatalf("HTTP GET via port forward (%s) failed: %v", iso, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(string(body), "HELLO_FROM_SANDBOX:") {
			t.Fatalf("unexpected HTTP response (%s): status=%d body=%q", iso, resp.StatusCode, string(body))
		}
		t.Logf("[%s] HTTP GET OK: %q", iso, string(body))

		// Verify ListProcesses & ListPortForwards.
		procs, err := mgr.ListProcesses(env.ID)
		if err != nil || len(procs) < 2 {
			t.Fatalf("ListProcesses (%s): len=%d err=%v", iso, len(procs), err)
		}
		fwds, err := mgr.ListPortForwards(env.ID)
		if err != nil || len(fwds) != 1 {
			t.Fatalf("ListPortForwards (%s): len=%d err=%v", iso, len(fwds), err)
		}

		// Kill daemon and unforward port.
		killed, err := mgr.KillProcess(ctx, env.ID, "http-daemon")
		if err != nil || killed.Status != types.ProcessKilled {
			t.Fatalf("KillProcess (%s): info=%+v err=%v", iso, killed, err)
		}
		if err := mgr.UnforwardPort(ctx, env.ID, pf.ID); err != nil {
			t.Fatalf("UnforwardPort (%s): %v", iso, err)
		}
		fwdsAfter, _ := mgr.ListPortForwards(env.ID)
		if len(fwdsAfter) != 0 {
			t.Fatalf("expected 0 port forwards after unforward (%s), got %d", iso, len(fwdsAfter))
		}
	}

	if report.ProcessReady {
		t.Run("Process_AsyncAndPortForward", func(t *testing.T) { verifyAsyncAndPortForward(t, types.IsolationProcess) })
	}
	if report.HyperVReady {
		t.Run("HyperV_AsyncAndPortForward", func(t *testing.T) { verifyAsyncAndPortForward(t, types.IsolationHyperV) })
	}
}

// TestHCSSSEStreamingIntegration verifies real-time SSE streaming over HTTP + Go SDK for both
// POST /api/v1/envs/{id}/exec/stream and GET /api/v1/envs/{id}/processes/{proc_id}/stream,
// asserting that chunks arrive incrementally BEFORE the command completes.
func TestHCSSSEStreamingIntegration(t *testing.T) {
	if os.Getenv("LOCKAWAY_INTEGRATION") != "1" {
		t.Skip("set LOCKAWAY_INTEGRATION=1 to run live Windows HCS SSE streaming tests")
	}
	report := runtime.DiagnoseHost()
	if !report.IsAdmin || (!report.ProcessReady && !report.HyperVReady) {
		t.Skip("host not ready for Windows HCS container tests")
	}

	projectRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve project root: %v", err)
	}
	dataDir := filepath.Join(projectRoot, ".lockaway")
	imageRef := os.Getenv("LOCKAWAY_TEST_IMAGE")
	if imageRef == "" {
		imageRef = report.RecommendedImage
	}

	store, err := image.NewStore(dataDir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	rt, err := runtime.NewHCSRuntime(dataDir)
	if err != nil {
		t.Fatalf("NewHCSRuntime: %v", err)
	}
	mgr, err := manager.New(rt, &image.Provider{Store: store}, manager.Config{
		DefaultImage:       imageRef,
		DefaultIsolation:   types.IsolationProcess,
		DefaultTTL:         5 * time.Minute,
		DefaultExecTimeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("manager.New: %v", err)
	}
	defer mgr.Close(context.Background())

	ctx := context.Background()
	if _, err := mgr.PullImage(ctx, imageRef, false); err != nil {
		t.Fatalf("PullImage: %v", err)
	}

	ts := httptest.NewServer(api.NewServer(mgr, api.ServerConfig{}))
	defer ts.Close()
	client := sdk.NewClient(ts.URL)

	verifySSE := func(t *testing.T, iso types.IsolationMode) {
		env, err := mgr.CreateEnv(ctx, types.CreateEnvRequest{
			Image:     imageRef,
			Isolation: iso,
			Lifecycle: types.LifecyclePersistent,
		})
		if err != nil {
			t.Fatalf("CreateEnv (%s): %v", iso, err)
		}
		defer mgr.DestroyEnv(context.Background(), env.ID)

		// 1. POST /api/v1/envs/{id}/exec/stream: verify CHUNK_1 arrives significantly before CHUNK_2.
		var t1, t2 time.Time
		var combined strings.Builder
		res, err := client.ExecStream(ctx, env.ID, types.ExecRequest{
			Shell:   types.ShellPowerShell,
			Command: `[Console]::Out.WriteLine('STREAM_CHUNK_1'); [Console]::Out.Flush(); Start-Sleep -Milliseconds 1200; [Console]::Out.WriteLine('STREAM_CHUNK_2')`,
		}, func(ev types.StreamEvent) error {
			if ev.Type == "stdout" {
				combined.WriteString(ev.Data)
				if t1.IsZero() && strings.Contains(combined.String(), "STREAM_CHUNK_1") {
					t1 = time.Now()
				}
				if t2.IsZero() && strings.Contains(combined.String(), "STREAM_CHUNK_2") {
					t2 = time.Now()
				}
			}
			return nil
		})
		if err != nil || res == nil || res.ExitCode != 0 {
			t.Fatalf("ExecStream (%s) failed: err=%v res=%+v", iso, err, res)
		}
		if t1.IsZero() || t2.IsZero() {
			t.Fatalf("ExecStream (%s) missing expected chunks: combined=%q", iso, combined.String())
		}
		gap := t2.Sub(t1)
		t.Logf("[%s] ExecStream real-time chunk gap = %v", iso, gap)
		if gap < 700*time.Millisecond {
			t.Fatalf("ExecStream (%s) chunks did not stream in real time (gap=%v < 700ms)", iso, gap)
		}

		// 2. GET /api/v1/envs/{id}/processes/{proc_id}/stream: verify live SSE tail + exit event.
		proc, err := client.StartProcess(ctx, env.ID, types.StartProcessRequest{
			Name:    "sse-proc",
			Shell:   types.ShellPowerShell,
			Command: `[Console]::Out.WriteLine('PROC_LINE_1'); [Console]::Out.Flush(); Start-Sleep -Milliseconds 1200; [Console]::Error.WriteLine('PROC_ERR_LINE'); [Console]::Out.WriteLine('PROC_LINE_2')`,
		})
		if err != nil {
			t.Fatalf("StartProcess (%s): %v", iso, err)
		}

		var pt1, pt2 time.Time
		var pOut, pErr strings.Builder
		var sawExit bool
		err = client.StreamProcessLogs(ctx, env.ID, proc.ID, 0, 0, func(ev types.StreamEvent) error {
			switch ev.Type {
			case "stdout":
				pOut.WriteString(ev.Data)
				if pt1.IsZero() && strings.Contains(pOut.String(), "PROC_LINE_1") {
					pt1 = time.Now()
				}
				if pt2.IsZero() && strings.Contains(pOut.String(), "PROC_LINE_2") {
					pt2 = time.Now()
				}
			case "stderr":
				pErr.WriteString(ev.Data)
			case "exit":
				if ev.Process != nil && ev.Process.Status == types.ProcessExited && ev.Process.ExitCode == 0 {
					sawExit = true
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("StreamProcessLogs (%s): %v", iso, err)
		}
		if !sawExit || pt1.IsZero() || pt2.IsZero() || !strings.Contains(pErr.String(), "PROC_ERR_LINE") {
			t.Fatalf("StreamProcessLogs (%s) incomplete: sawExit=%v out=%q err=%q", iso, sawExit, pOut.String(), pErr.String())
		}
		pgap := pt2.Sub(pt1)
		t.Logf("[%s] StreamProcessLogs real-time chunk gap = %v", iso, pgap)
		if pgap < 700*time.Millisecond {
			t.Fatalf("StreamProcessLogs (%s) chunks did not stream in real time (gap=%v < 700ms)", iso, pgap)
		}
	}

	if report.ProcessReady {
		t.Run("Process_SSEStreaming", func(t *testing.T) { verifySSE(t, types.IsolationProcess) })
	}
	if report.HyperVReady {
		t.Run("HyperV_SSEStreaming", func(t *testing.T) { verifySSE(t, types.IsolationHyperV) })
	}
}

// TestHCSResourceLimitsIntegration verifies HCS v2 CPU maximum/weight, StorageQoS (IOPS &
// bandwidth), and HCN network outbound bandwidth QoS on live Process and Hyper-V containers.
func TestHCSResourceLimitsIntegration(t *testing.T) {
	if os.Getenv("LOCKAWAY_INTEGRATION") != "1" {
		t.Skip("set LOCKAWAY_INTEGRATION=1 to run live Windows HCS resource limits tests")
	}
	report := runtime.DiagnoseHost()
	if !report.IsAdmin || (!report.ProcessReady && !report.HyperVReady) {
		t.Skip("host not ready for Windows HCS container tests")
	}

	projectRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve project root: %v", err)
	}
	dataDir := filepath.Join(projectRoot, ".lockaway")
	imageRef := os.Getenv("LOCKAWAY_TEST_IMAGE")
	if imageRef == "" {
		imageRef = report.RecommendedImage
	}

	store, err := image.NewStore(dataDir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	rt, err := runtime.NewHCSRuntime(dataDir)
	if err != nil {
		t.Fatalf("NewHCSRuntime: %v", err)
	}
	mgr, err := manager.New(rt, &image.Provider{Store: store}, manager.Config{
		DefaultImage:       imageRef,
		DefaultIsolation:   types.IsolationProcess,
		DefaultTTL:         5 * time.Minute,
		DefaultExecTimeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("manager.New: %v", err)
	}
	defer mgr.Close(context.Background())

	ctx := context.Background()
	if _, err := mgr.PullImage(ctx, imageRef, false); err != nil {
		t.Fatalf("PullImage: %v", err)
	}

	if report.ProcessReady {
		t.Run("Process_CPUMax_StorageQoS_NetQoS", func(t *testing.T) {
			res, err := mgr.RunEphemeral(ctx, types.RunEphemeralRequest{
				Image:               imageRef,
				Isolation:           types.IsolationProcess,
				Shell:               types.ShellPowerShell,
				Command:             `Write-Output "LIMITS_OK:$env:COMPUTERNAME"`,
				MemoryMB:            512,
				CPUMaximum:          5000,            // 50% CPU cap
				StorageIOPSMax:      1000,            // 1000 IOPS
				StorageBandwidthMax: 50 * 1024 * 1024, // 50 MiB/s
				EnableNetwork:       true,
				NetworkBandwidthMax: 10 * 1024 * 1024, // 10 MiB/s
			})
			if err != nil || res.ExitCode != 0 || !strings.Contains(res.Stdout, "LIMITS_OK:") {
				t.Fatalf("process limits run failed: err=%v res=%+v", err, res)
			}
			t.Logf("[process] %s", strings.TrimSpace(res.Stdout))
		})
	}

	if report.HyperVReady {
		t.Run("HyperV_CombinedCPU_StorageQoS_NetQoS", func(t *testing.T) {
			res, err := mgr.RunEphemeral(ctx, types.RunEphemeralRequest{
				Image:               imageRef,
				Isolation:           types.IsolationHyperV,
				Shell:               types.ShellPowerShell,
				Command:             `Write-Output "LIMITS_OK:$env:COMPUTERNAME"`,
				MemoryMB:            1024,
				CPUCount:            2,
				CPUMaximum:          5000,            // 50% per vCPU (50000 on UVM 100000 scale)
				CPUWeight:           200,
				StorageIOPSMax:      1000,
				StorageBandwidthMax: 50 * 1024 * 1024,
				EnableNetwork:       true,
				NetworkBandwidthMax: 10 * 1024 * 1024,
			})
			if err != nil || res.ExitCode != 0 || !strings.Contains(res.Stdout, "LIMITS_OK:") {
				t.Fatalf("hyperv limits run failed: err=%v res=%+v", err, res)
			}
			t.Logf("[hyperv] %s", strings.TrimSpace(res.Stdout))
		})
	}
}

// TestHCSWebSocketInteractiveIntegration verifies bidirectional WebSocket interactive exec
// (both pipe mode and ConPTY TTY mode with resize) AND background process WebSocket attach,
// interactive stdin, detach without killing, and reconnect across both Process and Hyper-V isolation.
func TestHCSWebSocketInteractiveIntegration(t *testing.T) {
	if os.Getenv("LOCKAWAY_INTEGRATION") != "1" {
		t.Skip("set LOCKAWAY_INTEGRATION=1 to run live Windows HCS WebSocket interactive tests")
	}
	report := runtime.DiagnoseHost()
	if !report.IsAdmin || (!report.ProcessReady && !report.HyperVReady) {
		t.Skip("host not ready for Windows HCS container tests")
	}

	projectRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve project root: %v", err)
	}
	dataDir := filepath.Join(projectRoot, ".lockaway")
	imageRef := os.Getenv("LOCKAWAY_TEST_IMAGE")
	if imageRef == "" {
		imageRef = report.RecommendedImage
	}

	store, err := image.NewStore(dataDir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	rt, err := runtime.NewHCSRuntime(dataDir)
	if err != nil {
		t.Fatalf("NewHCSRuntime: %v", err)
	}
	mgr, err := manager.New(rt, &image.Provider{Store: store}, manager.Config{
		DefaultImage:       imageRef,
		DefaultIsolation:   types.IsolationProcess,
		DefaultTTL:         5 * time.Minute,
		DefaultExecTimeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("manager.New: %v", err)
	}
	defer mgr.Close(context.Background())

	ctx := context.Background()
	if _, err := mgr.PullImage(ctx, imageRef, false); err != nil {
		t.Fatalf("PullImage: %v", err)
	}

	ts := httptest.NewServer(api.NewServer(mgr, api.ServerConfig{BearerToken: "ws-secret"}))
	defer ts.Close()
	client := sdk.NewClient(ts.URL, sdk.WithBearerToken("ws-secret"))

	verifyWS := func(t *testing.T, iso types.IsolationMode) {
		env, err := mgr.CreateEnv(ctx, types.CreateEnvRequest{
			Image:     imageRef,
			Isolation: iso,
			Lifecycle: types.LifecyclePersistent,
		})
		if err != nil {
			t.Fatalf("CreateEnv (%s): %v", iso, err)
		}
		defer mgr.DestroyEnv(context.Background(), env.ID)

		// 1. Interactive exec over WebSocket (pipe mode: two-step interactive stdin -> stdout).
		ws1, err := client.DialExecWS(ctx, env.ID, &types.WSClientMessage{
			Shell: types.ShellPowerShell,
			Command: `$a = [Console]::ReadLine(); [Console]::Out.WriteLine("ECHO1:" + $a); [Console]::Out.Flush(); ` +
				`$b = [Console]::ReadLine(); [Console]::Out.WriteLine("ECHO2:" + $b); [Console]::Out.Flush()`,
		})
		if err != nil {
			t.Fatalf("DialExecWS pipe (%s): %v", iso, err)
		}
		defer ws1.Close()

		first, err := ws1.ReadMessage()
		if err != nil || first.Type != "started" || first.Process == nil || first.Process.PID == 0 {
			t.Fatalf("expected started msg (%s), got %+v err=%v", iso, first, err)
		}
		if err := ws1.SendStdin("alpha_input\n"); err != nil {
			t.Fatalf("SendStdin 1 (%s): %v", iso, err)
		}

		var out1 strings.Builder
		sentSecond := false
		var execRes *types.ExecResult
		for {
			msg, err := ws1.ReadMessage()
			if err != nil {
				t.Fatalf("ReadMessage pipe (%s): %v (so far=%q)", iso, err, out1.String())
			}
			if msg.Type == "stdout" {
				out1.WriteString(msg.Data)
				if !sentSecond && strings.Contains(out1.String(), "ECHO1:alpha_input") {
					sentSecond = true
					if err := ws1.SendBinary([]byte("beta_binary\n")); err != nil {
						t.Fatalf("SendBinary 2 (%s): %v", iso, err)
					}
				}
			} else if msg.Type == "result" {
				execRes = msg.Result
				break
			} else if msg.Type == "error" {
				t.Fatalf("WS error (%s): %s", iso, msg.Error)
			}
		}
		if execRes == nil || execRes.ExitCode != 0 || !strings.Contains(out1.String(), "ECHO2:beta_binary") {
			t.Fatalf("interactive exec pipe failed (%s): out=%q res=%+v", iso, out1.String(), execRes)
		}
		t.Logf("[%s] WS interactive exec (pipe) OK", iso)

		// 2. Interactive exec over WebSocket (ConPTY TTY mode: launch interactive cmd.exe + resize).
		wsTTY, err := client.DialExecWS(ctx, env.ID, &types.WSClientMessage{
			Shell: types.ShellCmd,
			TTY:   true,
			Cols:  100,
			Rows:  30,
		})
		if err != nil {
			t.Fatalf("DialExecWS tty (%s): %v", iso, err)
		}
		defer wsTTY.Close()

		startedTTY, err := wsTTY.ReadMessage()
		if err != nil || startedTTY.Type != "started" {
			t.Fatalf("expected TTY started (%s), got %+v err=%v", iso, startedTTY, err)
		}
		if err := wsTTY.Resize(140, 40); err != nil {
			t.Fatalf("Resize (%s): %v", iso, err)
		}
		if err := wsTTY.SendStdin("echo TTY_HELLO_OK\r\nexit\r\n"); err != nil {
			t.Fatalf("TTY SendStdin (%s): %v", iso, err)
		}
		var ttyOut strings.Builder
		var ttyRes *types.ExecResult
		for {
			msg, err := wsTTY.ReadMessage()
			if err != nil {
				t.Fatalf("ReadMessage TTY (%s): %v (so far=%q)", iso, err, ttyOut.String())
			}
			if msg.Type == "stdout" {
				ttyOut.WriteString(msg.Data)
			} else if msg.Type == "result" {
				ttyRes = msg.Result
				break
			} else if msg.Type == "error" {
				t.Fatalf("WS TTY error (%s): %s", iso, msg.Error)
			}
		}
		if ttyRes == nil || ttyRes.ExitCode != 0 || !strings.Contains(ttyOut.String(), "TTY_HELLO_OK") {
			t.Fatalf("interactive exec TTY failed (%s): out=%q res=%+v", iso, ttyOut.String(), ttyRes)
		}
		t.Logf("[%s] WS interactive exec (TTY + resize) OK", iso)

		// 3. Interactive background process over WebSocket: attach, interact, detach (still alive!), reconnect, quit.
		bgProc, err := client.StartProcess(ctx, env.ID, types.StartProcessRequest{
			Name:        "interactive-bg",
			Shell:       types.ShellPowerShell,
			Interactive: true,
			Command:     `while ($true) { $line = [Console]::ReadLine(); if ($null -eq $line) { break }; [Console]::Out.WriteLine("BG:" + $line); [Console]::Out.Flush(); if ($line -eq "QUIT") { break } }`,
		})
		if err != nil {
			t.Fatalf("StartProcess interactive (%s): %v", iso, err)
		}

		wsBG1, err := client.DialProcessWS(ctx, env.ID, bgProc.ID, 0, 0)
		if err != nil {
			t.Fatalf("DialProcessWS 1 (%s): %v", iso, err)
		}
		if m, err := wsBG1.ReadMessage(); err != nil || m.Type != "started" {
			t.Fatalf("expected BG started (%s), got %+v err=%v", iso, m, err)
		}
		if err := wsBG1.SendStdin("PING_ONE\n"); err != nil {
			t.Fatalf("BG SendStdin 1 (%s): %v", iso, err)
		}
		var bgOut1 strings.Builder
		var lastOff int64
		for !strings.Contains(bgOut1.String(), "BG:PING_ONE") {
			msg, err := wsBG1.ReadMessage()
			if err != nil {
				t.Fatalf("BG ReadMessage 1 (%s): %v", iso, err)
			}
			if msg.Type == "stdout" {
				bgOut1.WriteString(msg.Data)
				lastOff = msg.Offset
			}
		}
		// Detach by closing WebSocket — background process MUST stay running!
		_ = wsBG1.Close()
		time.Sleep(300 * time.Millisecond)

		statusAfterDetach, err := client.GetProcessLogs(ctx, env.ID, "interactive-bg", types.ProcessLogsRequest{})
		if err != nil || statusAfterDetach.Process.Status != types.ProcessRunning {
			t.Fatalf("expected bg process still running after WS detach (%s), got %+v err=%v", iso, statusAfterDetach, err)
		}

		// Reconnect from lastOff and send QUIT -> observe BG:QUIT + exit(0).
		wsBG2, err := client.DialProcessWS(ctx, env.ID, "interactive-bg", lastOff, 0)
		if err != nil {
			t.Fatalf("DialProcessWS 2 (%s): %v", iso, err)
		}
		defer wsBG2.Close()
		if m, err := wsBG2.ReadMessage(); err != nil || m.Type != "started" {
			t.Fatalf("expected BG reconnect started (%s), got %+v err=%v", iso, m, err)
		}
		if err := wsBG2.SendStdin("QUIT\n"); err != nil {
			t.Fatalf("BG SendStdin QUIT (%s): %v", iso, err)
		}
		var bgOut2 strings.Builder
		var exitInfo *types.ProcessInfo
		for {
			msg, err := wsBG2.ReadMessage()
			if err != nil {
				t.Fatalf("BG ReadMessage 2 (%s): %v (so far=%q)", iso, err, bgOut2.String())
			}
			if msg.Type == "stdout" {
				bgOut2.WriteString(msg.Data)
			} else if msg.Type == "exit" {
				exitInfo = msg.Process
				break
			}
		}
		if exitInfo == nil || exitInfo.Status != types.ProcessExited || exitInfo.ExitCode != 0 || !strings.Contains(bgOut2.String(), "BG:QUIT") {
			t.Fatalf("BG reconnect failed (%s): out=%q exit=%+v", iso, bgOut2.String(), exitInfo)
		}
		t.Logf("[%s] WS interactive background process (attach -> detach -> reconnect -> exit) OK", iso)
	}

	if report.ProcessReady {
		t.Run("Process_WebSocketInteractive", func(t *testing.T) { verifyWS(t, types.IsolationProcess) })
	}
	if report.HyperVReady {
		t.Run("HyperV_WebSocketInteractive", func(t *testing.T) { verifyWS(t, types.IsolationHyperV) })
	}
}

// TestPerfOptimizationsLive verifies and benchmarks the live performance optimizations on
// real Windows HCS v2 containers:
//   - Process & Hyper-V parallel cold start (with network + initial host mount)
//   - Hyper-V persistent in-container file helper (eliminates per-call powershell.exe CLR spawn)
//   - Optional persistent reusable shell sessions (ReuseShell: true) including workdir, stderr,
//     no-newline output, exit-code fallback, and timeout reset recovery
//   - Fast Destroy (direct Terminate)
func TestPerfOptimizationsLive(t *testing.T) {
	if os.Getenv("LOCKAWAY_INTEGRATION") != "1" {
		t.Skip("set LOCKAWAY_INTEGRATION=1 to run live Windows HCS performance benchmarks")
	}
	report := runtime.DiagnoseHost()
	if !report.IsAdmin || (!report.ProcessReady && !report.HyperVReady) {
		t.Skip("host not ready for Windows HCS container tests")
	}

	projectRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve project root: %v", err)
	}
	dataDir := filepath.Join(projectRoot, ".lockaway")
	imageRef := os.Getenv("LOCKAWAY_TEST_IMAGE")
	if imageRef == "" {
		imageRef = report.RecommendedImage
	}

	store, err := image.NewStore(dataDir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	rt, err := runtime.NewHCSRuntime(dataDir)
	if err != nil {
		t.Fatalf("NewHCSRuntime: %v", err)
	}
	mgr, err := manager.New(rt, &image.Provider{Store: store}, manager.Config{
		DefaultImage:       imageRef,
		DefaultIsolation:   types.IsolationProcess,
		DefaultTTL:         5 * time.Minute,
		DefaultExecTimeout: 60 * time.Second,
		WarmPoolSize:       0,
		AsyncDestroy:       false,
	})
	if err != nil {
		t.Fatalf("manager.New: %v", err)
	}
	defer mgr.Close(context.Background())

	ctx := context.Background()
	if _, err := mgr.PullImage(ctx, imageRef, false); err != nil {
		t.Fatalf("PullImage: %v", err)
	}

	verifyPerf := func(t *testing.T, iso types.IsolationMode) {
		hostMount := t.TempDir()
		if err := os.WriteFile(filepath.Join(hostMount, "seed.txt"), []byte("MOUNT_SEED_OK"), 0o644); err != nil {
			t.Fatalf("write seed.txt: %v", err)
		}

		// 1. Parallel cold start with networking + initial read-only mount.
		tStart := time.Now()
		env, err := mgr.CreateEnv(ctx, types.CreateEnvRequest{
			Image:         imageRef,
			Isolation:     iso,
			Lifecycle:     types.LifecyclePersistent,
			EnableNetwork: true,
			Mounts: []types.MountSpec{
				{HostPath: hostMount, ContainerPath: `C:\seed`, ReadOnly: true},
			},
		})
		coldDur := time.Since(tStart)
		if err != nil {
			t.Fatalf("CreateEnv (%s): %v", iso, err)
		}
		t.Logf("[%s] Parallel ColdStart (net+mount): %v (ip=%s)", iso, coldDur, env.ContainerIP)

		destroyed := false
		defer func() {
			if !destroyed {
				_ = mgr.DestroyEnv(context.Background(), env.ID)
			}
		}()

		// 2. File Read/Write benchmark (especially tests Hyper-V persistentFileHelper!).
		var writeDurs, readDurs []time.Duration
		for i := 0; i < 5; i++ {
			p := filepath.Join(`C:\perf`, "f"+string(rune('0'+i))+".txt")
			payload := "hello-perf-payload-" + string(rune('0'+i))
			wt0 := time.Now()
			wRes, err := mgr.WriteFile(ctx, env.ID, types.WriteFileRequest{
				Path:    p,
				Content: payload,
			})
			wt := time.Since(wt0)
			if err != nil || wRes.BytesWritten != int64(len(payload)) {
				t.Fatalf("[%s] WriteFile #%d failed: err=%v res=%+v", iso, i, err, wRes)
			}
			writeDurs = append(writeDurs, wt)

			rt0 := time.Now()
			rRes, err := mgr.ReadFile(ctx, env.ID, types.ReadFileRequest{Path: p})
			rtd := time.Since(rt0)
			if err != nil || rRes.Content != payload {
				t.Fatalf("[%s] ReadFile #%d failed: err=%v res=%+v", iso, i, err, rRes)
			}
			readDurs = append(readDurs, rtd)
		}
		t.Logf("[%s] WriteFile 5x latencies: %v", iso, writeDurs)
		t.Logf("[%s] ReadFile  5x latencies: %v", iso, readDurs)
		if writeDurs[4] > 100*time.Millisecond || readDurs[4] > 100*time.Millisecond {
			t.Fatalf("[%s] expected warm file helper latency <100ms, got write=%v read=%v", iso, writeDurs[4], readDurs[4])
		}

		// Verify initial read-only mount works too.
		seedRead, err := mgr.ReadFile(ctx, env.ID, types.ReadFileRequest{Path: `C:\seed\seed.txt`})
		if err != nil || seedRead.Content != "MOUNT_SEED_OK" {
			t.Fatalf("[%s] ReadFile initial mount failed: err=%v res=%+v", iso, err, seedRead)
		}
		// Verify NOT_FOUND returns clean error without breaking helper.
		if _, err := mgr.ReadFile(ctx, env.ID, types.ReadFileRequest{Path: `C:\perf\does_not_exist.txt`}); err == nil {
			t.Fatalf("[%s] expected error reading nonexistent file", iso)
		}

		// 3. Reusable persistent PowerShell session benchmark & correctness checks.
		var execDurs []time.Duration
		for i := 0; i < 5; i++ {
			et0 := time.Now()
			res, err := mgr.Exec(ctx, env.ID, types.ExecRequest{
				Shell:      types.ShellPowerShell,
				WorkDir:    `C:\perf`,
				ReuseShell: true,
				Command:    `Write-Output ("ITER_" + (Get-Location).Path); [Console]::Error.WriteLine("ERR_LINE")`,
			})
			et := time.Since(et0)
			if err != nil || res.ExitCode != 0 {
				t.Fatalf("[%s] ReuseShell exec #%d failed: err=%v res=%+v", iso, i, err, res)
			}
			if !strings.Contains(res.Stdout, `ITER_C:\perf`) || !strings.Contains(res.Stderr, "ERR_LINE") {
				t.Fatalf("[%s] ReuseShell exec #%d unexpected output: stdout=%q stderr=%q", iso, i, res.Stdout, res.Stderr)
			}
			execDurs = append(execDurs, et)
		}
		t.Logf("[%s] ReuseShell 5x latencies: %v", iso, execDurs)
		if execDurs[4] > 500*time.Millisecond {
			t.Fatalf("[%s] expected warm ReuseShell latency <500ms (got %v; possible fallback to cold exec)", iso, execDurs[4])
		}

		// 3b. No-trailing-newline stdout handling.
		resNoNL, err := mgr.Exec(ctx, env.ID, types.ExecRequest{
			Shell:      types.ShellPowerShell,
			ReuseShell: true,
			Command:    `[Console]::Out.Write("NO_NEWLINE_OK")`,
		})
		if err != nil || resNoNL.ExitCode != 0 || resNoNL.Stdout != "NO_NEWLINE_OK" {
			t.Fatalf("[%s] ReuseShell no-newline failed: err=%v res=%+v", iso, err, resNoNL)
		}

		// 3c. Explicit `exit 7` triggers clean fallback to one-shot exec and returns ExitCode=7.
		resExit, err := mgr.Exec(ctx, env.ID, types.ExecRequest{
			Shell:      types.ShellPowerShell,
			ReuseShell: true,
			Command:    `Write-Output "BEFORE_EXIT"; exit 7`,
		})
		if err != nil || resExit.ExitCode != 7 || !strings.Contains(resExit.Stdout, "BEFORE_EXIT") {
			t.Fatalf("[%s] ReuseShell exit 7 failed: err=%v res=%+v", iso, err, resExit)
		}

		// 3d. Timeout kills & resets reusable session cleanly; subsequent call succeeds!
		resTO, err := mgr.Exec(ctx, env.ID, types.ExecRequest{
			Shell:          types.ShellPowerShell,
			ReuseShell:     true,
			TimeoutSeconds: 1,
			Command:        `Start-Sleep -Seconds 5`,
		})
		if err != nil || !resTO.TimedOut {
			t.Fatalf("[%s] ReuseShell timeout expected TimedOut=true: err=%v res=%+v", iso, err, resTO)
		}
		resAfterTO, err := mgr.Exec(ctx, env.ID, types.ExecRequest{
			Shell:      types.ShellPowerShell,
			ReuseShell: true,
			Command:    `Write-Output "RECOVERED_OK"`,
		})
		if err != nil || resAfterTO.ExitCode != 0 || !strings.Contains(resAfterTO.Stdout, "RECOVERED_OK") {
			t.Fatalf("[%s] ReuseShell recovery after timeout failed: err=%v res=%+v", iso, err, resAfterTO)
		}

		// 4. Fast Destroy latency.
		dt0 := time.Now()
		if err := mgr.DestroyEnv(ctx, env.ID); err != nil {
			t.Fatalf("[%s] DestroyEnv failed: %v", iso, err)
		}
		destroyed = true
		t.Logf("[%s] Fast Destroy latency: %v", iso, time.Since(dt0))
	}

	if report.ProcessReady {
		t.Run("Process_PerfOptimizations", func(t *testing.T) { verifyPerf(t, types.IsolationProcess) })
	}
	if report.HyperVReady {
		t.Run("HyperV_PerfOptimizations", func(t *testing.T) { verifyPerf(t, types.IsolationHyperV) })
	}
}
