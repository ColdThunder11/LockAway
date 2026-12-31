<h1 align="center">LockAway 技术实现约定</h1>

<p align="center">
  <a href="architecture.md">English</a> | 简体中文
</p>

本文档记录 LockAway（模块路径：`github.com/coldthunder11/lockaway`）的核心架构、Windows 原生接口调用约定、隔离与存储机制、网络控制策略以及并发与清理规范。

---

## 1. 模块分层与目录职责

| 目录 / 包 | 职责 |
| :--- | :--- |
| `cmd/lockaway` | CLI 入口（`service` / `serve` / `mcp` / `create` / `ps` / `inspect` / `stats` / `exec` / `attach` / `rm` / `run` / `pull` / `bake` / `tools` / `doctor` / `cleanup`），支持 Windows 服务模式、YAML 配置与免管理员自动代理 |
| `pkg/config` | 严格校验（`KnownFields`）的服务端 YAML/JSON 配置（`--config lockaway.yaml`）与声明式容器环境配置（`-f sandbox.yaml`）加载器 |
| `pkg/logrotate` | 零依赖并发安全的按体积自动轮转日志写入器（用于常驻服务 `service.log`） |
| `pkg/netpipe` | 基于 Windows 命名管道（`\\.\pipe\lockaway`）与内核 SDDL/DACL 用户/组级鉴权的本地传输监听封装 |
| `pkg/hcsv2` | 直接绑定 `vmcompute.dll`（HCS v2 Schema 2.1）与 `bindfltapi.dll` 的原生封装，含异步回调桥接、进程句柄并发保护及 `GrantVmAccess` |
| `pkg/runtime` | 容器生命周期实现（Process / Hyper-V 双隔离）、文件读写、宿主机↔容器单次复制、异步进程与 SSE 广播缓冲、TCP 端口映射、OS 兼容性矩阵与宿主机诊断 |
| `pkg/netpolicy` | 四模式网络策略解析、零依赖 RFC 1035 DNS 编解码、内置宿主机 DNS 拦截器（UDP+TCP 53）、Process 侧 HCN v2 WFP ACL 与 Hyper-V 侧 WMI 状态化扩展端口 ACL |
| `pkg/image` | OCI 镜像拉取、双轨解包导入（`wcifs` + Forked `cimfs`）、本地元数据管理及未引用层自动回收（`PruneUnusedLayers`） |
| `pkg/toolchain` | 内置开发工具配方（`python`+`uv`、`node`+`pnpm`、`dotnet`、`git`、`go`、`pwsh`、`java`+`maven`、`msvc`、`rust`）与单层工具烘焙（`ociwclayer.ExportLayerToTar`） |
| `pkg/manager` | 环境注册表、命名查找、预热池（Warm Pool）、空闲 TTL 回收（Reaper）、异步销毁队列及统一业务编排 |
| `pkg/api` | 基于标准库 `net/http` 的 REST API、SSE 流式端点、可选 Bearer Token 鉴权与 Streamable HTTP `/mcp` 挂载 |
| `pkg/mcpserver` | 基于官方 `github.com/modelcontextprotocol/go-sdk/mcp` 的 MCP 服务端（支持 Stdio、Stateless Streamable HTTP 与非管理员 Stdio→HTTP 服务桥接代理） |
| `pkg/sdk` | Go 客户端 SDK（同时支持 HTTP TCP 与 `\\.\pipe\lockaway` Windows 命名管道，含 JSON、原始字节传输、SSE 流式回调与 WebSocket 双向终端） |
| `pkg/types` | 跨层共享的请求/响应数据结构与枚举校验 |

---

## 2. 数据目录布局约定（`--data-dir`，默认 `./.lockaway`）

