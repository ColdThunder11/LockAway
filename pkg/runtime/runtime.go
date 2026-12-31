package runtime

import (
	"context"
	"io"
	"time"

	"github.com/coldthunder11/lockaway/pkg/types"
)

// DefaultMaxOutputBytes bounds captured stdout/stderr per exec call (4 MiB per stream).
const DefaultMaxOutputBytes = 4 * 1024 * 1024

// CreateOptions specifies low-level parameters to launch an isolated Windows container.
type CreateOptions struct {
	ID                  string
	Image               *types.ImageInfo
	Isolation           types.IsolationMode
	Hostname            string
	MemoryMB            int64
	CPUCount            uint32
	CPUMaximum          int32
	CPUWeight           int32
	ScratchSizeGB       uint64
	StorageIOPSMax      int32
	StorageBandwidthMax int32
	NetworkBandwidthMax uint64
	Mounts              []types.MountSpec
	EnableNetwork       bool
	NetworkPolicy       *types.NetworkPolicy
	EnableGPU           bool
	GPUDeviceIDs        []string
}

// ExecOptions specifies parameters to run a process inside a running container.
type ExecOptions struct {
	Command        string
	Shell          types.ShellType
	WorkDir        string
	Env            map[string]string
	Stdin          string
	User           string
	Timeout        time.Duration
	MaxOutputBytes int
	Interactive    bool
	TTY            bool
	ReuseShell     bool
	Cols           uint16
	Rows           uint16
}

// ExecOutput captures the result of running a process in a container.
type ExecOutput struct {
	Stdout     string
	Stderr     string
	ExitCode   int
	TimedOut   bool
	Truncated  bool
	DurationMS int64
}

// DefaultMaxFileBytes bounds single ReadFile/WriteFile transfers when MaxBytes is unspecified (4 MiB).
const DefaultMaxFileBytes = 4 * 1024 * 1024

// MaxTransferFileBytes is the hard safety ceiling for a single in-memory file transfer (64 MiB).
const MaxTransferFileBytes = 64 * 1024 * 1024

// FileData holds raw bytes read from a container file along with metadata.
type FileData struct {
	Path      string
	Data      []byte
	TotalSize int64
	Truncated bool
}

// ContainerHandle represents a live, isolated container instance managed by a Runtime.
type ContainerHandle interface {
	ID() string
	Isolation() types.IsolationMode
	Exec(ctx context.Context, opts ExecOptions) (*ExecOutput, error)
	ReadFile(ctx context.Context, containerPath string, offset, maxBytes int64) (*FileData, error)
	WriteFile(ctx context.Context, containerPath string, data []byte, appendMode bool) (int64, error)
	Destroy(ctx context.Context) error
}

// CommittableHandle is optionally implemented by container handles that can snapshot
// their writable scratch layer into an OCI/Win32-backup tar stream for permanent image baking.
type CommittableHandle interface {
	ContainerHandle
	ExportLayerTar(ctx context.Context, w io.Writer) error
}

// DynamicMountHandle is optionally implemented by container handles that support
// dynamically mounting and unmounting host directories on an active environment.
type DynamicMountHandle interface {
	ContainerHandle
	MountDir(ctx context.Context, spec types.MountSpec) error
	UnmountDir(ctx context.Context, containerPath string) error
}

// CopyResult summarizes a one-time host-to-container file or directory copy.
type CopyResult struct {
	HostPath      string
	ContainerPath string
	IsDir         bool
	FilesCopied   int
	BytesCopied   int64
}

// CopyHandle is optionally implemented by container handles that support
// one-time copying of files or directories between the host and a running container without two-way sync.
type CopyHandle interface {
	ContainerHandle
	CopyFromHost(ctx context.Context, hostPath, containerPath string) (*CopyResult, error)
	CopyToHost(ctx context.Context, containerPath, hostPath string) (*CopyResult, error)
}

