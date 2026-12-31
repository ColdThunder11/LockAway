package types

import (
	"fmt"
	"strings"
	"time"
)

const (
	// DefaultBaseImage is the upstream Windows Server Core base image.
	DefaultBaseImage = "mcr.microsoft.com/windows/servercore:ltsc2022"
	// DefaultDevImage is the default baked local dev image containing python+uv, node+pnpm, dotnet, git, go, pwsh, java.
	DefaultDevImage = "lockaway/servercore-dev:latest"
	// DefaultImage is kept as an alias to DefaultBaseImage for pull/bake defaults.
	DefaultImage = DefaultBaseImage
)

// IsolationMode controls the Windows container isolation boundary in HCS.
type IsolationMode string

const (
	// IsolationProcess runs the container in a Windows Server Silo sharing the host kernel.
	IsolationProcess IsolationMode = "process"
	// IsolationHyperV runs the container inside an isolated Hyper-V Utility VM.
	IsolationHyperV IsolationMode = "hyperv"
)

// Validate verifies the isolation mode is supported.
func (m IsolationMode) Validate() error {
	switch m {
	case IsolationProcess, IsolationHyperV:
		return nil
	default:
		return fmt.Errorf("unsupported isolation mode %q (expected %q or %q)", m, IsolationProcess, IsolationHyperV)
	}
}

// LifecycleMode controls whether an environment persists across calls or is destroyed automatically.
type LifecycleMode string

const (
	// LifecyclePersistent keeps the environment alive until explicitly destroyed or its idle TTL expires.
	LifecyclePersistent LifecycleMode = "persistent"
	// LifecycleEphemeral marks the environment for automatic destruction after execution completes.
	LifecycleEphemeral LifecycleMode = "ephemeral"
)

// Validate verifies the lifecycle mode is supported.
func (m LifecycleMode) Validate() error {
	switch m {
	case LifecyclePersistent, LifecycleEphemeral:
		return nil
	default:
		return fmt.Errorf("unsupported lifecycle mode %q (expected %q or %q)", m, LifecyclePersistent, LifecycleEphemeral)
	}
}

// ShellType identifies how a command string is invoked inside the container.
type ShellType string

const (
	ShellPowerShell ShellType = "powershell"
	ShellPwsh       ShellType = "pwsh"
	ShellCmd        ShellType = "cmd"
	ShellGitBash    ShellType = "gitbash"
	ShellRaw        ShellType = "raw"
)

// Validate verifies the shell type is supported.
func (s ShellType) Validate() error {
	switch s {
	case ShellPowerShell, ShellPwsh, ShellCmd, ShellGitBash, ShellRaw:
		return nil
	default:
		return fmt.Errorf("unsupported shell %q (expected %q, %q, %q, %q, or %q)", s, ShellPowerShell, ShellPwsh, ShellCmd, ShellGitBash, ShellRaw)
	}
}

// EnvStatus represents the current runtime state of a sandbox environment.
type EnvStatus string

const (
	StatusCreating  EnvStatus = "creating"
	StatusRunning   EnvStatus = "running"
	StatusPaused    EnvStatus = "paused"
	StatusDestroyed EnvStatus = "destroyed"
	StatusFailed    EnvStatus = "failed"
)

// NetworkMode selects the container's outbound network access control policy.
type NetworkMode string

const (
	NetworkModeNone      NetworkMode = "none"      // Completely offline (no virtual NIC attached)
	NetworkModeAllowAll  NetworkMode = "allow_all" // Full outbound network access
	NetworkModeDenylist  NetworkMode = "denylist"  // Allow outbound except denied domains / CIDRs / ports
	NetworkModeAllowlist NetworkMode = "allowlist" // Block all outbound except allowed domains / CIDRs / ports
)

// Validate checks whether the NetworkMode is recognized.
func (m NetworkMode) Validate() error {
	switch m {
	case "", NetworkModeNone, NetworkModeAllowAll, NetworkModeDenylist, NetworkModeAllowlist:
		return nil
	default:
		return fmt.Errorf("unsupported network mode %q (expected none, allow_all, denylist, or allowlist)", m)
	}
}