```text
.lockaway/
├── images.json            # 本地镜像索引（reference、layer_paths、cim_path、utility_vm_path 等）
├── layers/                # 只读镜像层（wcifs 目录）
├── cimfs/                 # Forked CimFS .cim 只读镜像文件（支持 CimFS 的宿主机自动生成）
├── cimmeta/               # Forked CimFS 辅助元数据目录
├── sandboxes/<env-id>/    # 运行中容器的可写差分盘（sandbox.vhdx；Hyper-V 另有 vm/sandbox.vhdx）
└── cache/                 # 工具烘焙安装包下载缓存
```

- **单层工具烘焙与层回收**：每次 `bake` 通过官方 `ociwclayer.ExportLayerToTar` 导出可写差分层并经 `importLayerDual` 生成单个只读工具层（同时生成 `wcifs` 与 Forked `cimfs`），完成后自动调用 `store.PruneUnusedLayers()` 回收不再被 `images.json` 引用的旧层、旧 `.cim` 与旧 `cimmeta/`，默认仅保留完整工具层。

---

## 3. 原生 HCS v2（Schema 2.1）双隔离实现约定

### 3.1 Process 隔离（Windows Server Silo）

- **镜像层挂载**：
  - 宿主机支持 CimFS（`cimfs.dll` 可用且镜像含 `cim_path`）时，优先采用 **Forked CimFS + UnionFS**（`computestorage.AttachOverlayFilter`），并按 `CimPath` 维护**进程级引用计数共享只读卷**（同镜像并发容器共享同一只读 CimFS 挂载点，最后一个引用销毁或服务退出时卸载）；否则回退标准 `wcifs`（`PrepareLayer`）。
  - **关键兼容修复（`materializeUnionFSHostBindTargets`）**：当容器镜像 LCU 补丁版本与宿主机内核不一致时，UnionFS（altitude `130850`）下 HCS 的 BindFilter（altitude `409800`）仅对已物化至上层 `sandbox.vhdx` 的 `win32u.dll` / `wow64*.dll` 生效。启动前以 `os.O_WRONLY`（不带 `O_CREATE`/`O_TRUNC`）触发 UnionFS copy-up，避免 `csrss.exe` 加载错误 `win32u.dll` 导致 `0xC0370106`。
- **GPU 设备映射**：通过 HCS v2 `Container.AssignedDevices` 映射宿主机 WDDM GPU（支持 `--gpu` 全部映射或 `gpu_device_ids` 指定设备实例位置路径）。
- **零停机动态挂载/卸载**：调用 `bindfltapi.dll`（`BfSetupFilter` / `BfRemoveMapping`）直接作用于容器已挂载的宿主机卷路径，支持 `ReadOnly`（内核只读标志）。

### 3.2 Hyper-V 隔离（Utility VM）

- **Utility VM 启动与冷启动并行化**：通过 HCS v2 `VirtualMachine` 文档启动 UEFI + `VmbFs` 引导的 UVM，配置 `VirtualMachine.GuestConnection = {}` 由 `vmcompute.exe` 内置托管 HvSocket + GCS v4 桥接，无需自维护 GCS RPC。创建路径对 `CreateScratchLayer` + `GrantVmAccess`、`SystemTemplate.vhdx` 克隆 + `GrantVmAccess` 以及 HCN `ProvisionEndpoint` 三路并行执行，并将只读镜像层 `VSMBShares`、初始目录挂载 `VSMBShares` 与容器可写盘 SCSI LUN 1 预声明在初始 UVM 文档内，大幅削减启动后的串行 `Modify` RPC 开销；Process 隔离同样将 `ProvisionEndpoint` 与 CimFS/差分盘存储初始化并行化，同时进程级缓存宿主机 OS 版本与 CimFS 能力探测。
- **存储挂载**：只读镜像层通过 UVM `VSMBShares`（只读、缓存 IO）共享进 Guest；可写 `sandbox.vhdx` 通过 `GrantVmAccess` 授权后挂到 SCSI Controller 0 LUN 1，再经 Guest `CombinedLayers` 合并为容器根路径。
- **零停机热挂载/热卸载**：动态挂载宿主机目录时先执行 `uvmSys.Modify(VSMBShares, Add)`，再执行 `ctrSys.Modify(Container/MappedDirectories, Add)`；卸载时按逆序执行 `Remove`，容器内进程与状态盘全程不中断。
- **常驻文件 Helper 与可选常驻 Shell 会话（`pkg/runtime/helper_windows.go`）**：
  - **Hyper-V 免拉起小文件读写**：在 Hyper-V 隔离（及 Process 非 C 盘路径）下，`ReadFile` / `WriteFile` 首次按需懒启动容器内单个常驻 PowerShell 文件 Helper，后续连续读写直接通过 stdin/stdout 管道帧协议收发，免去每次重新拉起 `powershell.exe` + CLR 的 ~300–500ms 开销（异常时自动销毁重置并透明回退单次 Exec 路径）。
  - **可选常驻 Shell 复用（`reuse_shell` / `--reuse-shell`）**：对无自定义 `stdin` / `env` / `user` / 流式回调的 `powershell`、`pwsh`、`gitbash` 连续命令，启用 `reuse_shell` 后会在容器内复用按 Shell 类型懒启动的常驻解释器进程，通过唯一 UUID 哨兵行精确隔离每次命令的 stdout、stderr 与退出码；超时或进程异常退出时自动终止重置并安全回退单次 Exec。

