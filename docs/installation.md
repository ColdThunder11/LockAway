<h1 align="center">LockAway Installation &amp; Usage Guide</h1>

<p align="center">
  English | <a href="installation.zh-CN.md">简体中文</a>
</p>

This guide covers host prerequisites, building or downloading the binary, pulling and baking Windows container images, deploying the persistent Windows Service, configuring network policies, integrating with MCP / Go SDK, and running tests.

---

## 1. Prerequisites

1. **Operating System**: Windows Server 2019 / 2022 / 2025, or Windows 10 / 11 Pro / Enterprise (x64 / arm64).
2. **Enable Windows Container Features** (run in an elevated Administrator PowerShell, then reboot):

   ```powershell
   # Required for Process isolation
   Enable-WindowsOptionalFeature -Online -FeatureName Containers -All

   # Also required for Hyper-V isolation
   Enable-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V -All
   ```

3. **Download or Build the Binary**:
   - Download `lockaway-windows-amd64.exe` (or `arm64`) from GitHub Releases and rename it to `lockaway.exe`;
   - Or build from source (requires Go 1.24+):

   ```powershell
   go build -trimpath "-ldflags=-s -w" -o lockaway.exe ./cmd/lockaway
   ```

4. **Check Host Readiness**:

   ```powershell
   .\lockaway.exe doctor
   ```

---

## 2. Pull Base Image & Bake Dev Tools

### 2.1 Pull and Unpack a `servercore` Base Image

Unpacked layers are cached under `.lockaway/` by default and shared read-only across containers. When `--image` is omitted, LockAway automatically selects the latest officially compatible `servercore` image for your Windows OS build and isolation mode:

```powershell
# Auto-select and pull a compatible base image for this Windows host
.\lockaway.exe pull

# Or explicitly specify an isolation mode or image reference
.\lockaway.exe pull --isolation hyperv
.\lockaway.exe pull --image mcr.microsoft.com/windows/servercore:ltsc2022
```

### 2.2 Bake a Single-Layer Dev Tools Image (Optional, Recommended)

Using native `ociwclayer.ExportLayerToTar`, LockAway bakes selected development tools into a **single reusable read-only tool layer** (automatically generating a Forked CimFS layer on CimFS-capable hosts for ultra-fast Process + UnionFS mounts, and pruning unused legacy layers after re-baking):

```powershell
# List built-in tool recipes (python, node, dotnet, git, go, pwsh, java, msvc, rust)
.\lockaway.exe tools

# Bake common dev tools (python includes uv, node includes pnpm, git includes Git Bash, java includes OpenJDK 21 + Maven)
.\lockaway.exe bake --name lockaway/servercore-dev:latest --tools python,node,dotnet,git,go,pwsh,java

# Include MSVC Build Tools and Rust toolchain for native extensions:
.\lockaway.exe bake --name lockaway/servercore-dev:latest --tools python,node,dotnet,git,go,pwsh,java,msvc,rust --force
```

When a compatible `lockaway/servercore-dev:latest` image is cached locally, `serve`, `mcp`, and `run` use it automatically as the default image. Baking can also be triggered via HTTP API (`POST /api/v1/images/bake`), Go SDK (`client.BakeImage`), or MCP (`image_bake`), with an optional custom PowerShell `setup_script`.

---

## 3. Deployment & Usage Modes

### Option A (Recommended): Persistent Windows Service Mode (Non-Admin Daily Use)

Windows HCS APIs require Administrator / `LocalSystem` privileges. Installing LockAway once as a Windows Service lets all daily CLI, MCP, and Go SDK invocations automatically connect over a kernel DACL-protected local Named Pipe (`\\.\pipe\lockaway`) **without Administrator privileges**:

```powershell
# 1. Install and start once from an elevated Administrator shell (auto-start on boot, Named Pipe + rotating service.log)
.\lockaway.exe service install --isolation process --warm-pool 1

# Recommended hardening: disable TCP, serve exclusively over the DACL-protected Named Pipe, and restrict allowed host roots
.\lockaway.exe service install --addr none --allowed-host-roots "D:\Code,D:\Work" --isolation process --warm-pool 1

# Or load all server settings from a YAML config file
.\lockaway.exe service install --config lockaway.yaml

# 2. Service management (status works without Admin; start/stop/restart/uninstall require Admin)
.\lockaway.exe service status
.\lockaway.exe service restart
.\lockaway.exe service stop
.\lockaway.exe service uninstall
```

### Option B: Foreground HTTP API + Streamable HTTP MCP Server

Isolation mode, default image, default shell, warm pool, and default network policy are locked at daemon startup:

```powershell
# Run in foreground (also supports --config lockaway.yaml)
.\lockaway.exe serve --addr 127.0.0.1:8080 --isolation process --warm-pool 1 --mcp=true

# Enable persistent reusable shell sessions globally for low-latency consecutive exec calls
.\lockaway.exe serve --addr 127.0.0.1:8080 --reuse-shell
```

