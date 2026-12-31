# LockAway

基于 **Windows 原生 HCS（Host Compute Service）v2** 的 Go 多容器沙箱引擎，提供在多个独立 Windows `servercore` 容器环境中执行 Shell、读写文件与动态挂载宿主机目录的能力。

## 核心特性

* **双隔离级别可选**：
  * `process`（进程隔离 / Windows Server Silo）：原生 HCS v2 + **Forked CimFS + UnionFS** 只读镜像层、支持 **GPU 设备映射**（`--gpu` / `AssignedDevices`）、HCN 网络命名空间与 **BindFilter 零停机动态挂载/卸载**。
  * `hyperv`（Hyper-V 隔离 / Utility VM）：原生 HCS v2 UVM（VmbFS 启动 + 内置 GCS 桥接）+ VSMB 只读层 + SCSI scratch 盘 + **VSMB 零停机热挂载/热卸载**。
* **细粒度网络访问控制（内置 DNS 拦截器 + 内核级 ACL）**：支持 4 种模式——`none`（完全断网，无虚拟网卡）、`allow_all`（完全放行，可选阻断内网/元数据段防 SSRF）、`denylist`（域名/CIDR/端口黑名单）、`allowlist`（默认拒绝全部出站，锁定容器仅走内置 DNS 拦截器并按允许域名动态放行解析出的公网 IP，防直连绕过、防外部 DNS 绕过与防 DNS Rebinding）。Process 隔离通过 HCN v2 WFP (`RuleTypeHost`) 执行，Hyper-V 隔离通过原生虚拟交换机状态化扩展端口 ACL (`Msvm_EthernetSwitchPortExtendedAclSettingData`) 执行。
* **灵活生命周期管理**：
  * **按需保留 (`persistent`)**：创建后跨多次 `exec` 保留文件系统与状态，支持空闲 TTL 自动回收、预热池（Warm Pool）与异步销毁。
  * **即用即毁 (`ephemeral` / `env_run`)**：单次执行完毕立即终止容器并清理差分磁盘（`sandbox.vhdx`），零残留。
* **异步命令、后台常驻进程、SSE 流式日志、WebSocket 双向交互与端口映射**：支持非阻塞启动异步任务与后台服务（增量 offset 拉取、`wait_seconds` 长轮询、**SSE 实时推送**、**WebSocket 双向交互 / ConPTY 终端 + `resize`** 及整棵进程树终止），以及零停机宿主机 TCP 端口映射（默认 `127.0.0.1:<随机空闲端口>` -> 容器端口，支持 Process/Hyper-V 双模式，且在 `allowlist` 严格模式下亦可安全预览本地服务）。
* **双协议接入**：
  * **MCP Server**：支持 **Stdio** (`lockaway mcp`) 与 **Streamable HTTP** (`http://<addr>/mcp`)，内置 `env_create`、`env_exec`、`env_exec_async`、`env_process_status`、`env_process_list`、`env_process_kill`、`env_port_forward`、`env_port_list`、`env_port_unforward`、`env_run`、`env_mount`、`env_unmount`、`env_copy_in`、`env_copy_out`、`env_read_file`、`env_write_file`、`env_list`、`env_get`、`env_destroy`、`image_list`、`image_pull`、`image_bake`、`tool_list` 工具。
  * **HTTP REST API + Go SDK (`github.com/coldthunder11/lockaway/pkg/sdk`)**：完整的 JSON API、SSE 实时流式端点与 Go 客户端库，支持可选 Bearer Token 鉴权。

## 详细文档

* [技术实现约定](docs/architecture.md) — HCS v2 双隔离、CimFS/单层烘焙、内置 DNS + 内核 ACL 网络控制、文件传输、异步进程与端口映射架构约定
* [HTTP API 规范](docs/http-api.md) — 鉴权、状态码、全部 28 个 REST / SSE 端点的请求与响应格式
* [MCP 工具参考](docs/mcp-tools.md) — Stdio / Streamable HTTP 接入方式与全部 23 个 MCP 工具的参数、返回值和编排示例