// NetworkPolicy configures fine-grained per-container egress filtering enforced by
// Windows HCN v2 Endpoint ACLs (VFP) and LockAway's built-in DNS interceptor.
type NetworkPolicy struct {
	Mode            NetworkMode `json:"mode,omitempty"`
	AllowDomains    []string    `json:"allow_domains,omitempty"`     // Exact or wildcard (e.g. "github.com", "*.github.com")
	DenyDomains     []string    `json:"deny_domains,omitempty"`      // Exact or wildcard
	AllowCIDRs      []string    `json:"allow_cidrs,omitempty"`       // IPv4 address or CIDR (e.g. "1.1.1.1", "93.184.216.0/24")
	DenyCIDRs       []string    `json:"deny_cidrs,omitempty"`        // IPv4 address or CIDR
	AllowPorts      []uint16    `json:"allow_ports,omitempty"`       // Optional remote TCP/UDP port allowlist
	DenyPorts       []uint16    `json:"deny_ports,omitempty"`        // Optional remote TCP/UDP port denylist
	BlockPrivateNet           bool     `json:"block_private_net,omitempty"`           // Block RFC1918, link-local, loopback & host IPs (anti-SSRF)
	UpstreamDNS               []string `json:"upstream_dns,omitempty"`                // Optional custom upstream DNS servers (ip or ip:port)
	MaxOutboundBandwidthBytes uint64   `json:"max_outbound_bandwidth_bytes,omitempty"` // Optional HCN QOS outbound bandwidth cap in bytes/sec
}

// MountSpec maps a host directory into a container path.
type MountSpec struct {
	HostPath      string `json:"host_path"`
	ContainerPath string `json:"container_path"`
	ReadOnly      bool   `json:"read_only,omitempty"`
}

// CreateEnvRequest configures a new isolated Windows container environment.
type CreateEnvRequest struct {
	// Name is an optional human-friendly label for the environment.
	Name string `json:"name,omitempty"`
	// Image is the OCI image reference (defaults to mcr.microsoft.com/windows/servercore:ltsc2022).
	Image string `json:"image,omitempty"`
	// Isolation selects "process" or "hyperv" isolation (defaults to manager's default).
	Isolation IsolationMode `json:"isolation,omitempty"`
	// Lifecycle selects "persistent" or "ephemeral" (defaults to "persistent").
	Lifecycle LifecycleMode `json:"lifecycle,omitempty"`
	// TTLSeconds is an optional idle timeout in seconds for persistent environments (0 = manager default, <0 = no expiry).
	TTLSeconds int `json:"ttl_seconds,omitempty"`
	// MemoryMB sets the maximum memory limit in MiB (0 = default).
	MemoryMB int64 `json:"memory_mb,omitempty"`
	// CPUCount sets the number of virtual processors (0 = default).
	CPUCount uint32 `json:"cpu_count,omitempty"`
	// CPUMaximum caps CPU usage on a 1..10000 scale (10000 = 100%, e.g. 5000 = 50%; mutually exclusive with cpu_count/cpu_weight in Process isolation).
	CPUMaximum int32 `json:"cpu_maximum,omitempty"`
	// CPUWeight sets relative CPU scheduling weight on a 1..10000 scale (mutually exclusive with cpu_count/cpu_maximum in Process isolation).
	CPUWeight int32 `json:"cpu_weight,omitempty"`
	// Hostname overrides the hostname inside the container.
	Hostname string `json:"hostname,omitempty"`
	// WorkDir sets the default working directory inside the container (defaults to C:\).
	WorkDir string `json:"workdir,omitempty"`
	// Env sets default environment variables for commands executed in this environment.
	Env map[string]string `json:"env,omitempty"`
	// Mounts binds host directories into the container.
	Mounts []MountSpec `json:"mounts,omitempty"`
	// ScratchSizeGB optionally expands the writable container layer size in GiB.
	ScratchSizeGB uint64 `json:"scratch_size_gb,omitempty"`
	// StorageIOPSMax caps container disk IOPS via HCS v2 StorageQoS (0 = unlimited).
	StorageIOPSMax int32 `json:"storage_iops_max,omitempty"`
	// StorageBandwidthMax caps container disk throughput in bytes/sec via HCS v2 StorageQoS (0 = unlimited).
	StorageBandwidthMax int32 `json:"storage_bandwidth_max,omitempty"`
	// NetworkBandwidthMax caps outbound network bandwidth in bytes/sec via HCN QosPolicySetting (0 = unlimited).
	NetworkBandwidthMax uint64 `json:"network_bandwidth_max,omitempty"`
	// EnableNetwork attaches the container to an HNS network if configured (shorthand for network_policy.mode="allow_all").
	EnableNetwork bool `json:"enable_network,omitempty"`
	// NetworkPolicy configures fine-grained network access control (none | allow_all | denylist | allowlist).
	NetworkPolicy *NetworkPolicy `json:"network_policy,omitempty"`
	// EnableGPU maps host WDDM GPU adapters into the container via HCS v2 AssignedDevices (Process isolation).
	EnableGPU bool `json:"enable_gpu,omitempty"`
	// GPUDeviceIDs optionally restricts GPU mapping to specific device instance location paths.
	GPUDeviceIDs []string `json:"gpu_device_ids,omitempty"`
}