### 3.3 Windows OS 与基础镜像兼容性约定

不显式指定 `--image` 时，LockAway 按宿主机 OS 版本与目标隔离模式自动选择最新兼容的 `servercore` 镜像（参见 `pkg/runtime/compat.go`）：

| 宿主机版本 | Hyper-V 隔离默认镜像 | Process 隔离默认镜像 |
| :--- | :--- | :--- |
| Windows 11 24H2+ / Server 2025 | `servercore:ltsc2025` | `servercore:ltsc2025` |
| Windows 11 21H2–23H2 / Server 2022 | `servercore:ltsc2022` | `servercore:ltsc2022` |
| Windows 10 (1809–22H2) | `servercore:ltsc2019` | 不支持（自动回退默认隔离为 `hyperv`） |
| Windows 10 (1607) | `servercore:ltsc2016` | 不支持 |
| Windows Server 2019 | `servercore:ltsc2019` | `servercore:ltsc2019` |

若本地已缓存 `lockaway/servercore-dev:latest` 且与当前宿主机和隔离级别兼容，服务启动时自动优先使用该镜像。

---

## 4. 生命周期、预热池与标识约定

- **环境标识（`env_id` / `name`）**：
  - 自动生成 ID 格式：`la-<16位hex>`。
  - 可选自定义 `name`：长度 `<= 64`，须以 ASCII 字母或数字开头，允许 `[a-zA-Z0-9._-]`，全局唯一（大小写不敏感）。所有按环境操作的 API/MCP 均可直接传入 `id` 或 `name`。