---

## 环境要求

1. **Windows Server 2019/2022/2025 或 Windows 10/11 Pro/Enterprise**（以 **管理员权限** 运行）。
2. 开启 Windows 原生容器特性（重启后生效）：
   ```powershell
   # 启用 Process 隔离所需特性
   Enable-WindowsOptionalFeature -Online -FeatureName Containers -All

   # 若需同时使用 Hyper-V 隔离，请启用 Hyper-V 特性
   Enable-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V -All
   ```
3. 使用内置诊断命令检查宿主就绪状态：
   ```powershell
   go build -o lockaway.exe ./cmd/lockaway
   .\lockaway.exe doctor
   ```

---

## 快速使用

### 1. 在项目目录下载并解压 `servercore` 镜像

镜像层默认缓存在项目目录的 `.lockaway/` 下（可在多容器间共享只读基础层）。不传 `--image` 时，LockAway 会根据当前宿主机 Windows 版本和隔离模式自动选择官方兼容的最新 `servercore` 基础镜像
```powershell
# 自动按当前 Windows 版本与隔离级别选择并拉取基础镜像
.\lockaway.exe pull

# 也可显式指定隔离模式或镜像
.\lockaway.exe pull --isolation hyperv
.\lockaway.exe pull --image mcr.microsoft.com/windows/servercore:ltsc2022
```

### 2. 为基础镜像烘焙开发工具

基于原生 `ociwclayer.ExportLayerToTar` 将开发工具固化为**单个可复用只读工具层**（在支持 CimFS 的系统上自动同时生成 Forked CimFS 层供 Process + UnionFS 极速挂载，并在重新烘焙后自动回收旧层）：

```powershell
# 查看内置开发工具列表（支持 python、node、dotnet、git、go、pwsh、java、msvc、rust）
.\lockaway.exe tools

# 烘焙包含常用开发工具的单个只读层（默认 --layer-format auto；python 默认含 uv，node 默认含 pnpm，java 默认含 OpenJDK 21 + Maven）
.\lockaway.exe bake --name lockaway/servercore-dev:latest --tools python,node,dotnet,git,go,pwsh,java
# 或包含 MSVC Build Tools + Rust 工具链：
.\lockaway.exe bake --name lockaway/servercore-dev:latest --tools python,node,dotnet,git,go,pwsh,java,msvc,rust --force

# 直接使用烘焙好的基础镜像运行独立沙箱（Process 模式下支持 --gpu 映射宿主机 GPU）
.\lockaway.exe run --isolation process --gpu --shell pwsh '$PSVersionTable.PSVersion.ToString(); python --version; uv --version; node --version; pnpm --version; dotnet --version; git --version; go version'
.\lockaway.exe run --isolation hyperv  --shell pwsh '$PSVersionTable.PSVersion.ToString(); python --version; node --version; go version'
```

也可以通过 HTTP API（`POST /api/v1/images/bake`、`GET /api/v1/tools`）、Go SDK（`client.BakeImage`）或 MCP 工具（`image_bake`、`tool_list`）动态触发，并支持附加自定义 `setup_script`（PowerShell）。

### 3. 单次即用即毁执行（CLI）

若本地已烘焙 `lockaway/servercore-dev:latest`，`run` / `serve` / `mcp` 会自动将其设为默认镜像，无需每次传 `--image`：

```powershell
# 直接使用默认镜像运行（默认 process 隔离，可通过 --isolation hyperv 切换）
.\lockaway.exe run "python --version; uv --version; node --version; pnpm --version"
.\lockaway.exe run --isolation hyperv --shell cmd "ver && hostname"
```

### 4. 细粒度网络访问控制（内置 DNS 拦截 + HCN v2 ACL）