// EnvInfo describes an active or tracked container environment.
type EnvInfo struct {
	ID           string            `json:"id"`
	Name         string            `json:"name,omitempty"`
	Image        string            `json:"image"`
	Isolation    IsolationMode     `json:"isolation"`
	Lifecycle    LifecycleMode     `json:"lifecycle"`
	Status       EnvStatus         `json:"status"`
	Hostname     string            `json:"hostname"`
	WorkDir      string            `json:"workdir"`
	MemoryMB            int64             `json:"memory_mb,omitempty"`
	CPUCount            uint32            `json:"cpu_count,omitempty"`
	CPUMaximum          int32             `json:"cpu_maximum,omitempty"`
	CPUWeight           int32             `json:"cpu_weight,omitempty"`
	ScratchSizeGB       uint64            `json:"scratch_size_gb,omitempty"`
	StorageIOPSMax      int32             `json:"storage_iops_max,omitempty"`
	StorageBandwidthMax int32             `json:"storage_bandwidth_max,omitempty"`
	NetworkBandwidthMax uint64            `json:"network_bandwidth_max,omitempty"`
	TTLSeconds          int               `json:"ttl_seconds,omitempty"`
	CreatedAt    time.Time         `json:"created_at"`
	LastUsedAt   time.Time         `json:"last_used_at"`
	ExpiresAt    *time.Time        `json:"expires_at,omitempty"`
	ExecCount    int64             `json:"exec_count"`
	DefaultEnv   map[string]string `json:"env,omitempty"`
	Mounts        []MountSpec       `json:"mounts,omitempty"`
	NetworkPolicy *NetworkPolicy    `json:"network_policy,omitempty"`
	ContainerIP   string            `json:"container_ip,omitempty"`
	PortForwards  []PortForwardInfo `json:"port_forwards,omitempty"`
	EnableGPU     bool              `json:"enable_gpu,omitempty"`
	FromWarmPool bool              `json:"from_warm_pool,omitempty"`
	LastError    string            `json:"last_error,omitempty"`
}

// ExecRequest specifies a shell command to execute inside an environment.
type ExecRequest struct {
	// Command is the shell command or script to execute.
	Command string `json:"command"`
	// Shell chooses "powershell" (5.1), "pwsh" (PowerShell 7), "cmd", "gitbash" (alias "bash"), or "raw".
	Shell ShellType `json:"shell,omitempty"`
	// WorkDir overrides the environment's default working directory for this command.
	WorkDir string `json:"workdir,omitempty"`
	// Env adds or overrides environment variables for this command.
	Env map[string]string `json:"env,omitempty"`
	// Stdin optionally provides standard input content to the process.
	Stdin string `json:"stdin,omitempty"`
	// TimeoutSeconds sets the execution timeout (0 = manager default, e.g. 120s).
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// DestroyAfter, when true, immediately destroys the environment after execution finishes.
	DestroyAfter bool `json:"destroy_after,omitempty"`
	// ReuseShell, when true, executes the command inside a lazy persistent shell process inside the
	// container to avoid per-call shell/CLR startup latency (when stdin/user/env are not overridden).
	ReuseShell bool `json:"reuse_shell,omitempty"`
	// User optionally overrides the Windows user account inside the container (e.g. ContainerAdministrator).
	User string `json:"user,omitempty"`
}