- **启动级隔离锁定与默认 Shell 配置**：`serve` 与 `mcp` 模式下隔离级别由启动参数 `--isolation`（或环境变量 `LOCKAWAY_ISOLATION`）统一锁定，HTTP API 与 MCP 请求体中的 `isolation` 字段会被忽略；同时支持通过 `--default-shell`（或 `LOCKAWAY_DEFAULT_SHELL`，支持 `powershell` / `pwsh` / `cmd` / `gitbash`（别名 `bash`）/ `raw`）设置未指定 `shell` 时的全局默认解释器（`gitbash` 使用 `bash.exe --noprofile --norc -c "source <(printf %s <utf8-base64> | base64 -d)"` 忠实透传多行脚本、引号、UTF-8、工作目录、退出码与 `stdin`；`toolchain` 的 `git` 配方使用官方 Git for Windows 静默安装包并自动将 `C:\tools\git\cmd` 与 `C:\tools\git\bin` 加入 `PATH`）。
- **预热池（Warm Pool）命中条件与并发补池**：预热容器按服务端默认镜像、默认隔离级别、默认 GPU、默认资源限额及默认网络策略（含 `--net-mode` / `--allow-domains` / `--deny-domains` / `--block-private-net` / `--net-bandwidth-max` 等）提前创建就绪。请求未指定自定义 `hostname`、`gpu_device_ids`，且生效镜像、隔离级别、GPU、资源限额与归一化后的网络策略（含显式传入与默认策略语义等价的 `enable_network` / `network_policy`）均与预热规格一致时直接命中预热池并按最多 4 路并发异步补充池容量；若请求附带 `mounts`，命中后自动通过 `DynamicMountHandle.MountDir` 零停机热挂目录（挂载失败则清理并回退冷创建）。
- **快速销毁**：普通 `Destroy` 路径在释放常驻 Helper 后直接调用 HCS v2 `Terminate`（免去常规销毁时无意义的 5 秒优雅关机等待），仅 `ExportLayerTar`（`bake` 导出层）保留 30 秒优雅 `Shutdown` 以确保文件系统落盘完整。
- **暂停/恢复、网络热更新与实时统计**：
  - **Pause / Resume**：通过 HCS v2 `HcsPauseComputeSystem` / `HcsResumeComputeSystem` 挂起与恢复执行（Hyper-V 隔离下直接挂起 UVM 释放 CPU 调度；暂停态下禁止新命令执行并返回 `409 Conflict`）。
  - **运行时网络策略热更新**：已启用网络的容器可通过 `PATCH /api/v1/envs/{id}/network` 在不重启的情况下动态替换 DNS 规则、内核 ACL（Process 侧 HCN WFP `Remove`+`Add`，Hyper-V 侧原生 COM/WMI `RemoveFeatureSettings`+`AddFeatureSettings`，同时自动保留已有的端口映射放行规则）及出站 QoS 带宽上限；若从无 DNS 拦截模式切换至域名过滤模式，自动将容器 DNS 指向宿主机内置拦截器。
  - **实时资源统计**：`GET /api/v1/envs/{id}/stats` 通过 HCS v2 `HcsGetComputeSystemProperties`（`Statistics` + UVM `Memory`）与 `hcsshim.GetHNSEndpointStats` 汇总实时 CPU 耗时、内存提交/工作集、磁盘 I/O 与网卡收发字节/包计数。
- **TTL 与异步销毁**：
  - `persistent` 环境默认空闲 TTL 为 30 分钟（`ttl_seconds < 0` 禁用过期），任意 `exec` / 文件读写 / 拷贝 / 挂载 / 进程日志查询 / 端口映射均会刷新 `LastUsedAt` 与 `ExpiresAt`。
  - 开启 `--async-destroy=true`（默认）时，`DestroyEnv` 立即将环境移出注册表并在后台 goroutine 中完成 HCS 终止与磁盘清理；进程关闭（`Manager.Close`）会等待所有在途异步销毁完成后再退出，避免残留容器或 HCN 端点。

---

## 5. 细粒度网络访问控制约定（`pkg/netpolicy`）

支持四种模式：`allow_all`（默认，完全放行）、`denylist`、`allowlist`、`none`（完全断网，无虚拟网卡）。

### 5.1 内置 DNS 拦截器

- 当策略处于 `allowlist` 模式，或配置了 `allow_domains` / `deny_domains` 时，懒启动宿主机内置 DNS 拦截器，监听 NAT 网关 IP 的 `UDP:53` 与 `TCP:53`（如 `172.27.144.1:53`），并将容器 HCN Endpoint 的 `Dns.ServerList` 锁定为该网关 IP。
- 上游 DNS 自动从宿主机注册表 `Tcpip\Parameters\Interfaces` 发现（排除回环与本机 NAT 网关），失败时回退 `223.5.5.5` / `8.8.8.8` / `1.1.1.1`，也可通过 `upstream_dns` 显式覆盖。
- **TTL 内存缓存、双上游竞速与并发限流**：
  - 拦截器内置有界 DNS 应答缓存（最多 2048 条，按 `(upstreamSet, qname, qtype)` 索引，TTL 按上游响应最小 TTL 钳制在 `[5s, 300s]`）；命中时动态改写 2 字节 Transaction ID 直接回包，同时仍为当前容器执行防 DNS Rebinding 校验与 `allowlist` 同步 ACL 放行，既消除重复上游往返又不绕过任何容器级安全策略。
  - 缓存未命中时对前 2 个上游 DNS 并发 UDP 竞速（1800ms 超时），任一上游率先返回有效应答即取消其余等待，避免主 DNS 丢包或抖动拖慢解析；UDP 监听侧通过 256 并发信号量限流，防止容器内突发 DNS 风暴打满宿主机 goroutine。
