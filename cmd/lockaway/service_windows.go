//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"

	"github.com/coldthunder11/lockaway/pkg/config"
	"github.com/coldthunder11/lockaway/pkg/netpipe"
	"github.com/coldthunder11/lockaway/pkg/netpolicy"
	"github.com/coldthunder11/lockaway/pkg/runtime"
	"github.com/coldthunder11/lockaway/pkg/sdk"
	"github.com/coldthunder11/lockaway/pkg/types"
)

const defaultWindowsServiceName = "LockAway"

// serviceMetadata is persisted to %ProgramData%\LockAway\service.json on `lockaway service install`
// so non-elevated users and CLI/MCP invocations automatically discover the active service endpoint
// (preferring the DACL-protected Windows Named Pipe over TCP when available).
type serviceMetadata struct {
	ServiceName   string    `json:"service_name"`
	Pipe          string    `json:"pipe,omitempty"`
	URL           string    `json:"url,omitempty"`
	Addr          string    `json:"addr,omitempty"`
	DataDir       string    `json:"data_dir"`
	LogFile       string    `json:"log_file"`
	TokenRequired bool      `json:"token_required"`
	InstalledAt   time.Time `json:"installed_at"`
}

// serviceStatusReport is returned by `lockaway service status` (human-readable or --json).
type serviceStatusReport struct {
	ServiceName   string              `json:"service_name"`
	SCMState      string              `json:"scm_state"`
	Pipe          string              `json:"pipe,omitempty"`
	URL           string              `json:"url,omitempty"`
	DataDir       string              `json:"data_dir,omitempty"`
	LogFile       string              `json:"log_file,omitempty"`
	TokenRequired bool                `json:"token_required,omitempty"`
	Reachable     bool                `json:"reachable"`
	ActiveTarget  string              `json:"active_target,omitempty"`
	Health        *sdk.HealthResponse `json:"health,omitempty"`
	HealthError   string              `json:"health_error,omitempty"`
}

type remoteClientFlags struct {
	remote *string
	token  *string
	local  *bool
}

func registerRemoteClientFlags(fs *flag.FlagSet) *remoteClientFlags {
	return &remoteClientFlags{
		remote: fs.String("remote", os.Getenv("LOCKAWAY_REMOTE"), "Optional LockAway service endpoint (e.g. \\\\.\\pipe\\lockaway or http://127.0.0.1:8080; auto-discovered when non-admin or when Windows Service is active)"),
		token:  fs.String("token", os.Getenv("LOCKAWAY_TOKEN"), "Optional bearer token for authenticating with a protected LockAway service"),
		local:  fs.Bool("local", false, "Force direct in-process HCS execution instead of routing through the LockAway Windows Service (requires Administrator)"),
	}
}

func defaultServiceName() string {
	if v := strings.TrimSpace(os.Getenv("LOCKAWAY_SERVICE_NAME")); v != "" {
		return v
	}
	return defaultWindowsServiceName
}

func defaultPipeForService(serviceName string) string {
	name := strings.TrimSpace(serviceName)
	if name == "" || strings.EqualFold(name, defaultWindowsServiceName) {
		return netpipe.DefaultPipePath
	}
	return `\\.\pipe\lockaway-` + strings.ToLower(name)
}

func isAddrDisabled(addr string) bool {
	a := strings.TrimSpace(addr)
	return a == "" || strings.EqualFold(a, "none") || strings.EqualFold(a, "off")
}

func serviceMetadataDir() string {
	progData := strings.TrimSpace(os.Getenv("ProgramData"))
	if progData == "" {
		progData = `C:\ProgramData`
	}
	return filepath.Join(progData, "LockAway")
}

func serviceMetadataPath(serviceName string) string {
	name := strings.TrimSpace(serviceName)
	if name == "" || strings.EqualFold(name, defaultWindowsServiceName) {
		return filepath.Join(serviceMetadataDir(), "service.json")
	}
	return filepath.Join(serviceMetadataDir(), "service-"+strings.ToLower(name)+".json")
}

func writeServiceMetadata(meta serviceMetadata) error {
	p := serviceMetadataPath(meta.ServiceName)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return fmt.Errorf("create service metadata dir: %w", err)
	}
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, raw, 0o644)
}

func readServiceMetadata(serviceName string) *serviceMetadata {
	raw, err := os.ReadFile(serviceMetadataPath(serviceName))
	if err != nil {
		return nil
	}
	var meta serviceMetadata
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil
	}
	return &meta
}

func removeServiceMetadata(serviceName string) {
	_ = os.Remove(serviceMetadataPath(serviceName))
}

func clientURLFromListenAddr(addr string) string {
	if isAddrDisabled(addr) {
		return ""
	}
	a := strings.TrimSpace(addr)
	if strings.HasPrefix(a, "http://") || strings.HasPrefix(a, "https://") {
		return strings.TrimRight(a, "/")
	}
	host, port, err := net.SplitHostPort(a)
	if err != nil {
		return "http://127.0.0.1:8080"
	}
	host = strings.TrimSpace(host)
	if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port)
}

func normalizeRemoteURL(raw string) string {
	u := strings.TrimSpace(raw)
	if u == "" {
		return ""
	}
	if pipePath, ok := netpipe.NormalizePipePath(u); ok {
		return pipePath
	}
	u = strings.TrimRight(u, "/")
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		u = "http://" + u
	}
	return u
}