// ExecResult contains the captured result of a container shell execution.
type ExecResult struct {
	EnvID      string `json:"env_id"`
	EnvName    string `json:"env_name,omitempty"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	ExitCode   int    `json:"exit_code"`
	TimedOut   bool   `json:"timed_out"`
	Truncated  bool   `json:"truncated,omitempty"`
	DurationMS int64  `json:"duration_ms"`
	Destroyed  bool   `json:"destroyed"`
}

// RunEphemeralRequest creates a temporary isolated environment, runs one command, and destroys it.
type RunEphemeralRequest struct {
	Image          string            `json:"image,omitempty"`
	Isolation      IsolationMode     `json:"isolation,omitempty"`
	Command        string            `json:"command"`
	Shell          ShellType         `json:"shell,omitempty"`
	WorkDir        string            `json:"workdir,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Stdin          string            `json:"stdin,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
	MemoryMB            int64             `json:"memory_mb,omitempty"`
	CPUCount            uint32            `json:"cpu_count,omitempty"`
	CPUMaximum          int32             `json:"cpu_maximum,omitempty"`
	CPUWeight           int32             `json:"cpu_weight,omitempty"`
	ScratchSizeGB       uint64            `json:"scratch_size_gb,omitempty"`
	StorageIOPSMax      int32             `json:"storage_iops_max,omitempty"`
	StorageBandwidthMax int32             `json:"storage_bandwidth_max,omitempty"`
	NetworkBandwidthMax uint64            `json:"network_bandwidth_max,omitempty"`
	Mounts              []MountSpec       `json:"mounts,omitempty"`
	User           string            `json:"user,omitempty"`
	EnableNetwork  bool              `json:"enable_network,omitempty"`
	NetworkPolicy  *NetworkPolicy    `json:"network_policy,omitempty"`
	EnableGPU      bool              `json:"enable_gpu,omitempty"`
	GPUDeviceIDs   []string          `json:"gpu_device_ids,omitempty"`
}

// ImageInfo describes a locally unpacked Windows OCI image stored on disk.
type ImageInfo struct {
	Reference     string    `json:"reference"`
	Digest        string    `json:"digest"`
	BaseImage     string    `json:"base_image,omitempty"`
	Tools         []string  `json:"tools,omitempty"`
	OSVersion     string    `json:"os_version,omitempty"`
	Architecture  string    `json:"architecture,omitempty"`
	LayerFormat   string    `json:"layer_format,omitempty"` // "wcifs" or "cimfs"
	LayerPaths    []string  `json:"layer_paths"`            // Ordered top-to-bottom as required by Windows HCS.
	CimPath       string    `json:"cim_path,omitempty"`     // Forked CimFS .cim path for fast HCS v2 UnionFS mounts.
	CimMetaPaths  []string  `json:"cim_meta_paths,omitempty"`
	UtilityVMPath string    `json:"utility_vm_path,omitempty"`
	SizeBytes     int64     `json:"size_bytes"`
	PulledAt      time.Time `json:"pulled_at"`
}

// MountDirRequest dynamically mounts a host directory into an existing environment.
type MountDirRequest struct {
	HostPath      string `json:"host_path"`
	ContainerPath string `json:"container_path"`
	ReadOnly      bool   `json:"read_only,omitempty"`
}

// UnmountDirRequest dynamically unmounts a previously mounted directory from an existing environment.
type UnmountDirRequest struct {
	ContainerPath string `json:"container_path"`
}

// MountDirResult describes the updated mount list of an environment.
type MountDirResult struct {
	EnvID   string      `json:"env_id"`
	EnvName string      `json:"env_name,omitempty"`
	Mounts  []MountSpec `json:"mounts"`
}

// PullImageRequest triggers pulling and unpacking a Windows OCI image into the local store.
type PullImageRequest struct {
	Reference string `json:"reference"`
	Force     bool   `json:"force,omitempty"`
}

// WriteFileRequest puts a text or binary (base64) file onto a container's disk.
type WriteFileRequest struct {
	// Path is the destination path inside the container (e.g. C:\work\app.py).
	Path string `json:"path"`
	// Content holds UTF-8 text content (used when ContentBase64 is empty).
	Content string `json:"content,omitempty"`
	// ContentBase64 holds Base64-encoded raw bytes (takes precedence over Content for binary files).
	ContentBase64 string `json:"content_base64,omitempty"`
	// Append appends to an existing file instead of overwriting it.
	Append bool `json:"append,omitempty"`
}

// WriteFileResult describes a completed file write inside a container.
type WriteFileResult struct {
	EnvID        string `json:"env_id"`
	EnvName      string `json:"env_name,omitempty"`
	Path         string `json:"path"`
	BytesWritten int64  `json:"bytes_written"`
}

// ReadFileRequest reads a text or binary file from a container's disk.
type ReadFileRequest struct {
	// Path is the source path inside the container (e.g. C:\work\result.txt).
	Path string `json:"path"`
	// Encoding controls output representation: "auto" (default), "utf8", or "base64".
	Encoding string `json:"encoding,omitempty"`
	// Offset optionally skips the first N bytes when reading.
	Offset int64 `json:"offset,omitempty"`
	// MaxBytes caps the number of bytes returned (0 = default 4 MiB).
	MaxBytes int64 `json:"max_bytes,omitempty"`
}

