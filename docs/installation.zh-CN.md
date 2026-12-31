<h1 align="center">LockAway 安装与使用指南</h1>

<p align="center">
  <a href="installation.md">English</a> | 简体中文
</p>

本文档介绍 LockAway 的宿主机环境准备、编译/获取二进制、拉取与烘焙镜像、Windows 常驻服务部署、网络访问控制、MCP / Go SDK 接入以及测试方式。

---

## 1. 环境要求

1. **操作系统**：Windows Server 2019 / 2022 / 2025，或 Windows 10 / 11 Pro / Enterprise（x64 / arm64）。
2. **开启 Windows 原生容器特性**（以管理员身份在 PowerShell 中执行，重启后生效）：

   ```powershell
   # 启用 Process 隔离所需特性
   Enable-WindowsOptionalFeature -Online -FeatureName Containers -All

   # 若需同时使用 Hyper-V 隔离，请启用 Hyper-V 特性
   Enable-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V -All
   ```

3. **获取或编译二进制**：
   - 从 GitHub Releases 下载对应架构的 `lockaway-windows-amd64.exe`（或 `arm64`），重命名为 `lockaway.exe`；
   - 或本地从源码编译（需要 Go 1.24+）：

   ```powershell
   go build -trimpath "-ldflags=-s -w" -o lockaway.exe ./cmd/lockaway
   ```

4. **检查宿主机就绪状态**：

   ```powershell
   .\lockaway.exe doctor
   ```

---

## 2. 拉取基础镜像与烘焙开发工具

### 2.1 下载并解压 `servercore` 基础镜像

镜像层默认缓存在 `.lockaway/` 下（可在多容器间共享只读基础层）。不传 `--image` 时，LockAway 会根据当前宿主机 Windows 版本和隔离模式自动选择兼容的最新 `servercore` 基础镜像：

```powershell
# 自动按当前 Windows 版本与隔离级别选择并拉取基础镜像
.\lockaway.exe pull

# 也可显式指定隔离模式或镜像
.\lockaway.exe pull --isolation hyperv
.\lockaway.exe pull --image mcr.microsoft.com/windows/servercore:ltsc2022
```

### 2.2 烘焙单层开发工具镜像（可选但推荐）

基于原生 `ociwclayer.ExportLayerToTar` 将开发工具固化为**单个可复用只读工具层**（支持 CimFS 的宿主机自动同时生成 Forked CimFS 层供 Process + UnionFS 极速挂载，重新烘焙后自动回收旧层）：

```powershell
# 查看内置开发工具配方（python、node、dotnet、git、go、pwsh、java、msvc、rust）
.\lockaway.exe tools

# 烘焙常用开发工具（python 含 uv，node 含 pnpm，git 含 Git Bash，java 含 OpenJDK 21 + Maven）
.\lockaway.exe bake --name lockaway/servercore-dev:latest --tools python,node,dotnet,git,go,pwsh,java

# 如需 C/C++ 原生扩展与 Rust 工具链，可追加 msvc,rust：
.\lockaway.exe bake --name lockaway/servercore-dev:latest --tools python,node,dotnet,git,go,pwsh,java,msvc,rust --force
```

本地存在兼容的 `lockaway/servercore-dev:latest` 时，`serve` / `mcp` / `run` 会自动将其作为默认镜像。也可通过 HTTP API（`POST /api/v1/images/bake`）、Go SDK（`client.BakeImage`）或 MCP 工具（`image_bake`）触发，并支持附加自定义 `setup_script`。

---

## 3. 部署与启动方式

### 方式 A（推荐）：Windows 常驻服务模式（日常免管理员调用）

Windows HCS API 要求服务进程具备管理员/系统权限。通过一次性安装为 Windows Service，后续日常 CLI、MCP 客户端与 Go SDK 会自动经由受内核 DACL 保护的本地命名管道（`\\.\pipe\lockaway`）连接服务，**全程无需管理员权限**：

```powershell
# 1. 仅需在管理员终端安装一次（默认开机自启、开启命名管道与 service.log 自动轮转）
.\lockaway.exe service install --isolation process --warm-pool 1

# 推荐安全加固：关闭 TCP 端口，仅开放受内核 DACL 保护的命名管道，并限制可挂载的宿主机根目录
.\lockaway.exe service install --addr none --allowed-host-roots "D:\Code,D:\Work" --isolation process --warm-pool 1

# 也可通过 YAML 配置文件统一管理所有服务端选项
.\lockaway.exe service install --config lockaway.yaml

# 2. 日常运维（状态查询无需管理员权限；启停/卸载需管理员权限）
.\lockaway.exe service status
.\lockaway.exe service restart
.\lockaway.exe service stop
.\lockaway.exe service uninstall
```

### 方式 B：前台运行 HTTP API + Streamable HTTP MCP 服务

隔离级别、默认基础镜像、默认 Shell、预热池与默认网络策略均在启动时统一指定：

