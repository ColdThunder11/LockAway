<h1 align="center">LockAway HTTP API Specification</h1>

<p align="center">
  English | <a href="http-api.zh-CN.md">简体中文</a>
</p>

This document specifies all HTTP REST, Server-Sent Events (SSE), and WebSocket endpoints exposed by `lockaway serve` (and the persistent Windows Service mode), reachable over local TCP (`http://127.0.0.1:8080`) and/or the kernel DACL-protected Windows Named Pipe (`\\.\pipe\lockaway`).

---

## 1. General Conventions

### 1.1 Authentication

- When the server is started with `--token <secret>` or `LOCKAWAY_TOKEN`, every `/api/*` and `/mcp` request (everything except `GET /health`) must include:
  ```http
  Authorization: Bearer <secret>
  ```
- Authentication failures return `401 Unauthorized`:
  ```json
  {"error": "unauthorized"}
  ```

### 1.2 Path Parameters

- `{id}`: Accepts either the system-generated environment ID (e.g. `la-46b320cb98c34964`) or the custom `name` assigned at creation (case-insensitive).
- `{proc_id}`: Accepts either the process ID (e.g. `proc-a1b2c3d4e5f6`) or the process `name`.
- `{port_id}`: Accepts either the port-forward ID (e.g. `pf-a1b2c3d4e5f6`) or the container port number string (e.g. `8000`).

### 1.3 Isolation Mode

- The isolation mode (`process` or `hyperv`) is locked at server startup via `--isolation`; any `isolation` field supplied in `POST /api/v1/envs`, `POST /api/v1/run`, or `POST /api/v1/images/bake` request bodies is ignored.

### 1.4 Error Format & Status Codes

All error responses return `application/json`:

```json
{"error": "<human-readable message>"}
```

| HTTP Status | Condition |
| :--- | :--- |
| `400 Bad Request` | Invalid JSON, missing required field, invalid path/port/mode, port forwarding on an offline container, etc. |
| `401 Unauthorized` | Missing or invalid Bearer Token |
| `403 Forbidden` | Writing/copying into a `read_only: true` mount, or host path outside `--allowed-host-roots` (or `--disable-host-mounts` enabled) |
| `404 Not Found` | Environment, process, port forward, mount, container path, or host source path not found |
| `409 Conflict` | Environment destroyed or `paused`, duplicate custom name, or container mount path already mounted |
| `413 Request Entity Too Large` | Raw `PUT /files` payload exceeds `64 MiB` |
| `429 Too Many Requests` | Active environment count reached `--max-envs` |
| `500 Internal Server Error` | Underlying Windows HCS / HCN / storage system call error |

---

## 2. Endpoint Summary