// ReadFileResult contains the contents and metadata of a file read from a container.
type ReadFileResult struct {
	EnvID         string `json:"env_id"`
	EnvName       string `json:"env_name,omitempty"`
	Path          string `json:"path"`
	SizeBytes     int64  `json:"size_bytes"`
	Encoding      string `json:"encoding"`
	Content       string `json:"content,omitempty"`
	ContentBase64 string `json:"content_base64,omitempty"`
	IsBinary      bool   `json:"is_binary"`
	Truncated     bool   `json:"truncated,omitempty"`
}

// CopyToEnvRequest performs a one-time copy of a host file or directory into a running container
// without creating a persistent bind mount or two-way synchronization.
type CopyToEnvRequest struct {
	HostPath      string `json:"host_path"`
	ContainerPath string `json:"container_path"`
}

// CopyToEnvResult reports the outcome of a one-time host-to-container copy operation.
type CopyToEnvResult struct {
	EnvID         string `json:"env_id"`
	EnvName       string `json:"env_name,omitempty"`
	HostPath      string `json:"host_path"`
	ContainerPath string `json:"container_path"`
	IsDir         bool   `json:"is_dir"`
	FilesCopied   int    `json:"files_copied"`
	BytesCopied   int64  `json:"bytes_copied"`
}

// CopyFromEnvRequest performs a one-time copy of a container file or directory out to the host
// without creating a persistent bind mount or two-way synchronization.
type CopyFromEnvRequest struct {
	ContainerPath string `json:"container_path"`
	HostPath      string `json:"host_path"`
}

// CopyFromEnvResult reports the outcome of a one-time container-to-host copy operation.
type CopyFromEnvResult struct {
	EnvID         string `json:"env_id"`
	EnvName       string `json:"env_name,omitempty"`
	ContainerPath string `json:"container_path"`
	HostPath      string `json:"host_path"`
	IsDir         bool   `json:"is_dir"`
	FilesCopied   int    `json:"files_copied"`
	BytesCopied   int64  `json:"bytes_copied"`
}

// ProcessStatus represents the lifecycle state of an async or background container process.
type ProcessStatus string

const (
	ProcessRunning  ProcessStatus = "running"
	ProcessExited   ProcessStatus = "exited"
	ProcessKilled   ProcessStatus = "killed"
	ProcessTimedOut ProcessStatus = "timed_out"
)

// StartProcessRequest launches a non-blocking async command or background daemon inside an environment.
type StartProcessRequest struct {
	// Name is an optional friendly label for the background process (e.g. "web-server").
	Name string `json:"name,omitempty"`
	// Command is the shell command or script to run asynchronously.
	Command string `json:"command"`
	// Shell selects "powershell" (5.1), "pwsh" (PowerShell 7), "cmd", "gitbash" (alias "bash"), or "raw".
	Shell ShellType `json:"shell,omitempty"`
	// WorkDir overrides the environment default working directory.
	WorkDir string `json:"workdir,omitempty"`
	// Env sets per-process environment variables.
	Env map[string]string `json:"env,omitempty"`
	// Stdin optionally provides initial standard input before closing stdin.
	Stdin string `json:"stdin,omitempty"`
	// User optionally overrides the Windows user account inside the container.
	User string `json:"user,omitempty"`
	// TimeoutSeconds optionally bounds runtime (0 = unlimited, ideal for background daemons).
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
	// Interactive keeps stdin open even if Stdin is provided (required for feeding interactive input later).
	Interactive bool `json:"interactive,omitempty"`
	// TTY enables Windows console emulation (ConPTY/conhost) with merged stdout/stderr and resize support.
	TTY bool `json:"tty,omitempty"`
	// Cols sets initial console width when TTY is true (defaults to 120).
	Cols uint16 `json:"cols,omitempty"`
	// Rows sets initial console height when TTY is true (defaults to 30).
	Rows uint16 `json:"rows,omitempty"`
}

// ProcessInfo describes a managed async or background process inside a container environment.
type ProcessInfo struct {
	ID         string        `json:"id"`
	Name       string        `json:"name,omitempty"`
	EnvID      string        `json:"env_id"`
	EnvName    string        `json:"env_name,omitempty"`
	PID        uint32        `json:"pid"`
	Command    string        `json:"command"`
	Shell      ShellType     `json:"shell"`
	WorkDir    string        `json:"workdir"`
	Status     ProcessStatus `json:"status"`
	ExitCode   int           `json:"exit_code"`
	StartedAt  time.Time     `json:"started_at"`
	FinishedAt *time.Time    `json:"finished_at,omitempty"`
	DurationMS int64         `json:"duration_ms"`
}

