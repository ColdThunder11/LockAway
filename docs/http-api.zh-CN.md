<h1 align="center">LockAway HTTP API 规范</h1>

<p align="center">
  <a href="http-api.md">English</a> | 简体中文
</p>

本文档定义 `lockaway serve`（及常驻 Windows 服务模式）暴露的全部 HTTP REST API、SSE 流式与 WebSocket 接口（支持监听本地 TCP `http://127.0.0.1:8080` 及受 Windows 内核 DACL 保护的命名管道 `\\.\pipe\lockaway`）。

---

## 1. 通用约定

### 1.1 鉴权

- 若服务端启动时指定了 `--token <secret>` 或环境变量 `LOCKAWAY_TOKEN`，除 `GET /health` 外，所有 `/api/*` 与 `/mcp` 请求均须携带请求头：
  ```http
  Authorization: Bearer <secret>
  ```
- 鉴权失败返回 `401 Unauthorized`：
  ```json
  {"error": "unauthorized"}
  ```

### 1.2 路径参数约定

- `{id}`：支持传入环境 ID（如 `la-46b320cb98c34964`）或创建时指定的自定义 `name`（大小写不敏感）。
- `{proc_id}`：支持传入进程 ID（如 `proc-a1b2c3d4e5f6`）或启动时指定的进程 `name`。
- `{port_id}`：支持传入端口转发 ID（如 `pf-a1b2c3d4e5f6`）或容器端口号字符串（如 `8000`）。

### 1.3 隔离级别说明

- 服务端启动时通过 `--isolation` 锁定容器隔离模式（`process` 或 `hyperv`），`POST /api/v1/envs`、`POST /api/v1/run`、`POST /api/v1/images/bake` 请求体中的 `isolation` 字段会被服务端忽略。

### 1.4 统一错误格式与状态码

错误响应统一返回 `application/json`：

```json
{"error": "<可读错误信息>"}
```

| HTTP 状态码 | 触发场景 |
| :--- | :--- |
| `400 Bad Request` | JSON 解析失败、必填字段为空、非法路径/端口/模式、未启用网络时请求端口映射等 |
| `401 Unauthorized` | Bearer Token 缺失或不匹配 |
| `403 Forbidden` | 向 `read_only: true` 的挂载目录写入/拷入，或宿主机路径不在服务端 `--allowed-host-roots` 白名单内（或启用了 `--disable-host-mounts`） |
| `404 Not Found` | 环境、进程、端口转发、挂载项、容器内文件/路径或宿主机源路径不存在 |
| `409 Conflict` | 环境已销毁、环境处于 `paused` 暂停态、自定义环境名重复、容器目标路径已存在挂载 |
| `413 Request Entity Too Large` | `PUT /files` 原始上传体超过 `64 MiB` |
| `429 Too Many Requests` | 活跃环境数量达到 `--max-envs` 上限 |
| `500 Internal Server Error` | 底层 Windows HCS / HCN / 存储等系统调用失败 |

---

## 2. 路由总览

