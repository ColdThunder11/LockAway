<h1 align="center">LockAway MCP 工具参考</h1>

<p align="center">
  <a href="mcp-tools.md">English</a> | 简体中文
</p>

LockAway 内置官方 MCP（Model Context Protocol）服务端（实现名：`lockaway`，版本：`0.1.0`），共提供 **27 个工具**，供 AI Agent 直接操作隔离的 Windows 容器沙箱。

---

## 1. 接入方式

### 1.1 Stdio 模式（本地 Agent 客户端直接拉起，支持免管理员代理）

`lockaway mcp` 固定将自身日志写往 `stderr`，`stdout` 严格保留给 MCP JSON-RPC 协议帧。

- **推荐方式（免管理员常驻服务模式）**：管理员执行一次 `lockaway service install` 安装并启动后台 Windows 服务后，任何普通非管理员权限启动的 IDE / Agent（Claude Desktop、Cursor、VS Code 等）直接运行 `lockaway mcp` 即可**自动发现并优先通过受 Windows 内核 DACL 保护的命名管道 `\\.\pipe\lockaway`（或回退 HTTP）桥接**到后台服务的 `/mcp` 端点（也可通过 `--remote \\.\pipe\lockaway` / `--remote http://127.0.0.1:8080` 或环境变量 `LOCKAWAY_REMOTE` 显式指定）：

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

- **独立直连模式（需管理员权限启动客户端）**：未安装后台服务或传入 `--local` 时，`lockaway mcp` 在当前进程内直接驱动 HCS：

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

### 1.2 Streamable HTTP 模式（挂载于 HTTP 服务）

启动 `lockaway serve --addr 127.0.0.1:8080 --mcp=true` 后，MCP 端点暴露在：

- URL：`http://127.0.0.1:8080/mcp`（Stateless Streamable HTTP）
- 若配置了 `--token`，请求需携带 `Authorization: Bearer <token>`。

### 1.3 全局调用约定

- **隔离级别、默认镜像与默认 Shell 由服务端启动参数统一控制**：调用方无需在每次工具调用时传入 `isolation`、`image` 或 `shell`（启动时可通过 `--default-shell gitbash` 将默认 Shell 设为 Git Bash）。
- **环境标识兼容 ID 与自定义名称**：所有接收 `env_id` 的工具均同时接受系统生成的 `la-...` ID 和 `env_create` 时指定的 `name`。
- **单次 vs 多步任务**：一次性命令优先用 `env_run`（自动即用即毁）；多步有状态开发/测试使用 `env_create` → `env_exec` / `env_exec_async` → `env_destroy`。

---

## 2. 工具速查表（共 27 个）

| 分类 | 工具名 | 核心用途 |
| :--- | :--- | :--- |
| 环境生命周期 | `env_create` | 创建并启动隔离容器环境（支持持久化/网络策略/挂载/GPU） |
| 环境生命周期 | `env_list` | 列出当前活跃环境 |
| 环境生命周期 | `env_get` | 查询指定环境详情（含 `container_ip`、`port_forwards`、`mounts`） |
| 环境生命周期 | `env_stats` | 查询容器实时 CPU / 内存 / 磁盘 I/O / 网络流量统计 |
| 环境生命周期 | `env_pause` | 暂停容器 CPU 调度（HCS v2 Pause） |
| 环境生命周期 | `env_resume` | 恢复已暂停的容器 |
| 环境生命周期 | `env_update_network` | 运行时热更新网络访问策略（DNS 规则 / 内核 ACL / 带宽限速） |
| 环境生命周期 | `env_destroy` | 销毁环境并清理差分盘 |
| 同步命令执行 | `env_exec` | 在已有环境内同步执行 Shell 命令（可设 `destroy_after`） |
| 同步命令执行 | `env_run` | 创建临时容器执行单次命令并立即销毁 |
| 异步与后台进程 | `env_exec_async` | 非阻塞启动异步任务或后台常驻服务（支持 `interactive`/`tty`） |
| 异步与后台进程 | `env_process_stdin` | 向运行中后台进程写入交互式 stdin 输入或发送 EOF |
| 异步与后台进程 | `env_process_status` | 查询异步/后台进程状态与增量日志（支持 `wait_seconds` 长轮询） |
| 异步与后台进程 | `env_process_list` | 列出环境内全部运行中与已结束的异步/后台进程 |
| 异步与后台进程 | `env_process_kill` | 强制终止异步/后台进程及其整棵子进程树 |
| 端口映射 | `env_port_forward` | 将容器内 TCP 端口映射到宿主机（默认 `127.0.0.1:<随机空闲端口>`） |
| 端口映射 | `env_port_list` | 列出环境内活跃的端口映射 |
| 端口映射 | `env_port_unforward` | 关闭指定的端口映射 |
| 目录挂载 | `env_mount` | 运行中零停机动态挂载宿主机目录（支持 `read_only`） |
| 目录挂载 | `env_unmount` | 运行中零停机动态卸载宿主机目录 |
| 文件与目录传输 | `env_read_file` | 读取容器内文本或 Base64 二进制文件 |
| 文件与目录传输 | `env_write_file` | 写入文本或 Base64 二进制文件到容器内（自动创建父目录） |
| 文件与目录传输 | `env_copy_in` | 宿主机→容器单次复制单个文件或整个目录（无双向同步） |
| 文件与目录传输 | `env_copy_out` | 容器→宿主机单次复制单个文件或整个目录（无双向同步） |
| 镜像与工具 | `image_list` | 列出本地已解包 Windows 镜像 |
| 镜像与工具 | `image_pull` | 拉取并解包 Windows OCI 基础镜像 |
| 镜像与工具 | `tool_list` | 列出内置可烘焙开发工具配方 |
| 镜像与工具 | `image_bake` | 烘焙单层开发工具镜像（可附加自定义 PowerShell 脚本） |