// ProcessLogsRequest queries status and incremental stdout/stderr logs for a managed process.
type ProcessLogsRequest struct {
	// StdoutOffset returns stdout bytes starting at this byte offset (0 = from start of buffer).
	StdoutOffset int64 `json:"stdout_offset,omitempty"`
	// StderrOffset returns stderr bytes starting at this byte offset (0 = from start of buffer).
	StderrOffset int64 `json:"stderr_offset,omitempty"`
	// WaitSeconds optionally long-polls up to N seconds (max 60) for the process to exit before returning.
	WaitSeconds int `json:"wait_seconds,omitempty"`
}

// ProcessLogsResult returns current process metadata along with incremental stdout/stderr output.
type ProcessLogsResult struct {
	Process          ProcessInfo `json:"process"`
	Stdout           string      `json:"stdout"`
	Stderr           string      `json:"stderr"`
	NextStdoutOffset int64       `json:"next_stdout_offset"`
	NextStderrOffset int64       `json:"next_stderr_offset"`
	StdoutTotalBytes int64       `json:"stdout_total_bytes"`
	StderrTotalBytes int64       `json:"stderr_total_bytes"`
	StdoutTruncated  bool        `json:"stdout_truncated,omitempty"`
	StderrTruncated  bool        `json:"stderr_truncated,omitempty"`
}

// PortForwardRequest exposes a container TCP port on the host via a managed reverse proxy.
type PortForwardRequest struct {
	// ContainerPort is the target TCP port inside the container (1..65535).
	ContainerPort uint16 `json:"container_port"`
	// HostPort is the desired host listen port (0 = auto-assign a free ephemeral port).
	HostPort uint16 `json:"host_port,omitempty"`
	// HostIP is the host bind address (defaults to "127.0.0.1" for safe local-only preview).
	HostIP string `json:"host_ip,omitempty"`
	// Protocol is the transport protocol ("tcp", default).
	Protocol string `json:"protocol,omitempty"`
}

// PortForwardInfo describes an active host-to-container port forward.
type PortForwardInfo struct {
	ID            string    `json:"id"`
	EnvID         string    `json:"env_id"`
	EnvName       string    `json:"env_name,omitempty"`
	HostIP        string    `json:"host_ip"`
	HostPort      uint16    `json:"host_port"`
	ContainerIP   string    `json:"container_ip"`
	ContainerPort uint16    `json:"container_port"`
	Protocol      string    `json:"protocol"`
	ListenAddr    string    `json:"listen_addr"`
	CreatedAt     time.Time `json:"created_at"`
}

// EnvStats reports live HCS v2 and HNS resource utilization metrics for a container environment.
type EnvStats struct {
	EnvID              string           `json:"env_id"`
	EnvName            string           `json:"env_name,omitempty"`
	Isolation          IsolationMode    `json:"isolation"`
	Status             EnvStatus        `json:"status"`
	HCSState           string           `json:"hcs_state,omitempty"`
	Timestamp          time.Time        `json:"timestamp"`
	ContainerStartTime *time.Time       `json:"container_start_time,omitempty"`
	UptimeMS           int64            `json:"uptime_ms,omitempty"`
	CPU                *EnvCPUStats     `json:"cpu,omitempty"`
	Memory             *EnvMemoryStats  `json:"memory,omitempty"`
	Storage            *EnvStorageStats `json:"storage,omitempty"`
	Network            *EnvNetworkStats `json:"network,omitempty"`
}

// EnvCPUStats reports cumulative container CPU execution time in milliseconds.
type EnvCPUStats struct {
	TotalRuntimeMS  int64  `json:"total_runtime_ms"`
	UserRuntimeMS   int64  `json:"user_runtime_ms"`
	KernelRuntimeMS int64  `json:"kernel_runtime_ms"`
	Total100ns      uint64 `json:"total_100ns"`
}

// EnvMemoryStats reports live container (and optional UVM) memory usage in bytes / MiB.
type EnvMemoryStats struct {
	CommitBytes            uint64 `json:"commit_bytes"`
	CommitPeakBytes        uint64 `json:"commit_peak_bytes"`
	PrivateWorkingSetBytes uint64 `json:"private_working_set_bytes"`
	VMAssignedMB           uint64 `json:"vm_assigned_mb,omitempty"`
	VMAvailableMB          int32  `json:"vm_available_mb,omitempty"`
}

