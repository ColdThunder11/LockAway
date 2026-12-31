<h1 align="center">LockAway Architecture &amp; Technical Conventions</h1>

<p align="center">
  English | <a href="architecture.zh-CN.md">简体中文</a>
</p>

This document describes the core architecture, native Windows API conventions, isolation and storage mechanisms, network access control policies, and concurrency/cleanup rules of LockAway (Go module: `github.com/coldthunder11/lockaway`).

---

## 1. Package Layout & Responsibilities

| Directory / Package | Responsibility |
| :--- | :--- |
| `cmd/lockaway` | CLI entry point (`service` / `serve` / `mcp` / `create` / `ps` / `inspect` / `stats` / `exec` / `attach` / `rm` / `run` / `pull` / `bake` / `tools` / `doctor` / `cleanup`), including Windows Service mode, YAML configs, and transparent non-admin proxying |
| `pkg/config` | Strictly validated (`KnownFields`) loaders for server YAML/JSON configs (`--config lockaway.yaml`) and declarative container specs (`-f sandbox.yaml`) |
| `pkg/logrotate` | Zero-dependency concurrency-safe size-based log rotator (used for persistent service `service.log`) |
| `pkg/netpipe` | Windows Named Pipe (`\\.\pipe\lockaway`) listener with kernel SDDL/DACL user/group authentication |
| `pkg/hcsv2` | Direct native bindings to `vmcompute.dll` (HCS v2 Schema 2.1) and `bindfltapi.dll`, including async callback bridging, mutex-protected process handles, and `GrantVmAccess` |
| `pkg/runtime` | Container lifecycle implementation (Process / Hyper-V dual isolation), file I/O, persistent file/shell helpers, one-time host ↔ container copy, async processes & SSE broadcast buffers, TCP port forwarding, OS compatibility matrix, and host diagnostics |
| `pkg/netpolicy` | 4-mode network policy resolver, zero-dependency RFC 1035 DNS wire codec, built-in host DNS interceptor (UDP+TCP 53) with TTL cache & upstream racing, Process HCN v2 WFP ACLs, and Hyper-V native COM/WMI stateful extended switch port ACLs |
| `pkg/image` | OCI image puller, dual-track layer unpacker (`wcifs` + Forked `cimfs`), local metadata index, and unused layer garbage collection (`PruneUnusedLayers`) |
| `pkg/toolchain` | Built-in dev tool recipes (`python`+`uv`, `node`+`pnpm`, `dotnet`, `git`+Git Bash, `go`, `pwsh`, `java`+`maven`, `msvc`, `rust`) and single-layer image baking (`ociwclayer.ExportLayerToTar`) |
| `pkg/manager` | Environment registry, custom name lookup, concurrent Warm Pool, idle TTL reaper, async destroy queue, host path access control, and unified orchestration |
| `pkg/api` | Standard-library `net/http` REST API, SSE streaming, WebSocket interactive terminals, optional Bearer Token auth, and Streamable HTTP `/mcp` mounting |
| `pkg/mcpserver` | Official `github.com/modelcontextprotocol/go-sdk/mcp` server (Stdio, Stateless Streamable HTTP, and non-admin Stdio → service bridge proxy) |
| `pkg/sdk` | Go client SDK supporting both HTTP TCP and Windows Named Pipes (`\\.\pipe\lockaway`), including JSON, raw byte transfers, SSE callbacks, and bidirectional WebSocket sessions |
| `pkg/types` | Cross-layer shared request/response structs and enum validation |

---

## 2. Data Directory Layout (`--data-dir`, default `./.lockaway`)

```text
.lockaway/
├── images.json            # Local image index (reference, layer_paths, cim_path, utility_vm_path, etc.)
├── layers/                # Read-only image layers (wcifs directories)
├── cimfs/                 # Forked CimFS .cim read-only images (generated automatically on CimFS-capable hosts)
├── cimmeta/               # Forked CimFS auxiliary metadata directories
├── sandboxes/<env-id>/    # Writable scratch disks for active containers (sandbox.vhdx; Hyper-V also has vm/sandbox.vhdx)
└── cache/                 # Downloaded installer cache for tool baking
```

