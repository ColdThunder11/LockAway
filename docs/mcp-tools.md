<h1 align="center">LockAway MCP Tools Reference</h1>

<p align="center">
  English | <a href="mcp-tools.zh-CN.md">简体中文</a>
</p>

LockAway includes a built-in official Model Context Protocol (MCP) server (implementation: `lockaway`, version: `0.1.0`) exposing **27 tools** so AI agents can directly operate isolated Windows container sandboxes.

---

## 1. Connection Modes

### 1.1 Stdio Mode (Launched by Local AI Clients, with Non-Admin Service Proxy)

`lockaway mcp` always writes diagnostic logs to `stderr`, keeping `stdout` strictly dedicated to MCP JSON-RPC frames.

- **Recommended (Non-Admin Persistent Windows Service Mode)**: After an Administrator runs `lockaway service install` once, any non-elevated IDE or AI agent (Claude Desktop, Cursor, VS Code, etc.) running `lockaway mcp` **automatically discovers and bridges over the kernel DACL-protected Windows Named Pipe `\\.\pipe\lockaway`** (or falls back to HTTP `/mcp`; can also be set explicitly via `--remote` or `LOCKAWAY_REMOTE`):

```json
{
  "mcpServers": {
    "lockaway": {
      "command": "D:\\Code\\LockAway\\bin\\lockaway.exe",
      "args": ["mcp"]
    }
  }
}
```

- **Standalone Mode (Requires Elevated Administrator Client)**: When no background service is installed or `--local` is passed, `lockaway mcp` drives Windows HCS directly in-process:

```json
{
  "mcpServers": {
    "lockaway": {
      "command": "D:\\Code\\LockAway\\bin\\lockaway.exe",
      "args": [
        "mcp",
        "--data-dir", "D:\\Code\\LockAway\\.lockaway",
        "--isolation", "process",
        "--warm-pool", "1"
      ]
    }
  }
}
```

### 1.2 Streamable HTTP Mode (Mounted on HTTP Server)

When running `lockaway serve --addr 127.0.0.1:8080 --mcp=true`, MCP is available at:

- URL: `http://127.0.0.1:8080/mcp` (Stateless Streamable HTTP)
- If `--token` is configured, pass `Authorization: Bearer <token>`.

### 1.3 Calling Conventions

- **Server-Governed Defaults**: Isolation mode, default base image, and default shell are configured at server startup (`--isolation`, `--image`, `--default-shell`, e.g. `--default-shell gitbash`); callers do not need to pass them on every tool call.
- **ID or Custom Name**: Every tool accepting `env_id` accepts either the auto-generated `la-...` ID or the custom `name` passed to `env_create`.
- **One-Shot vs. Multi-Step Workflows**: Prefer `env_run` for single disposable commands; use `env_create` → `env_exec` / `env_exec_async` → `env_destroy` for stateful multi-step workflows.

---

## 2. Tool Quick Reference (27 Tools)

| Category | Tool Name | Purpose |
| :--- | :--- | :--- |
| Lifecycle | `env_create` | Create and start an isolated container environment (lifecycle, network policy, mounts, GPU, limits) |
| Lifecycle | `env_list` | List active environments |
| Lifecycle | `env_get` | Get environment metadata (`container_ip`, `port_forwards`, `mounts`, etc.) |
| Lifecycle | `env_stats` | Live CPU / memory / disk I/O / network traffic stats |
| Lifecycle | `env_pause` | Suspend container CPU scheduling (HCS v2 Pause) |
| Lifecycle | `env_resume` | Resume a paused container |
| Lifecycle | `env_update_network` | Live hot-update of network policy (DNS / kernel ACL / bandwidth cap) |
| Lifecycle | `env_destroy` | Destroy an environment and delete its scratch disk |
| Sync Exec | `env_exec` | Run a command in an existing environment (optional `destroy_after`, `reuse_shell`) |
| Sync Exec | `env_run` | Run a one-shot command in a fresh ephemeral container and destroy immediately |
| Async / Daemons | `env_exec_async` | Start a non-blocking async job or background daemon (supports `interactive`/`tty`) |
| Async / Daemons | `env_process_stdin` | Write interactive stdin or send EOF to a running background process |
| Async / Daemons | `env_process_status` | Poll status & incremental logs (supports `wait_seconds` long-polling) |
| Async / Daemons | `env_process_list` | List running and completed processes in an environment |
| Async / Daemons | `env_process_kill` | Forcefully terminate a process and its entire child tree |
| Port Forwards | `env_port_forward` | Forward a container TCP port to the host (default `127.0.0.1:<ephemeral>`) |
| Port Forwards | `env_port_list` | List active port forwards for an environment |
| Port Forwards | `env_port_unforward` | Close a port forward |
| Mounts | `env_mount` | Zero-downtime dynamic host directory mount (supports `read_only`) |
| Mounts | `env_unmount` | Zero-downtime dynamic host directory unmount |
| Files & Copy | `env_read_file` | Read a text or Base64 binary file from a container |
| Files & Copy | `env_write_file` | Write a text or Base64 binary file to a container (auto-creates parent dirs) |
| Files & Copy | `env_copy_in` | One-time host → container file or folder copy (no two-way sync) |
| Files & Copy | `env_copy_out` | One-time container → host file or folder copy (no two-way sync) |
| Images & Tools | `image_list` | List locally unpacked Windows images |
| Images & Tools | `image_pull` | Pull and unpack a Windows OCI base image |
| Images & Tools | `tool_list` | List built-in bakeable dev tool recipes |
| Images & Tools | `image_bake` | Bake a single-layer dev tools image (with optional custom PowerShell script) |

