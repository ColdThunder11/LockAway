<h1 align="center">LockAway</h1>

<p align="center">
  English | <a href="README.zh-CN.md">简体中文</a>
</p>

A native **Windows HCS v2** multi-container sandbox engine written in Go, providing isolated Windows `servercore` container environments for shell execution.

If you need an isolated Linux runtime environment, check out [nanocell](https://github.com/nanocell-labs/nanocell).

## Core Features

* **Dual Isolation Modes**:
  * `process` (Process isolation / Windows Server Silo): Native HCS v2 + **Forked CimFS + UnionFS** shared read-only image layers, **GPU device passthrough** (`--gpu` / `AssignedDevices`), HCN network namespaces, and **zero-downtime BindFilter dynamic mount/unmount**.
  * `hyperv` (Hyper-V isolation / Utility VM): Native HCS v2 UVM (VmbFS boot + built-in GCS bridge) + VSMB read-only layers + SCSI scratch disk + **zero-downtime VSMB hot-mount/hot-unmount**.
* **Fine-Grained Network Access Control (Built-in DNS Interceptor + Kernel ACLs)**: Defaults to `allow_all` (full outbound access, with optional `--block-private-net` SSRF protection), and supports `denylist` (domain/CIDR/port blocklist), `allowlist` (built-in DNS interceptor + anti-DNS-rebinding + dynamic kernel ACL opening), and `none` (completely offline), with live hot-updates. Process isolation enforces HCN v2 WFP rules; Hyper-V isolation enforces native COM/WMI stateful extended switch port ACLs.
* **High Performance & Flexible Lifecycles**: Supports both `persistent` (with idle TTL and Pause/Resume) and `ephemeral` modes; includes a concurrent Warm Pool, fast async destroy, persistent Hyper-V in-container file helper, and optional reusable persistent shell sessions (`--reuse-shell`).
* **Async Processes, Streaming Logs, Interactive Terminals & Port Forwarding**: Non-blocking background daemons, real-time SSE log streaming, bidirectional WebSocket / ConPTY terminals (`lockaway attach`), one-time host ↔ container file/directory copy (no two-way sync), and host TCP port forwarding.
* **Persistent Windows Service & Multi-Protocol Access**: Install once as a Windows Service (Administrator), then run daily CLI, MCP, and Go SDK calls without Administrator privileges over a kernel DACL-protected Windows Named Pipe (`\\.\pipe\lockaway`). Supports **MCP Server** (Stdio + Streamable HTTP `/mcp`), **HTTP REST / SSE / WebSocket API**, **Go SDK**, and **YAML configuration files**.

## Documentation

* [Installation & Usage Guide](docs/installation.md) — Prerequisites, pulling & baking images, Windows Service deployment, network control, CLI / MCP / Go SDK integration, and testing
* [Architecture & Technical Conventions](docs/architecture.md) — HCS v2 dual isolation, CimFS / single-layer baking, built-in DNS + kernel ACLs, persistent helpers, and local access control
* [HTTP API Specification](docs/http-api.md) — Authentication, status codes, and full REST / SSE / WebSocket endpoint schemas
* [MCP Tools Reference](docs/mcp-tools.md) — Stdio / Streamable HTTP integration and reference for all MCP tools

## Quick Start

```powershell
# 1. Build and check Windows container readiness (see Installation Guide for enabling Containers / Hyper-V)
go build -o lockaway.exe ./cmd/lockaway
.\lockaway.exe doctor

# 2. Auto-pull a compatible servercore base image and run an ephemeral sandbox
.\lockaway.exe pull
.\lockaway.exe run "hostname; ver"
```

See the [Installation & Usage Guide](docs/installation.md) for full setup instructions, dev tool image baking, non-admin Windows Service deployment, and MCP / SDK integration.

## License

Released under the [MIT License](LICENSE).