// AsyncProcessHandle is optionally implemented by container handles that support
// non-blocking async command execution and background daemon process management.
type AsyncProcessHandle interface {
	ContainerHandle
	StartProcess(ctx context.Context, name string, opts ExecOptions) (*types.ProcessInfo, error)
	GetProcessLogs(ctx context.Context, procID string, stdoutOffset, stderrOffset int64, wait time.Duration) (*types.ProcessLogsResult, error)
	StreamProcessLogs(ctx context.Context, procID string, stdoutOffset, stderrOffset int64, emit func(types.StreamEvent) error) error
	WriteProcessStdin(procID string, data []byte) (int, error)
	CloseProcessStdin(procID string) error
	ResizeProcessConsole(procID string, cols, rows uint16) error
	ListProcesses() []types.ProcessInfo
	KillProcess(ctx context.Context, procID string) (*types.ProcessInfo, error)
}

// InteractiveExecSession represents a live interactive HCS process created for WebSocket exec.
type InteractiveExecSession interface {
	PID() uint32
	WriteStdin(data []byte) (int, error)
	CloseStdin() error
	Resize(cols, rows uint16) error
	Kill(ctx context.Context) error
	Wait(ctx context.Context) (*ExecOutput, error)
	Close() error
}

// StreamExecHandle is optionally implemented by container handles that support
// real-time chunk-by-chunk stdout/stderr streaming and interactive WebSocket execution.
type StreamExecHandle interface {
	ContainerHandle
	ExecStream(ctx context.Context, opts ExecOptions, onChunk func(stream, data string) error) (*ExecOutput, error)
	StartInteractiveExec(ctx context.Context, opts ExecOptions, onChunk func(stream, data string) error) (InteractiveExecSession, error)
}

// PortForwardHandle is optionally implemented by container handles that support
// dynamic host-to-container TCP port forwarding.
type PortForwardHandle interface {
	ContainerHandle
	ContainerIP() string
	ForwardPort(ctx context.Context, req types.PortForwardRequest) (*types.PortForwardInfo, error)
	ListPortForwards() []types.PortForwardInfo
	UnforwardPort(ctx context.Context, idOrContainerPort string) error
}

// PauseResumeHandle is optionally implemented by container handles that support
// suspending and resuming compute system execution via HCS v2.
type PauseResumeHandle interface {
	ContainerHandle
	Pause(ctx context.Context) error
	Resume(ctx context.Context) error
}

// NetworkPolicyHandle is optionally implemented by container handles that support
// hot-updating their active network policy (DNS rules, ACLs, and outbound QoS) without restart.
type NetworkPolicyHandle interface {
	ContainerHandle
	UpdateNetworkPolicy(ctx context.Context, policy *types.NetworkPolicy) error
}

// StatsHandle is optionally implemented by container handles that report live
// HCS v2 + HNS resource utilization metrics.
type StatsHandle interface {
	ContainerHandle
	Stats(ctx context.Context) (*types.EnvStats, error)
}

// Runtime abstracts the container execution backend (native Windows HCS in production,
// mock implementation in unit tests).
type Runtime interface {
	Create(ctx context.Context, opts CreateOptions) (ContainerHandle, error)
	CleanupOrphans(ctx context.Context) (int, error)
}

// ImageProvider abstracts local image lookup and pulling for the manager.
type ImageProvider interface {
	Ensure(ctx context.Context, reference string) (*types.ImageInfo, error)
	Pull(ctx context.Context, reference string, force bool) (*types.ImageInfo, error)
	List() ([]types.ImageInfo, error)
	Get(reference string) (*types.ImageInfo, error)
}

// ImageBaker builds reusable derived Windows container images with dev tools pre-installed.
type ImageBaker interface {
	Bake(ctx context.Context, req types.BakeImageRequest) (*types.BakeImageResult, error)
	ListTools() []types.ToolRecipeInfo
}