支持在 CLI (`run` / `serve` / `mcp`)、HTTP API (`POST /api/v1/envs`、`POST /api/v1/run`)、Go SDK 和 MCP (`env_create`、`env_run`) 中按需配置 4 种网络模式：

| 模式 | 说明 |
| :--- | :--- |
| `allow_all`（默认） | 允许完全出站访问；可选 `--block-private-net` 阻断 RFC1918 内网与云元数据地址（`169.254.0.0/16`） |
| `denylist` | 黑名单模式：通过内置 DNS 拦截器拦截指定域名（支持 `*.example.com`），并通过内核级 ACL（Process 走 HCN WFP / Hyper-V 走虚拟交换机扩展端口 ACL）拦截指定 CIDR/端口 |
| `allowlist` | 白名单模式：默认阻断 `0.0.0.0/0` 及外部 53/853 DNS 端口，容器仅能请求宿主机内置 DNS 拦截器；命中的允许域名会先校验防 DNS Rebinding 并同步动态放行解析出的 IP，再返回 DNS 应答 |
| `none` | 完全断网，不附加虚拟网卡与网络命名空间 |

```powershell
# 1. 允许完全网络访问（默认；可附加 --block-private-net 防内网 SSRF）
.\lockaway.exe run "curl.exe -sI https://example.com"
.\lockaway.exe run --block-private-net "curl.exe -sI https://example.com"

# 2. 完全断网
.\lockaway.exe run --net-mode none "Test-NetConnection 1.1.1.1 -Port 443"

# 3. 黑名单模式：拦截指定域名与内网段
.\lockaway.exe run --net-mode denylist --deny-domains "*.example.com,bad.org" --block-private-net "nslookup example.com"

# 4. 白名单模式：仅允许访问指定域名（且只开放 443 端口）
.\lockaway.exe run --net-mode allowlist --allow-domains "pypi.org,*.pythonhosted.org" --allow-ports 443 --block-private-net "curl.exe -sI https://pypi.org"
```

HTTP API / MCP 请求示例（`network_policy` 字段）：

```json
{
  "name": "pkg-builder",
  "lifecycle": "persistent",
  "network_policy": {
    "mode": "allowlist",
    "allow_domains": ["registry.npmjs.org", "*.github.com"],
    "allow_ports": [443],
    "block_private_net": true
  }
}
```

### 5. 启动 HTTP API + Streamable HTTP MCP 服务

隔离级别、默认基础镜像与预热池均在程序启动时统一指定（支持 `--isolation` / `LOCKAWAY_ISOLATION`、`--image` / `LOCKAWAY_IMAGE`、`--warm-pool` / `LOCKAWAY_WARM_POOL`、`--async-destroy`），HTTP API 与 MCP 调用方无需再传入 `isolation` 或 `image`：

```powershell
# 默认自动使用 lockaway/servercore-dev:latest、预热 1 个容器（--warm-pool 1）并开启异步销毁（--async-destroy=true）
.\lockaway.exe serve --addr 127.0.0.1:8080 --isolation hyperv --warm-pool 1 --mcp=true
```