| Category | Method & Path | Description |
| :--- | :--- | :--- |
| Health | `GET /health` | Server status, defaults, and warm pool readiness |
| Environments | `POST /api/v1/envs` | Create an environment |
| Environments | `GET /api/v1/envs` | List active environments |
| Environments | `GET /api/v1/envs/{id}` | Get environment details |
| Environments | `GET /api/v1/envs/{id}/stats` | Live resource stats (CPU / memory / disk I/O / network traffic) |
| Environments | `POST /api/v1/envs/{id}/pause` | Pause container CPU execution (HCS v2 Pause; Hyper-V supported) |
| Environments | `POST /api/v1/envs/{id}/resume` | Resume a paused container |
| Environments | `PATCH /api/v1/envs/{id}/network` | Live hot-update of network policy (DNS / kernel ACL / QoS cap) |
| Environments | `DELETE /api/v1/envs/{id}` | Destroy an environment |
| Execution | `POST /api/v1/envs/{id}/exec` | Synchronous command execution |
| Execution | `POST /api/v1/envs/{id}/exec/stream` | **SSE real-time streaming** execution |
| Execution | `GET /api/v1/envs/{id}/exec/ws` | **WebSocket bidirectional interactive** execution (pipe or ConPTY TTY, `resize`, `eof`) |
| Execution | `POST /api/v1/run` | One-shot ephemeral execution |
| Async / Daemons | `POST /api/v1/envs/{id}/processes` | Start an async job or background daemon (supports `interactive`/`tty`) |
| Async / Daemons | `GET /api/v1/envs/{id}/processes` | List all tracked processes in an environment |
| Async / Daemons | `GET /api/v1/envs/{id}/processes/{proc_id}` | Query process status & incremental logs (supports long-polling) |
| Async / Daemons | `GET /api/v1/envs/{id}/processes/{proc_id}/stream` | **SSE real-time** log subscription |
| Async / Daemons | `GET /api/v1/envs/{id}/processes/{proc_id}/ws` | **WebSocket attach** to background process (log replay + live stdin; disconnect detaches without killing) |
| Async / Daemons | `POST /api/v1/envs/{id}/processes/{proc_id}/stdin` | Write stdin / send EOF via REST |
| Async / Daemons | `DELETE /api/v1/envs/{id}/processes/{proc_id}` | Kill process and its entire child tree |
| Port Forwards | `POST /api/v1/envs/{id}/ports` | Create host → container TCP port forward |
| Port Forwards | `GET /api/v1/envs/{id}/ports` | List active port forwards |
| Port Forwards | `DELETE /api/v1/envs/{id}/ports/{port_id}` | Remove a port forward |
| Mounts | `POST /api/v1/envs/{id}/mounts` | Zero-downtime dynamic host directory mount |
| Mounts | `DELETE /api/v1/envs/{id}/mounts` | Zero-downtime dynamic host directory unmount |
| Files & Copy | `POST /api/v1/envs/{id}/files/read` | Read container file via JSON (UTF-8 / Base64) |
| Files & Copy | `POST /api/v1/envs/{id}/files/write` | Write container file via JSON (UTF-8 / Base64) |
| Files & Copy | `GET /api/v1/envs/{id}/files` | Download raw file bytes |
| Files & Copy | `PUT /api/v1/envs/{id}/files` | Upload raw file bytes |
| Files & Copy | `POST /api/v1/envs/{id}/copy` | One-time host → container file or folder copy (no sync) |
| Files & Copy | `POST /api/v1/envs/{id}/copy-out` | One-time container → host file or folder copy (no sync) |
| Images & Tools | `GET /api/v1/images` | List locally unpacked images |
| Images & Tools | `POST /api/v1/images/pull` | Pull & unpack a Windows OCI image |
| Images & Tools | `POST /api/v1/images/bake` | Bake a single-layer dev tools image |
| Images & Tools | `GET /api/v1/tools` | List built-in dev tool recipes |
| MCP Endpoint | `POST /mcp` (Streamable HTTP) | MCP Streamable HTTP endpoint (when `--mcp=true`) |

---

## 3. Health Check

### `GET /health`

Unauthenticated. Returns `200 OK`:

```json
{
  "status": "ok",
  "active_envs": 1,
  "mcp_enabled": true,
  "default_image": "lockaway/servercore-dev:latest",
  "default_isolation": "process",
  "default_shell": "powershell",
  "default_network_mode": "allow_all",
  "warm_pool_size": 1,
  "warm_pool_ready": 1,
  "async_destroy": true
}
```

---

## 4. Environment Lifecycle

### 4.1 Create Environment: `POST /api/v1/envs`

The request body may be empty (uses server defaults). Common fields:

```json
{
  "name": "dev-sandbox",
  "image": "lockaway/servercore-dev:latest",
  "lifecycle": "persistent",
  "ttl_seconds": 1800,
  "memory_mb": 2048,
  "cpu_count": 2,
  "cpu_maximum": 0,
  "cpu_weight": 0,
  "hostname": "devbox",
  "workdir": "C:\\work",
  "env": {"NODE_ENV": "development"},
  "mounts": [
    {"host_path": "D:\\Code\\repo", "container_path": "C:\\repo", "read_only": true}
  ],
  "scratch_size_gb": 20,
  "storage_iops_max": 2000,
  "storage_bandwidth_max": 52428800,
  "network_bandwidth_max": 10485760,
  "enable_network": false,
  "network_policy": {
    "mode": "allowlist",
    "allow_domains": ["pypi.org", "*.pythonhosted.org"],
    "deny_domains": [],
    "allow_cidrs": [],
    "deny_cidrs": [],
    "allow_ports": [443],
    "deny_ports": [],
    "block_private_net": true,
    "upstream_dns": [],
    "max_outbound_bandwidth_bytes": 10485760
  },
  "enable_gpu": false,
  "gpu_device_ids": []
}
```