// EnvStorageStats reports cumulative disk I/O read/write counts and bytes.
type EnvStorageStats struct {
	ReadCount  uint64 `json:"read_count"`
	ReadBytes  uint64 `json:"read_bytes"`
	WriteCount uint64 `json:"write_count"`
	WriteBytes uint64 `json:"write_bytes"`
}

// EnvNetworkStats reports cumulative HCN/HNS endpoint network counters.
type EnvNetworkStats struct {
	EndpointID             string `json:"endpoint_id,omitempty"`
	BytesReceived          uint64 `json:"bytes_received"`
	BytesSent              uint64 `json:"bytes_sent"`
	PacketsReceived        uint64 `json:"packets_received"`
	PacketsSent            uint64 `json:"packets_sent"`
	DroppedPacketsIncoming uint64 `json:"dropped_packets_incoming"`
	DroppedPacketsOutgoing uint64 `json:"dropped_packets_outgoing"`
}

// StreamEvent represents a single real-time Server-Sent Event (SSE) payload pushed by
// POST /api/v1/envs/{id}/exec/stream or GET /api/v1/envs/{id}/processes/{proc_id}/stream.
type StreamEvent struct {
	// Type is one of: "stdout", "stderr", "exit", "result", or "error".
	Type string `json:"type"`
	// Data holds the raw text chunk when Type is "stdout" or "stderr".
	Data string `json:"data,omitempty"`
	// Offset holds the next cumulative byte offset after Data (for process stream resume).
	Offset int64 `json:"offset,omitempty"`
	// Process holds final process metadata when Type is "exit" (process stream).
	Process *ProcessInfo `json:"process,omitempty"`
	// Result holds final command execution summary when Type is "result" (exec stream).
	Result *ExecResult `json:"result,omitempty"`
	// Error holds an error message when Type is "error".
	Error string `json:"error,omitempty"`
}

// ProcessStdinRequest writes interactive input to a running background process's stdin pipe.
type ProcessStdinRequest struct {
	// Data holds UTF-8 text to write to stdin (ignored if DataBase64 is provided).
	Data string `json:"data,omitempty"`
	// DataBase64 holds Base64-encoded raw bytes to write to stdin.
	DataBase64 string `json:"data_base64,omitempty"`
	// CloseStdin closes stdin after writing Data so readers observe EOF.
	CloseStdin bool `json:"close_stdin,omitempty"`
}

// ProcessStdinResult reports the outcome of writing to a process's stdin pipe.
type ProcessStdinResult struct {
	EnvID        string `json:"env_id"`
	EnvName      string `json:"env_name,omitempty"`
	ProcID       string `json:"proc_id"`
	BytesWritten int    `json:"bytes_written"`
	StdinClosed  bool   `json:"stdin_closed"`
}

// WSClientMessage is a JSON control/input frame sent by a WebSocket client to
// /api/v1/envs/{id}/exec/ws or /api/v1/envs/{id}/processes/{proc_id}/ws.
// Raw WebSocket binary frames are also accepted and written directly to stdin.
type WSClientMessage struct {
	// Type is one of: "start" (exec/ws only), "stdin", "stdin_base64", "eof", "resize", "kill", "ping".
	Type string `json:"type"`
	// Data holds UTF-8 text (for "stdin") or Base64 bytes (for "stdin_base64").
	Data string `json:"data,omitempty"`

	// Fields used when Type == "start" on /exec/ws:
	Command        string            `json:"command,omitempty"`
	Shell          ShellType         `json:"shell,omitempty"`
	WorkDir        string            `json:"workdir,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	User           string            `json:"user,omitempty"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
	DestroyAfter   bool              `json:"destroy_after,omitempty"`
	TTY            bool              `json:"tty,omitempty"`

	// Console dimensions (used for "start" with tty=true and for "resize"):
	Cols uint16 `json:"cols,omitempty"`
	Rows uint16 `json:"rows,omitempty"`
}

// WSServerMessage is a JSON frame pushed from server to WebSocket client.
type WSServerMessage struct {
	// Type is one of: "started", "stdout", "stderr", "exit", "result", "pong", "error".
	Type    string       `json:"type"`
	Data    string       `json:"data,omitempty"`
	Offset  int64        `json:"offset,omitempty"`
	Process *ProcessInfo `json:"process,omitempty"`
	Result  *ExecResult  `json:"result,omitempty"`
	Error   string       `json:"error,omitempty"`
}

// ToolRecipeInfo describes a built-in dev tool that can be baked into a base Windows image.
type ToolRecipeInfo struct {
	Name           string `json:"name"`
	DefaultVersion string `json:"default_version"`
	Description    string `json:"description"`
	InstallDir     string `json:"install_dir"`
	VerifyCommand  string `json:"verify_command"`
}