HTTP API 路由：
* `GET /health`（返回当前生效的 `default_image`、`default_isolation`、`warm_pool_size`、`warm_pool_ready`、`async_destroy`）
* `POST /api/v1/envs` — 创建容器环境（`lifecycle`: `persistent` | `ephemeral`，自动使用启动配置的镜像与隔离级别）
* `GET /api/v1/envs` — 列出活跃环境
* `GET /api/v1/envs/{id}` — 查询环境详情
* `POST /api/v1/envs/{id}/exec` / `POST /api/v1/envs/{id}/exec/stream` / `GET /api/v1/envs/{id}/exec/ws` — 同步执行、**SSE 流式执行**或 **WebSocket 双向交互执行**（支持管道与 ConPTY TTY 终端）
* `POST /api/v1/envs/{id}/processes` / `GET /api/v1/envs/{id}/processes` / `GET /api/v1/envs/{id}/processes/{proc_id}` / `GET /api/v1/envs/{id}/processes/{proc_id}/stream` / `GET /api/v1/envs/{id}/processes/{proc_id}/ws` / `POST /api/v1/envs/{id}/processes/{proc_id}/stdin` / `DELETE /api/v1/envs/{id}/processes/{proc_id}` — 异步命令与后台常驻进程管理（增量日志、长轮询、SSE 流、**WebSocket 双向附加/分离/重连**、REST stdin 写入与进程树强杀）
* `POST /api/v1/envs/{id}/ports` / `GET /api/v1/envs/{id}/ports` / `DELETE /api/v1/envs/{id}/ports/{port_id}` — 动态宿主机端口映射（默认监听 `127.0.0.1:<自动空闲端口>` 转发到容器端口，支持 Process 与 Hyper-V 隔离）
* `POST /api/v1/envs/{id}/mounts` / `DELETE /api/v1/envs/{id}/mounts` — 在运行中的环境内零停机动态挂载/卸载宿主机目录（Process 走 BindFilter，Hyper-V 走 VSMB 热插拔；支持 `read_only` 只读/可读写）
* `POST /api/v1/envs/{id}/copy` / `POST /api/v1/envs/{id}/copy-out` — 宿主机 ↔ 容器**单次复制**单个文件或整个文件夹（不挂载、不双向同步；Process 直读写容器卷，Hyper-V 通过临时隔离 VSMB 共享复制后立即卸载）
* `POST /api/v1/envs/{id}/files/read` / `POST /api/v1/envs/{id}/files/write` — JSON 方式读取/放入容器内文本或 Base64 二进制文件（同时支持 Process 与 Hyper-V 隔离）
* `GET /api/v1/envs/{id}/files?path=C:\...` / `PUT /api/v1/envs/{id}/files?path=C:\...` — 原始字节流方式直接下载/上传容器内文件
* `DELETE /api/v1/envs/{id}` — 销毁环境
* `POST /api/v1/run` — 一次性即用即毁执行
* `GET /api/v1/images` / `POST /api/v1/images/pull` / `POST /api/v1/images/bake` / `GET /api/v1/tools` — 镜像与工具管理
* `POST /mcp` — MCP Streamable HTTP 端点

### 6. MCP Stdio 配置示例（供 AI 客户端直接拉起）

```json
{
  "mcpServers": {
    "lockaway": {
      "command": "D:\\Code\\LockAway\\lockaway.exe",
      "args": ["mcp", "--data-dir", "D:\\Code\\LockAway\\.lockaway", "--isolation", "hyperv"]
    }
  }
}
```

### 7. Go SDK 示例

```go
client := sdk.NewClient("http://127.0.0.1:8080")

// 1. 创建按需保留的独立环境（无需传 image / isolation，直接使用服务端启动配置）
env, _ := client.CreateEnv(ctx, types.CreateEnvRequest{
    Name:       "build-sandbox",
    Lifecycle:  types.LifecyclePersistent,
    TTLSeconds: 600,
})
defer client.DestroyEnv(ctx, env.ID)

// 2. 在环境中连续执行命令
res, _ := client.Exec(ctx, env.ID, types.ExecRequest{
    Shell:   types.ShellPowerShell,
    Command: `python --version; uv --version; node --version; pnpm --version`,
})

// 3. 或者一次性即用即毁执行
eph, _ := client.RunEphemeral(ctx, types.RunEphemeralRequest{
    Command: `go version`,
})
```

---

## 测试

```powershell
# 单元测试（无需下载镜像）
go test -v ./...

# 真实 Windows HCS + servercore 端到端集成测试（自动在 ./.lockaway 下载镜像）
$env:LOCKAWAY_INTEGRATION = "1"
go test -v -timeout 30m ./pkg/runtime -run TestHCSServerCoreIntegration
```

---

## License

本项目基于 [MIT License](LICENSE) 开源。