- **匹配与防绕过规则**：
  - 域名匹配支持精确匹配与通配符 `*.example.com`（同时匹配根域 `example.com` 与任意子域）；`deny_domains` 始终优先于 `allow_domains`。
  - **防 DNS Rebinding**：收到上游 A 记录应答后，逐一校验解析结果是否命中 `deny_cidrs`、RFC1918/回环/链路本地/云元数据段（`block_private_net`）或宿主机自身 IPv4；命中则直接返回 `REFUSED`。
  - **`allowlist` 下屏蔽 `AAAA`**：因内核 ACL 仅管理 IPv4，在 `allowlist` 模式下对已允许域名的 `AAAA`（Type 28）查询直接返回空 `NOERROR`（NODATA，`ANCOUNT=0`），避免客户端尝试 IPv6 导致额外等待或绕过；未允许域名仍直接返回 `REFUSED`。
  - **同步动态放行**：在 `allowlist` 模式下，通过校验的 IPv4 会**先同步写入容器的内核级 ACL（按 IP 去重）**，成功后再将 DNS 应答返回容器，避免首次 `connect()` 竞态失败。

### 5.2 内核级 ACL 分层执行与优先级表

- **Process 隔离**：使用 HCN v2 **`RuleTypeHost`（状态化 WFP）**，Priority 必须 `>= 100`（Windows HCN 对 `< 100` 会报 `0x803B000D`），**数值越小优先级越高**：

| Priority | 方向 | 规则说明 |
| :--- | :--- | :--- |
| `140` | `In` & `Out` | 宿主机端口映射放行（`<gwIP>/32 <-> containerPort/TCP`） |
| `150` | `Out` | 放行内置 DNS（`<gwIP>/32` UDP/TCP `53`） |
| `160` | `Out` | 阻断外部 DNS 与 DoT（`0.0.0.0/0` UDP/TCP `53`、TCP `853`） |
| `200` | `Out` | 显式拒绝（`deny_cidrs`、`block_private_net`、`deny_ports`） |
| `300` | `Out` | 显式放行（`allow_cidrs`、`allow_ports` 及 `allowlist` 动态解析出的 IP） |
| `500` | `Out` | 默认兜底（`allowlist` 或仅限定 `allow_ports` 时 `Block 0.0.0.0/0`，否则 `Allow 0.0.0.0/0`） |

- **Hyper-V 隔离**：因 UVM 拥有独立内核协议栈不经过宿主机 WFP，改为通过**进程内常驻 COM/WMI Worker**（`WbemScripting.SWbemLocator` 直连 `root\virtualization\v2`，零 `powershell.exe` 进程拉起开销；缓存 `Msvm_VirtualEthernetSwitchManagementService`、默认 ACL 模板、方法入参模板及各端点端口 `__PATH`，并在容器释放时清理缓存）在 UVM 端口（`Msvm_EthernetPortAllocationSettingData`，按 `ElementName == EndpointID` 定位）直接下发 **`Msvm_EthernetSwitchPortExtendedAclSettingData`**：
  - **Weight 越大优先级越高**（范围 `1..65500`，同一方向每条规则必须使用唯一 Weight）；
  - `Action`: `1 = Allow`、`2 = Deny`；`Direction`: `1 = Inbound`、`2 = Outbound`；
  - `Allow` 规则启用 `Stateful = true`；`Deny` 规则必须设置 `Stateful = false` 且 `IdleSessionTimeout = 0`（否则 WMI 报错 `32773`）：