- `lifecycle`: `persistent` (default) or `ephemeral`.
- `ttl_seconds`: `0` uses server default; `< 0` disables idle expiration.
- `network_policy.mode`: `allow_all` (default) | `denylist` | `allowlist` | `none`. When omitted, inherits the server's default network policy (default `allow_all`); if the server is configured with `--net-mode none`, passing `enable_network: true` opts into `allow_all`.

Response: `201 Created` (`EnvInfo`):

```json
{
  "id": "la-46b320cb98c34964",
  "name": "dev-sandbox",
  "image": "lockaway/servercore-dev:latest",
  "isolation": "process",
  "lifecycle": "persistent",
  "status": "running",
  "hostname": "devbox",
  "workdir": "C:\\work",
  "ttl_seconds": 1800,
  "created_at": "2026-12-25T12:00:00Z",
  "last_used_at": "2026-12-25T12:00:00Z",
  "expires_at": "2026-12-25T12:30:00Z",
  "exec_count": 0,
  "mounts": [
    {"host_path": "D:\\Code\\repo", "container_path": "C:\\repo", "read_only": true}
  ],
  "network_policy": {"mode": "allowlist", "allow_domains": ["pypi.org", "*.pythonhosted.org"], "allow_ports": [443], "block_private_net": true},
  "container_ip": "172.27.158.179",
  "port_forwards": [],
  "enable_gpu": false,
  "from_warm_pool": false
}
```

### 4.2 List Environments: `GET /api/v1/envs`

Response: `200 OK` — `{"environments": [/* EnvInfo[] */]}`.

### 4.3 Get Environment: `GET /api/v1/envs/{id}`

Response: `200 OK` — `EnvInfo`.

### 4.4 Destroy Environment: `DELETE /api/v1/envs/{id}`

Response: `200 OK` — `{"env_id": "la-46b320cb98c34964", "destroyed": true}`.

### 4.5 Live Resource Stats: `GET /api/v1/envs/{id}/stats`

Queries HCS v2 `Statistics` (plus Hyper-V UVM `Memory`) and HNS endpoint counters. Response `200 OK` (`EnvStats`):

```json
{
  "env_id": "la-46b320cb98c34964",
  "env_name": "dev-sandbox",
  "isolation": "hyperv",
  "status": "running",
  "hcs_state": "Running",
  "timestamp": "2026-12-27T11:50:00Z",
  "uptime_ms": 12450,
  "cpu": {
    "total_runtime_ms": 480,
    "user_runtime_ms": 310,
    "kernel_runtime_ms": 170,
    "total_100ns": 4800000
  },
  "memory": {
    "commit_bytes": 134217728,
    "commit_peak_bytes": 167772160,
    "private_working_set_bytes": 96468992,
    "vm_assigned_mb": 1280,
    "vm_available_mb": 890
  },
  "storage": {
    "read_count": 120,
    "read_bytes": 4194304,
    "write_count": 35,
    "write_bytes": 1048576
  },
  "network": {
    "endpoint_id": "98f666ad-...",
    "bytes_received": 65536,
    "bytes_sent": 12288,
    "packets_received": 84,
    "packets_sent": 62,
    "dropped_packets_incoming": 0,
    "dropped_packets_outgoing": 0
  }
}
```

### 4.6 Pause & Resume: `POST /api/v1/envs/{id}/pause` / `POST /api/v1/envs/{id}/resume`

- `POST /api/v1/envs/{id}/pause`: Suspends CPU scheduling via HCS v2 `HcsPauseComputeSystem` (natively supported in Hyper-V; returns `400` if unsupported by the host build in Process isolation). Returns `200 OK` with `status: "paused"`. Calling `exec` / `processes` / `network` while paused returns `409 Conflict`.
- `POST /api/v1/envs/{id}/resume`: Resumes execution via `HcsResumeComputeSystem` and returns `status: "running"`.

### 4.7 Live Network Policy Update: `PATCH /api/v1/envs/{id}/network`

Hot-updates network access policy without restarting the container (requires an active networked environment and target `mode != "none"`). Request body is a full `NetworkPolicy` JSON:

```json
{
  "mode": "allowlist",
  "allow_domains": ["github.com", "*.pypi.org", "registry.npmjs.org"],
  "allow_ports": [80, 443],
  "block_private_net": true,
  "max_outbound_bandwidth_bytes": 10485760
}
```

