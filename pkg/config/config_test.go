package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coldthunder11/lockaway/pkg/types"
)

func TestLoadServerAndContainerConfigYAML(t *testing.T) {
	dir := t.TempDir()

	srvYAML := `
addr: "none"
pipe: '\\\\.\\pipe\\lockaway'
pipe_users:
  - 'BUILTIN\\Users'
isolation: process
default_shell: gitbash
ttl: 45m
warm_pool: 2
allowed_host_roots:
  - 'D:\\Work'
log:
  max_size_mb: 20
  max_backups: 5
resources:
  memory_mb: 2048
network_policy:
  mode: allowlist
  allow_domains:
    - github.com
  block_private_net: true
`
	srvPath := filepath.Join(dir, "server.yaml")
	if err := os.WriteFile(srvPath, []byte(srvYAML), 0o644); err != nil {
		t.Fatalf("write server.yaml: %v", err)
	}

	srvCfg, err := LoadServerConfig(srvPath)
	if err != nil {
		t.Fatalf("LoadServerConfig: %v", err)
	}
	if srvCfg.Addr != "none" || srvCfg.DefaultShell != "gitbash" || srvCfg.WarmPool == nil || *srvCfg.WarmPool != 2 {
		t.Fatalf("unexpected ServerConfig: %+v", srvCfg)
	}
	ttl, err := srvCfg.ParseTTL(10 * time.Minute)
	if err != nil || ttl != 45*time.Minute {
		t.Fatalf("ParseTTL=%v err=%v", ttl, err)
	}
	if srvCfg.Log.MaxSizeMB != 20 || srvCfg.Log.MaxBackups == nil || *srvCfg.Log.MaxBackups != 5 {
		t.Fatalf("unexpected Log config: %+v", srvCfg.Log)
	}

	ctrYAML := `
name: py-sandbox
workdir: 'C:\\app'
shell: pwsh
command: python -V
env:
  MODE: test
mounts:
  - host_path: 'D:\\Project'
    container_path: 'C:\\app'
    read_only: true
resources:
  memory_mb: 1024
  cpu_count: 2
network_policy:
  mode: allow_all
ports:
  - container_port: 8080
    host_port: 18080
processes:
  - name: web
    command: python -m http.server 8080
`
	ctrPath := filepath.Join(dir, "sandbox.yaml")
	if err := os.WriteFile(ctrPath, []byte(ctrYAML), 0o644); err != nil {
		t.Fatalf("write sandbox.yaml: %v", err)
	}

	ctrCfg, err := LoadContainerConfig(ctrPath)
	if err != nil {
		t.Fatalf("LoadContainerConfig: %v", err)
	}
	createReq := ctrCfg.ToCreateEnvRequest()
	if createReq.Name != "py-sandbox" || createReq.MemoryMB != 1024 || createReq.CPUCount != 2 || len(createReq.Mounts) != 1 || !createReq.Mounts[0].ReadOnly {
		t.Fatalf("unexpected CreateEnvRequest: %+v", createReq)
	}
	runReq := ctrCfg.ToRunEphemeralRequest("", "")
	if runReq.Command != "python -V" || runReq.Shell != types.ShellPwsh {
		t.Fatalf("unexpected RunEphemeralRequest: %+v", runReq)
	}
	if len(ctrCfg.Ports) != 1 || ctrCfg.Ports[0].ContainerPort != 8080 || len(ctrCfg.Processes) != 1 {
		t.Fatalf("unexpected ports/processes: ports=%+v procs=%+v", ctrCfg.Ports, ctrCfg.Processes)
	}

	// Unknown field must be rejected strictly.
	badPath := filepath.Join(dir, "bad.yaml")
	_ = os.WriteFile(badPath, []byte("unknown_field_xyz: 123\n"), 0o644)
	if _, err := LoadContainerConfig(badPath); err == nil || !strings.Contains(err.Error(), "unknown_field_xyz") {
		t.Fatalf("expected unknown field error, got %v", err)
	}
}