### Option C: Everyday CLI Operations

Once the Windows Service is running, all of the following commands work directly from a regular (non-Administrator) shell:

```powershell
# One-shot ephemeral execution
.\lockaway.exe run "python --version; uv --version; node --version; pnpm --version"
.\lockaway.exe run --isolation hyperv --shell gitbash "uname -a && ls -la"

# Create a persistent environment (also supports declarative YAML: lockaway create -f sandbox.yaml)
.\lockaway.exe create --name devbox --mount "D:\Code:C:\Code:ro"

# List environments, inspect metadata, and view live resource stats
.\lockaway.exe ps
.\lockaway.exe inspect devbox --stats
.\lockaway.exe stats devbox

# Stream command output in real time (with optional --reuse-shell)
.\lockaway.exe exec devbox "go version"
.\lockaway.exe exec --reuse-shell devbox "Get-Location"

# Attach an interactive local terminal (ConPTY over WebSocket)
.\lockaway.exe attach devbox

# Destroy an environment
.\lockaway.exe rm devbox
```

---

## 4. Network Access Control

LockAway supports 4 network modes across CLI (`run` / `serve` / `service install` / `mcp`), YAML configs, HTTP API, Go SDK, and MCP:

| Mode | Description |
| :--- | :--- |
| `allow_all` (default) | Full outbound internet access; optionally add `--block-private-net` to block RFC1918 private subnets and cloud metadata (`169.254.0.0/16`) |
| `denylist` | Blocklist mode: built-in DNS interceptor blocks listed domains (supports `*.example.com`); kernel ACLs block listed CIDRs/ports |
| `allowlist` | Allowlist mode: blocks `0.0.0.0/0` and external port 53/853 DNS by default; only domains matching `allow_domains` are resolved via the built-in DNS interceptor and dynamically opened in kernel ACLs (with anti-DNS-rebinding and `AAAA` suppression) |
| `none` | Completely offline; no virtual NIC or network namespace attached |

```powershell
# 1. Full network access (default; optionally add --block-private-net for SSRF protection)
.\lockaway.exe run "curl.exe -sI https://example.com"
.\lockaway.exe run --block-private-net "curl.exe -sI https://example.com"

# 2. Completely offline
.\lockaway.exe run --net-mode none "Test-NetConnection 1.1.1.1 -Port 443"

# 3. Denylist mode
.\lockaway.exe run --net-mode denylist --deny-domains "*.example.com,bad.org" --block-private-net "nslookup example.com"

# 4. Allowlist mode (only allow specific domains on TCP/UDP 443)
.\lockaway.exe run --net-mode allowlist --allow-domains "pypi.org,*.pythonhosted.org" --allow-ports 443 --block-private-net "curl.exe -sI https://pypi.org"
```

---

## 5. MCP & Go SDK Integration

### 5.1 MCP Stdio Configuration (AI Clients)

When the persistent Windows Service is installed, AI clients do **not** need Administrator privileges — `lockaway mcp` automatically bridges Stdio to the local service:

```json
{
  "mcpServers": {
    "lockaway": {
      "command": "D:\\Code\\LockAway\\lockaway.exe",
      "args": ["mcp"]
    }
  }
}
```

You can also run `lockaway mcp` standalone as Administrator or connect to Streamable HTTP at `http://127.0.0.1:8080/mcp`. See the [MCP Tools Reference](mcp-tools.md) for all 27 tools.

### 5.2 Go SDK Example

Supports both HTTP URLs and Windows Named Pipes (`\\.\pipe\lockaway`):

```go
// Connect over the non-admin Windows Named Pipe or local HTTP
client := sdk.NewClient(`\\.\pipe\lockaway`)
// Or: client := sdk.NewClient("http://127.0.0.1:8080")

// 1. Create a persistent environment (inherits server default image, isolation, and network policy)
env, _ := client.CreateEnv(ctx, types.CreateEnvRequest{
    Name:       "build-sandbox",
    Lifecycle:  types.LifecyclePersistent,
    TTLSeconds: 600,
})
defer client.DestroyEnv(ctx, env.ID)

// 2. Run commands inside the environment
res, _ := client.Exec(ctx, env.ID, types.ExecRequest{
    Shell:      types.ShellPowerShell,
    ReuseShell: true,
    Command:    `python --version; uv --version; node --version; pnpm --version`,
})

// 3. One-shot ephemeral execution
eph, _ := client.RunEphemeral(ctx, types.RunEphemeralRequest{
    Command: `go version`,
})
```

---

## 6. Running Tests

```powershell
# Unit tests (no container images or Administrator privileges required)
go test -v ./...

# Live Windows HCS + servercore end-to-end integration tests (requires Admin; downloads base image into ./.lockaway)
$env:LOCKAWAY_INTEGRATION = "1"
go test -v -timeout 30m ./pkg/runtime -run TestHCSServerCoreIntegration
```