Response: `200 OK`, returning updated `EnvInfo`.

---

## 5. Command Execution (Sync / SSE Stream / Ephemeral)

### 5.1 Synchronous Exec: `POST /api/v1/envs/{id}/exec`

Request body (`ExecRequest`):

```json
{
  "command": "python --version",
  "shell": "powershell",
  "workdir": "C:\\work",
  "env": {"FOO": "bar"},
  "stdin": "",
  "timeout_seconds": 120,
  "destroy_after": false,
  "reuse_shell": false,
  "user": ""
}
```

- `shell`: `powershell` (5.1) | `pwsh` (PowerShell 7) | `cmd` | `gitbash` (alias `bash`) | `raw`; omits to use server `--default-shell` (default `powershell`).
- `reuse_shell`: Optional boolean (also configurable globally via `--reuse-shell` or YAML `reuse_shell: true`). Reuses a persistent in-container shell session for consecutive `powershell`/`pwsh`/`gitbash` calls without `stdin`/`env`/`user` overrides, eliminating per-call shell cold-start latency.

Response: `200 OK` (`ExecResult`):

```json
{
  "env_id": "la-46b320cb98c34964",
  "env_name": "dev-sandbox",
  "stdout": "Python 3.12.10\r\n",
  "stderr": "",
  "exit_code": 0,
  "timed_out": false,
  "truncated": false,
  "duration_ms": 185,
  "destroyed": false
}
```

### 5.2 SSE Streaming Exec: `POST /api/v1/envs/{id}/exec/stream`

- Same request body as `POST /api/v1/envs/{id}/exec`.
- Response: `200 OK`, `Content-Type: text/event-stream`, emitting standard SSE frames:
  ```text
  event: stdout
  data: {"type":"stdout","data":"step 1\r\n","offset":8}

  event: stderr
  data: {"type":"stderr","data":"warn...\r\n","offset":9}

  event: result
  data: {"type":"result","result":{"env_id":"la-...","stdout":"step 1\r\n","stderr":"warn...\r\n","exit_code":0,"timed_out":false,"duration_ms":1230,"destroyed":false}}
  ```
- Emits `event: error` (`{"type":"error","error":"..."}`) if an error occurs after streaming begins.

### 5.3 One-Shot Ephemeral Execution: `POST /api/v1/run`

Request body (`RunEphemeralRequest`) combines create and exec options (`command` required). Response: `200 OK`, returning `ExecResult` (`destroyed: true`).

---

## 6. Async Commands & Background Daemons

### 6.1 Start Process: `POST /api/v1/envs/{id}/processes`

Request body (`StartProcessRequest`):

```json
{
  "name": "web-server",
  "command": "python -m http.server 8000",
  "shell": "powershell",
  "workdir": "C:\\work",
  "env": {"PYTHONUNBUFFERED": "1"},
  "stdin": "",
  "user": "",
  "timeout_seconds": 0
}
```

- `timeout_seconds`: `0` disables timeout (daemon mode); `> 0` terminates on expiry and marks `timed_out`.

Response: `201 Created` (`ProcessInfo`):

```json
{
  "id": "proc-8f3e12a9c4b0",
  "name": "web-server",
  "env_id": "la-46b320cb98c34964",
  "env_name": "dev-sandbox",
  "pid": 2416,
  "command": "python -m http.server 8000",
  "shell": "powershell",
  "workdir": "C:\\work",
  "status": "running",
  "exit_code": -1,
  "started_at": "2026-12-25T12:01:00Z",
  "duration_ms": 12
}
```

- `status` values: `running` | `exited` | `killed` | `timed_out`.

### 6.2 List Processes: `GET /api/v1/envs/{id}/processes`

Response: `200 OK` — `{"processes": [/* ProcessInfo[] */]}`.

### 6.3 Get Status & Incremental Logs: `GET /api/v1/envs/{id}/processes/{proc_id}`

Query parameters:
- `stdout_offset` (int64, default `0`): Byte offset to read from (pass previous `next_stdout_offset` for incremental polling).
- `stderr_offset` (int64, default `0`): Same for `stderr`.
- `wait_seconds` (int, default `0`, max `60`): Long-poll duration waiting for process exit.

