//go:build windows

package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"golang.org/x/sys/windows"

	"github.com/coldthunder11/lockaway/pkg/config"
	"github.com/coldthunder11/lockaway/pkg/sdk"
	"github.com/coldthunder11/lockaway/pkg/types"
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(val string) error {
	*s = append(*s, val)
	return nil
}

func parseEnvAssignments(pairs []string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(pairs))
	for _, p := range pairs {
		idx := strings.IndexByte(p, '=')
		if idx <= 0 {
			return nil, fmt.Errorf("invalid -e %q (expected KEY=VALUE)", p)
		}
		out[strings.TrimSpace(p[:idx])] = p[idx+1:]
	}
	return out, nil
}

// parseMountFlag parses "D:\HostDir:C:\ContainerDir[:ro]".
func parseMountFlags(specs []string) ([]types.MountSpec, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	out := make([]types.MountSpec, 0, len(specs))
	for _, raw := range specs {
		s := strings.TrimSpace(raw)
		readOnly := false
		lower := strings.ToLower(s)
		if strings.HasSuffix(lower, ":ro") {
			readOnly = true
			s = s[:len(s)-3]
		} else if strings.HasSuffix(lower, ":rw") {
			s = s[:len(s)-3]
		}
		// Split "<hostPath>:<containerPath>" while preserving Windows drive colons (e.g. D:\a:C:\b).
		splitIdx := -1
		for i := 2; i < len(s); i++ {
			if s[i] == ':' {
				splitIdx = i
				break
			}
		}
		if splitIdx <= 0 || splitIdx >= len(s)-1 {
			return nil, fmt.Errorf("invalid --mount %q (expected HOST_PATH:CONTAINER_PATH[:ro])", raw)
		}
		out = append(out, types.MountSpec{
			HostPath:      s[:splitIdx],
			ContainerPath: s[splitIdx+1:],
			ReadOnly:      readOnly,
		})
	}
	return out, nil
}

func requireServiceClient(rf *remoteClientFlags, longRunning bool) (*sdk.Client, error) {
	cli, _, _, useRemote, err := resolveRemoteClient(rf, longRunning)
	if err != nil {
		return nil, err
	}
	if useRemote && cli != nil {
		return cli, nil
	}
	// Even when running as Administrator without service.json, try default pipe then default TCP.
	tok := ""
	if rf != nil {
		tok = strings.TrimSpace(*rf.token)
	}
	for _, candidate := range []string{`\\.\pipe\lockaway`, "http://127.0.0.1:8080"} {
		if _, hErr := probeServiceHealth(candidate, tok, 1000*time.Millisecond); hErr == nil {
			return newConfiguredSDKClient(candidate, tok, longRunning), nil
		}
	}
	return nil, errors.New("no running LockAway service found; start `lockaway service install` or `lockaway serve`, or pass --remote")
}