- **Single-Layer Tool Baking & Pruning**: Each `bake` exports the writable diff layer via `ociwclayer.ExportLayerToTar`, imports a single read-only tool layer via `importLayerDual` (producing both `wcifs` and Forked `cimfs`), and runs `store.PruneUnusedLayers()` to reclaim unreferenced layers, `.cim` files, and `cimmeta/` directories.

---

## 3. Native HCS v2 (Schema 2.1) Dual-Isolation Conventions

### 3.1 Process Isolation (Windows Server Silo)

- **Layer Mounting**:
  - When `cimfs.dll` is supported and the image has `cim_path`, LockAway prefers **Forked CimFS + UnionFS** (`computestorage.AttachOverlayFilter`) with **process-wide refcounted shared read-only volumes** keyed by `CimPath` (concurrent containers on the same image share a single CimFS mount until the last reference exits); otherwise it falls back to standard `wcifs` (`PrepareLayer`).
  - **LCU Compatibility Fix (`materializeUnionFSHostBindTargets`)**: When the container image LCU patch differs from the host kernel, HCS BindFilter (altitude `409800`) over UnionFS (altitude `130850`) only binds to `win32u.dll` / `wow64*.dll` already materialized in the upper `sandbox.vhdx`. Opening those targets with `os.O_WRONLY` (without `O_CREATE`/`O_TRUNC`) triggers UnionFS copy-up before boot, preventing `csrss.exe` crashes (`0xC0370106`).
- **GPU Passthrough**: Maps host WDDM GPUs via HCS v2 `Container.AssignedDevices` (`--gpu` maps all adapters; `gpu_device_ids` targets specific device location paths).
- **Zero-Downtime Dynamic Mounts**: Invokes `bindfltapi.dll` (`BfSetupFilter` / `BfRemoveMapping`) directly on the container's mounted host volume path, supporting kernel-enforced `ReadOnly` flags.

### 3.2 Hyper-V Isolation (Utility VM)

- **Utility VM Boot & Parallelized Cold Start**: Launches a UEFI + `VmbFs` UVM via HCS v2 `VirtualMachine` with `VirtualMachine.GuestConnection = {}` so `vmcompute.exe` manages the HvSocket + GCS v4 bridge natively. Cold start executes three paths in parallel—`CreateScratchLayer` + `GrantVmAccess`, `SystemTemplate.vhdx` copy + `GrantVmAccess`, and HCN `ProvisionEndpoint`—and pre-declares read-only layer `VSMBShares`, initial mount `VSMBShares`, and container scratch SCSI LUN 1 directly in the initial UVM document to eliminate sequential post-boot `Modify` RPCs. Process isolation similarly overlaps `ProvisionEndpoint` with CimFS/scratch setup and caches host OS & CimFS probes once per process.
- **Storage**: Read-only image layers are shared into the guest via read-only cached `VSMBShares`; writable `sandbox.vhdx` is authorized via `GrantVmAccess`, attached to SCSI Controller 0 LUN 1, and combined via guest `CombinedLayers`.
- **Zero-Downtime Hot Mount/Unmount**: Dynamic mounts call `uvmSys.Modify(VSMBShares, Add)` followed by `ctrSys.Modify(Container/MappedDirectories, Add)`, and reverse on unmount without interrupting guest processes or disk state.
- **Persistent File Helper & Optional Reusable Shell (`pkg/runtime/helper_windows.go`)**:
  - **Zero-Spawn Small File I/O on Hyper-V**: In Hyper-V isolation (and non-`C:` paths in Process isolation), `ReadFile` / `WriteFile` lazily starts a single persistent PowerShell helper inside the container and exchanges framed requests over stdin/stdout pipes, eliminating the ~300–500 ms per-call `powershell.exe` + CLR cold start (automatically resetting and falling back to one-shot `Exec` on error).
  - **Optional Reusable Shell Sessions (`reuse_shell` / `--reuse-shell`)**: For consecutive `powershell`, `pwsh`, or `gitbash` commands without custom `stdin`/`env`/`user` overrides or streaming callbacks, reuses a lazy per-shell interpreter inside the container, isolating each command's stdout, stderr, and exit code with unique UUID sentinel lines; automatically terminates, resets, and falls back safely on timeout or interpreter exit.