---

## 3. Tool Details

### 3.1 Environment Lifecycle

#### `env_create`
Create and start a new container environment.

| Parameter | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `name` | string | No | Unique custom name (`[a-zA-Z0-9._-]`, starts with alphanumeric); usable directly as `env_id` |
| `image` | string | No | Image override (defaults to server config) |
| `lifecycle` | string | No | `persistent` (default) or `ephemeral` (destroyed after first `exec`) |
| `ttl_seconds` | int | No | Idle TTL for persistent envs (`0` = server default, `-1` = never expire) |
| `memory_mb` | int64 | No | Memory limit in MiB |
| `cpu_count` | uint32 | No | Virtual CPU count (mutually exclusive with `cpu_maximum`/`cpu_weight` in Process isolation) |
| `cpu_maximum` | int32 | No | CPU cap on `1..10000` scale (`10000` = 100%, e.g. `5000` = 50%) |
| `cpu_weight` | int32 | No | Relative CPU scheduling weight (`1..10000`) |
| `scratch_size_gb` | uint64 | No | Writable scratch disk size in GiB |
| `storage_iops_max` | int32 | No | Disk IOPS limit (HCS v2 StorageQoS) |
| `storage_bandwidth_max` | int32 | No | Disk throughput limit in bytes/sec (HCS v2 StorageQoS) |
| `network_bandwidth_max` | uint64 | No | Outbound network bandwidth cap in bytes/sec (HCN QOS) |
| `workdir` | string | No | Default working directory (default `C:\`) |
| `env` | map[string]string | No | Default environment variables |
| `mounts` | MountSpec[] | No | Initial host directory mounts (`host_path`, `container_path`, `read_only`) |
| `enable_network` | bool | No | Shorthand to enable NAT networking (`network_policy.mode="allow_all"`) |
| `network_policy` | NetworkPolicy | No | Fine-grained network control: `mode` (`allow_all` default / `denylist` / `allowlist` / `none`), `allow_domains`, `deny_domains`, `allow_cidrs`, `deny_cidrs`, `allow_ports`, `deny_ports`, `block_private_net`, `upstream_dns` |
| `enable_gpu` | bool | No | Map host WDDM GPUs (Process isolation) |

- **Returns**: `EnvInfo`.

#### `env_list`
- **Parameters**: None.
- **Returns**: `{"environments": [EnvInfo...]}`.

#### `env_get`
- **Parameters**: `env_id` (string, **required**).
- **Returns**: `EnvInfo`.

#### `env_stats`
- **Parameters**: `env_id` (string, **required**).
- **Returns**: `EnvStats` (`cpu`, `memory`, `storage`, `network`, `uptime_ms`, `hcs_state`).

#### `env_pause` / `env_resume`
- **Parameters**: `env_id` (string, **required**).
- **Returns**: Updated `EnvInfo` (`status: "paused"` / `"running"`).

#### `env_update_network`
- **Parameters**: `env_id` (string, **required**), `network_policy` (`NetworkPolicy`, **required**, `mode` must be `allow_all` / `denylist` / `allowlist`).
- **Returns**: Updated `EnvInfo`.

#### `env_destroy`
- **Parameters**: `env_id` (string, **required**).
- **Returns**: `{"env_id": "...", "destroyed": true}`.

---

### 3.2 Synchronous Command Execution

#### `env_exec`
Execute a command inside an existing environment and wait for completion.

| Parameter | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `env_id` | string | **Yes** | Target environment ID or custom name |
| `command` | string | **Yes** | Shell command or multi-line script |
| `shell` | string | No | `powershell` (5.1), `pwsh` (PowerShell 7), `cmd`, `gitbash` (alias `bash`), or `raw`; omits to use server default |
| `workdir` | string | No | Working directory override |
| `env` | map[string]string | No | Additional environment variables |
| `stdin` | string | No | Standard input |
| `timeout_seconds` | int | No | Timeout in seconds (default `120`) |
| `destroy_after` | bool | No | Destroy the environment immediately after execution |
| `reuse_shell` | bool | No | Reuse a persistent in-container shell session to eliminate per-call startup latency (`powershell`/`pwsh`/`gitbash`; falls back automatically when `stdin`/`env`/`user` are set) |

- **Returns**: `ExecResult`.

#### `env_run`
Create a disposable container, execute a single command, and immediately destroy it.

| Parameter | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `command` | string | **Yes** | Shell command or script |
| `image` | string | No | Optional image override |
| `shell` | string | No | `powershell` / `pwsh` / `cmd` / `gitbash` / `raw` |
| `workdir` | string | No | Working directory |
| `env` | map[string]string | No | Environment variables |
| `stdin` | string | No | Standard input |
| `timeout_seconds` | int | No | Timeout in seconds (default `120`) |
| `memory_mb` | int64 | No | Memory limit in MiB |
| `cpu_count` | uint32 | No | CPU count (mutually exclusive with `cpu_maximum`/`cpu_weight` in Process isolation) |
| `cpu_maximum` | int32 | No | CPU cap (`1..10000`) |
| `cpu_weight` | int32 | No | CPU scheduling weight (`1..10000`) |
| `scratch_size_gb` | uint64 | No | Scratch disk size in GiB |
| `storage_iops_max` | int32 | No | Disk IOPS cap |
| `storage_bandwidth_max` | int32 | No | Disk throughput cap (bytes/sec) |
| `network_bandwidth_max` | uint64 | No | Outbound network bandwidth cap (bytes/sec) |
| `mounts` | MountSpec[] | No | Directory mounts |
| `enable_network` | bool | No | Shorthand to enable NAT networking |
| `network_policy` | NetworkPolicy | No | Fine-grained network policy |
| `enable_gpu` | bool | No | Map host GPU |

- **Returns**: `ExecResult` (`destroyed: true`).

---

### 3.3 Async Commands & Background Daemons

#### `env_exec_async`
Launch a non-blocking async job or background daemon.

| Parameter | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `env_id` | string | **Yes** | Target environment ID or name |
| `command` | string | **Yes** | Command to launch (optional when `interactive=true` or `tty=true`) |
| `name` | string | No | Friendly process label (e.g. `dev-server`), usable as `proc_id` |
| `shell` | string | No | `powershell` / `pwsh` / `cmd` / `gitbash` / `raw` |
| `workdir` | string | No | Working directory |
| `env` | map[string]string | No | Environment variables |
| `stdin` | string | No | Initial stdin |
| `timeout_seconds` | int | No | Timeout in seconds (`0` = unlimited, ideal for daemons) |
| `interactive` | bool | No | Keep stdin open for subsequent `env_process_stdin` / WebSocket input |
| `tty` | bool | No | Enable Windows ConPTY emulation (merged stdout/stderr + resize) |
| `cols` / `rows` | uint16 | No | Initial console dimensions when `tty=true` (default `120x30`) |

- **Returns**: `ProcessInfo`.

#### `env_process_stdin`
Write interactive text or Base64 bytes to a running background process's stdin pipe and optionally close stdin (EOF).
- **Parameters**: `env_id` (**required**), `proc_id` (**required**), `data` (string), `data_base64` (string), `close_stdin` (bool).
- **Returns**: `ProcessStdinResult` (`bytes_written`, `stdin_closed`).

#### `env_process_status`
Poll status and incremental `stdout`/`stderr` logs.

| Parameter | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `env_id` | string | **Yes** | Target environment ID or name |
| `proc_id` | string | **Yes** | Process ID (`proc-...`) or custom name |
| `stdout_offset` | int64 | No | Byte offset to read from (pass previous `next_stdout_offset`) |
| `stderr_offset` | int64 | No | Byte offset to read from (pass previous `next_stderr_offset`) |
| `wait_seconds` | int | No | Long-poll seconds waiting for exit (max `60`) |

- **Returns**: `ProcessLogsResult`.

#### `env_process_list`
- **Parameters**: `env_id` (string, **required**).
- **Returns**: `{"processes": [ProcessInfo...]}`.

#### `env_process_kill`
Terminate a background process and its child tree.
- **Parameters**: `env_id` (string, **required**), `proc_id` (string, **required**).
- **Returns**: `ProcessInfo` (`status: "killed"`).

---

### 3.4 Port Forwarding

#### `env_port_forward`
Forward a container TCP port to a host listen address.

| Parameter | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `env_id` | string | **Yes** | Target networked environment ID or name |
| `container_port` | uint16 | **Yes** | Container TCP port (`1..65535`) |
| `host_port` | uint16 | No | Host listen port (`0` = auto-assign free port) |
| `host_ip` | string | No | Host bind IPv4 (default `127.0.0.1`) |

- **Returns**: `PortForwardInfo`.

#### `env_port_list`
- **Parameters**: `env_id` (string, **required**).
- **Returns**: `{"port_forwards": [PortForwardInfo...]}`.

#### `env_port_unforward`
- **Parameters**: `env_id` (string, **required**), `port_id` (string, **required**, `pf-...` or container port string).
- **Returns**: `{"env_id": "...", "port_id": "...", "removed": true}`.

---

### 3.5 Dynamic Directory Mounts

#### `env_mount`

| Parameter | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `env_id` | string | **Yes** | Target environment ID or name |
| `host_path` | string | **Yes** | Host directory path |
| `container_path` | string | **Yes** | Container mount path (e.g. `C:\Code`) |
| `read_only` | bool | No | Mount read-only (default `false`) |

- **Returns**: `MountDirResult`.

#### `env_unmount`
- **Parameters**: `env_id` (string, **required**), `container_path` (string, **required**).
- **Returns**: `MountDirResult`.

---

### 3.6 File I/O & One-Time Bidirectional Copy

#### `env_read_file`

| Parameter | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `env_id` | string | **Yes** | Target environment ID or name |
| `path` | string | **Yes** | Absolute container file path (e.g. `C:\work\output.txt`) |
| `encoding` | string | No | `auto` (default), `utf8`, or `base64` |
| `offset` | int64 | No | Byte offset to start reading from |
| `max_bytes` | int64 | No | Max bytes to read (default `4 MiB`, cap `64 MiB`) |

- **Returns**: `ReadFileResult`.

#### `env_write_file`

| Parameter | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `env_id` | string | **Yes** | Target environment ID or name |
| `path` | string | **Yes** | Target container file path (parent directories created automatically) |
| `content` | string | No | UTF-8 text content (used when `content_base64` is empty) |
| `content_base64` | string | No | Base64 binary content (takes precedence over `content`) |
| `append` | bool | No | Append instead of overwriting |

- **Returns**: `WriteFileResult`.

#### `env_copy_in` (Host → Container, One-Time Snapshot)
- **Parameters**: `env_id` (**required**), `host_path` (**required**, file or folder), `container_path` (**required**).
- **Returns**: `CopyToEnvResult`.

#### `env_copy_out` (Container → Host, One-Time Snapshot)
- **Parameters**: `env_id` (**required**), `container_path` (**required**, file or folder), `host_path` (**required**).
- **Returns**: `CopyFromEnvResult`.

---

### 3.7 Images & Dev Tools

#### `image_list`
- **Parameters**: None.
- **Returns**: `{"images": [ImageInfo...]}`.

#### `image_pull`
- **Parameters**: `reference` (string, optional; auto-selects compatible base image), `force` (bool, optional).
- **Returns**: `ImageInfo`.

#### `tool_list`
- **Parameters**: None.
- **Returns**: `{"tools": [ToolRecipeInfo...]}`.

#### `image_bake`

| Parameter | Type | Required | Description |
| :--- | :--- | :--- | :--- |
| `target_image` | string | **Yes** | Output local image tag (e.g. `lockaway/servercore-dev:latest`) |
| `base_image` | string | No | Base image override (auto-selected by default) |
| `tools` | string[] | No | Tool list, e.g. `["python", "node", "go"]` or pinned `["python@3.12.10", "java@25"]` |
| `setup_script` | string | No | Optional custom PowerShell script run after tool installation |
| `enable_network` | bool | No | Attach NAT networking during baking |
| `layer_format` | string | No | `auto` (default, prefers `cimfs`), `cimfs`, or `wcifs` |
| `force` | bool | No | Force rebuild even if target image already exists |

- **Returns**: `BakeImageResult`.

---

## 4. Agent Orchestration Example

### Isolated Build + Preview Server + Artifact Export

1. `env_create`: Create a persistent sandbox with `network_policy: {"mode": "allowlist", "allow_domains": ["registry.npmjs.org"], "allow_ports": [443], "block_private_net": true}`.
2. `env_copy_in`: Copy host project `D:\Code\demo` into `C:\work\demo` (one-time copy, no two-way sync).
3. `env_exec`: Run `pnpm install && pnpm build` inside `C:\work\demo`.
4. `env_exec_async`: Start the preview server in the background (`name: "preview"`, `timeout_seconds: 0`, listening on port `3000`).
5. `env_port_forward`: Forward `container_port: 3000` to host `127.0.0.1:<ephemeral>` for browser/test inspection.
6. `env_copy_out`: Export built artifacts `C:\work\demo\dist` to host `D:\Release\demo-dist`.
7. `env_destroy`: Destroy the environment, automatically cleaning up background processes, port forwards, network rules, and scratch disk.