// cmdCreate creates a persistent environment from CLI flags and/or a YAML container config file (`-f sandbox.yaml`).
func cmdCreate(args []string) error {
	fs := flag.NewFlagSet("create", flag.ExitOnError)
	cfgFile := fs.String("f", "", "Path to YAML/JSON container configuration file")
	fs.StringVar(cfgFile, "file", "", "Path to YAML/JSON container configuration file")
	name := fs.String("name", "", "Optional custom environment name")
	imgRef := fs.String("image", "", "Container image override")
	workDir := fs.String("workdir", "", "Default working directory inside container")
	ttlSec := fs.Int("ttl-seconds", 0, "Idle TTL in seconds (0 = server default, -1 = never expire)")
	enableNet := fs.Bool("network", false, "Enable outbound NAT networking (allow_all)")
	enableGPU := fs.Bool("gpu", false, "Enable GPU mapping (Process isolation)")
	asJSON := fs.Bool("json", false, "Emit full JSON EnvInfo")
	var envPairs stringSliceFlag
	var mountSpecs stringSliceFlag
	fs.Var(&envPairs, "e", "Environment variable KEY=VALUE (repeatable)")
	fs.Var(&mountSpecs, "mount", "Bind mount HOST_PATH:CONTAINER_PATH[:ro] (repeatable)")
	remoteFlags := registerRemoteClientFlags(fs)
	netFlags := registerNetworkFlags(fs)
	resFlags := registerResourceFlags(fs)
	_ = fs.Parse(args)

	var req types.CreateEnvRequest
	var yamlSpec *config.ContainerConfig
	if strings.TrimSpace(*cfgFile) != "" {
		loaded, err := config.LoadContainerConfig(*cfgFile)
		if err != nil {
			return err
		}
		yamlSpec = loaded
		req = loaded.ToCreateEnvRequest()
	}

	if *name != "" {
		req.Name = *name
	}
	if *imgRef != "" {
		req.Image = *imgRef
	}
	if *workDir != "" {
		req.WorkDir = *workDir
	}
	if *ttlSec != 0 {
		req.TTLSeconds = *ttlSec
	}
	if *enableNet {
		req.EnableNetwork = true
	}
	if *enableGPU {
		req.EnableGPU = true
	}
	var err error
	req.Env, err = mergeEnvFlags(req.Env, envPairs)
	if err != nil {
		return err
	}
	if len(mountSpecs) > 0 {
		parsedMounts, err := parseMountFlags(mountSpecs)
		if err != nil {
			return err
		}
		req.Mounts = append(req.Mounts, parsedMounts...)
	}
	if cliNetPol, err := netFlags.buildPolicy(false); err != nil {
		return err
	} else if cliNetPol != nil {
		req.NetworkPolicy = cliNetPol
	}
	resFlags.applyTo(
		&req.MemoryMB, &req.CPUCount, &req.CPUMaximum, &req.CPUWeight,
		&req.ScratchSizeGB, &req.StorageIOPSMax, &req.StorageBandwidthMax, &req.NetworkBandwidthMax,
	)

	client, err := requireServiceClient(remoteFlags, true)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	info, err := client.CreateEnv(ctx, req)
	if err != nil {
		return err
	}

	// Apply declarative background processes and port forwards from YAML if configured.
	if yamlSpec != nil {
		for _, p := range yamlSpec.Processes {
			if _, pErr := client.StartProcess(ctx, info.ID, types.StartProcessRequest{
				Name:           p.Name,
				Command:        p.Command,
				Shell:          p.Shell,
				WorkDir:        p.WorkDir,
				Env:            p.Env,
				Stdin:          p.Stdin,
				User:           p.User,
				TimeoutSeconds: p.TimeoutSeconds,
				Interactive:    p.Interactive,
				TTY:            p.TTY,
			}); pErr != nil {
				return fmt.Errorf("environment %s created, but failed to start process %q: %w", info.ID, p.Name, pErr)
			}
		}
		for _, pf := range yamlSpec.Ports {
			if _, fErr := client.ForwardPort(ctx, info.ID, types.PortForwardRequest{
				ContainerPort: pf.ContainerPort,
				HostPort:      pf.HostPort,
				HostIP:        pf.HostIP,
				Protocol:      pf.Protocol,
			}); fErr != nil {
				return fmt.Errorf("environment %s created, but failed to forward port %d: %w", info.ID, pf.ContainerPort, fErr)
			}
		}
		if len(yamlSpec.Ports) > 0 {
			if refreshed, gErr := client.GetEnv(ctx, info.ID); gErr == nil {
				info = refreshed
			}
		}
	}

	if *asJSON {
		return writePrettyJSON(info)
	}
	label := info.ID
	if info.Name != "" {
		label = fmt.Sprintf("%s (%s)", info.ID, info.Name)
	}
	fmt.Printf("Created environment %s [status=%s isolation=%s warm_pool=%v ip=%s]\n",
		label, info.Status, info.Isolation, info.FromWarmPool, dashIfEmpty(info.ContainerIP))
	for _, pf := range info.PortForwards {
		fmt.Printf("  Port forward: %s -> %s:%d\n", pf.ListenAddr, pf.ContainerIP, pf.ContainerPort)
	}
	return nil
}

// cmdPS lists active environments (`lockaway ps` / `lockaway ls`).
func cmdPS(args []string) error {
	fs := flag.NewFlagSet("ps", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "Emit JSON array")
	remoteFlags := registerRemoteClientFlags(fs)
	_ = fs.Parse(args)

	client, err := requireServiceClient(remoteFlags, false)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	envs, err := client.ListEnvs(ctx)
	if err != nil {
		return err
	}
	if *asJSON {
		return writePrettyJSON(envs)
	}

	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tISOLATION\tSTATUS\tIP\tPORTS\tAGE\tIMAGE")
	now := time.Now().UTC()
	for _, e := range envs {
		var ports []string
		for _, pf := range e.PortForwards {
			ports = append(ports, fmt.Sprintf("%s->%d", pf.ListenAddr, pf.ContainerPort))
		}
		age := now.Sub(e.CreatedAt).Truncate(time.Second).String()
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			e.ID,
			dashIfEmpty(e.Name),
			e.Isolation,
			e.Status,
			dashIfEmpty(e.ContainerIP),
			dashIfEmpty(strings.Join(ports, ",")),
			age,
			e.Image,
		)
	}
	return tw.Flush()
}

