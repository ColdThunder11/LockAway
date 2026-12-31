//go:build windows

package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/coldthunder11/lockaway/pkg/api"
	"github.com/coldthunder11/lockaway/pkg/config"
	"github.com/coldthunder11/lockaway/pkg/image"
	"github.com/coldthunder11/lockaway/pkg/logrotate"
	"github.com/coldthunder11/lockaway/pkg/manager"
	"github.com/coldthunder11/lockaway/pkg/mcpserver"
	"github.com/coldthunder11/lockaway/pkg/netpipe"
	"github.com/coldthunder11/lockaway/pkg/netpolicy"
	"github.com/coldthunder11/lockaway/pkg/runtime"
	"github.com/coldthunder11/lockaway/pkg/toolchain"
	"github.com/coldthunder11/lockaway/pkg/types"
	"golang.org/x/sys/windows/svc"
)

func main() {
	// Always log to stderr so `lockaway mcp` keeps stdout strictly for JSON-RPC.
	log.SetOutput(os.Stderr)
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[lockaway] ")

	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	subcmd := strings.ToLower(os.Args[1])
	args := os.Args[2:]

	var err error
	switch subcmd {
	case "serve":
		err = cmdServe(args)
	case "service", "svc":
		err = cmdService(args)
	case "mcp":
		err = cmdMCP(args)
	case "create":
		err = cmdCreate(args)
	case "ps", "ls":
		err = cmdPS(args)
	case "inspect":
		err = cmdInspect(args)
	case "stats":
		err = cmdStats(args)
	case "exec":
		err = cmdExec(args)
	case "attach":
		err = cmdAttach(args)
	case "rm", "destroy":
		err = cmdRM(args)
	case "pull":
		err = cmdPull(args)
	case "bake":
		err = cmdBake(args)
	case "tools":
		err = cmdTools(args)
	case "run":
		err = cmdRun(args)
	case "doctor":
		err = cmdDoctor(args)
	case "cleanup":
		err = cmdCleanup(args)
	case "-h", "--help", "help":
		printUsage()
		return
	default:
		printUsage()
		os.Exit(2)
	}

	if err != nil {
		log.Fatalf("error: %v", err)
	}
}

func printUsage() {
	fmt.Fprintln(os.Stderr, `LockAway - Native Windows HCS Container Sandbox for AI Shell Execution

Usage:
  lockaway service <action>  Install/start/stop/status/uninstall persistent Windows Service (run once as Admin)
  lockaway serve   [flags]   Start HTTP/NamedPipe API + Streamable HTTP MCP server (/mcp) in foreground
  lockaway mcp     [flags]   Start MCP server over stdio (auto-proxies to running service without Admin)
  lockaway create  [flags]   Create a persistent environment (supports -f sandbox.yaml)
  lockaway ps      [flags]   List active container environments
  lockaway inspect <env>     Show full JSON metadata (and --stats) of an environment
  lockaway stats   <env>     Show live CPU, Memory, Disk I/O, and Network stats of an environment
  lockaway exec    <env> ... Execute a command inside a running environment with live streaming
  lockaway attach  <env>     Attach local interactive terminal (ConPTY WebSocket) to an environment
  lockaway rm      <env...>  Destroy one or more environments (or --all)
  lockaway run     [flags]   Run a one-shot command in an ephemeral container (supports -f sandbox.yaml)
  lockaway pull    [flags]   Download & unpack a Windows Server Core OCI image
  lockaway bake    [flags]   Bake dev tools (python, node, dotnet, git, go, pwsh, java, msvc, rust) into a base image
  lockaway tools   [flags]   List built-in dev tool recipes available for baking
  lockaway doctor  [flags]   Check Windows HCS, Containers, Hyper-V, and LockAway Service readiness
  lockaway cleanup [flags]   Terminate & remove any orphaned LockAway HCS containers`)
}

func defaultDataDir() string {
	if v := strings.TrimSpace(os.Getenv("LOCKAWAY_DATA_DIR")); v != "" {
		return v
	}
	return filepath.Join(".", ".lockaway")
}

func defaultIsolation() string {
	if v := strings.TrimSpace(os.Getenv("LOCKAWAY_ISOLATION")); v != "" {
		return v
	}
	return string(runtime.DefaultIsolationForHost(runtime.DetectHostOS()))
}

func defaultShell() string {
	if v := strings.TrimSpace(os.Getenv("LOCKAWAY_DEFAULT_SHELL")); v != "" {
		return v
	}
	if v := strings.TrimSpace(os.Getenv("LOCKAWAY_SHELL")); v != "" {
		return v
	}
	return string(types.ShellPowerShell)
}