Response: `200 OK` (`ProcessLogsResult`):

```json
{
  "process": {/* ProcessInfo */},
  "stdout": "Serving HTTP on 0.0.0.0 port 8000 ...\r\n",
  "stderr": "",
  "next_stdout_offset": 40,
  "next_stderr_offset": 0,
  "stdout_total_bytes": 40,
  "stderr_total_bytes": 0,
  "stdout_truncated": false,
  "stderr_truncated": false
}
```

### 6.4 SSE Log Stream: `GET /api/v1/envs/{id}/processes/{proc_id}/stream`

Query parameters: `stdout_offset` (int64, default `0`), `stderr_offset` (int64, default `0`).
Streams `event: stdout` / `event: stderr` frames and finishes with:

```text
event: exit
data: {"type":"exit","process":{"id":"proc-...","status":"exited","exit_code":0,...}}
```

### 6.5 Kill Process Tree: `DELETE /api/v1/envs/{id}/processes/{proc_id}`

Kills the target process and all descendants, returning `200 OK` with updated `ProcessInfo` (`status: "killed"`).

### 6.6 Write Process Stdin (REST): `POST /api/v1/envs/{id}/processes/{proc_id}/stdin`

```json
{"data": "yes\n", "data_base64": "", "close_stdin": false}
```

Response: `200 OK` (`{"env_id":"...","proc_id":"...","bytes_written":4,"stdin_closed":false}`).

### 6.7 WebSocket Bidirectional Protocol (`/exec/ws` & `/processes/{proc_id}/ws`)

- Auth: Supports `Authorization: Bearer <token>` header or `?token=<secret>` query parameter (for browser `WebSocket` clients).
- **Interactive Exec**: `GET /api/v1/envs/{id}/exec/ws`
  - **Mode A (Query Start)**: `?command=...&shell=powershell|pwsh|cmd|gitbash|raw&workdir=C:\&tty=true&cols=120&rows=30&timeout_seconds=0&destroy_after=false` (passing `tty=true` or `auto_start=true` without `command` launches an interactive shell).
  - **Mode B (Initial JSON Frame)**: Connect without start params, then send `{"type":"start","command":"...","shell":"powershell","env":{...},"tty":true,"cols":120,"rows":30}`.
  - Disconnecting automatically kills the ephemeral interactive process.
- **Attach Background Process**: `GET /api/v1/envs/{id}/processes/{proc_id}/ws?stdout_offset=0&stderr_offset=0`
  - Emits `started`, replays buffered logs from the requested offsets, and streams live output. **Disconnecting detaches cleanly without killing the daemon**, allowing reconnection anytime.
- **Client → Server Frames**:
  - JSON text frames: `{"type":"stdin","data":"hello\n"}`, `{"type":"stdin_base64","data":"..."}`, `{"type":"eof"}`, `{"type":"resize","cols":140,"rows":40}`, `{"type":"kill"}`, `{"type":"ping"}`.
  - **Raw Binary frame**: Written directly as raw bytes to `stdin`.
- **Server → Client Frames (JSON text)**:
  - `started`, `stdout`, `stderr`, `result` (`/exec/ws` exit), `exit` (`/processes/{proc_id}/ws` exit), `pong`, `error`.

---

## 7. Port Forwarding

### 7.1 Create Port Forward: `POST /api/v1/envs/{id}/ports`

Requires container networking (`network_policy.mode != "none"`; works in strict `allowlist` mode as well).

```json
{
  "container_port": 8000,
  "host_port": 0,
  "host_ip": "127.0.0.1",
  "protocol": "tcp"
}
```

- `host_port`: `0` assigns a free ephemeral host port.
- `host_ip`: Defaults to `127.0.0.1` (loopback only); set `0.0.0.0` to expose externally.

Response: `201 Created` (`PortForwardInfo`):

```json
{
  "id": "pf-1a2b3c4d5e6f",
  "env_id": "la-46b320cb98c34964",
  "env_name": "dev-sandbox",
  "host_ip": "127.0.0.1",
  "host_port": 52534,
  "container_ip": "172.27.158.179",
  "container_port": 8000,
  "protocol": "tcp",
  "listen_addr": "127.0.0.1:52534",
  "created_at": "2026-12-25T12:02:00Z"
}
```

