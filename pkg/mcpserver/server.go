package mcpserver

import (
	"context"
	"fmt"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/coldthunder11/lockaway/pkg/manager"
	"github.com/coldthunder11/lockaway/pkg/types"
)

// ServerVersion is reported in the MCP server implementation handshake.
const ServerVersion = "0.1.0"

// New creates an official MCP server exposing LockAway's isolated Windows container tools.
func New(mgr *manager.Manager) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "lockaway",
		Version: ServerVersion,
	}, &mcp.ServerOptions{
		Instructions: fmt.Sprintf("LockAway manages isolated native Windows HCS containers. Container isolation mode, default base image, and default shell (%s) are pre-configured by the server at startup, so you do not need to specify isolation, image, or shell on every call. Use env_run for one-shot ephemeral commands, or env_create + env_exec + env_destroy when you need a persistent multi-step shell environment.", mgr.DefaultShell()),
	})

	registerTools(srv, mgr)
	return srv
}

// RunStdio serves MCP over stdin/stdout (ideal for local AI agent integrations).
func RunStdio(ctx context.Context, mgr *manager.Manager) error {
	srv := New(mgr)
	return srv.Run(ctx, &mcp.StdioTransport{})
}

// NewHTTPHandler returns an http.Handler implementing MCP Streamable HTTP transport.
func NewHTTPHandler(mgr *manager.Manager) http.Handler {
	srv := New(mgr)
	return mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return srv
	}, &mcp.StreamableHTTPOptions{
		Stateless: true,
	})
}

type envCreateArgs struct {
	Name          string            `json:"name,omitempty" jsonschema:"Optional unique custom name for the environment (letters, digits, '-', '_', '.'; can be used directly as env_id in env_exec/env_get/env_destroy)"`
	Image         string            `json:"image,omitempty" jsonschema:"Optional image override (omit to use the server's default configured base image)"`
	Lifecycle     string            `json:"lifecycle,omitempty" jsonschema:"Lifecycle mode: 'persistent' (keep until destroyed or TTL expires) or 'ephemeral' (destroy after first exec)"`
	TTLSeconds    int               `json:"ttl_seconds,omitempty" jsonschema:"Idle timeout in seconds for persistent environments (0 uses server default, -1 disables expiry)"`
	MemoryMB            int64                `json:"memory_mb,omitempty" jsonschema:"Optional memory limit in MiB"`
	CPUCount            uint32               `json:"cpu_count,omitempty" jsonschema:"Optional virtual CPU count (mutually exclusive with cpu_maximum/cpu_weight in Process isolation)"`
	CPUMaximum          int32                `json:"cpu_maximum,omitempty" jsonschema:"Optional CPU cap on 1..10000 scale (10000 = 100%, e.g. 5000 = 50%)"`
	CPUWeight           int32                `json:"cpu_weight,omitempty" jsonschema:"Optional relative CPU scheduling weight on 1..10000 scale"`
	ScratchSizeGB       uint64               `json:"scratch_size_gb,omitempty" jsonschema:"Optional writable container disk size in GiB"`
	StorageIOPSMax      int32                `json:"storage_iops_max,omitempty" jsonschema:"Optional disk IOPS cap via HCS v2 StorageQoS"`
	StorageBandwidthMax int32                `json:"storage_bandwidth_max,omitempty" jsonschema:"Optional disk throughput cap in bytes/sec via HCS v2 StorageQoS"`
	NetworkBandwidthMax uint64               `json:"network_bandwidth_max,omitempty" jsonschema:"Optional outbound network bandwidth cap in bytes/sec via HCN QOS"`
	WorkDir             string               `json:"workdir,omitempty" jsonschema:"Default working directory inside the container (defaults to C:\\)"`
	Env           map[string]string `json:"env,omitempty" jsonschema:"Default environment variables injected into shell commands"`
	Mounts        []types.MountSpec `json:"mounts,omitempty" jsonschema:"Optional host-to-container directory mounts"`
	EnableNetwork bool                 `json:"enable_network,omitempty" jsonschema:"Attach container to host HNS NAT network (shorthand for network_policy.mode='allow_all')"`
	NetworkPolicy *types.NetworkPolicy `json:"network_policy,omitempty" jsonschema:"Fine-grained network control (mode: 'none'|'allow_all'|'denylist'|'allowlist', with allow_domains, deny_domains, allow_cidrs, deny_cidrs, allow_ports, deny_ports, block_private_net)"`
	EnableGPU     bool                 `json:"enable_gpu,omitempty" jsonschema:"Map host WDDM GPU adapters into the container via HCS v2 AssignedDevices (Process isolation)"`
}