func defaultWarmPoolSize() int {
	if v := strings.TrimSpace(os.Getenv("LOCKAWAY_WARM_POOL")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return 1
}

func resolveRuntimeImage(store *image.Store, requested string, isolation types.IsolationMode) (string, error) {
	host := runtime.DetectHostOS()
	if v := strings.TrimSpace(requested); v != "" {
		return v, nil
	}
	if v := strings.TrimSpace(os.Getenv("LOCKAWAY_IMAGE")); v != "" {
		return v, nil
	}
	if store != nil {
		if devImg, err := store.Get(types.DefaultDevImage); err == nil {
			if runtime.CheckImageCompatibility(host, isolation, devImg.OSVersion) == nil {
				return types.DefaultDevImage, nil
			}
			log.Printf("warning: cached %s (os=%s) is not compatible with %s in %s isolation; auto-selecting compatible base image",
				devImg.Reference, devImg.OSVersion, host.Summary(), isolation)
		}
	}
	return runtime.SelectBaseImage(host, isolation)
}

type networkFlags struct {
	mode            *string
	allowDomains    *string
	denyDomains     *string
	allowCIDRs      *string
	denyCIDRs       *string
	allowPorts      *string
	denyPorts       *string
	blockPrivateNet *bool
	upstreamDNS     *string
}

func registerNetworkFlags(fs *flag.FlagSet) *networkFlags {
	return &networkFlags{
		mode:            fs.String("net-mode", "", "Network access mode: allow_all (default), denylist, allowlist, or none"),
		allowDomains:    fs.String("allow-domains", "", "Comma-separated allowed domains (supports wildcards like *.github.com; used in allowlist mode)"),
		denyDomains:     fs.String("deny-domains", "", "Comma-separated denied domains (supports wildcards; used in denylist/allowlist mode)"),
		allowCIDRs:      fs.String("allow-cidrs", "", "Comma-separated allowed IPv4 CIDRs or IPs (used in allowlist mode)"),
		denyCIDRs:       fs.String("deny-cidrs", "", "Comma-separated denied IPv4 CIDRs or IPs (used in denylist/allowlist/allow_all mode)"),
		allowPorts:      fs.String("allow-ports", "", "Comma-separated allowed TCP/UDP destination ports (e.g. 80,443; used in allowlist mode)"),
		denyPorts:       fs.String("deny-ports", "", "Comma-separated denied TCP/UDP destination ports (e.g. 25,445)"),
		blockPrivateNet: fs.Bool("block-private-net", false, "Block private/loopback/link-local RFC1918 and cloud metadata (169.254.0.0/16) ranges"),
		upstreamDNS:     fs.String("upstream-dns", "", "Optional comma-separated upstream DNS servers (host:port or IP) for the built-in DNS interceptor"),
	}
}

func splitCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func parsePortCSV(raw string) ([]uint16, error) {
	parts := splitCSV(raw)
	if len(parts) == 0 {
		return nil, nil
	}
	out := make([]uint16, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return nil, fmt.Errorf("invalid port %q: must be between 1 and 65535", p)
		}
		out = append(out, uint16(n))
	}
	return out, nil
}

func (nf *networkFlags) buildPolicy(legacyEnableNet bool) (*types.NetworkPolicy, error) {
	allowPorts, err := parsePortCSV(*nf.allowPorts)
	if err != nil {
		return nil, err
	}
	denyPorts, err := parsePortCSV(*nf.denyPorts)
	if err != nil {
		return nil, err
	}

	mode := types.NetworkMode(strings.ToLower(strings.TrimSpace(*nf.mode)))
	hasRules := len(splitCSV(*nf.allowDomains)) > 0 ||
		len(splitCSV(*nf.denyDomains)) > 0 ||
		len(splitCSV(*nf.allowCIDRs)) > 0 ||
		len(splitCSV(*nf.denyCIDRs)) > 0 ||
		len(allowPorts) > 0 ||
		len(denyPorts) > 0 ||
		*nf.blockPrivateNet ||
		len(splitCSV(*nf.upstreamDNS)) > 0

	if mode == "" && !hasRules {
		if legacyEnableNet {
			return netpolicy.ResolveEffectivePolicy(true, nil)
		}
		return nil, nil
	}
	if mode == "" {
		switch {
		case len(splitCSV(*nf.allowDomains)) > 0 || len(splitCSV(*nf.allowCIDRs)) > 0 || len(allowPorts) > 0:
			mode = types.NetworkModeAllowlist
		case len(splitCSV(*nf.denyDomains)) > 0 || len(splitCSV(*nf.denyCIDRs)) > 0 || len(denyPorts) > 0:
			mode = types.NetworkModeDenylist
		default:
			mode = types.NetworkModeAllowAll
		}
	}

	raw := &types.NetworkPolicy{
		Mode:            mode,
		AllowDomains:    splitCSV(*nf.allowDomains),
		DenyDomains:     splitCSV(*nf.denyDomains),
		AllowCIDRs:      splitCSV(*nf.allowCIDRs),
		DenyCIDRs:       splitCSV(*nf.denyCIDRs),
		AllowPorts:      allowPorts,
		DenyPorts:       denyPorts,
		BlockPrivateNet: *nf.blockPrivateNet,
		UpstreamDNS:     splitCSV(*nf.upstreamDNS),
	}
	return netpolicy.ResolveEffectivePolicy(legacyEnableNet, raw)
}