func probeServiceHealth(endpoint, token string, timeout time.Duration) (*sdk.HealthResponse, error) {
	var opts []sdk.ClientOption
	if token != "" {
		opts = append(opts, sdk.WithBearerToken(token))
	}
	cli := sdk.NewClient(endpoint, opts...)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return cli.Health(ctx)
}

// resolveRemoteClient determines whether a CLI/MCP command should route through a running
// LockAway service (over Windows Named Pipe or localhost HTTP) instead of initializing HCS locally.
func resolveRemoteClient(rf *remoteClientFlags, longRunning bool) (client *sdk.Client, endpoint, token string, useRemote bool, err error) {
	if rf != nil {
		token = strings.TrimSpace(*rf.token)
		if *rf.local {
			if !runtime.IsCurrentProcessAdmin() {
				return nil, "", "", false, errors.New("--local requires elevated Administrator privileges")
			}
			return nil, "", "", false, nil
		}
		if explicit := normalizeRemoteURL(*rf.remote); explicit != "" {
			return newConfiguredSDKClient(explicit, token, longRunning), explicit, token, true, nil
		}
	}

	svcName := defaultServiceName()
	meta := readServiceMetadata(svcName)
	if meta != nil {
		var candidates []string
		if meta.Pipe != "" {
			candidates = append(candidates, meta.Pipe)
		}
		if meta.URL != "" {
			candidates = append(candidates, meta.URL)
		}
		for _, target := range candidates {
			if _, hErr := probeServiceHealth(target, token, 1500*time.Millisecond); hErr == nil {
				if meta.TokenRequired && token == "" {
					return nil, "", "", false, fmt.Errorf("LockAway service (%s) requires authentication; pass --token or set LOCKAWAY_TOKEN", target)
				}
				return newConfiguredSDKClient(target, token, longRunning), target, token, true, nil
			}
		}
	}

	if !runtime.IsCurrentProcessAdmin() {
		for _, fallback := range []string{defaultPipeForService(svcName), "http://127.0.0.1:8080"} {
			if _, hErr := probeServiceHealth(fallback, token, 1000*time.Millisecond); hErr == nil {
				return newConfiguredSDKClient(fallback, token, longRunning), fallback, token, true, nil
			}
		}
		return nil, "", "", false, fmt.Errorf(
			"Administrator privileges are not active and no running LockAway service was found (service %q state=%s); install and start the persistent service once from an elevated Administrator shell with:\n  lockaway service install",
			svcName, runtime.QueryWindowsServiceState(svcName),
		)
	}

	return nil, "", "", false, nil
}

func newConfiguredSDKClient(endpoint, token string, longRunning bool) *sdk.Client {
	var opts []sdk.ClientOption
	if token != "" {
		opts = append(opts, sdk.WithBearerToken(token))
	}
	if longRunning {
		opts = append(opts, sdk.WithHTTPClient(&http.Client{Timeout: 0}))
	}
	return sdk.NewClient(endpoint, opts...)
}

// --- Shared Daemon Flag & YAML Config Merger ---

type daemonOptions struct {
	serviceName       string
	addr              string
	pipe              string
	pipeUsers         []string
	pipeSDDL          string
	token             string
	dataDir           string
	image             string
	isolation         string
	defaultShell      string
	networkName       string
	ttl               time.Duration
	execTimeout       time.Duration
	maxEnvs           int
	warmPool          int
	asyncDestroy      bool
	reuseShell        bool
	enableGPU         bool
	enableMCP         bool
	cleanupOrphans    bool
	allowedHostRoots  []string
	disableHostMounts bool
	logMaxSizeMB      int
	logMaxBackups     int
	netPolicy         *types.NetworkPolicy
	res               config.ResourceLimitsConfig
}

type daemonFlagSet struct {
	configPath        *string
	serviceName       *string
	addr              *string
	pipe              *string
	pipeUsersCSV      *string
	pipeSDDL          *string
	token             *string
	dataDir           *string
	defaultImg        *string
	isolation         *string
	defShell          *string
	networkName       *string
	ttl               *time.Duration
	execTimeout       *time.Duration
	maxEnvs           *int
	warmPool          *int
	asyncDestroy      *bool
	reuseShell        *bool
	enableGPU         *bool
	enableMCP         *bool
	cleanupOrphans    *bool
	allowedRootsCSV   *string
	disableHostMounts *bool
	logMaxMB          *int
	logMaxBackups     *int
	netFlags          *networkFlags
	resFlags          *resourceFlags
}