### 3.3 Windows OS & Base Image Compatibility Matrix

When `--image` is not specified, LockAway selects the newest compatible `servercore` tag for the host OS build and isolation mode (see `pkg/runtime/compat.go`):

| Host Windows Version | Default Hyper-V Image | Default Process Image |
| :--- | :--- | :--- |
| Windows 11 24H2+ / Server 2025 | `servercore:ltsc2025` | `servercore:ltsc2025` |
| Windows 11 21H2–23H2 / Server 2022 | `servercore:ltsc2022` | `servercore:ltsc2022` |
| Windows 10 (1809–22H2) | `servercore:ltsc2019` | Unsupported (auto-defaults isolation to `hyperv`) |
| Windows 10 (1607) | `servercore:ltsc2016` | Unsupported |
| Windows Server 2019 | `servercore:ltsc2019` | `servercore:ltsc2019` |

If a compatible `lockaway/servercore-dev:latest` image is cached locally, it is preferred automatically at startup.

---

## 4. Lifecycle, Warm Pool & Naming Conventions

- **Identifiers (`env_id` / `name`)**:
  - Auto-generated ID format: `la-<16-hex-chars>`.
  - Optional custom `name`: `<= 64` chars, starts with ASCII letter/digit, allows `[a-zA-Z0-9._-]`, globally unique (case-insensitive). Every API/MCP call accepts either `id` or `name`.
- **Startup-Locked Isolation & Default Shell**: In `serve` and `mcp` modes, isolation is locked by `--isolation` (`LOCKAWAY_ISOLATION`) and per-request `isolation` fields are ignored. `--default-shell` (`LOCKAWAY_DEFAULT_SHELL`) sets the default interpreter (`powershell` / `pwsh` / `cmd` / `gitbash` (alias `bash`) / `raw`). `gitbash` encodes scripts in UTF-8 Base64 via `bash.exe --noprofile --norc -c "source <(printf %s <b64> | base64 -d)"` to faithfully preserve quotes, newlines, UTF-8, working directory, exit codes, and `stdin`.
- **Warm Pool Matching & Concurrent Refill**: Pre-warmed containers inherit the server's default image, isolation, GPU setting, resource limits, and default network policy (including `--net-mode`, domain/CIDR/port rules, and bandwidth caps). Matching requests (including semantically equivalent explicit `network_policy` / `enable_network`) claim from the pool immediately and trigger up to 4-way concurrent background refills; requests with `mounts` hit the pool via zero-downtime `DynamicMountHandle.MountDir` (falling back cleanly to cold creation if mount fails).
- **Fast Destroy**: Regular `Destroy` closes persistent helpers and calls HCS v2 `Terminate` directly (skipping the unnecessary 5-second graceful shutdown wait); only `ExportLayerTar` (during `bake`) retains a 30-second graceful `Shutdown` so Windows flushes registry hives cleanly.
- **Pause/Resume, Live Network Updates & Stats**:
  - **Pause / Resume**: Suspends/resumes compute systems via `HcsPauseComputeSystem` / `HcsResumeComputeSystem` (returning `409 Conflict` for new commands while paused).
  - **Live Network Policy Hot-Update**: `PATCH /api/v1/envs/{id}/network` atomically swaps DNS rules, kernel ACLs (preserving active port-forward allows), and outbound QoS caps without restarting the container.
  - **Live Stats**: `GET /api/v1/envs/{id}/stats` aggregates HCS v2 `Statistics` (plus UVM `Memory`) and `hcsshim.GetHNSEndpointStats`.
- **TTL & Async Destroy**:
  - `persistent` environments default to a 30-minute idle TTL (`ttl_seconds < 0` disables expiration); every exec, file, copy, mount, log, or port-forward operation refreshes `LastUsedAt` and `ExpiresAt`.
  - With `--async-destroy=true` (default), `DestroyEnv` unregisters immediately and tears down HCS + disk in the background; `Manager.Close` waits for all in-flight destroys to finish before exiting.

---

## 5. Fine-Grained Network Access Control (`pkg/netpolicy`)