type resourceFlags struct {
	memoryMB            *int64
	cpuCount            *uint
	cpuMax              *int
	cpuWeight           *int
	scratchGB           *uint64
	storageIOPSMax      *int
	storageBandwidthMax *int
	netBandwidthMax     *uint64
}

func registerResourceFlags(fs *flag.FlagSet) *resourceFlags {
	return &resourceFlags{
		memoryMB:            fs.Int64("memory-mb", 0, "Memory limit in MiB (0 = platform default)"),
		cpuCount:            fs.Uint("cpus", 0, "Virtual CPU count (0 = default; mutually exclusive with --cpu-max/--cpu-weight in Process isolation)"),
		cpuMax:              fs.Int("cpu-max", 0, "CPU maximum cap on 1..10000 scale (10000 = 100%, e.g. 5000 = 50%)"),
		cpuWeight:           fs.Int("cpu-weight", 0, "Relative CPU scheduling weight on 1..10000 scale"),
		scratchGB:           fs.Uint64("scratch-gb", 0, "Writable container scratch disk size in GiB (0 = default 20 GiB)"),
		storageIOPSMax:      fs.Int("storage-iops-max", 0, "Disk IOPS cap via HCS v2 StorageQoS (0 = unlimited)"),
		storageBandwidthMax: fs.Int("storage-bandwidth-max", 0, "Disk throughput cap in bytes/sec via HCS v2 StorageQoS (0 = unlimited)"),
		netBandwidthMax:     fs.Uint64("net-bandwidth-max", 0, "Outbound network bandwidth cap in bytes/sec via HCN QOS (0 = unlimited)"),
	}
}

func writePrettyJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func finishExecResult(res *types.ExecResult, printOutput bool) error {
	if res == nil {
		return nil
	}
	if printOutput {
		if res.Stdout != "" {
			fmt.Fprint(os.Stdout, res.Stdout)
		}
		if res.Stderr != "" {
			fmt.Fprint(os.Stderr, res.Stderr)
		}
	}
	if res.TimedOut {
		return fmt.Errorf("command timed out after %dms", res.DurationMS)
	}
	if res.ExitCode != 0 {
		os.Exit(res.ExitCode)
	}
	return nil
}

func (rf *resourceFlags) applyTo(memoryMB *int64, cpuCount *uint32, cpuMax, cpuWeight *int32, scratchGB *uint64, iopsMax, bwMax *int32, netBwMax *uint64) {
	if *rf.memoryMB != 0 {
		*memoryMB = *rf.memoryMB
	}
	if *rf.cpuCount != 0 {
		*cpuCount = uint32(*rf.cpuCount)
	}
	if *rf.cpuMax != 0 {
		*cpuMax = int32(*rf.cpuMax)
	}
	if *rf.cpuWeight != 0 {
		*cpuWeight = int32(*rf.cpuWeight)
	}
	if *rf.scratchGB != 0 {
		*scratchGB = *rf.scratchGB
	}
	if *rf.storageIOPSMax != 0 {
		*iopsMax = int32(*rf.storageIOPSMax)
	}
	if *rf.storageBandwidthMax != 0 {
		*bwMax = int32(*rf.storageBandwidthMax)
	}
	if *rf.netBandwidthMax != 0 {
		*netBwMax = *rf.netBandwidthMax
	}
}

func mergeEnvFlags(dst map[string]string, pairs []string) (map[string]string, error) {
	if len(pairs) == 0 {
		return dst, nil
	}
	parsed, err := parseEnvAssignments(pairs)
	if err != nil {
		return nil, err
	}
	if dst == nil {
		dst = make(map[string]string, len(parsed))
	}
	for k, v := range parsed {
		dst[k] = v
	}
	return dst, nil
}