type envExecArgs struct {
	EnvID          string            `json:"env_id" jsonschema:"ID or custom name of an existing environment returned by env_create"`
	Command        string            `json:"command" jsonschema:"Shell command or multi-line script to run inside the container"`
	Shell          string            `json:"shell,omitempty" jsonschema:"Shell interpreter: 'powershell' (5.1), 'pwsh' (PowerShell 7), 'cmd', 'gitbash' (alias 'bash'), or 'raw'. Omit to use the server's configured default shell."`
	WorkDir        string            `json:"workdir,omitempty" jsonschema:"Working directory override for this command"`
	Env            map[string]string `json:"env,omitempty" jsonschema:"Additional environment variables for this command"`
	Stdin          string            `json:"stdin,omitempty" jsonschema:"Optional standard input passed to the command"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty" jsonschema:"Execution timeout in seconds (defaults to 120)"`
	DestroyAfter   bool              `json:"destroy_after,omitempty" jsonschema:"Destroy the environment immediately after this command completes"`
	ReuseShell     bool              `json:"reuse_shell,omitempty" jsonschema:"Reuse a warm persistent shell process inside the container across calls (eliminates PowerShell/Git Bash startup overhead; automatically falls back to one-shot exec when stdin/env/user overrides are set)"`
}

type envRunArgs struct {
	Image          string            `json:"image,omitempty" jsonschema:"Optional image override (omit to use the server's default configured base image)"`
	Command        string            `json:"command" jsonschema:"Shell command or script to execute in a fresh disposable container"`
	Shell          string            `json:"shell,omitempty" jsonschema:"Shell interpreter: 'powershell' (5.1), 'pwsh' (PowerShell 7), 'cmd', 'gitbash' (alias 'bash'), or 'raw'. Omit to use the server's configured default shell."`
	WorkDir        string            `json:"workdir,omitempty" jsonschema:"Working directory inside the container"`
	Env            map[string]string `json:"env,omitempty" jsonschema:"Environment variables for the command"`
	Stdin          string            `json:"stdin,omitempty" jsonschema:"Optional standard input"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty" jsonschema:"Execution timeout in seconds (defaults to 120)"`
	MemoryMB            int64                `json:"memory_mb,omitempty" jsonschema:"Optional memory limit in MiB"`
	CPUCount            uint32               `json:"cpu_count,omitempty" jsonschema:"Optional virtual CPU count (mutually exclusive with cpu_maximum/cpu_weight in Process isolation)"`
	CPUMaximum          int32                `json:"cpu_maximum,omitempty" jsonschema:"Optional CPU cap on 1..10000 scale (10000 = 100%, e.g. 5000 = 50%)"`
	CPUWeight           int32                `json:"cpu_weight,omitempty" jsonschema:"Optional relative CPU scheduling weight on 1..10000 scale"`
	ScratchSizeGB       uint64               `json:"scratch_size_gb,omitempty" jsonschema:"Optional writable container disk size in GiB"`
	StorageIOPSMax      int32                `json:"storage_iops_max,omitempty" jsonschema:"Optional disk IOPS cap via HCS v2 StorageQoS"`
	StorageBandwidthMax int32                `json:"storage_bandwidth_max,omitempty" jsonschema:"Optional disk throughput cap in bytes/sec via HCS v2 StorageQoS"`
	NetworkBandwidthMax uint64               `json:"network_bandwidth_max,omitempty" jsonschema:"Optional outbound network bandwidth cap in bytes/sec via HCN QOS"`
	Mounts              []types.MountSpec    `json:"mounts,omitempty" jsonschema:"Optional host-to-container directory mounts"`
	EnableNetwork  bool                 `json:"enable_network,omitempty" jsonschema:"Attach container to HNS NAT network (shorthand for network_policy.mode='allow_all')"`
	NetworkPolicy  *types.NetworkPolicy `json:"network_policy,omitempty" jsonschema:"Fine-grained network control (mode: 'none'|'allow_all'|'denylist'|'allowlist', with allow_domains, deny_domains, allow_cidrs, deny_cidrs, allow_ports, deny_ports, block_private_net)"`
	EnableGPU      bool                 `json:"enable_gpu,omitempty" jsonschema:"Map host WDDM GPU adapters into the container via HCS v2 AssignedDevices (Process isolation)"`
}