func registerDaemonFlags(fs *flag.FlagSet) *daemonFlagSet {
	return &daemonFlagSet{
		configPath:        fs.String("config", os.Getenv("LOCKAWAY_CONFIG"), "Optional path to YAML/JSON server configuration file"),
		serviceName:       fs.String("service-name", defaultServiceName(), "Windows Service name"),
		addr:              fs.String("addr", "127.0.0.1:8080", "HTTP TCP listen address (set 'none' to disable TCP and expose Named Pipe only)"),
		pipe:              fs.String("pipe", "", "Windows Named Pipe listen path (e.g. \\\\.\\pipe\\lockaway; set 'none' to disable)"),
		pipeUsersCSV:      fs.String("pipe-users", "", "Comma-separated Windows users/groups/SIDs granted Named Pipe access (default: LocalSystem, Administrators, and Interactive users)"),
		pipeSDDL:          fs.String("pipe-sddl", "", "Optional raw SDDL security descriptor override for Named Pipe DACL"),
		token:             fs.String("token", os.Getenv("LOCKAWAY_TOKEN"), "Optional bearer token for HTTP API and /mcp"),
		dataDir:           fs.String("data-dir", defaultDataDir(), "Directory for unpacked images and container scratch layers"),
		defaultImg:        fs.String("image", "", "Default Windows container image"),
		isolation:         fs.String("isolation", defaultIsolation(), "Container isolation mode: process or hyperv"),
		defShell:          fs.String("default-shell", defaultShell(), "Default shell: powershell, pwsh, cmd, gitbash (alias: bash), or raw"),
		networkName:       fs.String("network", "nat", "HCN NAT network name"),
		ttl:               fs.Duration("ttl", 30*time.Minute, "Default idle TTL for persistent environments"),
		execTimeout:       fs.Duration("exec-timeout", 120*time.Second, "Default command execution timeout"),
		maxEnvs:           fs.Int("max-envs", 32, "Maximum concurrent active environments (0 = unlimited)"),
		warmPool:          fs.Int("warm-pool", defaultWarmPoolSize(), "Number of pre-warmed containers kept ready (0 disables)"),
		asyncDestroy:      fs.Bool("async-destroy", true, "Destroy containers asynchronously in the background"),
		reuseShell:        fs.Bool("reuse-shell", false, "Reuse a warm persistent shell process per container across simple exec calls (eliminates per-call shell startup overhead)"),
		enableGPU:         fs.Bool("gpu", false, "Map host WDDM GPU adapters into Process-isolated containers by default"),
		enableMCP:         fs.Bool("mcp", true, "Mount Streamable HTTP MCP endpoint at /mcp"),
		cleanupOrphans:    fs.Bool("cleanup-orphans", true, "Clean up orphaned LockAway HCS containers on startup"),
		allowedRootsCSV:   fs.String("allowed-host-roots", "", "Optional comma-separated host root directories permitted for mounts, copy, and copy-out"),
		disableHostMounts: fs.Bool("disable-host-mounts", false, "Forbid all host directory mounts and host<->container file copies"),
		logMaxMB:          fs.Int("log-max-mb", 10, "Maximum service.log file size in MiB before automatic rotation"),
		logMaxBackups:     fs.Int("log-max-backups", 3, "Number of rotated service.log backup files retained"),
		netFlags:          registerNetworkFlags(fs),
		resFlags:          registerResourceFlags(fs),
	}
}

func setIfUnset[T comparable](explicit map[string]bool, key string, dst *T, val T) {
	var zero T
	if !explicit[key] && val != zero {
		*dst = val
	}
}

func setPtrIfUnset[T any](explicit map[string]bool, key string, dst *T, ptr *T) {
	if !explicit[key] && ptr != nil {
		*dst = *ptr
	}
}