// BakeImageRequest creates a reusable read-only derived Windows HCS image layer
// with selected development tools (e.g. python, node, dotnet, git, go) pre-installed.
type BakeImageRequest struct {
	// BaseImage is the parent image to build upon (defaults to manager default servercore image).
	BaseImage string `json:"base_image,omitempty"`
	// TargetImage is the resulting local image reference (e.g. "lockaway/servercore-dev:latest").
	TargetImage string `json:"target_image"`
	// Tools lists tool specs such as ["python", "node", "dotnet"] or pinned ["python@3.12.10", "dotnet@9.0.200"].
	Tools []string `json:"tools,omitempty"`
	// SetupScript is an optional custom PowerShell script executed after built-in tools are installed.
	SetupScript string `json:"setup_script,omitempty"`
	// Isolation selects "process" (default, fastest) or "hyperv" for the provisioning container.
	Isolation IsolationMode `json:"isolation,omitempty"`
	// EnableNetwork optionally attaches an HNS network during baking (not required for built-in tools).
	EnableNetwork bool `json:"enable_network,omitempty"`
	// LayerFormat selects "cimfs" (default when supported by host), "wcifs", or "" (auto).
	LayerFormat string `json:"layer_format,omitempty"`
	// Force rebuilds and overwrites TargetImage even if it already exists.
	Force bool `json:"force,omitempty"`
}

// BakeImageResult describes the newly baked image and verification outputs for installed tools.
type BakeImageResult struct {
	Image        ImageInfo         `json:"image"`
	ToolVersions map[string]string `json:"tool_versions,omitempty"`
	DurationMS   int64             `json:"duration_ms"`
}

// ValidateResourceLimits verifies CPU, memory, and storage QoS bounds and enforces
// Windows Process-isolation mutual exclusivity among cpu_count, cpu_maximum, and cpu_weight.
func ValidateResourceLimits(isolation IsolationMode, memoryMB int64, cpuCount uint32, cpuMax, cpuWeight, storageIOPS, storageBW int32) error {
	if memoryMB < 0 {
		return fmt.Errorf("invalid memory_mb %d: must be >= 0", memoryMB)
	}
	if cpuMax < 0 || cpuMax > 10000 {
		return fmt.Errorf("invalid cpu_maximum %d: must be between 1 and 10000 (10000 = 100%% CPU)", cpuMax)
	}
	if cpuWeight < 0 || cpuWeight > 10000 {
		return fmt.Errorf("invalid cpu_weight %d: must be between 1 and 10000", cpuWeight)
	}
	if storageIOPS < 0 {
		return fmt.Errorf("invalid storage_iops_max %d: must be >= 0", storageIOPS)
	}
	if storageBW < 0 {
		return fmt.Errorf("invalid storage_bandwidth_max %d: must be >= 0", storageBW)
	}
	if isolation == IsolationProcess {
		setCount := 0
		if cpuCount > 0 {
			setCount++
		}
		if cpuMax > 0 {
			setCount++
		}
		if cpuWeight > 0 {
			setCount++
		}
		if setCount > 1 {
			return fmt.Errorf("invalid CPU limits for process isolation: cpu_count (%d), cpu_maximum (%d), and cpu_weight (%d) are mutually exclusive in Windows Process containers", cpuCount, cpuMax, cpuWeight)
		}
	}
	return nil
}

// NormalizeShell returns a validated shell type with default fallback to PowerShell.
func NormalizeShell(s ShellType) (ShellType, error) {
	return NormalizeShellWithDefault(s, ShellPowerShell)
}

// NormalizeShellWithDefault returns a validated shell type, falling back to fallback (or PowerShell)
// when s is empty. Recognizes common aliases ("bash", "git-bash", "git_bash" -> "gitbash").
func NormalizeShellWithDefault(s, fallback ShellType) (ShellType, error) {
	trimmed := canonicalShellAlias(s)
	if trimmed == "" {
		trimmed = canonicalShellAlias(fallback)
	}
	if trimmed == "" {
		trimmed = ShellPowerShell
	}
	if err := trimmed.Validate(); err != nil {
		return "", err
	}
	return trimmed, nil
}

func canonicalShellAlias(s ShellType) ShellType {
	lower := strings.ToLower(strings.TrimSpace(string(s)))
	switch lower {
	case "bash", "git-bash", "git_bash", "gitbash":
		return ShellGitBash
	default:
		return ShellType(lower)
	}
}