type envMountArgs struct {
	EnvID         string `json:"env_id" jsonschema:"Target environment ID or custom name"`
	HostPath      string `json:"host_path" jsonschema:"Host directory path to bind-mount into the running container"`
	ContainerPath string `json:"container_path" jsonschema:"Destination Windows directory path inside the container (e.g. C:\\Code)"`
	ReadOnly      bool   `json:"read_only,omitempty" jsonschema:"Mount directory as read-only (default false)"`
}

type envUnmountArgs struct {
	EnvID         string `json:"env_id" jsonschema:"Target environment ID or custom name"`
	ContainerPath string `json:"container_path" jsonschema:"Mounted Windows directory path inside the container to unmount (e.g. C:\\Code)"`
}

type envIDArgs struct {
	EnvID string `json:"env_id" jsonschema:"Target environment ID or custom name"`
}

type envUpdateNetworkArgs struct {
	EnvID         string              `json:"env_id" jsonschema:"Target networked environment ID or custom name"`
	NetworkPolicy types.NetworkPolicy `json:"network_policy" jsonschema:"Updated network policy (mode: 'allow_all'|'denylist'|'allowlist', with allow_domains, deny_domains, allow_cidrs, deny_cidrs, allow_ports, deny_ports, block_private_net, upstream_dns, max_outbound_bandwidth_bytes)"`
}

type envReadFileArgs struct {
	EnvID    string `json:"env_id" jsonschema:"Target environment ID or custom name"`
	Path     string `json:"path" jsonschema:"Absolute Windows file path inside the container (e.g. C:\\work\\output.txt)"`
	Encoding string `json:"encoding,omitempty" jsonschema:"Output encoding: 'auto' (default), 'utf8', or 'base64'"`
	Offset   int64  `json:"offset,omitempty" jsonschema:"Optional byte offset to start reading from"`
	MaxBytes int64  `json:"max_bytes,omitempty" jsonschema:"Optional maximum bytes to read (defaults to 4 MiB)"`
}

type envWriteFileArgs struct {
	EnvID         string `json:"env_id" jsonschema:"Target environment ID or custom name"`
	Path          string `json:"path" jsonschema:"Destination Windows file path inside the container (e.g. C:\\work\\app.py); parent directories are created automatically"`
	Content       string `json:"content,omitempty" jsonschema:"UTF-8 text content to write (ignored if content_base64 is provided)"`
	ContentBase64 string `json:"content_base64,omitempty" jsonschema:"Base64-encoded binary content to write (for binary files such as images or archives)"`
	Append        bool   `json:"append,omitempty" jsonschema:"Append to the file instead of overwriting it"`
}

type envCopyInArgs struct {
	EnvID         string `json:"env_id" jsonschema:"Target environment ID or custom name"`
	HostPath      string `json:"host_path" jsonschema:"Host file or directory path to copy into the container (one-time snapshot copy, no two-way sync)"`
	ContainerPath string `json:"container_path" jsonschema:"Destination Windows file or directory path inside the container (e.g. C:\\work\\project or C:\\work\\config.json)"`
}

type envCopyOutArgs struct {
	EnvID         string `json:"env_id" jsonschema:"Target environment ID or custom name"`
	ContainerPath string `json:"container_path" jsonschema:"Source Windows file or directory path inside the container (e.g. C:\\work\\dist or C:\\work\\report.pdf)"`
	HostPath      string `json:"host_path" jsonschema:"Destination file or directory path on the host (one-time snapshot copy, no two-way sync)"`
}