| 分类 | 方法与路径 | 说明 |
| :--- | :--- | :--- |
| 健康检查 | `GET /health` | 查看服务状态、默认配置与预热池状态 |
| 环境管理 | `POST /api/v1/envs` | 创建环境 |
| 环境管理 | `GET /api/v1/envs` | 列出活跃环境 |
| 环境管理 | `GET /api/v1/envs/{id}` | 查询环境详情 |
| 环境管理 | `GET /api/v1/envs/{id}/stats` | 查询容器实时资源统计（CPU / 内存 / 磁盘 I/O / 网络流量） |
| 环境管理 | `POST /api/v1/envs/{id}/pause` | 暂停容器执行（HCS v2 Pause，Hyper-V 隔离支持） |
| 环境管理 | `POST /api/v1/envs/{id}/resume` | 恢复已暂停的容器 |
| 环境管理 | `PATCH /api/v1/envs/{id}/network` | 运行时热更新网络策略（DNS 规则 / 内核 ACL / 出站带宽限速） |
| 环境管理 | `DELETE /api/v1/envs/{id}` | 销毁环境 |
| 命令执行 | `POST /api/v1/envs/{id}/exec` | 同步执行命令 |
| 命令执行 | `POST /api/v1/envs/{id}/exec/stream` | **SSE 实时流式**执行命令 |
| 命令执行 | `GET /api/v1/envs/{id}/exec/ws` | **WebSocket 双向交互**执行（支持管道与 ConPTY TTY、`resize`、`eof`） |
| 命令执行 | `POST /api/v1/run` | 一次性即用即毁执行 |
| 异步/后台进程 | `POST /api/v1/envs/{id}/processes` | 启动异步命令或后台常驻进程（支持 `interactive`/`tty`） |
| 异步/后台进程 | `GET /api/v1/envs/{id}/processes` | 列出环境内全部进程 |
| 异步/后台进程 | `GET /api/v1/envs/{id}/processes/{proc_id}` | 查询进程状态与增量日志（支持长轮询） |
| 异步/后台进程 | `GET /api/v1/envs/{id}/processes/{proc_id}/stream` | **SSE 实时流式**订阅进程日志 |
| 异步/后台进程 | `GET /api/v1/envs/{id}/processes/{proc_id}/ws` | **WebSocket 双向附加**后台进程（回放日志 + 实时交互输入，断开不杀进程） |
| 异步/后台进程 | `POST /api/v1/envs/{id}/processes/{proc_id}/stdin` | REST 方式向运行中后台进程写入 stdin / 发送 EOF |
| 异步/后台进程 | `DELETE /api/v1/envs/{id}/processes/{proc_id}` | 强制终止进程及其子进程树 |
| 端口映射 | `POST /api/v1/envs/{id}/ports` | 创建宿主机→容器 TCP 端口映射 |
| 端口映射 | `GET /api/v1/envs/{id}/ports` | 列出活跃端口映射 |
| 端口映射 | `DELETE /api/v1/envs/{id}/ports/{port_id}` | 关闭端口映射 |
| 目录挂载 | `POST /api/v1/envs/{id}/mounts` | 运行时零停机挂载宿主机目录 |
| 目录挂载 | `DELETE /api/v1/envs/{id}/mounts` | 运行时零停机卸载宿主机目录 |
| 文件与目录传输 | `POST /api/v1/envs/{id}/files/read` | JSON 方式读取容器内文件（文本/Base64） |
| 文件与目录传输 | `POST /api/v1/envs/{id}/files/write` | JSON 方式写入容器内文件（文本/Base64） |
| 文件与目录传输 | `GET /api/v1/envs/{id}/files` | 原始字节流下载容器内文件 |
| 文件与目录传输 | `PUT /api/v1/envs/{id}/files` | 原始字节流上传容器内文件 |
| 文件与目录传输 | `POST /api/v1/envs/{id}/copy` | 宿主机→容器单次复制文件或文件夹（无同步） |
| 文件与目录传输 | `POST /api/v1/envs/{id}/copy-out` | 容器→宿主机单次复制文件或文件夹（无同步） |
| 镜像与工具 | `GET /api/v1/images` | 列出本地已解包镜像 |
| 镜像与工具 | `POST /api/v1/images/pull` | 拉取并解包 Windows OCI 镜像 |
| 镜像与工具 | `POST /api/v1/images/bake` | 烘焙单层开发工具镜像 |
| 镜像与工具 | `GET /api/v1/tools` | 列出内置可烘焙开发工具配方 |
| MCP 端点 | `POST /mcp`（及 Streamable HTTP） | 挂载 MCP Streamable HTTP 服务端（`--mcp=true` 时启用） |

---

## 3. 健康检查

### `GET /health`