func (df *daemonFlagSet) resolve(fs *flag.FlagSet) (*daemonOptions, map[string]bool, error) {
	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})

	opts := &daemonOptions{
		serviceName:       *df.serviceName,
		addr:              *df.addr,
		pipe:              *df.pipe,
		pipeUsers:         splitCSV(*df.pipeUsersCSV),
		pipeSDDL:          *df.pipeSDDL,
		token:             *df.token,
		dataDir:           *df.dataDir,
		image:             *df.defaultImg,
		isolation:         *df.isolation,
		defaultShell:      *df.defShell,
		networkName:       *df.networkName,
		ttl:               *df.ttl,
		execTimeout:       *df.execTimeout,
		maxEnvs:           *df.maxEnvs,
		warmPool:          *df.warmPool,
		asyncDestroy:      *df.asyncDestroy,
		reuseShell:        *df.reuseShell,
		enableGPU:         *df.enableGPU,
		enableMCP:         *df.enableMCP,
		cleanupOrphans:    *df.cleanupOrphans,
		allowedHostRoots:  splitCSV(*df.allowedRootsCSV),
		disableHostMounts: *df.disableHostMounts,
		logMaxSizeMB:      *df.logMaxMB,
		logMaxBackups:     *df.logMaxBackups,
		res: config.ResourceLimitsConfig{
			MemoryMB:            *df.resFlags.memoryMB,
			CPUCount:            uint32(*df.resFlags.cpuCount),
			CPUMaximum:          int32(*df.resFlags.cpuMax),
			CPUWeight:           int32(*df.resFlags.cpuWeight),
			ScratchSizeGB:       *df.resFlags.scratchGB,
			StorageIOPSMax:      int32(*df.resFlags.storageIOPSMax),
			StorageBandwidthMax: int32(*df.resFlags.storageBandwidthMax),
			NetworkBandwidthMax: *df.resFlags.netBandwidthMax,
		},
	}

	var yamlNetPolicy *types.NetworkPolicy
	if cfgPath := strings.TrimSpace(*df.configPath); cfgPath != "" {
		sc, err := config.LoadServerConfig(cfgPath)
		if err != nil {
			return nil, nil, err
		}
		setIfUnset(explicit, "service-name", &opts.serviceName, sc.ServiceName)
		setIfUnset(explicit, "addr", &opts.addr, sc.Addr)
		setIfUnset(explicit, "pipe", &opts.pipe, sc.Pipe)
		if !explicit["pipe-users"] && len(sc.PipeUsers) > 0 {
			opts.pipeUsers = append([]string(nil), sc.PipeUsers...)
		}
		setIfUnset(explicit, "pipe-sddl", &opts.pipeSDDL, sc.PipeSDDL)
		setIfUnset(explicit, "token", &opts.token, sc.Token)
		setIfUnset(explicit, "data-dir", &opts.dataDir, sc.DataDir)
		setIfUnset(explicit, "image", &opts.image, sc.Image)
		setIfUnset(explicit, "isolation", &opts.isolation, sc.Isolation)
		setIfUnset(explicit, "default-shell", &opts.defaultShell, sc.DefaultShell)
		setIfUnset(explicit, "network", &opts.networkName, sc.Network)
		if !explicit["ttl"] && sc.TTL != "" {
			if d, err := sc.ParseTTL(opts.ttl); err != nil {
				return nil, nil, err
			} else {
				opts.ttl = d
			}
		}
		if !explicit["exec-timeout"] && sc.ExecTimeout != "" {
			if d, err := sc.ParseExecTimeout(opts.execTimeout); err != nil {
				return nil, nil, err
			} else {
				opts.execTimeout = d
			}
		}
		setPtrIfUnset(explicit, "max-envs", &opts.maxEnvs, sc.MaxEnvs)
		setPtrIfUnset(explicit, "warm-pool", &opts.warmPool, sc.WarmPool)
		setPtrIfUnset(explicit, "async-destroy", &opts.asyncDestroy, sc.AsyncDestroy)
		setPtrIfUnset(explicit, "reuse-shell", &opts.reuseShell, sc.ReuseShell)
		setPtrIfUnset(explicit, "gpu", &opts.enableGPU, sc.GPU)
		setPtrIfUnset(explicit, "mcp", &opts.enableMCP, sc.MCP)
		setPtrIfUnset(explicit, "cleanup-orphans", &opts.cleanupOrphans, sc.CleanupOrphans)
		if !explicit["allowed-host-roots"] && len(sc.AllowedHostRoots) > 0 {
			opts.allowedHostRoots = append([]string(nil), sc.AllowedHostRoots...)
		}
		setPtrIfUnset(explicit, "disable-host-mounts", &opts.disableHostMounts, sc.DisableHostMounts)
		if !explicit["log-max-mb"] && sc.Log.MaxSizeMB > 0 {
			opts.logMaxSizeMB = sc.Log.MaxSizeMB
		}
		setPtrIfUnset(explicit, "log-max-backups", &opts.logMaxBackups, sc.Log.MaxBackups)
		setIfUnset(explicit, "memory-mb", &opts.res.MemoryMB, sc.Resources.MemoryMB)
		setIfUnset(explicit, "cpus", &opts.res.CPUCount, sc.Resources.CPUCount)
		setIfUnset(explicit, "cpu-max", &opts.res.CPUMaximum, sc.Resources.CPUMaximum)
		setIfUnset(explicit, "cpu-weight", &opts.res.CPUWeight, sc.Resources.CPUWeight)
		setIfUnset(explicit, "scratch-gb", &opts.res.ScratchSizeGB, sc.Resources.ScratchSizeGB)
		setIfUnset(explicit, "storage-iops-max", &opts.res.StorageIOPSMax, sc.Resources.StorageIOPSMax)
		setIfUnset(explicit, "storage-bandwidth-max", &opts.res.StorageBandwidthMax, sc.Resources.StorageBandwidthMax)
		setIfUnset(explicit, "net-bandwidth-max", &opts.res.NetworkBandwidthMax, sc.Resources.NetworkBandwidthMax)
		if sc.NetworkPolicy != nil {
			resolved, err := netpolicy.ResolveEffectivePolicy(false, sc.NetworkPolicy.ToTypes())
			if err != nil {
				return nil, nil, fmt.Errorf("invalid network_policy in config: %w", err)
			}
			yamlNetPolicy = resolved
		}
	}

	cliNetPolicy, err := df.netFlags.buildPolicy(false)
	if err != nil {
		return nil, nil, err
	}
	if cliNetPolicy != nil {
		opts.netPolicy = cliNetPolicy
	} else {
		opts.netPolicy = yamlNetPolicy
	}
	return opts, explicit, nil
}

// --- Windows SCM Service Handler (`svc.Run`) ---

type lockawayWinService struct {
	startFn func() (stopFn func(context.Context) error, errCh <-chan error, err error)
}

func (s *lockawayWinService) Execute(_ []string, r <-chan svc.ChangeRequest, changes chan<- svc.Status) (bool, uint32) {
	const cmdsAccepted = svc.AcceptStop | svc.AcceptShutdown
	changes <- svc.Status{State: svc.StartPending}

	stopFn, errCh, err := s.startFn()
	if err != nil {
		log.Printf("service startup failed: %v", err)
		return true, 1
	}

	changes <- svc.Status{State: svc.Running, Accepts: cmdsAccepted}
	log.Printf("Windows Service entered Running state")

	shutdown := func() {
		changes <- svc.Status{State: svc.StopPending}
		log.Printf("Windows Service stopping gracefully...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if closeErr := stopFn(shutdownCtx); closeErr != nil {
			log.Printf("warning: service shutdown error: %v", closeErr)
		}
		log.Printf("Windows Service stopped cleanly")
	}

	for {
		select {
		case srvErr, ok := <-errCh:
			if ok && srvErr != nil {
				log.Printf("server fatal error: %v", srvErr)
				shutdown()
				return true, 2
			}
			return false, 0
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				changes <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				shutdown()
				return false, 0
			default:
			}
		}
	}
}