type envExecAsyncArgs struct {
	EnvID          string            `json:"env_id" jsonschema:"ID or custom name of an existing environment"`
	Name           string            `json:"name,omitempty" jsonschema:"Optional friendly label for this async job or background daemon (e.g. 'dev-server')"`
	Command        string            `json:"command,omitempty" jsonschema:"Shell command or daemon command to start asynchronously without blocking (may be omitted when interactive=true or tty=true to launch an interactive shell)"`
	Shell          string            `json:"shell,omitempty" jsonschema:"Shell interpreter: 'powershell' (5.1), 'pwsh' (PowerShell 7), 'cmd', 'gitbash' (alias 'bash'), or 'raw'. Omit to use the server's configured default shell."`
	WorkDir        string            `json:"workdir,omitempty" jsonschema:"Working directory override"`
	Env            map[string]string `json:"env,omitempty" jsonschema:"Additional environment variables"`
	Stdin          string            `json:"stdin,omitempty" jsonschema:"Optional initial standard input"`
	TimeoutSeconds int               `json:"timeout_seconds,omitempty" jsonschema:"Optional timeout in seconds (0 = unlimited, ideal for background daemons)"`
	Interactive    bool              `json:"interactive,omitempty" jsonschema:"Keep stdin open for subsequent interactive input via env_process_stdin or WebSocket"`
	TTY            bool              `json:"tty,omitempty" jsonschema:"Enable Windows console emulation (ConPTY) with merged stdout/stderr and resize support"`
	Cols           uint16            `json:"cols,omitempty" jsonschema:"Initial console width when tty=true (default 120)"`
	Rows           uint16            `json:"rows,omitempty" jsonschema:"Initial console height when tty=true (default 30)"`
}

type envProcessStdinArgs struct {
	EnvID      string `json:"env_id" jsonschema:"Target environment ID or custom name"`
	ProcID     string `json:"proc_id" jsonschema:"Running process ID (e.g. proc-...) or friendly process name"`
	Data       string `json:"data,omitempty" jsonschema:"UTF-8 text input to write to the process stdin (include \\n for Enter)"`
	DataBase64 string `json:"data_base64,omitempty" jsonschema:"Optional Base64-encoded raw bytes to write to stdin"`
	CloseStdin bool   `json:"close_stdin,omitempty" jsonschema:"Close stdin after writing so the process receives EOF"`
}

type envProcessStatusArgs struct {
	EnvID        string `json:"env_id" jsonschema:"Target environment ID or custom name"`
	ProcID       string `json:"proc_id" jsonschema:"Process ID (e.g. proc-...) or friendly process name returned by env_exec_async"`
	StdoutOffset int64  `json:"stdout_offset,omitempty" jsonschema:"Byte offset to read incremental stdout from (use next_stdout_offset from previous call)"`
	StderrOffset int64  `json:"stderr_offset,omitempty" jsonschema:"Byte offset to read incremental stderr from (use next_stderr_offset from previous call)"`
	WaitSeconds  int    `json:"wait_seconds,omitempty" jsonschema:"Optional long-poll wait in seconds (max 60) for the process to exit before returning"`
}

type envProcessKillArgs struct {
	EnvID  string `json:"env_id" jsonschema:"Target environment ID or custom name"`
	ProcID string `json:"proc_id" jsonschema:"Process ID or friendly process name to stop (terminates process tree)"`
}

type envPortForwardArgs struct {
	EnvID         string `json:"env_id" jsonschema:"Target environment ID or custom name (must have networking enabled)"`
	ContainerPort uint16 `json:"container_port" jsonschema:"Target TCP port listening inside the container (1..65535)"`
	HostPort      uint16 `json:"host_port,omitempty" jsonschema:"Desired host port (0 = auto-assign a free ephemeral port)"`
	HostIP        string `json:"host_ip,omitempty" jsonschema:"Host bind IPv4 address (defaults to '127.0.0.1')"`
}

type envPortUnforwardArgs struct {
	EnvID  string `json:"env_id" jsonschema:"Target environment ID or custom name"`
	PortID string `json:"port_id" jsonschema:"Port forward ID (e.g. pf-...) or container port number (e.g. '8000')"`
}

type processListOut struct {
	Processes []types.ProcessInfo `json:"processes"`
}

type portListOut struct {
	PortForwards []types.PortForwardInfo `json:"port_forwards"`
}

type portUnforwardOut struct {
	EnvID   string `json:"env_id"`
	PortID  string `json:"port_id"`
	Removed bool   `json:"removed"`
}

