<h1 align="center">LockAway</h1>

<p align="center">
  <a href="README.md">English</a> | 简体中文
</p>

基于 **Windows 原生 HCS v2** 的 Go 多容器沙箱引擎，提供在独立 Windows `servercore` 容器环境中执行 Shell 的能力。

如果想要独立的Linux运行环境，可以使用[nanocell](https://github.com/nanocell-labs/nanocell)项目

## 核心特性

* **双隔离级别可选**：
  * `process`（进程隔离 / Windows Server Silo）：原生 HCS v2 + **Forked CimFS + UnionFS** 共享只读镜像层、支持 **GPU 设备映射**（`--gpu` / `AssignedDevices`）、HCN 网络命名空间与 **BindFilter 零停机动态挂载/卸载**。
  * `hyperv`（Hyper-V 隔离 / Utility VM）：原生 HCS v2 UVM（VmbFS 启动 + 内置 GCS 桥接）+ VSMB 只读层 + SCSI scratch 盘 + **VSMB 零停机热挂载/热卸载**。
* **细粒度网络访问控制（内置 DNS 拦截器 + 内核级 ACL）**：默认 `allow_all`（完全放行，可选 `--block-private-net` 防 SSRF），同时支持 `denylist`（域名/CIDR/端口黑名单）、`allowlist`（内置 DNS 拦截 + 防 DNS Rebinding + 动态内核 ACL 放行）与 `none`（完全断网），支持运行时热更新。Process 隔离使用 HCN v2 WFP，Hyper-V 隔离使用原生 COM/WMI 状态化扩展端口 ACL。
* **高性能与灵活生命周期管理**：支持持久化（`persistent`，带空闲 TTL 与暂停/恢复）与即用即毁（`ephemeral`）模式；内置多路并发预热池（Warm Pool）、快速异步销毁、Hyper-V 常驻文件 Helper 及可选常驻 Shell 复用（`--reuse-shell`）。
* **异步进程、流式日志、双向终端与端口映射**：支持后台常驻进程、SSE 实时日志推送、WebSocket 双向交互 / ConPTY 终端（`lockaway attach`）、宿主机 ↔ 容器单次文件/目录复制以及宿主机 TCP 端口映射。
* **常驻 Windows 服务与多协议接入**：支持一次性管理员安装为 Windows Service，后续日常 CLI / MCP / Go SDK 免管理员经由受内核 DACL 保护的本地命名管道（`\\.\pipe\lockaway`）调用；同时提供 **MCP Server**（Stdio + Streamable HTTP `/mcp`）、**HTTP REST / SSE / WebSocket API**、**Go SDK** 与 **YAML 配置文件**支持。

## 文档导航

* [安装与使用指南](docs/installation.zh-CN.md) — 环境准备、镜像拉取与工具烘焙、Windows 服务部署、网络控制、CLI / MCP / Go SDK 接入与测试
* [技术实现约定](docs/architecture.zh-CN.md) — HCS v2 双隔离、CimFS/单层烘焙、内置 DNS + 内核 ACL、常驻 Helper 与本机访问控制架构
* [HTTP API 规范](docs/http-api.zh-CN.md) — 鉴权、状态码与全部 REST / SSE / WebSocket 端点的请求与响应格式
* [MCP 工具参考](docs/mcp-tools.zh-CN.md) — Stdio / Streamable HTTP 接入方式与全部 MCP 工具参数说明

## 快速体验

```powershell
# 1. 编译并检查 Windows 容器环境（首次需开启 Containers / Hyper-V 特性，详见安装指南）
go build -o lockaway.exe ./cmd/lockaway
.\lockaway.exe doctor

# 2. 自动拉取匹配的 servercore 基础镜像并运行一次性沙箱
.\lockaway.exe pull
.\lockaway.exe run "hostname; ver"
```

完整安装步骤、开发工具镜像烘焙、Windows 常驻服务模式（免管理员调用）与 MCP / SDK 接入配置请参阅 [安装与使用指南](docs/installation.zh-CN.md)。

## License

本项目基于 [MIT License](LICENSE) 开源。