无需鉴权。返回 `200 OK`：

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

## 4. 环境生命周期

### 4.1 创建环境：`POST /api/v1/envs`

请求体可为空（全部使用服务端默认配置），常用字段如下：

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

- `lifecycle`：`persistent`（默认）或 `ephemeral`。
- `ttl_seconds`：`0` 使用服务端默认值，`< 0` 永不空闲过期。
- `network_policy.mode`：`allow_all`（默认）| `denylist` | `allowlist` | `none`；未传 `network_policy` 时继承服务端默认网络策略（默认 `allow_all`），若服务端配置为 `--net-mode none` 且请求显式传 `enable_network: true` 则等价于 `allow_all`。

响应：`201 Created`，返回 `EnvInfo`：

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

### 4.2 列出环境：`GET /api/v1/envs`

响应：`200 OK`

```json
{"environments": [/* EnvInfo[] */]}
```

### 4.3 查询单个环境：`GET /api/v1/envs/{id}`

响应：`200 OK`，返回 `EnvInfo`。

### 4.4 销毁环境：`DELETE /api/v1/envs/{id}`

响应：`200 OK`

```json
{"env_id": "la-46b320cb98c34964", "destroyed": true}
```

### 4.5 实时资源统计：`GET /api/v1/envs/{id}/stats`

查询 HCS v2 `Statistics`（及 Hyper-V UVM `Memory`）与 HNS 端点网络流量计数。响应 `200 OK`（`EnvStats`）：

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

### 4.6 暂停与恢复：`POST /api/v1/envs/{id}/pause` / `POST /api/v1/envs/{id}/resume`

- `POST /api/v1/envs/{id}/pause`：通过 HCS v2 `HcsPauseComputeSystem` 挂起容器 CPU 调度（Hyper-V 隔离原生支持；Windows Process 隔离视宿主机内核版本而定，不支持时返回 `400`）。成功返回 `200 OK` 与更新后 `status: "paused"` 的 `EnvInfo`。暂停态下调用 `exec` / `processes` / `network` 会返回 `409 Conflict`。
- `POST /api/v1/envs/{id}/resume`：通过 HCS v2 `HcsResumeComputeSystem` 恢复执行，返回 `status: "running"` 的 `EnvInfo`。

### 4.7 运行时网络策略热更新：`PATCH /api/v1/envs/{id}/network`

在不重启容器的情况下热更新已联网环境的网络访问策略（要求原环境创建时已启用网络且目标 `mode != "none"`）。请求体为完整的 `NetworkPolicy` JSON：

```json
{
  "mode": "allowlist",
  "allow_domains": ["github.com", "*.pypi.org", "registry.npmjs.org"],
  "allow_ports": [80, 443],
  "block_private_net": true,
  "max_outbound_bandwidth_bytes": 10485760
}
```

响应：`200 OK`，返回更新后包含最新 `network_policy` 与 `network_bandwidth_max` 的 `EnvInfo`。

---

## 5. 命令执行（同步 / SSE 流式 / 一次性）

### 5.1 同步执行：`POST /api/v1/envs/{id}/exec`

请求体（`ExecRequest`）：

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

- `shell`：`powershell`（5.1）| `pwsh`（PowerShell 7）| `cmd` | `gitbash`（别名 `bash`）| `raw`；省略时使用服务端 `--default-shell`（默认 `powershell`）。
- `reuse_shell`：可选布尔值（也可通过服务端 `--reuse-shell` 或 YAML `reuse_shell: true` 全局默认开启）。启用后，对不带 `stdin`/`env`/`user` 覆盖的同步 `powershell`/`pwsh`/`gitbash` 命令复用容器内常驻解释器会话，免去每次命令的 Shell 冷启动开销。

响应：`200 OK`（`ExecResult`）：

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

### 5.2 SSE 实时流式执行：`POST /api/v1/envs/{id}/exec/stream`