func buildManagerFromDaemonOpts(opts *daemonOptions, lockIsolation bool) (*manager.Manager, error) {
	iso := types.IsolationMode(strings.TrimSpace(opts.isolation))
	if iso == "" {
		iso = runtime.DefaultIsolationForHost(runtime.DetectHostOS())
	}
	if err := iso.Validate(); err != nil {
		return nil, err
	}
	normShell, err := types.NormalizeShell(types.ShellType(opts.defaultShell))
	if err != nil {
		return nil, fmt.Errorf("invalid --default-shell: %w", err)
	}

	configureDataTempDir(opts.dataDir)
	store, err := image.NewStore(opts.dataDir)
	if err != nil {
		return nil, err
	}
	resolvedImg, err := resolveRuntimeImage(store, opts.image, iso)
	if err != nil {
		return nil, err
	}
	rt, err := runtime.NewHCSRuntime(opts.dataDir, runtime.WithNetworkName(opts.networkName))
	if err != nil {
		return nil, err
	}
	if opts.cleanupOrphans {
		if n, err := rt.CleanupOrphans(context.Background()); err != nil {
			log.Printf("warning: orphan cleanup failed: %v", err)
		} else if n > 0 {
			log.Printf("cleaned up %d orphaned HCS containers", n)
		}
	}

	provider := &image.Provider{
		Store: store,
		Progress: func(stage, detail string) {
			log.Printf("image[%s]: %s", stage, detail)
		},
	}

	baker, err := toolchain.NewBaker(store, rt, func(stage, detail string) {
		log.Printf("bake[%s]: %s", stage, detail)
	})
	if err != nil {
		return nil, err
	}

	cfg := manager.Config{
		DefaultImage:               resolvedImg,
		DefaultIsolation:           iso,
		DefaultShell:               normShell,
		LockIsolation:              lockIsolation,
		DefaultNetworkPolicy:       opts.netPolicy,
		DefaultEnableGPU:           opts.enableGPU,
		DefaultMemoryMB:            opts.res.MemoryMB,
		DefaultCPUCount:            opts.res.CPUCount,
		DefaultCPUMaximum:          opts.res.CPUMaximum,
		DefaultCPUWeight:           opts.res.CPUWeight,
		DefaultScratchSizeGB:       opts.res.ScratchSizeGB,
		DefaultStorageIOPSMax:      opts.res.StorageIOPSMax,
		DefaultStorageBandwidthMax: opts.res.StorageBandwidthMax,
		DefaultNetworkBandwidthMax: opts.res.NetworkBandwidthMax,
		AllowedHostRoots:           opts.allowedHostRoots,
		DisableHostMounts:          opts.disableHostMounts,
		WarmPoolSize:               opts.warmPool,
		AsyncDestroy:               opts.asyncDestroy,
		DefaultReuseShell:          opts.reuseShell,
		DefaultTTL:                 opts.ttl,
		DefaultExecTimeout:         opts.execTimeout,
		MaxEnvs:                    opts.maxEnvs,
		Baker:                      baker,
	}
	if err := types.ValidateResourceLimits(iso, cfg.DefaultMemoryMB, cfg.DefaultCPUCount, cfg.DefaultCPUMaximum, cfg.DefaultCPUWeight, cfg.DefaultStorageIOPSMax, cfg.DefaultStorageBandwidthMax); err != nil {
		return nil, err
	}

	mgr, err := manager.New(rt, provider, cfg)
	if err != nil {
		return nil, err
	}
	return mgr, nil
}