// --- `lockaway service` CLI subcommand ---

func cmdService(args []string) error {
	if len(args) == 0 {
		printServiceUsage()
		return errors.New("missing service action (expected install, uninstall, start, stop, restart, or status)")
	}
	action := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]

	switch action {
	case "install":
		return cmdServiceInstall(rest)
	case "uninstall", "remove":
		return cmdServiceUninstall(rest)
	case "start":
		return cmdServiceStart(rest)
	case "stop":
		return cmdServiceStop(rest)
	case "restart":
		return cmdServiceRestart(rest)
	case "status":
		return cmdServiceStatus(rest)
	case "-h", "--help", "help":
		printServiceUsage()
		return nil
	default:
		printServiceUsage()
		return fmt.Errorf("unknown service action %q (expected install, uninstall, start, stop, restart, or status)", action)
	}
}

func printServiceUsage() {
	fmt.Fprintln(os.Stderr, `Manage LockAway persistent Windows Service (run once as Administrator; subsequent calls need no elevation)

Usage:
  lockaway service install   [--config lockaway.yaml] [serve-flags...]   Install (or update) and start Windows Service
  lockaway service uninstall [flags]                                     Stop and remove Windows Service
  lockaway service start     [flags]                                     Start installed Windows Service
  lockaway service stop      [flags]                                     Gracefully stop Windows Service
  lockaway service restart   [flags]                                     Restart Windows Service
  lockaway service status    [flags]                                     Query service status and health (no Admin required)`)
}

func requireAdminForServiceOp(action string) error {
	if !runtime.IsCurrentProcessAdmin() {
		return fmt.Errorf("`lockaway service %s` requires an elevated Administrator shell", action)
	}
	return nil
}

func resolveInstallDataDir(rawDataDir string, explicitlySet bool, exePath string) (string, error) {
	if explicitlySet || strings.TrimSpace(os.Getenv("LOCKAWAY_DATA_DIR")) != "" {
		return filepath.Abs(rawDataDir)
	}
	candidates := []string{
		filepath.Join(".", ".lockaway"),
		filepath.Join(filepath.Dir(exePath), ".lockaway"),
		filepath.Join(filepath.Dir(filepath.Dir(exePath)), ".lockaway"),
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && st.IsDir() {
			return filepath.Abs(c)
		}
	}
	return filepath.Abs(rawDataDir)
}