- 请求体与 `POST /api/v1/envs/{id}/exec` 完全相同（`ExecRequest`）。
- 响应：`200 OK`，`Content-Type: text/event-stream`，每个事件以标准 SSE 帧推送：
  ```text
  event: stdout
  data: {"type":"stdout","data":"step 1\r\n","offset":8}

  event: stderr
  data: {"type":"stderr","data":"warn...\r\n","offset":9}

  event: result
  data: {"type":"result","result":{"env_id":"la-...","stdout":"step 1\r\n","stderr":"warn...\r\n","exit_code":0,"timed_out":false,"duration_ms":1230,"destroyed":false}}
  ```
- 若流开始后发生错误，额外推送 `event: error`（`{"type":"error","error":"..."}`）。

### 5.3 一次性即用即毁执行：`POST /api/v1/run`

请求体（`RunEphemeralRequest`）：合并了创建参数与执行参数（`command` 必填，支持 `image`、`shell`、`workdir`、`env`、`stdin`、`timeout_seconds`、`memory_mb`、`cpu_count`、`mounts`、`user`、`enable_network`、`network_policy`、`enable_gpu`、`gpu_device_ids`）。

响应：`200 OK`，返回 `ExecResult`（其中 `destroyed: true`）。

---

## 6. 异步命令与后台常驻进程

### 6.1 启动异步/后台进程：`POST /api/v1/envs/{id}/processes`

请求体（`StartProcessRequest`）：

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

- `timeout_seconds`: `0` 表示不超时（常驻后台模式）；`> 0` 表示到达秒数后自动强杀并标记 `timed_out`。

响应：`201 Created`（`ProcessInfo`）：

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

- `status` 枚举：`running` | `exited` | `killed` | `timed_out`。

### 6.2 列出进程：`GET /api/v1/envs/{id}/processes`

响应：`200 OK`

```json
{"processes": [/* ProcessInfo[] */]}
```

### 6.3 查询状态与增量日志：`GET /api/v1/envs/{id}/processes/{proc_id}`

查询参数：
- `stdout_offset`（int64，默认 `0`）：从该字节偏移起读取新增 `stdout`（传上次返回的 `next_stdout_offset` 实现增量拉取）。
- `stderr_offset`（int64，默认 `0`）：同上，对应 `stderr`。
- `wait_seconds`（int，默认 `0`，上限 `60`）：长轮询等待进程退出的最长时间。

响应：`200 OK`（`ProcessLogsResult`）：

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

### 6.4 SSE 实时订阅进程日志：`GET /api/v1/envs/{id}/processes/{proc_id}/stream`

查询参数：
- `stdout_offset`（int64，默认 `0`）
- `stderr_offset`（int64，默认 `0`）

响应：`200 OK`，`Content-Type: text/event-stream`。实时推送 `event: stdout`、`event: stderr`，进程退出后排空剩余日志并推送：

```text
event: exit
data: {"type":"exit","process":{"id":"proc-...","status":"exited","exit_code":0,...}}
```

### 6.5 终止进程树：`DELETE /api/v1/envs/{id}/processes/{proc_id}`

强杀目标进程及其全部子进程，返回 `200 OK` 及最新 `ProcessInfo`（`status: "killed"`）。

### 6.6 REST 写入后台进程 stdin：`POST /api/v1/envs/{id}/processes/{proc_id}/stdin`

```json
{"data": "yes\n", "data_base64": "", "close_stdin": false}
```

响应：`200 OK`（`{"env_id":"...","proc_id":"...","bytes_written":4,"stdin_closed":false}`）。

### 6.7 WebSocket 双向交互协议（`/exec/ws` 与 `/processes/{proc_id}/ws`）