func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	df := registerDaemonFlags(fs)
	_ = fs.Parse(args)

	opts, _, err := df.resolve(fs)
	if err != nil {
		return err
	}

	startInstance := func() (func(context.Context) error, <-chan error, error) {
		hasTCP := !isAddrDisabled(opts.addr)
		hasPipe := !isAddrDisabled(opts.pipe)
		if !hasTCP && !hasPipe {
			return nil, nil, errors.New("at least one of --addr or --pipe must be enabled")
		}

		mgr, err := buildManagerFromDaemonOpts(opts, true)
		if err != nil {
			return nil, nil, err
		}

		apiSrv := api.NewServer(mgr, api.ServerConfig{
			BearerToken: opts.token,
			EnableMCP:   opts.enableMCP,
		})

		var servers []*http.Server
		errCh := make(chan error, 2)

		if hasPipe {
			pipeLn, normPipe, pErr := netpipe.Listen(opts.pipe, opts.pipeUsers, opts.pipeSDDL)
			if pErr != nil {
				_ = mgr.Close(context.Background())
				return nil, nil, pErr
			}
			pipeSrv := &http.Server{
				Handler:           apiSrv,
				ReadHeaderTimeout: 15 * time.Second,
			}
			servers = append(servers, pipeSrv)
			go func() {
				log.Printf("listening on Named Pipe %s (users=%v)", normPipe, opts.pipeUsers)
				if sErr := pipeSrv.Serve(pipeLn); sErr != nil && !errors.Is(sErr, http.ErrServerClosed) {
					errCh <- sErr
				}
			}()
		}

		if hasTCP {
			tcpSrv := &http.Server{
				Addr:              opts.addr,
				Handler:           apiSrv,
				ReadHeaderTimeout: 15 * time.Second,
			}
			servers = append(servers, tcpSrv)
			go func() {
				log.Printf("listening on http://%s (data-dir=%s, image=%s, isolation=%s, default-shell=%s, net-mode=%s, warm-pool=%d, async-destroy=%v, mcp=%v)",
					opts.addr, opts.dataDir, mgr.DefaultImage(), mgr.DefaultIsolation(), mgr.DefaultShell(), mgr.DefaultNetworkMode(), opts.warmPool, opts.asyncDestroy, opts.enableMCP)
				if sErr := tcpSrv.ListenAndServe(); sErr != nil && !errors.Is(sErr, http.ErrServerClosed) {
					errCh <- sErr
				}
			}()
		} else {
			log.Printf("TCP listener disabled (--addr=none); serving exclusively over Named Pipe (data-dir=%s, image=%s, isolation=%s, default-shell=%s, net-mode=%s, warm-pool=%d)",
				opts.dataDir, mgr.DefaultImage(), mgr.DefaultIsolation(), mgr.DefaultShell(), mgr.DefaultNetworkMode(), opts.warmPool)
		}

		stopFn := func(shutdownCtx context.Context) error {
			for _, srv := range servers {
				_ = srv.Shutdown(shutdownCtx)
			}
			return mgr.Close(shutdownCtx)
		}
		return stopFn, errCh, nil
	}

	if isSvc, err := svc.IsWindowsService(); err == nil && isSvc {
		if absDir, aErr := filepath.Abs(opts.dataDir); aErr == nil {
			maxBytes := int64(opts.logMaxSizeMB) * 1024 * 1024
			if rotWriter, lErr := logrotate.New(filepath.Join(absDir, "service.log"), maxBytes, opts.logMaxBackups); lErr == nil {
				defer rotWriter.Close()
				log.SetOutput(rotWriter)
			}
		}
		return svc.Run(opts.serviceName, &lockawayWinService{startFn: startInstance})
	}

	stopFn, errCh, err := startInstance()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	select {
	case err := <-errCh:
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = stopFn(shutdownCtx)
		return err
	case <-ctx.Done():
		log.Printf("shutting down gracefully...")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return stopFn(shutdownCtx)
	}
}

func cmdMCP(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ExitOnError)
	df := registerDaemonFlags(fs)
	remoteFlags := &remoteClientFlags{
		remote: fs.String("remote", os.Getenv("LOCKAWAY_REMOTE"), "Optional LockAway service endpoint (e.g. \\\\.\\pipe\\lockaway or http://127.0.0.1:8080)"),
		token:  df.token,
		local:  fs.Bool("local", false, "Force direct in-process HCS execution instead of routing through the LockAway Windows Service"),
	}
	_ = fs.Parse(args)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	_, remoteTarget, token, useRemote, err := resolveRemoteClient(remoteFlags, true)
	if err != nil {
		return err
	}
	if useRemote {
		log.Printf("bridging MCP stdio to LockAway service at %s (no Administrator privileges required)", remoteTarget)
		return mcpserver.RunStdioProxy(ctx, remoteTarget, token)
	}

	opts, _, err := df.resolve(fs)
	if err != nil {
		return err
	}
	mgr, err := buildManagerFromDaemonOpts(opts, true)
	if err != nil {
		return err
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = mgr.Close(shutdownCtx)
	}()

	log.Printf("starting standalone MCP stdio server (data-dir=%s, image=%s, isolation=%s, default-shell=%s, net-mode=%s, warm-pool=%d, async-destroy=%v)",
		opts.dataDir, mgr.DefaultImage(), mgr.DefaultIsolation(), mgr.DefaultShell(), mgr.DefaultNetworkMode(), opts.warmPool, opts.asyncDestroy)
	return mcpserver.RunStdio(ctx, mgr)
}