Supports four modes: `allow_all` (default, full outbound access), `denylist`, `allowlist`, and `none` (completely offline, no virtual NIC).

### 5.1 Built-in DNS Interceptor

- Lazily started on the NAT gateway IP (`UDP:53` & `TCP:53`, e.g. `172.27.144.1:53`) whenever the policy is `allowlist` or configures `allow_domains`/`deny_domains`/`upstream_dns`, locking the container endpoint's `Dns.ServerList` to that gateway IP.
- Upstream DNS servers are auto-discovered from Windows registry `Tcpip\Parameters\Interfaces` (excluding loopback and the local NAT gateway), falling back to `223.5.5.5` / `8.8.8.8` / `1.1.1.1` unless overridden via `upstream_dns`.
- **TTL Cache, Dual-Upstream Racing & Concurrency Limiting**:
  - Bounded in-memory cache (max 2,048 entries keyed by `(upstreamSet, qname, qtype)`, TTL clamped to `[5s, 300s]`). Cache hits patch the 2-byte Transaction ID per query while still running per-container anti-DNS-rebinding checks and synchronous `allowlist` ACL opening.
  - Cache misses race the first 2 UDP upstreams concurrently (`1800ms` timeout), returning the fastest valid answer; the UDP listener caps concurrent handlers at 256 via a semaphore to shed DNS floods cleanly.
- **Anti-Bypass Guarantees**:
  - Supports exact and wildcard (`*.example.com`, matching apex and subdomains) domain matching; `deny_domains` always takes precedence over `allow_domains`.
  - **Anti-DNS-Rebinding**: Every upstream `A` answer IP is validated against `deny_cidrs`, private/loopback/link-local/metadata ranges (`block_private_net`), and host IPv4 addresses; any violation returns `REFUSED`.
  - **`AAAA` Suppression in `allowlist` Mode**: Because kernel ACLs govern IPv4 only, allowed domains' `AAAA` queries return empty `NOERROR` (NODATA) to prevent IPv6 stalls or bypasses; disallowed domains still receive `REFUSED`.
  - **Synchronous Dynamic ACL Opening**: In `allowlist` mode, validated IPv4 addresses are inserted into the container's kernel ACL (deduplicated) *before* replying to the container so the immediate `connect()` succeeds without races.

### 5.2 Kernel ACL Layers & Priority Tables

- **Process Isolation**: HCN v2 **`RuleTypeHost` (stateful WFP)**, Priority must be `>= 100` (lower value = higher priority):

| Priority | Direction | Rule |
| :--- | :--- | :--- |
| `140` | `In` & `Out` | Host port-forward allow (`<gwIP>/32 <-> containerPort/TCP`) |
| `150` | `Out` | Allow built-in DNS (`<gwIP>/32` UDP/TCP `53`) |
| `160` | `Out` | Block external DNS & DoT (`0.0.0.0/0` UDP/TCP `53`, TCP `853`) |
| `200` | `Out` | Explicit denies (`deny_cidrs`, `block_private_net`, `deny_ports`) |
| `300` | `Out` | Explicit allows (`allow_cidrs`, `allow_ports`, and dynamic `allowlist` IPs) |
| `500` | `Out` | Default catch-all (`Block 0.0.0.0/0` for `allowlist` or port-restricted policies; `Allow 0.0.0.0/0` otherwise) |

- **Hyper-V Isolation**: Because UVM guest stacks bypass host WFP, an **in-process persistent COM/WMI worker** (`WbemScripting.SWbemLocator` connected to `root\virtualization\v2`, zero `powershell.exe` spawn overhead, caching switch management service, default ACL/parameter templates, and port `__PATH` entries) applies **`Msvm_EthernetSwitchPortExtendedAclSettingData`** directly on the UVM switch port (`ElementName == EndpointID`):
  - **Higher Weight = higher priority** (`1..65500`, unique per direction);
  - `Allow` rules set `Stateful = true`; `Deny` rules set `Stateful = false` and `IdleSessionTimeout = 0`:

| Weight Band | Direction | Rule |
| :--- | :--- | :--- |
| `60000` down | `Inbound` | Stateful host port-forward allow (`<gwIP>/32 -> LocalPort/TCP`) |
| `60000–59999` | `Outbound` | Allow built-in DNS (`<gwIP>/32` UDP/TCP `53`) |
| `55000–54998` | `Outbound` | Block external DNS & DoT (`ANY` UDP/TCP `53`, TCP `853`) |
| `50000` down | `Outbound` | Explicit denies (`deny_cidrs`, `block_private_net`, `deny_ports`) |
| `40000` down | `Outbound` | Explicit allows & dynamic `allowlist` IPs |
| `100` (`101/102`) | `Outbound` | Default catch-all (`Deny ANY` for `allowlist`; stateful `Allow TCP/UDP` + `Allow ANY` for `denylist`) |

---

## 6. Path Normalization, Mounts & One-Time File/Folder Copy

- **Container Path Normalization (`NormalizeContainerFilePath`)**: Converts `/` to `\`, prefixes leading `\` (e.g. `/work/a.txt`) with `C:`, requires an absolute non-root drive path, and cleans `..` traversals.
- **Read-Only Mount Protection**: `MountSpec.ReadOnly = true` is enforced at both kernel/HCS layer (BindFilter / VSMB + MappedDirectory) and the file-write / copy-in API layer (`403 Forbidden`).
- **In-Memory Single-File Limits**: `ReadFile`/`WriteFile` default to `4 MiB` per read with a `64 MiB` hard cap.
- **One-Time Host ↔ Container Copy (No Two-Way Sync)**:
  - **Process Isolation**: Streams directly to/from the mounted container host volume (`\\?\Volume{GUID}\...`) with no size cap, skipping symlinks/reparse points.
  - **Hyper-V Isolation**: Single files `<= 8 MiB` use the direct file helper fast path; directories and large files attach a **transient VSMB share** (read-only for copy-in; isolated empty host temp dir for copy-out) and detach immediately via `defer`.

---

## 7. Async Processes, SSE Streaming, WebSockets & Port Forwarding

- **Log Ring Buffer & Broadcast Wakeup**: Each managed process owns a 4 MiB sliding `syncLogBuffer` tracking cumulative stdout/stderr byte offsets and broadcasting via channel close/recreate (zero polling), supporting concurrent SSE/WebSocket subscribers and offset resume. Exited process buffers older than 10 minutes without active subscribers are pruned, and exited history is capped at 64 entries per container.
- **Process Handle Safety & Tree Cleanup**: `hcsv2.Process` serializes `Kill`, `CloseStdin`, `ResizeConsole`, and `Close` under a mutex (zeroing handles on close); `KillProcess` runs `taskkill.exe /F /T /PID <pid>` before terminating the root process.
- **WebSocket Bidirectional I/O & ConPTY**:
  - `/api/v1/envs/{id}/exec/ws` runs an ephemeral interactive process (pipe or `EmulateConsole: true` ConPTY) and kills it on disconnect.
  - `/api/v1/envs/{id}/processes/{proc_id}/ws` attaches to any background process with offset replay, live output, stdin (text/Base64/raw binary), `eof`, `resize`, and `kill`; **disconnecting detaches without killing the background process**.
- **Host TCP Port Forwarding**: Implemented as a host-side Go TCP reverse proxy (`127.0.0.1:<ephemeral>` → `<containerIP>:<containerPort>`), avoiding WinNAT loopback limitations and automatically opening the kernel ACL via `AllowHostPortForward`.

---

## 8. HCS v2 & HCN Resource Limits

Global defaults can be configured at daemon startup (`--memory-mb`, `--cpus`, `--cpu-max`, `--cpu-weight`, `--scratch-gb`, `--storage-iops-max`, `--storage-bandwidth-max`, `--net-bandwidth-max`) and overridden per `CreateEnv` / `RunEphemeral`:

| Resource | Field & Unit | Process Isolation Mapping | Hyper-V Isolation Mapping |
| :--- | :--- | :--- | :--- |
| Memory Cap | `memory_mb` (MiB) | `Container.Memory.SizeInMB` | `VirtualMachine.ComputeTopology.Memory.SizeInMB` (+256 MiB UVM overhead) & `Container.Memory.SizeInMB` |
| CPU Count | `cpu_count` (cores) | `Container.Processor.Count` | `VirtualMachine.ComputeTopology.Processor.Count` & `Container.Processor.Count` |
| CPU Cap | `cpu_maximum` (`1..10000`, `10000` = 100%) | `Container.Processor.Maximum` | `VirtualMachine.ComputeTopology.Processor.Limit = cpu_maximum * 10` (`1..100000` UVM scale) |
| CPU Weight | `cpu_weight` (`1..10000`) | `Container.Processor.Weight` | `VirtualMachine.ComputeTopology.Processor.Weight` |
| Writable Disk | `scratch_size_gb` (GiB) | `ExpandScratchSize` | `ExpandScratchSize` |
| Disk IOPS | `storage_iops_max` (IOPS) | `Container.Storage.QoS.IopsMaximum` | `VirtualMachine.StorageQoS.IopsMaximum` |
| Disk Throughput | `storage_bandwidth_max` (bytes/sec) | `Container.Storage.QoS.BandwidthMaximum` | `VirtualMachine.StorageQoS.BandwidthMaximum` |
| Outbound Bandwidth | `network_bandwidth_max` / `network_policy.max_outbound_bandwidth_bytes` (bytes/sec) | HCN `EndpointPolicy{Type: "QOS"}` (`MaximumOutgoingBandwidthInBytes`) | HCN `EndpointPolicy{Type: "QOS"}` (`MaximumOutgoingBandwidthInBytes`) |

- **Process Isolation CPU Constraint**: Per Windows Job Object / HCS v2 rules, `cpu_count`, `cpu_maximum`, and `cpu_weight` are mutually exclusive in `process` isolation (`400 Bad Request` if combined), whereas `hyperv` isolation allows combining all three.

---

## 9. Persistent Windows Service, Local Access Control, Log Rotation & YAML Configs

Because Windows HCS (`vmcompute.dll`) and HCN require Administrator/`LocalSystem` privileges, LockAway provides a **Windows Service (SCM) + dual-layer local access control + transparent non-admin client proxy**:

- **One-Time Admin Install (`lockaway service install`)**: Registers `lockaway.exe serve ...` as an auto-starting `LocalSystem` Windows Service (with 5s/10s/30s crash recovery) and writes non-sensitive discovery metadata (`pipe`, `url`, `data_dir`, `token_required` — never plaintext tokens) to `%ProgramData%\LockAway\service.json`.
- **Automatic `service.log` Rotation (`pkg/logrotate`)**: Service logs write to `<data-dir>\service.log` and automatically rotate at `--log-max-mb` (default `10 MiB`), retaining `--log-max-backups` (default `3`) archives.
- **Dual-Layer Local Access Control**:
  1. **Kernel DACL-Protected Named Pipe (`pkg/netpipe`)**: Enables `\\.\pipe\lockaway` by default with SDDL granting Full Control to `LocalSystem` (`SY`) and `Administrators` (`BA`), and Read/Write only to `--pipe-users` (defaulting to local interactive users `IU`, denying network/anonymous/non-interactive accounts). Combining with `--addr none` disables TCP entirely.
  2. **Host Path Allowlist (`--allowed-host-roots` / `--disable-host-mounts`)**: Enforced uniformly in `Manager` across mounts and host ↔ container copies using `EvalSymlinks` on the longest existing ancestor prefix to block symlink/junction escapes (`403 Forbidden`).
- **YAML Configurations (`pkg/config`)**:
  - **Server Config (`--config lockaway.yaml`)**: Unified config for `serve`, `service install`, and `mcp` (overridable by explicit CLI flags).
  - **Declarative Container Spec (`-f sandbox.yaml`)**: Used by `lockaway create -f` and `lockaway run -f`, including auto-started `processes` and `ports`.
- **Non-Admin Daily Operations**: All CLI ops (`create`, `ps`, `inspect`, `stats`, `exec`, `attach`, `rm`, `run`, `pull`, `bake`, `mcp`) and Go SDK (`sdk.NewClient("\\\\.\\pipe\\lockaway")`) auto-discover and connect over the Named Pipe without Administrator privileges; `lockaway attach <env>` enables native Windows Console VT raw mode with automatic terminal resize sync.