```powershell
# 启动前台服务（支持 --config lockaway.yaml）
.\lockaway.exe serve --addr 127.0.0.1:8080 --isolation process --warm-pool 1 --mcp=true

# 开启可选常驻 Shell 复用以大幅降低连续 exec 延迟
.\lockaway.exe serve --addr 127.0.0.1:8080 --reuse-shell
```

### 方式 C：日常 CLI 运维命令

安装常驻服务后，以下所有命令均可直接在普通（非管理员）终端执行：

```powershell
# 单次即用即毁执行
.\lockaway.exe run "python --version; uv --version; node --version; pnpm --version"
.\lockaway.exe run --isolation hyperv --shell gitbash "uname -a && ls -la"

# 创建持久化环境（支持声明式 YAML：lockaway create -f sandbox.yaml）
.\lockaway.exe create --name devbox --mount "D:\Code:C:\Code:ro"

# 列出环境、查看详情与实时资源统计
.\lockaway.exe ps
.\lockaway.exe inspect devbox --stats
.\lockaway.exe stats devbox

# 实时流式执行命令（支持 --reuse-shell 复用常驻 Shell）
.\lockaway.exe exec devbox "go version"
.\lockaway.exe exec --reuse-shell devbox "Get-Location"

# 附加本地交互终端（ConPTY WebSocket）
.\lockaway.exe attach devbox

# 销毁环境
.\lockaway.exe rm devbox
```

---

## 4. 网络访问控制配置

支持在 CLI（`run` / `serve` / `service install` / `mcp`）、YAML 配置、HTTP API、Go SDK 与 MCP 中配置 4 种网络模式：

| 模式 | 说明 |
| :--- | :--- |
| `allow_all`（默认） | 允许完全出站访问；可选 `--block-private-net` 阻断 RFC1918 内网与云元数据地址（`169.254.0.0/16`） |
| `denylist` | 黑名单模式：内置 DNS 拦截器拦截指定域名（支持 `*.example.com`），内核 ACL 拦截指定 CIDR/端口 |
| `allowlist` | 白名单模式：默认阻断 `0.0.0.0/0` 及外部 53/853 DNS，仅允许经由内置 DNS 拦截器解析命中白名单域名并同步动态放行公网 IP（防 DNS Rebinding、屏蔽 `AAAA`） |
| `none` | 完全断网，不附加虚拟网卡与网络命名空间 |

```powershell
# 1. 允许完全网络访问（默认；可附加 --block-private-net 防内网 SSRF）
.\lockaway.exe run "curl.exe -sI https://example.com"
.\lockaway.exe run --block-private-net "curl.exe -sI https://example.com"

# 2. 完全断网
.\lockaway.exe run --net-mode none "Test-NetConnection 1.1.1.1 -Port 443"

# 3. 黑名单模式
.\lockaway.exe run --net-mode denylist --deny-domains "*.example.com,bad.org" --block-private-net "nslookup example.com"

# 4. 白名单模式（仅放行指定域名与 443 端口）
.\lockaway.exe run --net-mode allowlist --allow-domains "pypi.org,*.pythonhosted.org" --allow-ports 443 --block-private-net "curl.exe -sI https://pypi.org"
```

---

## 5. MCP 与 Go SDK 接入

### 5.1 MCP Stdio 配置（AI 客户端）

若已安装常驻 Windows Service，AI 客户端无需管理员权限，`lockaway mcp` 会自动将 Stdio 透明桥接到本地服务：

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

也可直接以管理员权限独立运行 Stdio MCP（或接入 Streamable HTTP 端点 `http://127.0.0.1:8080/mcp`），详见 [MCP 工具参考](mcp-tools.zh-CN.md)。

### 5.2 Go SDK 示例

同时支持 HTTP URL 与 Windows 命名管道（`\\.\pipe\lockaway`）：

```go
// 连接本地 HTTP 服务或免管理员连接 Windows 命名管道服务
client := sdk.NewClient(`\\.\pipe\lockaway`)
// 或：client := sdk.NewClient("http://127.0.0.1:8080")

// 1. 创建按需保留的独立环境（自动继承服务端镜像、隔离级别与默认网络策略）
env, _ := client.CreateEnv(ctx, types.CreateEnvRequest{
    Name:       "build-sandbox",
    Lifecycle:  types.LifecyclePersistent,
    TTLSeconds: 600,
})
defer client.DestroyEnv(ctx, env.ID)

// 2. 在环境中连续执行命令
res, _ := client.Exec(ctx, env.ID, types.ExecRequest{
    Shell:      types.ShellPowerShell,
    ReuseShell: true,
    Command:    `python --version; uv --version; node --version; pnpm --version`,
})

// 3. 一次性即用即毁执行
eph, _ := client.RunEphemeral(ctx, types.RunEphemeralRequest{
    Command: `go version`,
})
```

---

## 6. 运行测试

```powershell
# 单元测试（无需下载容器镜像，无需管理员权限）
go test -v ./...

# 真实 Windows HCS + servercore 端到端集成测试（需管理员权限，自动在 ./.lockaway 下载镜像）
$env:LOCKAWAY_INTEGRATION = "1"
go test -v -timeout 30m ./pkg/runtime -run TestHCSServerCoreIntegration
```