---

## 3. 各工具详细参数与返回说明

### 3.1 环境生命周期

#### `env_create`
创建并启动新容器环境。

| 参数 | 类型 | 必填 | 说明 |
| :--- | :--- | :--- | :--- |
| `name` | string | 否 | 唯一自定义环境名（允许字母、数字、`-`、`_`、`.`），可直接作为 `env_id` 使用 |
| `image` | string | 否 | 覆盖默认镜像（省略则用服务端配置） |
| `lifecycle` | string | 否 | `persistent`（默认）或 `ephemeral`（首次 `exec` 后销毁） |
| `ttl_seconds` | int | 否 | 持久化环境空闲超时秒数（`0` 用服务端默认，`-1` 不自动过期） |
| `memory_mb` | int64 | 否 | 内存上限（MiB） |
| `cpu_count` | uint32 | 否 | 虚拟 CPU 核数（Process 隔离下与 `cpu_maximum`/`cpu_weight` 互斥） |
| `cpu_maximum` | int32 | 否 | CPU 最大占比上限（`1..10000`，`10000` = 100%，如 `5000` = 50%） |
| `cpu_weight` | int32 | 否 | CPU 相对调度权重（`1..10000`） |
| `scratch_size_gb` | uint64 | 否 | 可写容器差分盘上限（GiB） |
| `storage_iops_max` | int32 | 否 | 磁盘 IOPS 上限（HCS v2 StorageQoS） |
| `storage_bandwidth_max` | int32 | 否 | 磁盘吞吐量上限（bytes/sec，HCS v2 StorageQoS） |
| `network_bandwidth_max` | uint64 | 否 | 出站网络带宽上限（bytes/sec，HCN QOS） |
| `workdir` | string | 否 | 默认工作目录（默认 `C:\`） |
| `env` | map[string]string | 否 | 默认环境变量 |
| `mounts` | MountSpec[] | 否 | 初始目录挂载列表（`host_path`、`container_path`、`read_only`） |
| `enable_network` | bool | 否 | 快捷开启 NAT 网络（等价于 `network_policy.mode="allow_all"`） |
| `network_policy` | NetworkPolicy | 否 | 细粒度网络控制：`mode`（`allow_all` 默认 / `denylist` / `allowlist` / `none`）、`allow_domains`、`deny_domains`、`allow_cidrs`、`deny_cidrs`、`allow_ports`、`deny_ports`、`block_private_net`、`upstream_dns` |
| `enable_gpu` | bool | 否 | 映射宿主机 WDDM GPU（Process 隔离） |

- **返回**：`EnvInfo`（含 `id`、`name`、`isolation`、`status`、`container_ip`、`mounts`、`network_policy`、`expires_at` 等）。

#### `env_list`
- **参数**：无。
- **返回**：`{"environments": [EnvInfo...]}`。

#### `env_get`
- **参数**：`env_id`（string，**必填**）。
- **返回**：`EnvInfo`。

#### `env_stats`
- **参数**：`env_id`（string，**必填**）。
- **返回**：`EnvStats`（包含 `cpu`、`memory`、`storage`、`network`、`uptime_ms`、`hcs_state`）。

#### `env_pause` / `env_resume`
- **参数**：`env_id`（string，**必填**）。
- **返回**：状态更新为 `paused` / `running` 的 `EnvInfo`。

#### `env_update_network`
- **参数**：`env_id`（string，**必填**）、`network_policy`（`NetworkPolicy`，**必填**，`mode` 须为 `allow_all` / `denylist` / `allowlist`）。
- **返回**：包含更新后 `network_policy` 的 `EnvInfo`。

#### `env_destroy`
- **参数**：`env_id`（string，**必填**）。
- **返回**：`{"env_id": "...", "destroyed": true}`。

---

### 3.2 同步命令执行

#### `env_exec`
在已有环境内执行命令并等待结束。

| 参数 | 类型 | 必填 | 说明 |
| :--- | :--- | :--- | :--- |
| `env_id` | string | **是** | 目标环境 ID 或自定义名称 |
| `command` | string | **是** | Shell 命令或多行脚本 |
| `shell` | string | 否 | `powershell`（5.1）、`pwsh`（PowerShell 7）、`cmd`、`gitbash`（别名 `bash`）、`raw`；省略则用服务端默认 |
| `workdir` | string | 否 | 覆盖本次命令工作目录 |
| `env` | map[string]string | 否 | 本次命令附加环境变量 |
| `stdin` | string | 否 | 标准输入内容 |
| `timeout_seconds` | int | 否 | 超时秒数（默认 `120`） |
| `destroy_after` | bool | 否 | 执行完毕后立即销毁该环境 |
| `reuse_shell` | bool | 否 | 复用容器内常驻 Shell 会话以消除每次命令启动延迟（`powershell`/`pwsh`/`gitbash` 有效，存在 `stdin`/`env`/`user` 时自动回退单次执行） |

- **返回**：`ExecResult`（`env_id`、`stdout`、`stderr`、`exit_code`、`timed_out`、`truncated`、`duration_ms`、`destroyed`）。

#### `env_run`
创建临时容器执行单次命令并立即销毁。

| 参数 | 类型 | 必填 | 说明 |
| :--- | :--- | :--- | :--- |
| `command` | string | **是** | Shell 命令或脚本 |
| `image` | string | 否 | 可选覆盖镜像 |
| `shell` | string | 否 | `powershell` / `pwsh` / `cmd` / `raw` |
| `workdir` | string | 否 | 工作目录 |
| `env` | map[string]string | 否 | 环境变量 |
| `stdin` | string | 否 | 标准输入 |
| `timeout_seconds` | int | 否 | 超时秒数（默认 `120`） |
| `memory_mb` | int64 | 否 | 内存上限（MiB） |
| `cpu_count` | uint32 | 否 | CPU 核数（Process 隔离下与 `cpu_maximum`/`cpu_weight` 互斥） |
| `cpu_maximum` | int32 | 否 | CPU 最大占比上限（`1..10000`） |
| `cpu_weight` | int32 | 否 | CPU 相对调度权重（`1..10000`） |
| `scratch_size_gb` | uint64 | 否 | 可写差分盘大小（GiB） |
| `storage_iops_max` | int32 | 否 | 磁盘 IOPS 上限 |
| `storage_bandwidth_max` | int32 | 否 | 磁盘吞吐量上限（bytes/sec） |
| `network_bandwidth_max` | uint64 | 否 | 出站网络带宽上限（bytes/sec） |
| `mounts` | MountSpec[] | 否 | 目录挂载 |
| `enable_network` | bool | 否 | 是否开启 NAT 网络 |
| `network_policy` | NetworkPolicy | 否 | 细粒度网络策略 |
| `enable_gpu` | bool | 否 | 是否映射 GPU |

- **返回**：`ExecResult`（`destroyed: true`）。

---

### 3.3 异步命令与后台常驻进程

#### `env_exec_async`
非阻塞启动异步任务或后台常驻服务。

| 参数 | 类型 | 必填 | 说明 |
| :--- | :--- | :--- | :--- |
| `env_id` | string | **是** | 目标环境 ID 或名称 |
| `command` | string | **是** | 异步命令或常驻服务启动命令 |
| `name` | string | 否 | 友好进程标签（如 `dev-server`），后续可直接作为 `proc_id` 使用 |
| `shell` | string | 否 | `powershell`（默认）/ `pwsh` / `cmd` / `raw` |
| `workdir` | string | 否 | 工作目录 |
| `env` | map[string]string | 否 | 环境变量 |
| `stdin` | string | 否 | 初始标准输入 |
| `timeout_seconds` | int | 否 | 超时秒数；`0` 表示无超时限制（后台常驻模式） |
| `interactive` | bool | 否 | 保持 `stdin` 打开供后续交互输入（可省略 `command` 直接启动交互 Shell） |
| `tty` | bool | 否 | 启用 Windows ConPTY 终端模拟（合并 stdout/stderr，支持 resize） |
| `cols` / `rows` | uint16 | 否 | `tty=true` 时的初始终端宽高（默认 `120x30`） |

- **返回**：`ProcessInfo`（`id`、`name`、`pid`、`status: "running"`、`started_at` 等）。

#### `env_process_stdin`
向运行中的后台进程持续写入交互式 `stdin`（文本或 Base64 字节）并可选关闭 `stdin`（发送 EOF）。
- **参数**：`env_id`（**必填**）、`proc_id`（**必填**）、`data`（string）、`data_base64`（string）、`close_stdin`（bool）。
- **返回**：`ProcessStdinResult`（`bytes_written`、`stdin_closed`）。

#### `env_process_status`
查询进程状态与增量 `stdout`/`stderr` 日志。

| 参数 | 类型 | 必填 | 说明 |
| :--- | :--- | :--- | :--- |
| `env_id` | string | **是** | 目标环境 ID 或名称 |
| `proc_id` | string | **是** | 进程 ID（`proc-...`）或自定义进程名 |
| `stdout_offset` | int64 | 否 | 增量读取起始偏移（传入上次的 `next_stdout_offset`） |
| `stderr_offset` | int64 | 否 | 增量读取起始偏移（传入上次的 `next_stderr_offset`） |
| `wait_seconds` | int | 否 | 长轮询等待进程退出的秒数（最大 `60`） |

- **返回**：`ProcessLogsResult`（含 `process`、`stdout`、`stderr`、`next_stdout_offset`、`next_stderr_offset`、`stdout_total_bytes`、`stderr_total_bytes`、`stdout_truncated`、`stderr_truncated`）。

#### `env_process_list`
- **参数**：`env_id`（string，**必填**）。
- **返回**：`{"processes": [ProcessInfo...]}`。

#### `env_process_kill`
终止指定后台进程及其子进程树。
- **参数**：`env_id`（string，**必填**）、`proc_id`（string，**必填**）。
- **返回**：`ProcessInfo`（`status: "killed"`）。

---

### 3.4 端口映射

#### `env_port_forward`
将容器内监听的 TCP 端口映射到宿主机。

| 参数 | 类型 | 必填 | 说明 |
| :--- | :--- | :--- | :--- |
| `env_id` | string | **是** | 目标环境 ID 或名称（需已启用网络） |
| `container_port` | uint16 | **是** | 容器内目标 TCP 端口（`1..65535`） |
| `host_port` | uint16 | 否 | 宿主机监听端口；`0` 自动分配空闲端口 |
| `host_ip` | string | 否 | 宿主机绑定 IPv4，默认 `127.0.0.1` |

- **返回**：`PortForwardInfo`（含 `id`、`listen_addr`、`host_port`、`container_ip`、`container_port`）。

#### `env_port_list`
- **参数**：`env_id`（string，**必填**）。
- **返回**：`{"port_forwards": [PortForwardInfo...]}`。

#### `env_port_unforward`
- **参数**：`env_id`（string，**必填**）、`port_id`（string，**必填**，支持 `pf-...` 或容器端口号字符串）。
- **返回**：`{"env_id": "...", "port_id": "...", "removed": true}`。

---

### 3.5 动态目录挂载

#### `env_mount`

| 参数 | 类型 | 必填 | 说明 |
| :--- | :--- | :--- | :--- |
| `env_id` | string | **是** | 目标环境 ID 或名称 |
| `host_path` | string | **是** | 宿主机目录路径 |
| `container_path` | string | **是** | 容器内目标目录路径（如 `C:\Code`） |
| `read_only` | bool | 否 | 是否只读挂载（默认 `false`，即可读写） |

- **返回**：`MountDirResult`（更新后的完整 `mounts` 列表）。

#### `env_unmount`
- **参数**：`env_id`（string，**必填**）、`container_path`（string，**必填**）。
- **返回**：`MountDirResult`。

---

### 3.6 文件读写与单次双向复制

#### `env_read_file`

| 参数 | 类型 | 必填 | 说明 |
| :--- | :--- | :--- | :--- |
| `env_id` | string | **是** | 目标环境 ID 或名称 |
| `path` | string | **是** | 容器内绝对文件路径（如 `C:\work\output.txt`） |
| `encoding` | string | 否 | `auto`（默认）、`utf8`、`base64` |
| `offset` | int64 | 否 | 起始读取字节偏移 |
| `max_bytes` | int64 | 否 | 最大读取字节数（默认 `4 MiB`，上限 `64 MiB`） |

- **返回**：`ReadFileResult`。

#### `env_write_file`

| 参数 | 类型 | 必填 | 说明 |
| :--- | :--- | :--- | :--- |
| `env_id` | string | **是** | 目标环境 ID 或名称 |
| `path` | string | **是** | 容器内目标文件路径（自动创建父目录） |
| `content` | string | 否 | UTF-8 文本内容（当 `content_base64` 为空时生效） |
| `content_base64` | string | 否 | Base64 编码二进制内容（优先级高于 `content`） |
| `append` | bool | 否 | 是否追加写入（默认覆盖） |

- **返回**：`WriteFileResult`。

#### `env_copy_in`（宿主机 → 容器，单次无同步）
- **参数**：`env_id`（**必填**）、`host_path`（**必填**，支持单个文件或文件夹）、`container_path`（**必填**）。
- **返回**：`CopyToEnvResult`（含 `is_dir`、`files_copied`、`bytes_copied`、`container_path`）。

#### `env_copy_out`（容器 → 宿主机，单次无同步）
- **参数**：`env_id`（**必填**）、`container_path`（**必填**，支持单个文件或文件夹）、`host_path`（**必填**）。
- **返回**：`CopyFromEnvResult`（含 `is_dir`、`files_copied`、`bytes_copied`、`host_path`）。

---

### 3.7 镜像与开发工具管理

#### `image_list`
- **参数**：无。
- **返回**：`{"images": [ImageInfo...]}`。

#### `image_pull`
- **参数**：`reference`（string，可选，默认使用适配本机的基础镜像）、`force`（bool，可选）。
- **返回**：`ImageInfo`。

#### `tool_list`
- **参数**：无。
- **返回**：`{"tools": [ToolRecipeInfo...]}`。

#### `image_bake`

| 参数 | 类型 | 必填 | 说明 |
| :--- | :--- | :--- | :--- |
| `target_image` | string | **是** | 烘焙后的本地镜像名（如 `lockaway/servercore-dev:latest`） |
| `base_image` | string | 否 | 基础镜像（默认自动选用适配基础镜像） |
| `tools` | string[] | 否 | 工具列表，如 `["python", "node", "go"]` 或指定版本 `["python@3.12.10", "java@25"]` |
| `setup_script` | string | 否 | 工具安装完成后附加执行的自定义 PowerShell 脚本 |
| `enable_network` | bool | 否 | 烘焙期间是否附加 NAT 网络 |
| `layer_format` | string | 否 | `auto`（默认，优先 `cimfs`）、`cimfs`、`wcifs` |
| `force` | bool | 否 | 镜像已存在时强制重建 |

- **返回**：`BakeImageResult`（`image`、`tool_versions`、`duration_ms`）。

---

## 4. 典型 Agent 编排示例

### 示例：隔离构建 + 启动服务 + 本地预览 + 导出产物

1. `env_create`：创建持久化沙箱，设置 `network_policy: {"mode": "allowlist", "allow_domains": ["registry.npmjs.org"], "allow_ports": [443], "block_private_net": true}`。
2. `env_copy_in`：将宿主机项目目录 `D:\Code\demo` 单次拷入 `C:\work\demo`（不双向同步，避免污染源码）。
3. `env_exec`：在 `C:\work\demo` 内运行 `pnpm install && pnpm build`。
4. `env_exec_async`：以 `name: "preview"`、 `timeout_seconds: 0` 后台启动预览服务（监听 `3000`）。
5. `env_port_forward`：将 `container_port: 3000` 映射为宿主机 `127.0.0.1:<随机端口>`，供浏览器/测试访问。
6. `env_copy_out`：将构建产物 `C:\work\demo\dist` 单次拷出至宿主机 `D:\Release\demo-dist`。
7. `env_destroy`：任务完成后销毁环境，自动回收后台进程、端口映射、网络策略与差分盘。