func cmdPull(args []string) error {
	fs := flag.NewFlagSet("pull", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "Directory for unpacked image layers")
	imgRef := fs.String("image", "", "Windows OCI image reference (defaults to auto-selected compatible servercore image for this Windows OS and isolation mode)")
	isolation := fs.String("isolation", defaultIsolation(), "Target isolation mode used when auto-selecting base image: process or hyperv")
	force := fs.Bool("force", false, "Force re-download and re-import")
	remoteFlags := registerRemoteClientFlags(fs)
	_ = fs.Parse(args)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client, remoteURL, _, useRemote, err := resolveRemoteClient(remoteFlags, true)
	if err != nil {
		return err
	}
	if useRemote {
		log.Printf("routing image pull via LockAway service at %s", remoteURL)
		info, err := client.PullImage(ctx, types.PullImageRequest{
			Reference: strings.TrimSpace(*imgRef),
			Force:     *force,
		})
		if err != nil {
			return err
		}
		return writePrettyJSON(info)
	}

	targetRef := strings.TrimSpace(*imgRef)
	if targetRef == "" {
		iso := types.IsolationMode(strings.TrimSpace(*isolation))
		selected, err := runtime.SelectBaseImage(runtime.DetectHostOS(), iso)
		if err != nil {
			return err
		}
		targetRef = selected
		log.Printf("auto-selected base image %s for %s (isolation=%s)", targetRef, runtime.DetectHostOS().Summary(), iso)
	}

	configureDataTempDir(*dataDir)
	store, err := image.NewStore(*dataDir)
	if err != nil {
		return err
	}

	info, err := store.Pull(ctx, targetRef, *force, func(stage, detail string) {
		log.Printf("[%s] %s", stage, detail)
	})
	if err != nil {
		return err
	}
	return writePrettyJSON(info)
}

func cmdTools(args []string) error {
	fs := flag.NewFlagSet("tools", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "Emit JSON")
	_ = fs.Parse(args)

	recipes := toolchain.ListRecipes()
	if *asJSON {
		return writePrettyJSON(recipes)
	}
	for _, r := range recipes {
		fmt.Printf("%-10s default=%-10s dir=%-18s %s\n", r.Name, r.DefaultVersion, r.InstallDir, r.Description)
	}
	return nil
}