// cmdInspect queries full metadata (and optional live stats) for an environment.
func cmdInspect(args []string) error {
	fs := flag.NewFlagSet("inspect", flag.ExitOnError)
	withStats := fs.Bool("stats", false, "Include live HCS/HNS resource statistics")
	remoteFlags := registerRemoteClientFlags(fs)
	_ = fs.Parse(args)

	if fs.NArg() < 1 {
		return errors.New("usage: lockaway inspect [flags] <env-id-or-name>")
	}
	target := fs.Arg(0)

	client, err := requireServiceClient(remoteFlags, false)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	info, err := client.GetEnv(ctx, target)
	if err != nil {
		return err
	}
	if !*withStats {
		return writePrettyJSON(info)
	}
	stats, sErr := client.GetEnvStats(ctx, target)
	payload := map[string]any{
		"environment": info,
		"stats":       stats,
	}
	if sErr != nil {
		payload["stats_error"] = sErr.Error()
	}
	return writePrettyJSON(payload)
}

// cmdStats displays live CPU, Memory, Disk I/O, and Network utilization for an environment.
func cmdStats(args []string) error {
	fs := flag.NewFlagSet("stats", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "Emit JSON")
	remoteFlags := registerRemoteClientFlags(fs)
	_ = fs.Parse(args)

	if fs.NArg() < 1 {
		return errors.New("usage: lockaway stats [flags] <env-id-or-name>")
	}
	target := fs.Arg(0)

	client, err := requireServiceClient(remoteFlags, false)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	stats, err := client.GetEnvStats(ctx, target)
	if err != nil {
		return err
	}
	if *asJSON {
		return writePrettyJSON(stats)
	}

	fmt.Printf("Environment: %s (name=%s, isolation=%s, status=%s, hcs=%s, uptime=%dms)\n",
		stats.EnvID, dashIfEmpty(stats.EnvName), stats.Isolation, stats.Status, dashIfEmpty(stats.HCSState), stats.UptimeMS)
	if stats.CPU != nil {
		fmt.Printf("CPU Time:    total=%dms (user=%dms, kernel=%dms)\n",
			stats.CPU.TotalRuntimeMS, stats.CPU.UserRuntimeMS, stats.CPU.KernelRuntimeMS)
	}
	if stats.Memory != nil {
		fmt.Printf("Memory:      commit=%.2f MiB (peak=%.2f MiB), working_set=%.2f MiB",
			float64(stats.Memory.CommitBytes)/(1024*1024),
			float64(stats.Memory.CommitPeakBytes)/(1024*1024),
			float64(stats.Memory.PrivateWorkingSetBytes)/(1024*1024))
		if stats.Memory.VMAssignedMB > 0 {
			fmt.Printf(", uvm_assigned=%d MiB", stats.Memory.VMAssignedMB)
		}
		fmt.Println()
	}
	if stats.Storage != nil {
		fmt.Printf("Disk I/O:    read=%d ops (%d B), write=%d ops (%d B)\n",
			stats.Storage.ReadCount, stats.Storage.ReadBytes, stats.Storage.WriteCount, stats.Storage.WriteBytes)
	}
	if stats.Network != nil {
		fmt.Printf("Network:     rx=%d B (%d pkts, %d drop), tx=%d B (%d pkts, %d drop)\n",
			stats.Network.BytesReceived, stats.Network.PacketsReceived, stats.Network.DroppedPacketsIncoming,
			stats.Network.BytesSent, stats.Network.PacketsSent, stats.Network.DroppedPacketsOutgoing)
	}
	return nil
}