- 鉴权：支持 `Authorization: Bearer <token>` 请求头，浏览器 `new WebSocket(...)` 也可使用查询参数 `?token=<secret>`。
- **交互式启动 Exec**：`GET /api/v1/envs/{id}/exec/ws`
  - **方式 A（查询参数立即启动）**：`?command=...&shell=powershell|pwsh|cmd|raw&workdir=C:\&tty=true&cols=120&rows=30&timeout_seconds=0&destroy_after=false`（仅传 `tty=true` 或 `auto_start=true` 且省略 `command` 时自动启动交互式 Shell）。
  - **方式 B（首帧 JSON 启动）**：不传上述启动参数直接建连后，发送首帧 `{"type":"start","command":"...","shell":"powershell","env":{...},"tty":true,"cols":120,"rows":30}`。
  - 客户端断开 WebSocket 时自动终止该临时交互进程。
- **附加交互后台进程**：`GET /api/v1/envs/{id}/processes/{proc_id}/ws?stdout_offset=0&stderr_offset=0`
  - 建连后先推送 `started`，从偏移量回放缓冲并转入实时推送；**断开 WebSocket 仅分离，不会杀死后台进程**，可随时重连。
- **客户端 → 服务端帧**：
  - JSON 文本帧：`{"type":"stdin","data":"hello\n"}`、`{"type":"stdin_base64","data":"..."}`、`{"type":"eof"}`、`{"type":"resize","cols":140,"rows":40}`、`{"type":"kill"}`、`{"type":"ping"}`。
  - **原始 Binary 帧**：直接作为原始字节写入目标进程 `stdin`。
- **服务端 → 客户端帧（JSON 文本帧）**：
  - `{"type":"started","process":{...}}`、`{"type":"stdout","data":"...","offset":42}`、`{"type":"stderr","data":"...","offset":12}`、`{"type":"result","result":{...}}`（`/exec/ws` 结束）、`{"type":"exit","process":{...}}`（`/processes/{proc_id}/ws` 结束）、`{"type":"pong"}`、`{"type":"error","error":"..."}`。

---

## 7. 端口映射

### 7.1 创建端口映射：`POST /api/v1/envs/{id}/ports`

要求容器已启用网络（`network_policy.mode != "none"`；支持在 `allowlist` 零外网模式下使用）。

请求体（`PortForwardRequest`）：

```json
{
  "container_port": 8000,
  "host_port": 0,
  "host_ip": "127.0.0.1",
  "protocol": "tcp"
}
```

- `host_port`: `0` 表示自动分配宿主机空闲端口。
- `host_ip`: 默认 `127.0.0.1`（仅本机可访问），可显式指定 `0.0.0.0`。

响应：`201 Created`（`PortForwardInfo`）：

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

### 7.2 列出端口映射：`GET /api/v1/envs/{id}/ports`

响应：`200 OK`

```json
{"port_forwards": [/* PortForwardInfo[] */]}
```

### 7.3 关闭端口映射：`DELETE /api/v1/envs/{id}/ports/{port_id}`

`{port_id}` 可传转发 ID（`pf-...`）或容器端口号（如 `8000`）。响应：`200 OK`：

```json
{"env_id": "la-46b320cb98c34964", "port_id": "pf-1a2b3c4d5e6f", "removed": true}
```

---

## 8. 目录挂载（运行时零停机）

### 8.1 动态挂载目录：`POST /api/v1/envs/{id}/mounts`

```json
{
  "host_path": "D:\\Data",
  "container_path": "C:\\data",
  "read_only": true
}
```

响应：`200 OK`（`MountDirResult`）：

```json
{
  "env_id": "la-46b320cb98c34964",
  "env_name": "dev-sandbox",
  "mounts": [
    {"host_path": "D:\\Data", "container_path": "C:\\data", "read_only": true}
  ]
}
```

### 8.2 动态卸载目录：`DELETE /api/v1/envs/{id}/mounts`

支持查询参数 `?path=C:\data` 或 JSON 请求体 `{"container_path": "C:\\data"}`。响应：`200 OK`，返回更新后的 `MountDirResult`。