func cmdBake(args []string) error {
	fs := flag.NewFlagSet("bake", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "Directory for images, layers, and download cache")
	baseImg := fs.String("base", "", "Base Windows image reference (defaults to auto-selected compatible servercore image for this Windows OS and isolation mode)")
	targetImg := fs.String("name", "lockaway/servercore-dev:latest", "Target local image reference")
	toolsCSV := fs.String("tools", "python,node,dotnet,git,go,pwsh,java", "Comma-separated dev tools (available: python,node,dotnet,git,go,pwsh,java,msvc,rust; python bundles uv, node bundles pnpm, java bundles maven)")
	isolation := fs.String("isolation", defaultIsolation(), "Isolation mode during baking: process or hyperv (defaults to hyperv on Windows 10, process on Windows 11 / Windows Server)")
	setupScript := fs.String("setup-script", "", "Optional custom PowerShell setup script executed after tool install")
	setupFile := fs.String("setup-file", "", "Optional path to a custom PowerShell setup script file")
	enableNet := fs.Bool("network", false, "Attach container to host HNS NAT network during baking")
	layerFormat := fs.String("layer-format", "auto", "Baked image layer format: auto (cimfs when supported), cimfs, or wcifs")
	force := fs.Bool("force", false, "Rebuild target image even if already cached")
	remoteFlags := registerRemoteClientFlags(fs)
	_ = fs.Parse(args)

	toolSpecs := splitCSV(*toolsCSV)

	script := *setupScript
	if strings.TrimSpace(*setupFile) != "" {
		raw, err := os.ReadFile(*setupFile)
		if err != nil {
			return fmt.Errorf("read setup file %q: %w", *setupFile, err)
		}
		if script != "" {
			script += "\n"
		}
		script += string(raw)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	bakeReq := types.BakeImageRequest{
		BaseImage:     *baseImg,
		TargetImage:   *targetImg,
		Tools:         toolSpecs,
		SetupScript:   script,
		Isolation:     types.IsolationMode(*isolation),
		EnableNetwork: *enableNet,
		LayerFormat:   *layerFormat,
		Force:         *force,
	}

	client, remoteURL, _, useRemote, err := resolveRemoteClient(remoteFlags, true)
	if err != nil {
		return err
	}
	if useRemote {
		log.Printf("routing image bake via LockAway service at %s", remoteURL)
		res, err := client.BakeImage(ctx, bakeReq)
		if err != nil {
			return err
		}
		return writePrettyJSON(res)
	}

	configureDataTempDir(*dataDir)
	store, err := image.NewStore(*dataDir)
	if err != nil {
		return err
	}
	rt, err := runtime.NewHCSRuntime(*dataDir)
	if err != nil {
		return err
	}
	baker, err := toolchain.NewBaker(store, rt, func(stage, detail string) {
		log.Printf("[%s] %s", stage, detail)
	})
	if err != nil {
		return err
	}

	res, err := baker.Bake(ctx, bakeReq)
	if err != nil {
		return err
	}
	return writePrettyJSON(res)
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfgFile := fs.String("f", "", "Optional path to YAML/JSON container configuration file")
	fs.StringVar(cfgFile, "file", "", "Optional path to YAML/JSON container configuration file")
	dataDir := fs.String("data-dir", defaultDataDir(), "Directory for images and scratch layers")
	imgRef := fs.String("image", "", "Windows container image")
	isolation := fs.String("isolation", defaultIsolation(), "Isolation mode: process or hyperv")
	shell := fs.String("shell", defaultShell(), "Shell: powershell, pwsh, cmd, gitbash (alias: bash), or raw")
	workDir := fs.String("workdir", `C:\`, "Working directory inside container")
	timeout := fs.Duration("timeout", 120*time.Second, "Execution timeout")
	enableNet := fs.Bool("network", false, "Attach container to host HNS NAT network (shorthand for --net-mode=allow_all)")
	networkName := fs.String("network-name", "nat", "HCN NAT network name")
	enableGPU := fs.Bool("gpu", false, "Map host WDDM GPU adapters into the container (Process isolation / HCS v2)")
	var envPairs stringSliceFlag
	var mountSpecs stringSliceFlag
	fs.Var(&envPairs, "e", "Environment variable KEY=VALUE (repeatable)")
	fs.Var(&mountSpecs, "mount", "Bind mount HOST_PATH:CONTAINER_PATH[:ro] (repeatable)")
	remoteFlags := registerRemoteClientFlags(fs)
	netFlags := registerNetworkFlags(fs)
	resFlags := registerResourceFlags(fs)
	_ = fs.Parse(args)

	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})

	var runReq types.RunEphemeralRequest
	if strings.TrimSpace(*cfgFile) != "" {
		loaded, err := config.LoadContainerConfig(*cfgFile)
		if err != nil {
			return err
		}
		runReq = loaded.ToRunEphemeralRequest("", "")
	}

	if cliCmd := strings.TrimSpace(strings.Join(fs.Args(), " ")); cliCmd != "" {
		runReq.Command = cliCmd
	}
	if strings.TrimSpace(runReq.Command) == "" {
		return errors.New("usage: lockaway run [-f sandbox.yaml] [flags] <command>")
	}

	if explicit["image"] || (runReq.Image == "" && *imgRef != "") {
		runReq.Image = strings.TrimSpace(*imgRef)
	}
	if explicit["isolation"] || runReq.Isolation == "" {
		runReq.Isolation = types.IsolationMode(*isolation)
	}
	if explicit["shell"] {
		runReq.Shell = types.ShellType(*shell)
	}
	if explicit["workdir"] || runReq.WorkDir == "" {
		runReq.WorkDir = *workDir
	}
	if explicit["timeout"] || runReq.TimeoutSeconds == 0 {
		runReq.TimeoutSeconds = int(timeout.Seconds())
	}
	if *enableNet {
		runReq.EnableNetwork = true
	}
	if *enableGPU {
		runReq.EnableGPU = true
	}
	var err error
	runReq.Env, err = mergeEnvFlags(runReq.Env, envPairs)
	if err != nil {
		return err
	}
	if len(mountSpecs) > 0 {
		parsedMounts, err := parseMountFlags(mountSpecs)
		if err != nil {
			return err
		}
		runReq.Mounts = append(runReq.Mounts, parsedMounts...)
	}
	if cliNetPol, err := netFlags.buildPolicy(*enableNet); err != nil {
		return err
	} else if cliNetPol != nil {
		runReq.NetworkPolicy = cliNetPol
	}
	resFlags.applyTo(
		&runReq.MemoryMB, &runReq.CPUCount, &runReq.CPUMaximum, &runReq.CPUWeight,
		&runReq.ScratchSizeGB, &runReq.StorageIOPSMax, &runReq.StorageBandwidthMax, &runReq.NetworkBandwidthMax,
	)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client, _, _, useRemote, err := resolveRemoteClient(remoteFlags, true)
	if err != nil {
		return err
	}
	if useRemote {
		res, err := client.RunEphemeral(ctx, runReq)
		if err != nil {
			return err
		}
		return finishExecResult(res, true)
	}

	if runReq.Shell == "" {
		runReq.Shell = types.ShellType(*shell)
	}
	localOpts := &daemonOptions{
		dataDir:      *dataDir,
		image:        runReq.Image,
		isolation:    string(runReq.Isolation),
		defaultShell: string(runReq.Shell),
		networkName:  *networkName,
		ttl:          5 * time.Minute,
		execTimeout:  *timeout,
		maxEnvs:      4,
		enableGPU:    runReq.EnableGPU,
	}
	mgr, err := buildManagerFromDaemonOpts(localOpts, false)
	if err != nil {
		return err
	}
	defer mgr.Close(context.Background())

	runReq.Image = mgr.DefaultImage()
	res, err := mgr.RunEphemeral(ctx, runReq)
	if err != nil {
		return err
	}
	return finishExecResult(res, true)
}

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "Emit JSON report")
	_ = fs.Parse(args)

	report := runtime.DiagnoseHost()
	if *asJSON {
		return writePrettyJSON(report)
	}

	fmt.Printf("Host OS:                %s (default isolation: %s)\n", report.HostOS.Summary(), report.DefaultIsolation)
	fmt.Printf("HCS Engine:             %s (CimFS=%v, BindFilter=%v)\n", report.HCSEngine, report.CimFSSupported, report.BindFilterReady)
	fmt.Printf("Recommended Image:      %s\n", report.RecommendedImage)
	if report.ProcessImage.Supported {
		fmt.Printf("Process Base Image:     %s (supported: %s)\n", report.ProcessImage.RecommendedImage, strings.Join(report.ProcessImage.SupportedImages, ", "))
	} else {
		fmt.Printf("Process Base Image:     unsupported (%s)\n", report.ProcessImage.Note)
	}
	if report.HyperVImage.Supported {
		fmt.Printf("Hyper-V Base Image:     %s (supported: %s)\n", report.HyperVImage.RecommendedImage, strings.Join(report.HyperVImage.SupportedImages, ", "))
	} else {
		fmt.Printf("Hyper-V Base Image:     unsupported (%s)\n", report.HyperVImage.Note)
	}
	fmt.Printf("Elevated Administrator: %v\n", report.IsAdmin)
	fmt.Printf("LockAway Service:       %s\n", report.Services["LockAway"])
	fmt.Printf("Services:               vmcompute=%s, wcifs=%s, hns=%s, vmms=%s\n",
		report.Services["vmcompute"], report.Services["wcifs"], report.Services["hns"], report.Services["vmms"])
	fmt.Printf("Optional Features:      Containers=%s, Microsoft-Hyper-V=%s, VirtualMachinePlatform=%s\n",
		report.Features["Containers"], report.Features["Microsoft-Hyper-V"], report.Features["VirtualMachinePlatform"])
	fmt.Printf("Process Isolation:      ready=%v\n", report.ProcessReady)
	fmt.Printf("Hyper-V Isolation:      ready=%v\n", report.HyperVReady)
	fmt.Printf("Active LockAway Envs:   %d\n", report.ActiveLockAwayEnvs)
	if report.HCSQueryError != "" {
		fmt.Printf("HCS Query Error:        %s\n", report.HCSQueryError)
	}
	if len(report.Recommendations) > 0 {
		fmt.Println("\nRecommendations:")
		for _, rec := range report.Recommendations {
			fmt.Printf("  - %s\n", rec)
		}
	}
	return nil
}

func cmdCleanup(args []string) error {
	fs := flag.NewFlagSet("cleanup", flag.ExitOnError)
	dataDir := fs.String("data-dir", defaultDataDir(), "Directory containing sandboxes and layers")
	pruneLayers := fs.Bool("prune-layers", false, "Also destroy unreferenced layers left behind by rebuilt images")
	_ = fs.Parse(args)

	rt, err := runtime.NewHCSRuntime(*dataDir)
	if err != nil {
		return err
	}
	n, err := rt.CleanupOrphans(context.Background())
	if err != nil {
		return err
	}
	fmt.Printf("Cleaned up %d orphaned LockAway container(s).\n", n)

	if *pruneLayers {
		store, err := image.NewStore(*dataDir)
		if err != nil {
			return err
		}
		pruned, err := store.PruneUnusedLayers()
		if err != nil {
			return err
		}
		fmt.Printf("Pruned %d unreferenced layer(s).\n", pruned)
	}
	return nil
}

// configureDataTempDir directs process TMP/TEMP to <data-dir>/tmp so large
// hcsshim layer export/import staging and cp-out temp dirs stay on the data
// volume instead of exhausting the OS system drive.
func configureDataTempDir(dataDir string) {
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return
	}
	tmpDir := filepath.Join(abs, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return
	}
	_ = os.Setenv("TMP", tmpDir)
	_ = os.Setenv("TEMP", tmpDir)
}