// cmdExec executes a command inside an existing environment with real-time SSE output streaming.
func cmdExec(args []string) error {
	fs := flag.NewFlagSet("exec", flag.ExitOnError)
	shell := fs.String("shell", "", "Shell override: powershell, pwsh, cmd, gitbash (alias: bash), or raw (default: server default)")
	workDir := fs.String("workdir", "", "Working directory override inside container")
	user := fs.String("user", "", "Windows user inside container")
	timeout := fs.Duration("timeout", 0, "Execution timeout (0 = server default)")
	destroyAfter := fs.Bool("destroy-after", false, "Destroy environment immediately after command exits")
	reuseShell := fs.Bool("reuse-shell", false, "Reuse a warm persistent shell session inside the container when possible")
	noStream := fs.Bool("no-stream", false, "Buffer output instead of real-time SSE streaming")
	var envPairs stringSliceFlag
	fs.Var(&envPairs, "e", "Environment variable KEY=VALUE (repeatable)")
	remoteFlags := registerRemoteClientFlags(fs)
	_ = fs.Parse(args)

	if fs.NArg() < 2 {
		return errors.New("usage: lockaway exec [flags] <env-id-or-name> <command...>")
	}
	envTarget := fs.Arg(0)
	command := strings.TrimSpace(strings.Join(fs.Args()[1:], " "))

	envMap, err := parseEnvAssignments(envPairs)
	if err != nil {
		return err
	}

	client, err := requireServiceClient(remoteFlags, true)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	execReq := types.ExecRequest{
		Command:        command,
		Shell:          types.ShellType(*shell),
		WorkDir:        *workDir,
		Env:            envMap,
		User:           *user,
		TimeoutSeconds: int(timeout.Seconds()),
		DestroyAfter:   *destroyAfter,
		ReuseShell:     *reuseShell,
	}

	var res *types.ExecResult
	if *noStream {
		res, err = client.Exec(ctx, envTarget, execReq)
		if err != nil {
			return err
		}
	} else {
		res, err = client.ExecStream(ctx, envTarget, execReq, func(ev types.StreamEvent) error {
			switch ev.Type {
			case "stdout":
				_, _ = io.WriteString(os.Stdout, ev.Data)
			case "stderr":
				_, _ = io.WriteString(os.Stderr, ev.Data)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	return finishExecResult(res, *noStream)
}

// cmdRM destroys one or more environments (`lockaway rm <env...>` or `lockaway rm --all`).
func cmdRM(args []string) error {
	fs := flag.NewFlagSet("rm", flag.ExitOnError)
	all := fs.Bool("all", false, "Destroy all active environments")
	force := fs.Bool("f", false, "Ignore not-found errors")
	remoteFlags := registerRemoteClientFlags(fs)
	_ = fs.Parse(args)

	if !*all && fs.NArg() == 0 {
		return errors.New("usage: lockaway rm [--all] [-f] <env-id-or-name...>")
	}

	client, err := requireServiceClient(remoteFlags, false)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	targets := fs.Args()
	if *all {
		envs, err := client.ListEnvs(ctx)
		if err != nil {
			return err
		}
		targets = make([]string, 0, len(envs))
		for _, e := range envs {
			targets = append(targets, e.ID)
		}
	}

	for _, id := range targets {
		if err := client.DestroyEnv(ctx, id); err != nil {
			var apiErr *sdk.APIError
			if *force && errors.As(err, &apiErr) && apiErr.StatusCode == 404 {
				continue
			}
			return fmt.Errorf("destroy %s: %w", id, err)
		}
		fmt.Println(id)
	}
	return nil
}

// cmdAttach attaches the local terminal interactively to a container shell (or background process)
// over WebSocket ConPTY with live terminal raw mode and console resize synchronization.
func cmdAttach(args []string) error {
	fs := flag.NewFlagSet("attach", flag.ExitOnError)
	shell := fs.String("shell", "", "Interactive shell to launch: powershell, pwsh, cmd, or gitbash (default: server default)")
	command := fs.String("command", "", "Optional command to launch interactively instead of a bare shell")
	workDir := fs.String("workdir", "", "Working directory inside container")
	user := fs.String("user", "", "Windows user inside container")
	procID := fs.String("proc", "", "Attach to an existing running background process ID or name (detaching leaves it running)")
	noTTY := fs.Bool("no-tty", false, "Use plain stdin/stdout pipes instead of ConPTY console emulation")
	remoteFlags := registerRemoteClientFlags(fs)
	_ = fs.Parse(args)

	if fs.NArg() < 1 {
		return errors.New("usage: lockaway attach [flags] <env-id-or-name>")
	}
	envTarget := fs.Arg(0)

	client, err := requireServiceClient(remoteFlags, true)
	if err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cols, rows, isConsole := detectConsoleSize()
	restoreConsole := enableRawVTConsole(isConsole && !*noTTY)
	defer restoreConsole()

	var sess *sdk.WSSession
	if strings.TrimSpace(*procID) != "" {
		sess, err = client.DialProcessWS(ctx, envTarget, strings.TrimSpace(*procID), 0, 0)
	} else {
		sess, err = client.DialExecWS(ctx, envTarget, &types.WSClientMessage{
			Type:    "start",
			Command: *command,
			Shell:   types.ShellType(*shell),
			WorkDir: *workDir,
			User:    *user,
			TTY:     !*noTTY,
			Cols:    cols,
			Rows:    rows,
		})
	}
	if err != nil {
		return err
	}
	defer sess.Close()

	// Forward console window resize events when attached to a live Windows console.
	if isConsole && !*noTTY {
		go watchConsoleResize(ctx, sess, cols, rows)
	}

	// Forward local stdin -> WebSocket binary frames.
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rErr := os.Stdin.Read(buf)
			if n > 0 {
				if wErr := sess.SendBinary(buf[:n]); wErr != nil {
					return
				}
			}
			if rErr != nil {
				if errors.Is(rErr, io.EOF) && *noTTY {
					_ = sess.SendEOF()
				}
				return
			}
		}
	}()

	exitCode := 0
	for {
		msg, rErr := sess.ReadMessage()
		if rErr != nil {
			break
		}
		switch msg.Type {
		case "stdout":
			_, _ = io.WriteString(os.Stdout, msg.Data)
		case "stderr":
			_, _ = io.WriteString(os.Stderr, msg.Data)
		case "result":
			if msg.Result != nil {
				exitCode = msg.Result.ExitCode
			}
			goto done
		case "exit":
			if msg.Process != nil {
				exitCode = msg.Process.ExitCode
			}
			goto done
		case "error":
			restoreConsole()
			return errors.New(msg.Error)
		}
	}

done:
	restoreConsole()
	if exitCode != 0 {
		os.Exit(exitCode)
	}
	return nil
}

func detectConsoleSize() (cols, rows uint16, isConsole bool) {
	hOut := windows.Handle(os.Stdout.Fd())
	var info windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(hOut, &info); err != nil {
		return 120, 30, false
	}
	w := info.Window.Right - info.Window.Left + 1
	h := info.Window.Bottom - info.Window.Top + 1
	if w <= 0 {
		w = 120
	}
	if h <= 0 {
		h = 30
	}
	return uint16(w), uint16(h), true
}

func enableRawVTConsole(enable bool) func() {
	if !enable {
		return func() {}
	}
	hIn := windows.Handle(os.Stdin.Fd())
	hOut := windows.Handle(os.Stdout.Fd())

	var origIn, origOut uint32
	hasIn := windows.GetConsoleMode(hIn, &origIn) == nil
	hasOut := windows.GetConsoleMode(hOut, &origOut) == nil

	if hasIn {
		// Disable line input / echo / processed Ctrl+C and enable VT input sequences so ConPTY handles keys directly.
		rawIn := (origIn &^ (windows.ENABLE_LINE_INPUT | windows.ENABLE_ECHO_INPUT | windows.ENABLE_PROCESSED_INPUT)) | windows.ENABLE_VIRTUAL_TERMINAL_INPUT
		_ = windows.SetConsoleMode(hIn, rawIn)
	}
	if hasOut {
		rawOut := origOut | windows.ENABLE_PROCESSED_OUTPUT | windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING
		_ = windows.SetConsoleMode(hOut, rawOut)
	}

	var restored bool
	return func() {
		if restored {
			return
		}
		restored = true
		if hasIn {
			_ = windows.SetConsoleMode(hIn, origIn)
		}
		if hasOut {
			_ = windows.SetConsoleMode(hOut, origOut)
		}
	}
}

func watchConsoleResize(ctx context.Context, sess *sdk.WSSession, initCols, initRows uint16) {
	lastCols, lastRows := initCols, initRows
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c, r, ok := detectConsoleSize()
			if ok && (c != lastCols || r != lastRows) {
				lastCols, lastRows = c, r
				_ = sess.Resize(c, r)
			}
		}
	}
}

func dashIfEmpty(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}