type emptyArgs struct{}

type envListOut struct {
	Environments []types.EnvInfo `json:"environments"`
}

type destroyOut struct {
	EnvID     string `json:"env_id"`
	Destroyed bool   `json:"destroyed"`
}

type imageListOut struct {
	Images []types.ImageInfo `json:"images"`
}

type imagePullArgs struct {
	Reference string `json:"reference,omitempty" jsonschema:"Windows OCI image reference (omit to use the server's default configured base image for this Windows host)"`
	Force     bool   `json:"force,omitempty" jsonschema:"Re-download and re-import layers even if cached"`
}

type toolListOut struct {
	Tools []types.ToolRecipeInfo `json:"tools"`
}

type imageBakeArgs struct {
	BaseImage     string   `json:"base_image,omitempty" jsonschema:"Base Windows image reference (defaults to mcr.microsoft.com/windows/servercore:ltsc2022)"`
	TargetImage   string   `json:"target_image" jsonschema:"Name/tag for the newly baked local image (e.g. 'lockaway/servercore-dev:latest')"`
	Tools         []string `json:"tools,omitempty" jsonschema:"Dev tools to install, e.g. ['python', 'node', 'dotnet', 'git', 'go', 'pwsh', 'java', 'msvc', 'rust'] or pinned versions like ['python@3.12.10', 'java@25', 'msvc@2022', 'rust@1.101.0']"`
	SetupScript   string   `json:"setup_script,omitempty" jsonschema:"Optional custom PowerShell setup script executed after installing built-in tools"`
	EnableNetwork bool     `json:"enable_network,omitempty" jsonschema:"Attach HNS network during baking (not required for built-in tools)"`
	LayerFormat   string   `json:"layer_format,omitempty" jsonschema:"Baked layer format: 'auto' (default: cimfs when supported), 'cimfs', or 'wcifs'"`
	Force         bool     `json:"force,omitempty" jsonschema:"Rebuild target_image even if it already exists"`
}

func addToolPtr[In, Out any](srv *mcp.Server, name, desc string, fn func(context.Context, In) (*Out, error)) {
	mcp.AddTool(srv, &mcp.Tool{Name: name, Description: desc}, func(ctx context.Context, _ *mcp.CallToolRequest, args In) (*mcp.CallToolResult, Out, error) {
		res, err := fn(ctx, args)
		if err != nil {
			var zero Out
			return nil, zero, err
		}
		return nil, *res, nil
	})
}

func addToolVal[In, Out any](srv *mcp.Server, name, desc string, fn func(context.Context, In) (Out, error)) {
	mcp.AddTool(srv, &mcp.Tool{Name: name, Description: desc}, func(ctx context.Context, _ *mcp.CallToolRequest, args In) (*mcp.CallToolResult, Out, error) {
		res, err := fn(ctx, args)
		return nil, res, err
	})
}