| Weight 区间 | 方向 | 规则说明 |
| :--- | :--- | :--- |
| `60000` 递减 | `Inbound` | 宿主机端口映射状态化放行（`<gwIP>/32 -> LocalPort/TCP`） |
| `60000–59999` | `Outbound` | 放行内置 DNS（`<gwIP>/32` UDP/TCP `53`） |
| `55000–54998` | `Outbound` | 阻断外部 DNS 与 DoT（`ANY` UDP/TCP `53`、TCP `853`） |
| `50000` 递减 | `Outbound` | 显式拒绝（`deny_cidrs`、`block_private_net`、`deny_ports`） |
| `40000` 递减 | `Outbound` | 显式放行与 `allowlist` 动态解析 IP 放行 |
| `100`（及 `101/102`） | `Outbound` | 默认兜底（`allowlist` 时 `Deny ANY`；`denylist` 时状态化 `Allow TCP/UDP` + `Allow ANY`） |

---

## 6. 路径规范、挂载与单次文件/目录复制约定

- **容器路径规范（`NormalizeContainerFilePath`）**：
  - 统一将 `/` 转为 `\`；以单反斜杠开头（如 `/work/a.txt`）自动补全为 `C:\work\a.txt`。
  - 必须为合法盘符绝对路径且不允许指向盘符根目录（如 `C:\`），并通过 `filepath.Clean` 阻断 `..` 越界穿越。
- **挂载只读保护**：
  - `MountSpec.ReadOnly = true` 在 Process 侧通过 BindFilter 内核只读标志与 HCS `MappedDirectories.ReadOnly` 生效，在 Hyper-V 侧通过 VSMB 与 `MappedDirectory` 双层只读生效；文件写入 API 与 `CopyToEnv` 也会主动校验并拦截向只读挂载目录的写入（HTTP `403`）。
- **单文件内存读写上限**：`ReadFile`/`WriteFile` 默认单次读取上限 `4 MiB`，硬上限 `64 MiB`。
- **宿主机 ↔ 容器单次复制（无双向同步）**：
  - **Process 隔离**：直接流式读写容器在宿主机上的挂载卷（`\\?\Volume{GUID}\...`），无大小上限，跳过符号链接/重解析点。
  - **Hyper-V 隔离**：单文件 `<= 8 MiB` 走 Exec Base64 快速路径；文件夹或大文件自动创建**临时 VSMB 共享**——拷入使用只读共享、拷出使用宿主机独立空临时暂存目录——复制完成后立即在 `defer` 中卸载 `MappedDirectory` 并移除 VSMB 共享，不残留挂载且不暴露宿主机其他目录。

---

## 7. 异步进程、SSE 流式推送与端口映射约定

- **日志缓冲与并发推送**：每个后台/异步进程各自持有 4 MiB 滑动窗口 `syncLogBuffer`（分别追踪 `stdout` / `stderr` 的累计字节偏移 `baseOffset + len(buf)`），每次写入关闭并重建 `notifyCh` 实现无轮询广播唤醒，支持多路并发 SSE 订阅与断点续流；对长生命周期容器自动回收已退出进程内存——退出超过 10 分钟且无活跃订阅者的进程释放日志缓冲，已退出条目超过 64 条时按结束时间淘汰最旧记录（绝不淘汰运行中或正在被流式订阅的进程）。
- **进程句柄与进程树清理**：
  - `hcsv2.Process.Kill()`、`CloseStdin()`、`ResizeConsole()` 与 `Close()` 共享互斥锁并在关闭时将句柄置零，杜绝已退出进程的 use-after-close；`CloseStdin` 遵循 HCS v2 Schema 2.1 的 `{"Operation":"CloseHandle","CloseHandle":{"Handle":"StdIn"}}`，`ResizeConsole` 遵循 `{"Operation":"ConsoleSize","ConsoleSize":{"Height":rows,"Width":cols}}`。
  - `KillProcess` 先在容器内执行 `taskkill.exe /F /T /PID <pid>` 清理整棵子进程树，再调用 `proc.Kill()`。
- **WebSocket 双向交互与 ConPTY**：
  - `/api/v1/envs/{id}/exec/ws` 启动临时交互进程（支持管道路由与 `EmulateConsole: true` ConPTY 终端，断开 WebSocket 自动终止进程防泄漏）。
  - `/api/v1/envs/{id}/processes/{proc_id}/ws` 附加到任意运行中的后台进程，支持从偏移量回放缓冲并实时推送输出、双向写入 stdin（文本 / Base64 / 原始二进制帧）、`eof`、`resize`、`kill`；**断开 WebSocket 仅分离而不终止后台进程**，支持随时重连。
- **端口映射**：
  - 由宿主机侧 Go TCP 反向代理实现（默认监听 `127.0.0.1:<随机空闲端口>` -> `<containerIP>:<containerPort>`），规避 WinNAT 本机回环限制，Process 与 Hyper-V 行为一致。
  - 建立转发前自动调用 `EndpointHandle.AllowHostPortForward(containerPort)` 放行内核 ACL，取消转发或销毁容器时立刻关闭监听与所有活跃连接。

---

## 8. HCS v2 与 HCN 资源限额约定

支持在服务端启动（`--memory-mb`、`--cpus`、`--cpu-max`、`--cpu-weight`、`--scratch-gb`、`--storage-iops-max`、`--storage-bandwidth-max`、`--net-bandwidth-max`）设置全局默认值，并可在每次 `CreateEnv` / `RunEphemeral` 中按需覆盖：

| 限额维度 | 字段与单位 | Process 隔离映射 | Hyper-V 隔离映射 |
| :--- | :--- | :--- | :--- |
| 内存上限 | `memory_mb`（MiB） | `Container.Memory.SizeInMB` | `VirtualMachine.ComputeTopology.Memory.SizeInMB`（+256 MiB UVM 预留）与 `Container.Memory.SizeInMB` |
| CPU 核数 | `cpu_count`（核数） | `Container.Processor.Count` | `VirtualMachine.ComputeTopology.Processor.Count` 与 `Container.Processor.Count` |
| CPU 最大占比 | `cpu_maximum`（`1..10000`，`10000` = 100%） | `Container.Processor.Maximum` | `VirtualMachine.ComputeTopology.Processor.Limit = cpu_maximum * 10`（UVM 为 `1..100000` 标度） |
| CPU 调度权重 | `cpu_weight`（`1..10000`） | `Container.Processor.Weight` | `VirtualMachine.ComputeTopology.Processor.Weight` |
| 可写盘容量 | `scratch_size_gb`（GiB） | `ExpandScratchSize` | `ExpandScratchSize` |
| 磁盘 IOPS 上限 | `storage_iops_max`（IOPS） | `Container.Storage.QoS.IopsMaximum` | `VirtualMachine.StorageQoS.IopsMaximum` |
| 磁盘带宽上限 | `storage_bandwidth_max`（bytes/sec） | `Container.Storage.QoS.BandwidthMaximum` | `VirtualMachine.StorageQoS.BandwidthMaximum` |
| 出站网络带宽上限 | `network_bandwidth_max` / `network_policy.max_outbound_bandwidth_bytes`（bytes/sec） | HCN `EndpointPolicy{Type: "QOS"}`（`MaximumOutgoingBandwidthInBytes`） | HCN `EndpointPolicy{Type: "QOS"}`（`MaximumOutgoingBandwidthInBytes`） |

- **Process 隔离 CPU 互斥约定**：遵循 Windows Job Object / HCS v2 限制，在 `process` 隔离模式下 `cpu_count`、`cpu_maximum`、`cpu_weight` 三者互斥（不可同时指定多个，否则返回 `400 Bad Request`）；而在 `hyperv` 隔离模式下三者可同时组合生效。

---

## 9. 常驻 Windows 服务模式、本机访问控制、日志轮转与 YAML 配置约定

Windows HCS（`vmcompute.dll`）与 HCN 网络接口要求进程具备管理员（或 `LocalSystem`）权限。为避免日常 AI Agent、IDE 或业务进程以管理员身份运行，LockAway 原生支持 **Windows Service（SCM）常驻服务 + 本机双层访问控制 + 非管理员透明代理**：

- **一次性安装与启动（需管理员权限）**：
  - `lockaway service install [--config lockaway.yaml] [serve-flags...]`：将当前 `lockaway.exe serve ...` 注册为开机自启的 `LocalSystem` Windows 服务（默认名 `LockAway`，含 5s/10s/30s 崩溃自动恢复），并在 `%ProgramData%\LockAway\service.json` 写入非敏感服务发现元数据（`pipe`、`url`、`data_dir`、`token_required`，**绝不落盘明文 Bearer Token**）。
  - **`service.log` 自动大小轮转（`pkg/logrotate`）**：服务模式下通过并发安全的 `logrotate.Writer` 将日志写入 `<data-dir>\service.log`，超过 `--log-max-mb`（默认 `10 MiB`）自动关闭句柄并轮转为 `.1`..`.N`（默认保留 `--log-max-backups=3` 份），杜绝长期常驻运行占满磁盘。
- **本机双层访问控制**：
  1. **Windows 命名管道内核级 DACL（`pkg/netpipe`）**：服务模式默认启用 `\\.\pipe\lockaway`，通过 SDDL 仅授予 `LocalSystem`（`SY`）、管理员组（`BA`）完全控制权限，以及 `--pipe-users` 指定本地用户/组或 SID（未显式指定时默认授予本地交互登录用户 `IU`，拒绝网络/匿名/非交互服务账户）读写权限。配合 `--addr none` 可**完全关闭 TCP 监听端口**，仅通过受内核 DACL 保护的命名管道提供 HTTP / SSE / WebSocket / MCP 服务。
  2. **宿主机路径白名单（`--allowed-host-roots` / `--disable-host-mounts`）**：在 `Manager` 层统一拦截 `CreateEnv`、`RunEphemeral`、`MountDir`、`CopyToEnv`、`CopyFromEnv` 的宿主机路径参数，通过 `EvalSymlinks` 解析最长已存在父路径防符号链接/重解析点逃逸，越界一律拒绝并返回 `403 Forbidden`，防止低权限调用方借助 `LocalSystem` 服务读写宿主机敏感系统目录。
- **YAML 配置文件支持（`pkg/config`）**：
  - **服务端配置（`--config lockaway.yaml`）**：供 `serve`、`service install`、`mcp` 统一配置监听地址、命名管道 ACL、宿主机路径白名单、日志轮转、默认镜像/隔离/Shell、预热池、默认资源限额与默认网络策略（显式 CLI 参数可覆盖 YAML）。
  - **声明式容器配置（`-f sandbox.yaml`）**：供 `lockaway create -f` 与 `lockaway run -f` 一键声明环境名称、镜像、挂载、环境变量、资源限额、网络策略，以及创建后自动拉起的后台进程（`processes`）与端口映射（`ports`）。
- **日常 CLI 运维与免管理员调用**：
  - 所有客户端（`lockaway create | ps | inspect | stats | exec | attach | rm | run | pull | bake | mcp` 及 Go SDK `sdk.NewClient("\\\\.\\pipe\\lockaway")`）优先通过命名管道连接常驻服务，全程无需管理员权限；其中 `lockaway attach <env>` 直接启用 Windows Console VT Raw 模式并同步终端尺寸变化，通过 WebSocket ConPTY 提供原生交互终端体验。