---

## 9. 文件读写与单次文件/目录双向复制

### 9.1 JSON 读取文件：`POST /api/v1/envs/{id}/files/read`

```json
{
  "path": "C:\\work\\result.txt",
  "encoding": "auto",
  "offset": 0,
  "max_bytes": 4194304
}
```

- `encoding`：`auto`（默认，自动区分 UTF-8 文本与二进制 Base64）| `utf8` | `base64`。
- 响应：`200 OK`（`ReadFileResult`：含 `size_bytes`、`encoding`、`content` / `content_base64`、`is_binary`、`truncated`）。

### 9.2 JSON 写入文件：`POST /api/v1/envs/{id}/files/write`

```json
{
  "path": "C:\\work\\app.py",
  "content": "print('hi')\n",
  "content_base64": "",
  "append": false
}
```

- `content_base64` 非空时优先于 `content`（适合二进制文件）。
- 响应：`200 OK`（`WriteFileResult`：`{"env_id":"...","path":"C:\\work\\app.py","bytes_written":12}`）。

### 9.3 原始字节流下载：`GET /api/v1/envs/{id}/files?path=C:\...&offset=0&max_bytes=0`

- 响应：`200 OK`，`Content-Type: application/octet-stream`，响应体为原始字节。
- 附加响应头：`X-LockAway-Path`、`X-LockAway-Total-Size`、可选 `X-LockAway-Truncated: true`。

### 9.4 原始字节流上传：`PUT /api/v1/envs/{id}/files?path=C:\...&append=false`

- 请求体为原始二进制字节流（上限 `64 MiB`）。
- 响应：`200 OK`，返回 `WriteFileResult`。

### 9.5 宿主机→容器单次复制（文件或文件夹）：`POST /api/v1/envs/{id}/copy`

```json
{
  "host_path": "D:\\MyProject",
  "container_path": "C:\\work\\MyProject"
}
```

响应：`200 OK`（`CopyToEnvResult`）：

```json
{
  "env_id": "la-46b320cb98c34964",
  "env_name": "dev-sandbox",
  "host_path": "D:\\MyProject",
  "container_path": "C:\\work\\MyProject",
  "is_dir": true,
  "files_copied": 42,
  "bytes_copied": 1048576
}
```

### 9.6 容器→宿主机单次拷出（文件或文件夹）：`POST /api/v1/envs/{id}/copy-out`

```json
{
  "container_path": "C:\\work\\dist",
  "host_path": "D:\\Artifacts\\dist"
}
```

响应：`200 OK`（`CopyFromEnvResult`）：

```json
{
  "env_id": "la-46b320cb98c34964",
  "env_name": "dev-sandbox",
  "container_path": "C:\\work\\dist",
  "host_path": "D:\\Artifacts\\dist",
  "is_dir": true,
  "files_copied": 12,
  "bytes_copied": 524288
}
```

---

## 10. 镜像与开发工具管理

### 10.1 列出本地镜像：`GET /api/v1/images`

响应：`200 OK`，`{"images": [/* ImageInfo[] */]}`。

### 10.2 拉取镜像：`POST /api/v1/images/pull`

```json
{"reference": "mcr.microsoft.com/windows/servercore:ltsc2022", "force": false}
```

`reference` 可省略（使用服务端默认基础镜像）。响应：`200 OK`，返回 `ImageInfo`。

### 10.3 列出内置工具配方：`GET /api/v1/tools`

响应：`200 OK`，`{"tools": [/* ToolRecipeInfo[] */]}`（包含 `python`、`node`、`dotnet`、`git`、`go`、`pwsh`、`java`、`msvc`、`rust`）。

### 10.4 烘焙开发工具镜像：`POST /api/v1/images/bake`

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

响应：`201 Created`（`BakeImageResult`：含 `image`、`tool_versions`、`duration_ms`）。