func cmdServiceInstall(args []string) error {
	if err := requireAdminForServiceOp("install"); err != nil {
		return err
	}

	fs := flag.NewFlagSet("service install", flag.ExitOnError)
	manual := fs.Bool("manual", false, "Configure service as manual demand-start instead of automatic boot-start")
	startNow := fs.Bool("start", true, "Immediately start the service after installation and verify /health")
	force := fs.Bool("force", true, "Update/reinstall existing service if already installed")
	df := registerDaemonFlags(fs)
	_ = fs.Parse(args)

	opts, explicit, err := df.resolve(fs)
	if err != nil {
		return err
	}

	// Default Named Pipe for Windows Services (unless explicitly disabled with --pipe none or config pipe: none).
	if !explicit["pipe"] && opts.pipe == "" {
		opts.pipe = defaultPipeForService(opts.serviceName)
	}
	normPipe, hasPipe := netpipe.NormalizePipePath(opts.pipe)
	if !hasPipe && strings.TrimSpace(opts.pipe) != "" && !isAddrDisabled(opts.pipe) {
		normPipe = `\\.\pipe\` + strings.Trim(strings.TrimSpace(opts.pipe), `\/`)
		hasPipe = true
	}
	hasTCP := !isAddrDisabled(opts.addr)
	if !hasPipe && !hasTCP {
		return errors.New("at least one of --pipe or --addr must be enabled")
	}

	iso := types.IsolationMode(strings.TrimSpace(opts.isolation))
	if err := iso.Validate(); err != nil {
		return err
	}
	normShell, err := types.NormalizeShell(types.ShellType(opts.defaultShell))
	if err != nil {
		return fmt.Errorf("invalid --default-shell: %w", err)
	}
	if hasPipe {
		if _, err := netpipe.BuildPipeSDDL(opts.pipeUsers, opts.pipeSDDL); err != nil {
			return fmt.Errorf("invalid Named Pipe ACL: %w", err)
		}
	}
	if err := types.ValidateResourceLimits(iso, opts.res.MemoryMB, opts.res.CPUCount, opts.res.CPUMaximum, opts.res.CPUWeight, opts.res.StorageIOPSMax, opts.res.StorageBandwidthMax); err != nil {
		return err
	}

	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve executable path: %w", err)
	}
	exePath, err = filepath.Abs(exePath)
	if err != nil {
		return err
	}

	absDataDir, err := resolveInstallDataDir(opts.dataDir, explicit["data-dir"] || opts.dataDir != defaultDataDir(), exePath)
	if err != nil {
		return fmt.Errorf("resolve data-dir: %w", err)
	}
	if err := os.MkdirAll(absDataDir, 0o755); err != nil {
		return fmt.Errorf("create data-dir %q: %w", absDataDir, err)
	}

	serveArgs := []string{
		"serve",
		"--service-name", opts.serviceName,
		"--data-dir", absDataDir,
	}
	if strings.TrimSpace(*df.configPath) != "" {
		absCfg, cErr := filepath.Abs(strings.TrimSpace(*df.configPath))
		if cErr != nil {
			return fmt.Errorf("resolve --config path: %w", cErr)
		}
		serveArgs = append(serveArgs, "--config", absCfg)
	}
	if hasTCP {
		serveArgs = append(serveArgs, "--addr", opts.addr)
	} else {
		serveArgs = append(serveArgs, "--addr", "none")
	}
	if hasPipe {
		serveArgs = append(serveArgs, "--pipe", normPipe)
	} else {
		serveArgs = append(serveArgs, "--pipe", "none")
	}
	if len(opts.pipeUsers) > 0 {
		serveArgs = append(serveArgs, "--pipe-users", strings.Join(opts.pipeUsers, ","))
	}
	if opts.pipeSDDL != "" {
		serveArgs = append(serveArgs, "--pipe-sddl", opts.pipeSDDL)
	}
	serveArgs = append(serveArgs,
		"--isolation", string(iso),
		"--default-shell", string(normShell),
		"--network", opts.networkName,
		"--ttl", opts.ttl.String(),
		"--exec-timeout", opts.execTimeout.String(),
		"--max-envs", strconv.Itoa(opts.maxEnvs),
		"--warm-pool", strconv.Itoa(opts.warmPool),
		"--log-max-mb", strconv.Itoa(opts.logMaxSizeMB),
		"--log-max-backups", strconv.Itoa(opts.logMaxBackups),
		fmt.Sprintf("--async-destroy=%v", opts.asyncDestroy),
		fmt.Sprintf("--reuse-shell=%v", opts.reuseShell),
		fmt.Sprintf("--gpu=%v", opts.enableGPU),
		fmt.Sprintf("--mcp=%v", opts.enableMCP),
		fmt.Sprintf("--cleanup-orphans=%v", opts.cleanupOrphans),
		fmt.Sprintf("--disable-host-mounts=%v", opts.disableHostMounts),
	)
	appendStrFlag := func(flagName, val string) {
		if s := strings.TrimSpace(val); s != "" {
			serveArgs = append(serveArgs, flagName, s)
		}
	}
	appendIntFlag := func(flagName string, val int64) {
		if val > 0 {
			serveArgs = append(serveArgs, flagName, strconv.FormatInt(val, 10))
		}
	}
	appendUintFlag := func(flagName string, val uint64) {
		if val > 0 {
			serveArgs = append(serveArgs, flagName, strconv.FormatUint(val, 10))
		}
	}

	appendStrFlag("--allowed-host-roots", strings.Join(opts.allowedHostRoots, ","))
	appendStrFlag("--image", opts.image)
	appendStrFlag("--token", opts.token)
	// Forward CLI network flags if explicitly provided (YAML config is also re-read directly via --config).
	appendStrFlag("--net-mode", *df.netFlags.mode)
	appendStrFlag("--allow-domains", *df.netFlags.allowDomains)
	appendStrFlag("--deny-domains", *df.netFlags.denyDomains)
	appendStrFlag("--allow-cidrs", *df.netFlags.allowCIDRs)
	appendStrFlag("--deny-cidrs", *df.netFlags.denyCIDRs)
	appendStrFlag("--allow-ports", *df.netFlags.allowPorts)
	appendStrFlag("--deny-ports", *df.netFlags.denyPorts)
	if *df.netFlags.blockPrivateNet {
		serveArgs = append(serveArgs, "--block-private-net=true")
	}
	appendStrFlag("--upstream-dns", *df.netFlags.upstreamDNS)
	appendIntFlag("--memory-mb", opts.res.MemoryMB)
	appendUintFlag("--cpus", uint64(opts.res.CPUCount))
	appendIntFlag("--cpu-max", int64(opts.res.CPUMaximum))
	appendIntFlag("--cpu-weight", int64(opts.res.CPUWeight))
	appendUintFlag("--scratch-gb", opts.res.ScratchSizeGB)
	appendIntFlag("--storage-iops-max", int64(opts.res.StorageIOPSMax))
	appendIntFlag("--storage-bandwidth-max", int64(opts.res.StorageBandwidthMax))
	appendUintFlag("--net-bandwidth-max", opts.res.NetworkBandwidthMax)

	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect Windows Service Control Manager: %w", err)
	}
	defer m.Disconnect()

	if existing, openErr := m.OpenService(opts.serviceName); openErr == nil {
		if !*force {
			_ = existing.Close()
			return fmt.Errorf("Windows Service %q already exists (pass --force to update)", opts.serviceName)
		}
		_ = stopServiceAndWait(existing, 25*time.Second)
		deleteErr := existing.Delete()
		_ = existing.Close()
		if deleteErr != nil {
			return fmt.Errorf("delete existing service %q for update: %w", opts.serviceName, deleteErr)
		}
		for i := 0; i < 20; i++ {
			if runtime.QueryWindowsServiceState(opts.serviceName) == "not_installed" {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	}

	startType := uint32(mgr.StartAutomatic)
	if *manual {
		startType = mgr.StartManual
	}
	displayName := "LockAway Container Sandbox Service"
	if !strings.EqualFold(opts.serviceName, defaultWindowsServiceName) {
		displayName = fmt.Sprintf("LockAway Container Sandbox Service (%s)", opts.serviceName)
	}

	s, err := m.CreateService(opts.serviceName, exePath, mgr.Config{
		StartType:   startType,
		DisplayName: displayName,
		Description: "Native Windows HCS v2 Container Sandbox Service for AI Shell Execution (allows non-admin clients to run isolated containers via Named Pipe / HTTP / MCP / CLI).",
	}, serveArgs...)
	if err != nil {
		return fmt.Errorf("create Windows Service %q: %w", opts.serviceName, err)
	}
	defer s.Close()

	_ = s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 10 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
	}, 86400)

	clientURL := clientURLFromListenAddr(opts.addr)
	logFile := filepath.Join(absDataDir, "service.log")
	meta := serviceMetadata{
		ServiceName:   opts.serviceName,
		Pipe:          normPipe,
		URL:           clientURL,
		Addr:          opts.addr,
		DataDir:       absDataDir,
		LogFile:       logFile,
		TokenRequired: strings.TrimSpace(opts.token) != "",
		InstalledAt:   time.Now().UTC(),
	}
	if err := writeServiceMetadata(meta); err != nil {
		log.Printf("warning: failed to write service discovery metadata: %v", err)
	}

	probeTarget := normPipe
	if probeTarget == "" {
		probeTarget = clientURL
	}

	fmt.Printf("Installed Windows Service %q\n", opts.serviceName)
	fmt.Printf("  Binary:    %s\n", exePath)
	if normPipe != "" {
		fmt.Printf("  Pipe ACL:  %s\n", normPipe)
	}
	if clientURL != "" {
		fmt.Printf("  HTTP URL:  %s (MCP: %s/mcp)\n", clientURL, clientURL)
	}
	fmt.Printf("  Data Dir:  %s\n", absDataDir)
	fmt.Printf("  Log File:  %s (rotate: %d MiB x %d)\n", logFile, opts.logMaxSizeMB, opts.logMaxBackups)

	if *startNow {
		if err := s.Start(); err != nil {
			return fmt.Errorf("start Windows Service %q: %w (check %s)", opts.serviceName, err, logFile)
		}
		if err := waitForServiceHealthy(opts.serviceName, probeTarget, strings.TrimSpace(opts.token), 25*time.Second); err != nil {
			return fmt.Errorf("%w (check %s)", err, logFile)
		}
		fmt.Printf("Service %q is running and healthy. Subsequent CLI, MCP, and SDK calls no longer require Administrator privileges.\n", opts.serviceName)
	}
	return nil
}

func withWindowsService(op, svcName string, fn func(*mgr.Service) error) error {
	m, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect Windows Service Control Manager: %w", err)
	}
	defer m.Disconnect()

	s, err := m.OpenService(svcName)
	if err != nil {
		if op == "uninstall" {
			removeServiceMetadata(svcName)
		}
		return fmt.Errorf("open Windows Service %q: %w", svcName, err)
	}
	defer s.Close()
	return fn(s)
}

func cmdServiceUninstall(args []string) error {
	if err := requireAdminForServiceOp("uninstall"); err != nil {
		return err
	}
	fs := flag.NewFlagSet("service uninstall", flag.ExitOnError)
	svcName := fs.String("service-name", defaultServiceName(), "Windows Service name")
	_ = fs.Parse(args)

	if err := withWindowsService("uninstall", *svcName, func(s *mgr.Service) error {
		if err := stopServiceAndWait(s, 25*time.Second); err != nil {
			log.Printf("warning: stopping service %q before delete: %v", *svcName, err)
		}
		if err := s.Delete(); err != nil {
			return fmt.Errorf("delete Windows Service %q: %w", *svcName, err)
		}
		return nil
	}); err != nil {
		return err
	}
	removeServiceMetadata(*svcName)
	fmt.Printf("Stopped and uninstalled Windows Service %q.\n", *svcName)
	return nil
}

func cmdServiceStart(args []string) error {
	if err := requireAdminForServiceOp("start"); err != nil {
		return err
	}
	fs := flag.NewFlagSet("service start", flag.ExitOnError)
	svcName := fs.String("service-name", defaultServiceName(), "Windows Service name")
	token := fs.String("token", os.Getenv("LOCKAWAY_TOKEN"), "Optional bearer token for health check")
	_ = fs.Parse(args)

	alreadyRunning := false
	if err := withWindowsService("start", *svcName, func(s *mgr.Service) error {
		if st, err := s.Query(); err == nil && st.State == svc.Running {
			alreadyRunning = true
			return nil
		}
		if err := s.Start(); err != nil {
			return fmt.Errorf("start Windows Service %q: %w", *svcName, err)
		}
		return nil
	}); err != nil {
		return err
	}
	if alreadyRunning {
		fmt.Printf("Windows Service %q is already running.\n", *svcName)
		return nil
	}
	probeTarget := defaultPipeForService(*svcName)
	if meta := readServiceMetadata(*svcName); meta != nil {
		if meta.Pipe != "" {
			probeTarget = meta.Pipe
		} else if meta.URL != "" {
			probeTarget = meta.URL
		}
	}
	if err := waitForServiceHealthy(*svcName, probeTarget, strings.TrimSpace(*token), 25*time.Second); err != nil {
		return err
	}
	fmt.Printf("Windows Service %q started and healthy at %s.\n", *svcName, probeTarget)
	return nil
}

func cmdServiceStop(args []string) error {
	if err := requireAdminForServiceOp("stop"); err != nil {
		return err
	}
	fs := flag.NewFlagSet("service stop", flag.ExitOnError)
	svcName := fs.String("service-name", defaultServiceName(), "Windows Service name")
	_ = fs.Parse(args)

	if err := withWindowsService("stop", *svcName, func(s *mgr.Service) error {
		return stopServiceAndWait(s, 25*time.Second)
	}); err != nil {
		return err
	}
	fmt.Printf("Windows Service %q stopped.\n", *svcName)
	return nil
}

func cmdServiceRestart(args []string) error {
	if err := requireAdminForServiceOp("restart"); err != nil {
		return err
	}
	if err := cmdServiceStop(args); err != nil {
		return err
	}
	return cmdServiceStart(args)
}

func cmdServiceStatus(args []string) error {
	fs := flag.NewFlagSet("service status", flag.ExitOnError)
	svcName := fs.String("service-name", defaultServiceName(), "Windows Service name")
	token := fs.String("token", os.Getenv("LOCKAWAY_TOKEN"), "Optional bearer token")
	asJSON := fs.Bool("json", false, "Emit JSON report")
	_ = fs.Parse(args)

	report := serviceStatusReport{
		ServiceName: *svcName,
		SCMState:    runtime.QueryWindowsServiceState(*svcName),
	}
	var targets []string
	if meta := readServiceMetadata(*svcName); meta != nil {
		report.Pipe = meta.Pipe
		report.URL = meta.URL
		report.DataDir = meta.DataDir
		report.LogFile = meta.LogFile
		report.TokenRequired = meta.TokenRequired
		if meta.Pipe != "" {
			targets = append(targets, meta.Pipe)
		}
		if meta.URL != "" {
			targets = append(targets, meta.URL)
		}
	}
	if len(targets) == 0 && strings.EqualFold(*svcName, defaultWindowsServiceName) {
		targets = []string{netpipe.DefaultPipePath, "http://127.0.0.1:8080"}
	}
	if report.SCMState == "running" {
		for _, target := range targets {
			health, err := probeServiceHealth(target, strings.TrimSpace(*token), 2*time.Second)
			if err == nil {
				report.Reachable = true
				report.ActiveTarget = target
				report.Health = health
				report.HealthError = ""
				break
			}
			report.HealthError = err.Error()
		}
	}

	if *asJSON {
		return writePrettyJSON(report)
	}

	fmt.Printf("Service Name:   %s\n", report.ServiceName)
	fmt.Printf("SCM State:      %s\n", report.SCMState)
	if report.Pipe != "" {
		fmt.Printf("Named Pipe:     %s\n", report.Pipe)
	}
	if report.URL != "" {
		fmt.Printf("HTTP Endpoint:  %s\n", report.URL)
	}
	fmt.Printf("Reachable:      %v", report.Reachable)
	if report.ActiveTarget != "" {
		fmt.Printf(" (via %s)", report.ActiveTarget)
	}
	fmt.Println()
	if report.DataDir != "" {
		fmt.Printf("Data Dir:       %s\n", report.DataDir)
	}
	if report.LogFile != "" {
		fmt.Printf("Log File:       %s\n", report.LogFile)
	}
	if report.Health != nil {
		fmt.Printf("Runtime Config: image=%s, isolation=%s, default_shell=%s, net_mode=%s\n",
			report.Health.DefaultImage, report.Health.DefaultIsolation, report.Health.DefaultShell, report.Health.DefaultNetworkMode)
		fmt.Printf("Warm Pool:      ready=%d / size=%d (active_envs=%d, mcp=%v)\n",
			report.Health.WarmPoolReady, report.Health.WarmPoolSize, report.Health.ActiveEnvs, report.Health.MCPEnabled)
	} else if report.HealthError != "" {
		fmt.Printf("Health Error:   %s\n", report.HealthError)
	}
	return nil
}

func stopServiceAndWait(s *mgr.Service, timeout time.Duration) error {
	st, err := s.Query()
	if err != nil {
		return err
	}
	if st.State == svc.Stopped {
		return nil
	}
	if st.State != svc.StopPending {
		if _, err := s.Control(svc.Stop); err != nil {
			if st2, qErr := s.Query(); qErr == nil && st2.State == svc.Stopped {
				return nil
			}
			return fmt.Errorf("send stop control: %w", err)
		}
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st, err = s.Query()
		if err != nil {
			return err
		}
		if st.State == svc.Stopped {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return fmt.Errorf("timed out waiting %v for service to stop (last state=%d)", timeout, st.State)
}

func waitForServiceHealthy(serviceName, target, token string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		state := runtime.QueryWindowsServiceState(serviceName)
		if state == "stopped" {
			return fmt.Errorf("Windows Service %q exited unexpectedly during startup", serviceName)
		}
		if _, err := probeServiceHealth(target, token, 1500*time.Millisecond); err == nil {
			return nil
		} else {
			lastErr = err
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("Windows Service %q started, but %s (/health) did not become ready within %v: %v", serviceName, target, timeout, lastErr)
}