func registerTools(srv *mcp.Server, mgr *manager.Manager) {
	addToolPtr(srv, "env_create",
		"Create and start a new isolated native Windows container environment using the server's configured isolation level and default base image. Use lifecycle='persistent' to keep the container across multiple shell commands, or 'ephemeral' to destroy after the first command.",
		func(ctx context.Context, args envCreateArgs) (*types.EnvInfo, error) {
			return mgr.CreateEnv(ctx, types.CreateEnvRequest{
				Name:                args.Name,
				Image:               args.Image,
				Lifecycle:           types.LifecycleMode(args.Lifecycle),
				TTLSeconds:          args.TTLSeconds,
				MemoryMB:            args.MemoryMB,
				CPUCount:            args.CPUCount,
				CPUMaximum:          args.CPUMaximum,
				CPUWeight:           args.CPUWeight,
				ScratchSizeGB:       args.ScratchSizeGB,
				StorageIOPSMax:      args.StorageIOPSMax,
				StorageBandwidthMax: args.StorageBandwidthMax,
				NetworkBandwidthMax: args.NetworkBandwidthMax,
				WorkDir:             args.WorkDir,
				Env:                 args.Env,
				Mounts:              args.Mounts,
				EnableNetwork:       args.EnableNetwork,
				NetworkPolicy:       args.NetworkPolicy,
				EnableGPU:           args.EnableGPU,
			})
		})

	addToolPtr(srv, "env_exec",
		"Execute a PowerShell (5.1/7), cmd, gitbash, or raw command inside an existing isolated Windows container environment. Set destroy_after=true to dispose of the environment immediately after execution.",
		func(ctx context.Context, args envExecArgs) (*types.ExecResult, error) {
			return mgr.Exec(ctx, args.EnvID, types.ExecRequest{
				Command:        args.Command,
				Shell:          types.ShellType(args.Shell),
				WorkDir:        args.WorkDir,
				Env:            args.Env,
				Stdin:          args.Stdin,
				TimeoutSeconds: args.TimeoutSeconds,
				DestroyAfter:   args.DestroyAfter,
				ReuseShell:     args.ReuseShell,
			})
		})

	addToolPtr(srv, "env_run",
		"One-shot isolated shell execution using the server's configured isolation level and default base image: creates a fresh Windows container, runs the command, returns stdout/stderr/exit_code, and immediately destroys the container.",
		func(ctx context.Context, args envRunArgs) (*types.ExecResult, error) {
			return mgr.RunEphemeral(ctx, types.RunEphemeralRequest{
				Image:               args.Image,
				Command:             args.Command,
				Shell:               types.ShellType(args.Shell),
				WorkDir:             args.WorkDir,
				Env:                 args.Env,
				Stdin:               args.Stdin,
				TimeoutSeconds:      args.TimeoutSeconds,
				MemoryMB:            args.MemoryMB,
				CPUCount:            args.CPUCount,
				CPUMaximum:          args.CPUMaximum,
				CPUWeight:           args.CPUWeight,
				ScratchSizeGB:       args.ScratchSizeGB,
				StorageIOPSMax:      args.StorageIOPSMax,
				StorageBandwidthMax: args.StorageBandwidthMax,
				NetworkBandwidthMax: args.NetworkBandwidthMax,
				Mounts:              args.Mounts,
				EnableNetwork:       args.EnableNetwork,
				NetworkPolicy:       args.NetworkPolicy,
				EnableGPU:           args.EnableGPU,
			})
		})

	addToolVal(srv, "env_list",
		"List all currently active isolated Windows container environments with their isolation level, lifecycle mode, and idle TTL.",
		func(_ context.Context, _ emptyArgs) (envListOut, error) {
			return envListOut{Environments: mgr.ListEnvs()}, nil
		})

	addToolPtr(srv, "env_get",
		"Get metadata and status for a specific container environment by ID or custom name.",
		func(_ context.Context, args envIDArgs) (*types.EnvInfo, error) {
			return mgr.GetEnv(args.EnvID)
		})

	addToolVal(srv, "env_destroy",
		"Immediately stop and destroy an isolated container environment and delete its writable scratch layer.",
		func(ctx context.Context, args envIDArgs) (destroyOut, error) {
			if err := mgr.DestroyEnv(ctx, args.EnvID); err != nil {
				return destroyOut{}, err
			}
			return destroyOut{EnvID: args.EnvID, Destroyed: true}, nil
		})

	addToolPtr(srv, "env_read_file",
		"Read a text or binary (base64) file from inside an existing Windows container environment (works in both process and Hyper-V isolation).",
		func(ctx context.Context, args envReadFileArgs) (*types.ReadFileResult, error) {
			return mgr.ReadFile(ctx, args.EnvID, types.ReadFileRequest{
				Path: args.Path, Encoding: args.Encoding, Offset: args.Offset, MaxBytes: args.MaxBytes,
			})
		})

	addToolPtr(srv, "env_write_file",
		"Write or put a text or binary (base64) file onto an existing Windows container's disk (creates parent directories automatically; works in both process and Hyper-V isolation).",
		func(ctx context.Context, args envWriteFileArgs) (*types.WriteFileResult, error) {
			return mgr.WriteFile(ctx, args.EnvID, types.WriteFileRequest{
				Path: args.Path, Content: args.Content, ContentBase64: args.ContentBase64, Append: args.Append,
			})
		})

	addToolPtr(srv, "env_copy_in",
		"Perform a one-time copy of a host file or entire directory into a running Windows container without creating a persistent bind mount or two-way sync (works in both process and Hyper-V isolation).",
		func(ctx context.Context, args envCopyInArgs) (*types.CopyToEnvResult, error) {
			return mgr.CopyToEnv(ctx, args.EnvID, types.CopyToEnvRequest{
				HostPath: args.HostPath, ContainerPath: args.ContainerPath,
			})
		})

	addToolPtr(srv, "env_copy_out",
		"Perform a one-time copy of a container file or entire directory out to the host without creating a persistent bind mount or two-way sync (works in both process and Hyper-V isolation).",
		func(ctx context.Context, args envCopyOutArgs) (*types.CopyFromEnvResult, error) {
			return mgr.CopyFromEnv(ctx, args.EnvID, types.CopyFromEnvRequest{
				ContainerPath: args.ContainerPath, HostPath: args.HostPath,
			})
		})

	addToolPtr(srv, "env_exec_async",
		"Launch an asynchronous command or long-running background daemon process inside a container without blocking (e.g. dev server, build job). Returns immediately with proc_id and pid; poll logs/status with env_process_status and stop with env_process_kill.",
		func(ctx context.Context, args envExecAsyncArgs) (*types.ProcessInfo, error) {
			return mgr.StartProcess(ctx, args.EnvID, types.StartProcessRequest{
				Name:           args.Name,
				Command:        args.Command,
				Shell:          types.ShellType(args.Shell),
				WorkDir:        args.WorkDir,
				Env:            args.Env,
				Stdin:          args.Stdin,
				TimeoutSeconds: args.TimeoutSeconds,
				Interactive:    args.Interactive,
				TTY:            args.TTY,
				Cols:           args.Cols,
				Rows:           args.Rows,
			})
		})

	addToolPtr(srv, "env_process_stdin",
		"Write interactive input (text or base64 bytes) to a running async/background process's stdin pipe, and optionally close stdin (EOF).",
		func(ctx context.Context, args envProcessStdinArgs) (*types.ProcessStdinResult, error) {
			return mgr.WriteProcessStdin(ctx, args.EnvID, args.ProcID, types.ProcessStdinRequest{
				Data: args.Data, DataBase64: args.DataBase64, CloseStdin: args.CloseStdin,
			})
		})

	addToolPtr(srv, "env_process_status",
		"Check status and fetch incremental stdout/stderr logs of an async command or background daemon started by env_exec_async (supports optional wait_seconds long-polling).",
		func(ctx context.Context, args envProcessStatusArgs) (*types.ProcessLogsResult, error) {
			return mgr.GetProcessLogs(ctx, args.EnvID, args.ProcID, types.ProcessLogsRequest{
				StdoutOffset: args.StdoutOffset, StderrOffset: args.StderrOffset, WaitSeconds: args.WaitSeconds,
			})
		})

	addToolVal(srv, "env_process_list",
		"List all running and completed async/background processes inside a container environment.",
		func(_ context.Context, args envIDArgs) (processListOut, error) {
			procs, err := mgr.ListProcesses(args.EnvID)
			return processListOut{Processes: procs}, err
		})

	addToolPtr(srv, "env_process_kill",
		"Forcefully stop a running async command or background daemon (and its child process tree) inside a container environment.",
		func(ctx context.Context, args envProcessKillArgs) (*types.ProcessInfo, error) {
			return mgr.KillProcess(ctx, args.EnvID, args.ProcID)
		})

	addToolPtr(srv, "env_port_forward",
		"Forward a TCP port from inside a running container to a host listen address (defaults to 127.0.0.1 with an auto-assigned free port) for local preview or testing; works in both process and Hyper-V isolation.",
		func(ctx context.Context, args envPortForwardArgs) (*types.PortForwardInfo, error) {
			return mgr.ForwardPort(ctx, args.EnvID, types.PortForwardRequest{
				ContainerPort: args.ContainerPort, HostPort: args.HostPort, HostIP: args.HostIP,
			})
		})

	addToolVal(srv, "env_port_list",
		"List all active host-to-container port forwards for a container environment.",
		func(_ context.Context, args envIDArgs) (portListOut, error) {
			fwds, err := mgr.ListPortForwards(args.EnvID)
			return portListOut{PortForwards: fwds}, err
		})

	addToolVal(srv, "env_port_unforward",
		"Close and remove an active host-to-container port forward by its forward ID or container port number.",
		func(ctx context.Context, args envPortUnforwardArgs) (portUnforwardOut, error) {
			if err := mgr.UnforwardPort(ctx, args.EnvID, args.PortID); err != nil {
				return portUnforwardOut{}, err
			}
			return portUnforwardOut{EnvID: args.EnvID, PortID: args.PortID, Removed: true}, nil
		})

	addToolPtr(srv, "env_mount",
		"Dynamically mount a host directory into a running Windows container environment (zero-downtime Bind Filter in process isolation; stateful remount preserving sandbox disk in Hyper-V isolation).",
		func(ctx context.Context, args envMountArgs) (*types.MountDirResult, error) {
			return mgr.MountDir(ctx, args.EnvID, types.MountDirRequest{
				HostPath: args.HostPath, ContainerPath: args.ContainerPath, ReadOnly: args.ReadOnly,
			})
		})

	addToolPtr(srv, "env_unmount",
		"Dynamically unmount a previously mounted host directory from a running Windows container environment.",
		func(ctx context.Context, args envUnmountArgs) (*types.MountDirResult, error) {
			return mgr.UnmountDir(ctx, args.EnvID, args.ContainerPath)
		})

	addToolPtr(srv, "env_stats",
		"Fetch live HCS v2 + HNS resource utilization metrics (CPU time, memory commit/working set, disk I/O, network traffic) for an active environment.",
		func(ctx context.Context, args envIDArgs) (*types.EnvStats, error) {
			return mgr.GetEnvStats(ctx, args.EnvID)
		})

	addToolPtr(srv, "env_pause",
		"Suspend CPU scheduling of an active Windows container environment via HCS v2 Pause (supported in Hyper-V isolation).",
		func(ctx context.Context, args envIDArgs) (*types.EnvInfo, error) {
			return mgr.PauseEnv(ctx, args.EnvID)
		})

	addToolPtr(srv, "env_resume",
		"Resume CPU execution of a previously paused Windows container environment.",
		func(ctx context.Context, args envIDArgs) (*types.EnvInfo, error) {
			return mgr.ResumeEnv(ctx, args.EnvID)
		})

	addToolPtr(srv, "env_update_network",
		"Hot-update the active network policy (DNS allow/deny domains, CIDRs, ports, block_private_net, outbound bandwidth cap) on a running networked environment without restarting it.",
		func(ctx context.Context, args envUpdateNetworkArgs) (*types.EnvInfo, error) {
			return mgr.UpdateNetworkPolicy(ctx, args.EnvID, &args.NetworkPolicy)
		})

	addToolVal(srv, "image_list",
		"List locally unpacked Windows container images available for creating environments.",
		func(_ context.Context, _ emptyArgs) (imageListOut, error) {
			imgs, err := mgr.ListImages()
			return imageListOut{Images: imgs}, err
		})

	addToolPtr(srv, "image_pull",
		"Download and unpack a Windows OCI container image (such as mcr.microsoft.com/windows/servercore:ltsc2022) into the local layer store.",
		func(ctx context.Context, args imagePullArgs) (*types.ImageInfo, error) {
			return mgr.PullImage(ctx, args.Reference, args.Force)
		})

	addToolVal(srv, "tool_list",
		"List built-in development tool recipes (python, node, dotnet, git, go, pwsh, java, msvc, rust) that can be baked into reusable Windows container base images via image_bake.",
		func(_ context.Context, _ emptyArgs) (toolListOut, error) {
			return toolListOut{Tools: mgr.ListTools()}, nil
		})

	addToolPtr(srv, "image_bake",
		"Bake a reusable read-only derived Windows HCS container image with pre-installed dev tools (e.g. python, node, dotnet, git, go) and optional custom PowerShell setup_script. The resulting image works in both process and hyperv isolation.",
		func(ctx context.Context, args imageBakeArgs) (*types.BakeImageResult, error) {
			return mgr.BakeImage(ctx, types.BakeImageRequest{
				BaseImage:     args.BaseImage,
				TargetImage:   args.TargetImage,
				Tools:         args.Tools,
				SetupScript:   args.SetupScript,
				EnableNetwork: args.EnableNetwork,
				LayerFormat:   args.LayerFormat,
				Force:         args.Force,
			})
		})
}