### 7.2 List Port Forwards: `GET /api/v1/envs/{id}/ports`

Response: `200 OK` — `{"port_forwards": [/* PortForwardInfo[] */]}`.

### 7.3 Remove Port Forward: `DELETE /api/v1/envs/{id}/ports/{port_id}`

`{port_id}` accepts either `pf-...` or a container port string (e.g. `8000`). Response: `200 OK` — `{"env_id": "...", "port_id": "...", "removed": true}`.

---

## 8. Dynamic Directory Mounts (Zero-Downtime)

### 8.1 Mount Directory: `POST /api/v1/envs/{id}/mounts`

```json
{
  "host_path": "D:\\Data",
  "container_path": "C:\\data",
  "read_only": true
}
```

Response: `200 OK` (`MountDirResult`) containing the updated `mounts` array.

### 8.2 Unmount Directory: `DELETE /api/v1/envs/{id}/mounts`

Accepts query `?path=C:\data` or JSON body `{"container_path": "C:\\data"}`. Response: `200 OK` (`MountDirResult`).

---

## 9. File I/O & One-Time Bidirectional Copy

### 9.1 Read File (JSON): `POST /api/v1/envs/{id}/files/read`

```json
{
  "path": "C:\\work\\result.txt",
  "encoding": "auto",
  "offset": 0,
  "max_bytes": 4194304
}
```

- `encoding`: `auto` (default; auto-detects UTF-8 vs Base64 binary) | `utf8` | `base64`.
- Response: `200 OK` (`ReadFileResult`).

### 9.2 Write File (JSON): `POST /api/v1/envs/{id}/files/write`

```json
{
  "path": "C:\\work\\app.py",
  "content": "print('hi')\n",
  "content_base64": "",
  "append": false
}
```

- `content_base64` takes precedence over `content` when non-empty.
- Response: `200 OK` (`WriteFileResult`).

### 9.3 Download Raw Bytes: `GET /api/v1/envs/{id}/files?path=C:\...&offset=0&max_bytes=0`

- Response: `200 OK`, `Content-Type: application/octet-stream`.
- Headers: `X-LockAway-Path`, `X-LockAway-Total-Size`, optional `X-LockAway-Truncated: true`.

### 9.4 Upload Raw Bytes: `PUT /api/v1/envs/{id}/files?path=C:\...&append=false`

- Raw binary body (up to `64 MiB`). Response: `200 OK` (`WriteFileResult`).

### 9.5 One-Time Copy Host → Container: `POST /api/v1/envs/{id}/copy`

```json
{
  "host_path": "D:\\MyProject",
  "container_path": "C:\\work\\MyProject"
}
```

Response: `200 OK` (`CopyToEnvResult` with `is_dir`, `files_copied`, `bytes_copied`).

### 9.6 One-Time Copy Container → Host: `POST /api/v1/envs/{id}/copy-out`

```json
{
  "container_path": "C:\\work\\dist",
  "host_path": "D:\\Artifacts\\dist"
}
```

Response: `200 OK` (`CopyFromEnvResult` with `is_dir`, `files_copied`, `bytes_copied`).

---

## 10. Images & Dev Tool Recipes

### 10.1 List Local Images: `GET /api/v1/images`

Response: `200 OK` — `{"images": [/* ImageInfo[] */]}`.

### 10.2 Pull Image: `POST /api/v1/images/pull`

```json
{"reference": "mcr.microsoft.com/windows/servercore:ltsc2022", "force": false}
```

`reference` is optional (auto-selects compatible base image). Response: `200 OK` (`ImageInfo`).

### 10.3 List Tool Recipes: `GET /api/v1/tools`

Response: `200 OK` — `{"tools": [/* ToolRecipeInfo[] */]}` (`python`, `node`, `dotnet`, `git`, `go`, `pwsh`, `java`, `msvc`, `rust`).

### 10.4 Bake Dev Tools Image: `POST /api/v1/images/bake`

```json
{
  "base_image": "",
  "target_image": "lockaway/servercore-dev:latest",
  "tools": ["python", "node", "dotnet", "git", "go", "pwsh", "java"],
  "setup_script": "",
  "enable_network": false,
  "layer_format": "auto",
  "force": false
}
```

Response: `201 Created` (`BakeImageResult` with `image`, `tool_versions`, `duration_ms`).
