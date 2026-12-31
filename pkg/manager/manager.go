package manager

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/coldthunder11/lockaway/pkg/netpolicy"
	"github.com/coldthunder11/lockaway/pkg/runtime"
	"github.com/coldthunder11/lockaway/pkg/types"
)

var (
	ErrEnvNotFound       = errors.New("environment not found")
	ErrEnvDestroyed      = errors.New("environment is being destroyed")
	ErrEnvPaused         = errors.New("environment is paused")
	ErrEnvNameExists     = errors.New("environment name already exists")
	ErrMaxEnvs           = errors.New("maximum concurrent environments reached")
	ErrHostPathForbidden = errors.New("host path access is denied by server policy")
)

// Config controls defaults and resource guardrails for the Manager.
type Config struct {
	DefaultImage       string
	DefaultIsolation   types.IsolationMode
	// DefaultShell selects the default shell used when Exec/StartProcess/RunEphemeral omits shell
	// ("powershell", "pwsh", "cmd", "gitbash"/"bash", or "raw"). Defaults to "powershell".
	DefaultShell       types.ShellType
	// DefaultReuseShell enables persistent reusable shell sessions for Exec by default to eliminate
	// per-command powershell/pwsh/bash cold-start overhead.
	DefaultReuseShell  bool
	// LockIsolation enforces DefaultIsolation for all environments regardless of per-request Isolation.
	LockIsolation      bool
	// DefaultEnableGPU enables host GPU device mapping by default for new Process-isolated containers.
	DefaultEnableGPU bool
	// DefaultNetworkPolicy sets the default network policy applied when a request omits network_policy/enable_network.
	DefaultNetworkPolicy *types.NetworkPolicy
	// Default resource limits applied when a CreateEnv/RunEphemeral request leaves the field unset (0).
	DefaultMemoryMB            int64
	DefaultCPUCount            uint32
	DefaultCPUMaximum          int32
	DefaultCPUWeight           int32
	DefaultScratchSizeGB       uint64
	DefaultStorageIOPSMax      int32
	DefaultStorageBandwidthMax int32
	DefaultNetworkBandwidthMax uint64
	// AllowedHostRoots restricts host paths used in mounts, CopyToEnv, and CopyFromEnv to
	// subdirectories of these roots (empty = unrestricted unless DisableHostMounts is true).
	AllowedHostRoots   []string
	// DisableHostMounts forbids all host directory mounts and host<->container file copies.
	DisableHostMounts  bool
	// WarmPoolSize keeps up to N pre-started default containers ready for instant allocation.
	WarmPoolSize       int
	// AsyncDestroy tears down destroyed containers in the background so API/MCP responses return immediately.
	AsyncDestroy       bool
	DefaultTTL         time.Duration
	DefaultExecTimeout time.Duration
	ReapInterval       time.Duration
	MaxEnvs            int
	MaxOutputBytes     int
	Baker              runtime.ImageBaker
}

func (c Config) withDefaults() Config {
	if strings.TrimSpace(c.DefaultImage) == "" {
		c.DefaultImage = types.DefaultImage
	}
	if c.DefaultIsolation == "" {
		c.DefaultIsolation = types.IsolationProcess
	}
	if c.DefaultShell == "" {
		c.DefaultShell = types.ShellPowerShell
	}
	if c.DefaultTTL == 0 {
		c.DefaultTTL = 30 * time.Minute
	}
	if c.DefaultExecTimeout == 0 {
		c.DefaultExecTimeout = 120 * time.Second
	}
	if c.ReapInterval <= 0 {
		c.ReapInterval = 15 * time.Second
	}
	if c.MaxOutputBytes <= 0 {
		c.MaxOutputBytes = runtime.DefaultMaxOutputBytes
	}
	return c
}

type managedEnv struct {
	info       types.EnvInfo
	handle     runtime.ContainerHandle
	inFlight   int
	destroying bool
}

type warmEntry struct {
	id       string
	image    string
	hostname string
	handle   runtime.ContainerHandle
}

func touchEnvLocked(env *managedEnv) {
	now := time.Now().UTC()
	env.info.LastUsedAt = now
	if env.info.Lifecycle == types.LifecyclePersistent && env.info.TTLSeconds > 0 {
		exp := now.Add(time.Duration(env.info.TTLSeconds) * time.Second)
		env.info.ExpiresAt = &exp
	}
}

// Manager orchestrates multiple isolated Windows container environments,
// handling ephemeral vs. persistent lifecycles, idle TTL expiration, warm pooling,
// async destruction, and shell execution.
type Manager struct {
	cfg              Config
	defaultNetPolicy *types.NetworkPolicy
	allowedHostRoots []string
	rt               runtime.Runtime
	images           runtime.ImageProvider

	mu           sync.RWMutex
	envs         map[string]*managedEnv
	pool         []*warmEntry
	poolInFlight int
	closed       bool

	poolCtx    context.Context
	poolCancel context.CancelFunc
	refillCh   chan struct{}
	poolDone   chan struct{}
	poolWG     sync.WaitGroup

	destroyWG sync.WaitGroup

	stopReaper chan struct{}
	reaperDone chan struct{}
}

// New constructs a Manager and starts its background idle-TTL reaper and optional warm pool.
func New(rt runtime.Runtime, images runtime.ImageProvider, cfg Config) (*Manager, error) {
	if rt == nil {
		return nil, errors.New("runtime cannot be nil")
	}
	if images == nil {
		return nil, errors.New("image provider cannot be nil")
	}
	cfg = cfg.withDefaults()
	if err := cfg.DefaultIsolation.Validate(); err != nil {
		return nil, err
	}
	normDefaultShell, err := types.NormalizeShell(cfg.DefaultShell)
	if err != nil {
		return nil, fmt.Errorf("invalid default shell: %w", err)
	}
	cfg.DefaultShell = normDefaultShell
	if cfg.WarmPoolSize < 0 {
		cfg.WarmPoolSize = 0
	}
	defaultNetPolicy, err := netpolicy.ResolveEffectivePolicy(false, cfg.DefaultNetworkPolicy)
	if err != nil {
		return nil, fmt.Errorf("invalid default network policy: %w", err)
	}
	if defaultNetPolicy.Mode == types.NetworkModeNone {
		defaultNetPolicy.MaxOutboundBandwidthBytes = 0
	} else if cfg.DefaultNetworkBandwidthMax > 0 && defaultNetPolicy.MaxOutboundBandwidthBytes == 0 {
		defaultNetPolicy.MaxOutboundBandwidthBytes = cfg.DefaultNetworkBandwidthMax
	}

	var allowedRoots []string
	for _, rawRoot := range cfg.AllowedHostRoots {
		trimmed := strings.TrimSpace(rawRoot)
		if trimmed == "" {
			continue
		}
		canon, err := canonicalizeHostPath(trimmed)
		if err != nil {
			return nil, fmt.Errorf("invalid allowed_host_root %q: %w", rawRoot, err)
		}
		allowedRoots = append(allowedRoots, canon)
	}

	poolCtx, poolCancel := context.WithCancel(context.Background())
	m := &Manager{
		cfg:              cfg,
		defaultNetPolicy: defaultNetPolicy,
		allowedHostRoots: allowedRoots,
		rt:               rt,
		images:           images,
		envs:       make(map[string]*managedEnv),
		poolCtx:    poolCtx,
		poolCancel: poolCancel,
		refillCh:   make(chan struct{}, 1),
		poolDone:   make(chan struct{}),
		stopReaper: make(chan struct{}),
		reaperDone: make(chan struct{}),
	}
	go m.reapLoop()
	if cfg.WarmPoolSize > 0 {
		go m.warmPoolLoop()
		m.notifyRefill()
	} else {
		close(m.poolDone)
	}
	return m, nil
}

func orDefault[T comparable](v, fallback T) T {
	var zero T
	if v == zero {
		return fallback
	}
	return v
}

func (m *Manager) checkCreatePreconditionsLocked(customName string) error {
	if m.closed {
		return errors.New("manager is closed")
	}
	if m.cfg.MaxEnvs > 0 && len(m.envs) >= m.cfg.MaxEnvs {
		return fmt.Errorf("%w (limit=%d)", ErrMaxEnvs, m.cfg.MaxEnvs)
	}
	if customName != "" && m.hasNameConflictLocked(customName) {
		return fmt.Errorf("%w: %s", ErrEnvNameExists, customName)
	}
	return nil
}

// CreateEnv provisions and starts a new isolated Windows container environment.
func (m *Manager) CreateEnv(ctx context.Context, req types.CreateEnvRequest) (*types.EnvInfo, error) {
	customName := strings.TrimSpace(req.Name)
	if customName != "" {
		if err := validateEnvName(customName); err != nil {
			return nil, err
		}
	}

	m.mu.RLock()
	preErr := m.checkCreatePreconditionsLocked(customName)
	m.mu.RUnlock()
	if preErr != nil {
		return nil, preErr
	}

	isolation := req.Isolation
	if m.cfg.LockIsolation || isolation == "" {
		isolation = m.cfg.DefaultIsolation
	}
	if err := isolation.Validate(); err != nil {
		return nil, err
	}

	lifecycle := orDefault(req.Lifecycle, types.LifecyclePersistent)
	if err := lifecycle.Validate(); err != nil {
		return nil, err
	}

	imageRef := orDefault(strings.TrimSpace(req.Image), m.cfg.DefaultImage)
	enableGPU := req.EnableGPU || m.cfg.DefaultEnableGPU

	rawNetPolicy := req.NetworkPolicy
	if rawNetPolicy == nil && !req.EnableNetwork && m.cfg.DefaultNetworkPolicy != nil {
		rawNetPolicy = m.cfg.DefaultNetworkPolicy
	}
	effNetPolicy, err := netpolicy.ResolveEffectivePolicy(req.EnableNetwork, rawNetPolicy)
	if err != nil {
		return nil, fmt.Errorf("invalid network_policy: %w", err)
	}

	// Resolve effective HCS v2 resource limits (request overrides manager defaults).
	memMB := orDefault(req.MemoryMB, m.cfg.DefaultMemoryMB)
	cpuCount, cpuMax, cpuWeight := req.CPUCount, req.CPUMaximum, req.CPUWeight
	if cpuCount == 0 && cpuMax == 0 && cpuWeight == 0 {
		cpuCount, cpuMax, cpuWeight = m.cfg.DefaultCPUCount, m.cfg.DefaultCPUMaximum, m.cfg.DefaultCPUWeight
	}
	scratchGB := orDefault(req.ScratchSizeGB, m.cfg.DefaultScratchSizeGB)
	storageIOPS := orDefault(req.StorageIOPSMax, m.cfg.DefaultStorageIOPSMax)
	storageBW := orDefault(req.StorageBandwidthMax, m.cfg.DefaultStorageBandwidthMax)

	var netBW uint64
	if effNetPolicy.Mode == types.NetworkModeNone {
		effNetPolicy.MaxOutboundBandwidthBytes = 0
	} else {
		netBW = orDefault(orDefault(req.NetworkBandwidthMax, effNetPolicy.MaxOutboundBandwidthBytes), m.cfg.DefaultNetworkBandwidthMax)
		if netBW > 0 {
			effNetPolicy.MaxOutboundBandwidthBytes = netBW
		}
	}
	if err := types.ValidateResourceLimits(isolation, memMB, cpuCount, cpuMax, cpuWeight, storageIOPS, storageBW); err != nil {
		return nil, err
	}
	for _, ms := range req.Mounts {
		if err := m.checkHostPathAllowed(ms.HostPath, "directory mount"); err != nil {
			return nil, err
		}
	}

	workDir := orDefault(strings.TrimSpace(req.WorkDir), `C:\`)

	var (
		envID        string
		hostname     string
		resolvedRef  string
		handle       runtime.ContainerHandle
		fromWarmPool bool
	)

	// Fast path: claim a pre-warmed container if the effective spec matches the warm pool defaults.
	// Requests with custom mounts also hit the warm pool by hot-mounting via DynamicMountHandle.
	if m.canUseWarmPool(req, imageRef, isolation, enableGPU, memMB, cpuCount, cpuMax, cpuWeight, scratchGB, storageIOPS, storageBW, effNetPolicy) {
		if warm := m.claimWarmContainer(); warm != nil {
			canAccept := len(req.Mounts) == 0
			if !canAccept {
				if dm, ok := warm.handle.(runtime.DynamicMountHandle); ok {
					canAccept = true
					for _, spec := range req.Mounts {
						if dm.MountDir(ctx, spec) != nil {
							canAccept = false
							break
						}
					}
					if !canAccept {
						_ = warm.handle.Destroy(context.Background())
						m.notifyRefill()
					}
				} else {
					m.returnWarmContainer(warm)
				}
			}
			if canAccept {
				envID, hostname, resolvedRef, handle, fromWarmPool = warm.id, warm.hostname, warm.image, warm.handle, true
				m.notifyRefill()
			}
		}
	}

	if handle == nil {
		imgInfo, err := m.images.Ensure(ctx, imageRef)
		if err != nil {
			return nil, fmt.Errorf("ensure image %q: %w", imageRef, err)
		}
		resolvedRef = imgInfo.Reference

		envID = "la-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
		hostCandidate := req.Hostname
		if strings.TrimSpace(hostCandidate) == "" && customName != "" {
			hostCandidate = customName
		}
		hostname = runtime.SanitizeHostname(hostCandidate, envID)

		handle, err = m.rt.Create(ctx, runtime.CreateOptions{
			ID:                  envID,
			Image:               imgInfo,
			Isolation:           isolation,
			Hostname:            hostname,
			MemoryMB:            memMB,
			CPUCount:            cpuCount,
			CPUMaximum:          cpuMax,
			CPUWeight:           cpuWeight,
			ScratchSizeGB:       scratchGB,
			StorageIOPSMax:      storageIOPS,
			StorageBandwidthMax: storageBW,
			NetworkBandwidthMax: netBW,
			Mounts:              req.Mounts,
			EnableNetwork:       effNetPolicy.Mode != types.NetworkModeNone,
			NetworkPolicy:       effNetPolicy,
			EnableGPU:           enableGPU,
			GPUDeviceIDs:        req.GPUDeviceIDs,
		})
		if err != nil {
			return nil, err
		}
	}

	now := time.Now().UTC()
	ttlSeconds := req.TTLSeconds
	var expiresAt *time.Time
	if lifecycle == types.LifecyclePersistent {
		if ttlSeconds == 0 && m.cfg.DefaultTTL > 0 {
			ttlSeconds = int(m.cfg.DefaultTTL.Seconds())
		}
		if ttlSeconds > 0 {
			t := now.Add(time.Duration(ttlSeconds) * time.Second)
			expiresAt = &t
		}
	}

	defaultEnv := maps.Clone(req.Env)
	mountsCopy := append([]types.MountSpec(nil), req.Mounts...)

	var containerIP string
	if pf, ok := handle.(runtime.PortForwardHandle); ok {
		containerIP = pf.ContainerIP()
	}

	info := types.EnvInfo{
		ID:            envID,
		Name:          customName,
		Image:         resolvedRef,
		Isolation:     isolation,
		Lifecycle:     lifecycle,
		Status:        types.StatusRunning,
		Hostname:      hostname,
		WorkDir:             workDir,
		MemoryMB:            memMB,
		CPUCount:            cpuCount,
		CPUMaximum:          cpuMax,
		CPUWeight:           cpuWeight,
		ScratchSizeGB:       scratchGB,
		StorageIOPSMax:      storageIOPS,
		StorageBandwidthMax: storageBW,
		NetworkBandwidthMax: netBW,
		TTLSeconds:          ttlSeconds,
		CreatedAt:     now,
		LastUsedAt:    now,
		ExpiresAt:     expiresAt,
		DefaultEnv:    defaultEnv,
		Mounts:        mountsCopy,
		NetworkPolicy: effNetPolicy,
		ContainerIP:   containerIP,
		EnableGPU:     enableGPU || len(req.GPUDeviceIDs) > 0,
		FromWarmPool:  fromWarmPool,
	}

	m.mu.Lock()
	if err := m.checkCreatePreconditionsLocked(customName); err != nil {
		m.mu.Unlock()
		_ = handle.Destroy(context.Background())
		return nil, err
	}
	m.envs[envID] = &managedEnv{
		info:   info,
		handle: handle,
	}
	m.mu.Unlock()

	cp := cloneEnvInfo(info)
	return &cp, nil
}

type acquiredEnv[T any] struct {
	id         string
	name       string
	handle     T
	workDir    string
	defaultEnv map[string]string
	lifecycle  types.LifecycleMode
	isolation  types.IsolationMode
	status     types.EnvStatus
}

// acquireEnv looks up an environment by ID or custom name, validates active/paused state and
// optional runtime capability T, optionally increments inFlight (returning a release callback),
// and captures immutable snapshot metadata so callers never repeat lock/guard boilerplate.
func acquireEnv[T any](m *Manager, envIDOrName string, trackInFlight, allowPaused bool, pauseOp, unsupportedMsg string) (acquiredEnv[T], func(touch bool), error) {
	m.mu.Lock()
	envID, env, ok := m.findEnvLocked(envIDOrName)
	if !ok {
		m.mu.Unlock()
		return acquiredEnv[T]{}, nil, fmt.Errorf("%w: %s", ErrEnvNotFound, envIDOrName)
	}
	if env.destroying {
		m.mu.Unlock()
		return acquiredEnv[T]{}, nil, fmt.Errorf("%w: %s", ErrEnvDestroyed, envID)
	}
	if !allowPaused && env.info.Status == types.StatusPaused {
		m.mu.Unlock()
		return acquiredEnv[T]{}, nil, fmt.Errorf("%w: %s (resume it before %s)", ErrEnvPaused, envIDOrName, pauseOp)
	}
	h, ok := env.handle.(T)
	if !ok {
		m.mu.Unlock()
		return acquiredEnv[T]{}, nil, errors.New(unsupportedMsg)
	}
	if trackInFlight {
		env.inFlight++
	}
	snap := acquiredEnv[T]{
		id:         envID,
		name:       env.info.Name,
		handle:     h,
		workDir:    env.info.WorkDir,
		defaultEnv: env.info.DefaultEnv,
		lifecycle:  env.info.Lifecycle,
		isolation:  env.info.Isolation,
		status:     env.info.Status,
	}
	if !trackInFlight && pauseOp == "touch" {
		touchEnvLocked(env)
	}
	m.mu.Unlock()

	release := func(touch bool) {
		if !trackInFlight {
			return
		}
		m.mu.Lock()
		if cur, exists := m.envs[envID]; exists {
			cur.inFlight--
			if touch {
				touchEnvLocked(cur)
			}
		}
		m.mu.Unlock()
	}
	return snap, release, nil
}

// Exec runs a shell command inside an existing environment identified by ID or custom name.
// If the environment is ephemeral or req.DestroyAfter is true, it is destroyed
// immediately after the command completes.
func (m *Manager) Exec(ctx context.Context, envIDOrName string, req types.ExecRequest) (*types.ExecResult, error) {
	return m.execInternal(ctx, envIDOrName, req, nil)
}

// ExecStream runs a command inside an environment while pushing real-time stdout/stderr
// StreamEvents to emit as output arrives, finishing with a "result" event.
func (m *Manager) ExecStream(ctx context.Context, envIDOrName string, req types.ExecRequest, emit func(types.StreamEvent) error) (*types.ExecResult, error) {
	return m.execInternal(ctx, envIDOrName, req, emit)
}

func (m *Manager) execInternal(ctx context.Context, envIDOrName string, req types.ExecRequest, emit func(types.StreamEvent) error) (*types.ExecResult, error) {
	if strings.TrimSpace(req.Command) == "" {
		return nil, errors.New("command cannot be empty")
	}
	shell, err := types.NormalizeShellWithDefault(req.Shell, m.cfg.DefaultShell)
	if err != nil {
		return nil, err
	}

	ae, _, err := acquireEnv[runtime.ContainerHandle](m, envIDOrName, true, false, "executing commands", "")
	if err != nil {
		return nil, err
	}

	workDir := strings.TrimSpace(req.WorkDir)
	if workDir == "" {
		workDir = ae.workDir
	}
	timeout := m.cfg.DefaultExecTimeout
	if req.TimeoutSeconds > 0 {
		timeout = time.Duration(req.TimeoutSeconds) * time.Second
	}

	execOpts := runtime.ExecOptions{
		Command:        req.Command,
		Shell:          shell,
		WorkDir:        workDir,
		Env:            mergeEnvMaps(ae.defaultEnv, req.Env),
		Stdin:          req.Stdin,
		User:           req.User,
		Timeout:        timeout,
		MaxOutputBytes: m.cfg.MaxOutputBytes,
		ReuseShell:     emit == nil && (req.ReuseShell || m.cfg.DefaultReuseShell),
	}

	var (
		out     *runtime.ExecOutput
		execErr error
	)
	if emit != nil {
		if se, ok := ae.handle.(runtime.StreamExecHandle); ok {
			var outOff, errOff int64
			out, execErr = se.ExecStream(ctx, execOpts, func(streamName, data string) error {
				var off int64
				if streamName == "stderr" {
					errOff += int64(len(data))
					off = errOff
				} else {
					outOff += int64(len(data))
					off = outOff
				}
				return emit(types.StreamEvent{Type: streamName, Data: data, Offset: off})
			})
		} else {
			out, execErr = ae.handle.Exec(ctx, execOpts)
			if execErr == nil {
				if out.Stdout != "" {
					_ = emit(types.StreamEvent{Type: "stdout", Data: out.Stdout, Offset: int64(len(out.Stdout))})
				}
				if out.Stderr != "" {
					_ = emit(types.StreamEvent{Type: "stderr", Data: out.Stderr, Offset: int64(len(out.Stderr))})
				}
			}
		}
	} else {
		out, execErr = ae.handle.Exec(ctx, execOpts)
	}

	shouldDestroy := req.DestroyAfter || ae.lifecycle == types.LifecycleEphemeral
	m.mu.Lock()
	if cur, exists := m.envs[ae.id]; exists {
		cur.inFlight--
		cur.info.ExecCount++
		touchEnvLocked(cur)
		if execErr != nil {
			cur.info.LastError = execErr.Error()
		}
	}
	m.mu.Unlock()

	destroyed := false
	if shouldDestroy {
		if dErr := m.DestroyEnv(context.Background(), ae.id); dErr == nil || errors.Is(dErr, ErrEnvNotFound) {
			destroyed = true
		}
	}
	if execErr != nil {
		return nil, execErr
	}

	res := &types.ExecResult{
		EnvID:      ae.id,
		EnvName:    ae.name,
		Stdout:     out.Stdout,
		Stderr:     out.Stderr,
		ExitCode:   out.ExitCode,
		TimedOut:   out.TimedOut,
		Truncated:  out.Truncated,
		DurationMS: out.DurationMS,
		Destroyed:  destroyed,
	}
	if emit != nil {
		if err := emit(types.StreamEvent{Type: "result", Result: res}); err != nil {
			return res, err
		}
	}
	return res, nil
}

// ReadFileRaw reads raw bytes from a file inside an existing environment (by ID or custom name).
func (m *Manager) ReadFileRaw(ctx context.Context, envIDOrName, containerPath string, offset, maxBytes int64) (*runtime.FileData, string, string, error) {
	if strings.TrimSpace(containerPath) == "" {
		return nil, "", "", errors.New("path cannot be empty")
	}
	ae, release, err := acquireEnv[runtime.ContainerHandle](m, envIDOrName, true, true, "", "")
	if err != nil {
		return nil, "", "", err
	}
	fd, readErr := ae.handle.ReadFile(ctx, containerPath, offset, maxBytes)
	release(true)
	if readErr != nil {
		return nil, ae.id, ae.name, readErr
	}
	return fd, ae.id, ae.name, nil
}

// ReadFile reads a text or binary file from an existing environment (by ID or custom name).
func (m *Manager) ReadFile(ctx context.Context, envIDOrName string, req types.ReadFileRequest) (*types.ReadFileResult, error) {
	enc := strings.ToLower(strings.TrimSpace(req.Encoding))
	if enc == "" {
		enc = "auto"
	}
	if enc != "auto" && enc != "utf8" && enc != "base64" {
		return nil, fmt.Errorf("unsupported encoding %q (expected auto, utf8, or base64)", req.Encoding)
	}

	fd, envID, envName, err := m.ReadFileRaw(ctx, envIDOrName, req.Path, req.Offset, req.MaxBytes)
	if err != nil {
		return nil, err
	}

	isBinary := !utf8.Valid(fd.Data) || bytes.IndexByte(fd.Data, 0) >= 0
	out := &types.ReadFileResult{
		EnvID:     envID,
		EnvName:   envName,
		Path:      fd.Path,
		SizeBytes: fd.TotalSize,
		IsBinary:  isBinary,
		Truncated: fd.Truncated,
	}
	if enc == "base64" || (enc == "auto" && isBinary) {
		out.Encoding = "base64"
		out.ContentBase64 = base64.StdEncoding.EncodeToString(fd.Data)
	} else {
		out.Encoding = "utf8"
		out.Content = string(fd.Data)
	}
	return out, nil
}

// WriteFileRaw writes raw bytes to a file inside an existing environment (by ID or custom name).
func (m *Manager) WriteFileRaw(ctx context.Context, envIDOrName, containerPath string, data []byte, appendMode bool) (*types.WriteFileResult, error) {
	if strings.TrimSpace(containerPath) == "" {
		return nil, errors.New("path cannot be empty")
	}
	ae, release, err := acquireEnv[runtime.ContainerHandle](m, envIDOrName, true, true, "", "")
	if err != nil {
		return nil, err
	}
	written, writeErr := ae.handle.WriteFile(ctx, containerPath, data, appendMode)
	release(true)
	if writeErr != nil {
		return nil, writeErr
	}
	return &types.WriteFileResult{
		EnvID:        ae.id,
		EnvName:      ae.name,
		Path:         containerPath,
		BytesWritten: written,
	}, nil
}

// WriteFile puts a UTF-8 text or Base64-encoded binary file onto a container's disk.
func (m *Manager) WriteFile(ctx context.Context, envIDOrName string, req types.WriteFileRequest) (*types.WriteFileResult, error) {
	var payload []byte
	if req.ContentBase64 != "" {
		decoded, err := base64.StdEncoding.DecodeString(req.ContentBase64)
		if err != nil {
			return nil, fmt.Errorf("invalid content_base64: %w", err)
		}
		payload = decoded
	} else {
		payload = []byte(req.Content)
	}
	return m.WriteFileRaw(ctx, envIDOrName, req.Path, payload, req.Append)
}

// CopyToEnv performs a one-time copy of a host file or directory into an active container
// environment with no persistent bind mount or two-way sync.
func (m *Manager) CopyToEnv(ctx context.Context, envIDOrName string, req types.CopyToEnvRequest) (*types.CopyToEnvResult, error) {
	if strings.TrimSpace(req.HostPath) == "" {
		return nil, errors.New("host_path cannot be empty")
	}
	if strings.TrimSpace(req.ContainerPath) == "" {
		return nil, errors.New("container_path cannot be empty")
	}
	if err := m.checkHostPathAllowed(req.HostPath, "copy-in"); err != nil {
		return nil, err
	}
	ae, release, err := acquireEnv[runtime.CopyHandle](m, envIDOrName, true, true, "", "container runtime does not support host-to-container copy")
	if err != nil {
		return nil, err
	}
	res, copyErr := ae.handle.CopyFromHost(ctx, req.HostPath, req.ContainerPath)
	release(true)
	if copyErr != nil {
		return nil, copyErr
	}
	return &types.CopyToEnvResult{
		EnvID:         ae.id,
		EnvName:       ae.name,
		HostPath:      res.HostPath,
		ContainerPath: res.ContainerPath,
		IsDir:         res.IsDir,
		FilesCopied:   res.FilesCopied,
		BytesCopied:   res.BytesCopied,
	}, nil
}

// checkHostPathAllowed verifies rawHostPath against DisableHostMounts and AllowedHostRoots.
func (m *Manager) checkHostPathAllowed(rawHostPath, op string) error {
	if m.cfg.DisableHostMounts {
		return fmt.Errorf("%w: host %s is disabled on this server", ErrHostPathForbidden, op)
	}
	if len(m.allowedHostRoots) == 0 {
		return nil
	}
	target, err := canonicalizeHostPath(rawHostPath)
	if err != nil {
		return fmt.Errorf("resolve host_path %q: %w", rawHostPath, err)
	}
	lowerTarget := strings.ToLower(target)
	for _, root := range m.allowedHostRoots {
		lowerRoot := strings.ToLower(root)
		sep := string(filepath.Separator)
		rootWithSep := lowerRoot
		if !strings.HasSuffix(rootWithSep, sep) {
			rootWithSep += sep
		}
		if lowerTarget == lowerRoot || strings.HasPrefix(lowerTarget, rootWithSep) {
			return nil
		}
	}
	return fmt.Errorf("%w: %q is outside configured allowed_host_roots", ErrHostPathForbidden, rawHostPath)
}

// canonicalizeHostPath resolves rawPath to an absolute cleaned path and evaluates symlinks/junctions
// on the longest existing ancestor prefix so symlink traversal cannot escape allowed_host_roots.
func canonicalizeHostPath(rawPath string) (string, error) {
	trimmed := strings.TrimSpace(rawPath)
	if trimmed == "" {
		return "", errors.New("empty host path")
	}
	abs, err := filepath.Abs(trimmed)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)

	// Walk up until we find an existing ancestor to resolve symlinks/reparse points.
	cur := abs
	var tail []string
	for {
		if _, sErr := os.Lstat(cur); sErr == nil {
			resolved, rErr := filepath.EvalSymlinks(cur)
			if rErr == nil {
				for i := len(tail) - 1; i >= 0; i-- {
					resolved = filepath.Join(resolved, tail[i])
				}
				return filepath.Clean(resolved), nil
			}
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
	return abs, nil
}

// CopyFromEnv performs a one-time copy of a container file or directory out to the host
// with no persistent bind mount or two-way sync.
func (m *Manager) CopyFromEnv(ctx context.Context, envIDOrName string, req types.CopyFromEnvRequest) (*types.CopyFromEnvResult, error) {
	if strings.TrimSpace(req.ContainerPath) == "" {
		return nil, errors.New("container_path cannot be empty")
	}
	if strings.TrimSpace(req.HostPath) == "" {
		return nil, errors.New("host_path cannot be empty")
	}
	if err := m.checkHostPathAllowed(req.HostPath, "copy-out"); err != nil {
		return nil, err
	}
	ae, release, err := acquireEnv[runtime.CopyHandle](m, envIDOrName, true, true, "", "container runtime does not support container-to-host copy")
	if err != nil {
		return nil, err
	}
	res, copyErr := ae.handle.CopyToHost(ctx, req.ContainerPath, req.HostPath)
	release(true)
	if copyErr != nil {
		return nil, copyErr
	}
	return &types.CopyFromEnvResult{
		EnvID:         ae.id,
		EnvName:       ae.name,
		ContainerPath: res.ContainerPath,
		HostPath:      res.HostPath,
		IsDir:         res.IsDir,
		FilesCopied:   res.FilesCopied,
		BytesCopied:   res.BytesCopied,
	}, nil
}

// StartProcess launches an async command or long-running background daemon inside an environment.
func (m *Manager) StartProcess(ctx context.Context, envIDOrName string, req types.StartProcessRequest) (*types.ProcessInfo, error) {
	if strings.TrimSpace(req.Command) == "" && !req.Interactive && !req.TTY {
		return nil, errors.New("command cannot be empty")
	}
	shell, err := types.NormalizeShellWithDefault(req.Shell, m.cfg.DefaultShell)
	if err != nil {
		return nil, err
	}
	ae, _, err := acquireEnv[runtime.AsyncProcessHandle](m, envIDOrName, true, false, "starting processes", "container runtime does not support async/background processes")
	if err != nil {
		return nil, err
	}

	workDir := strings.TrimSpace(req.WorkDir)
	if workDir == "" {
		workDir = ae.workDir
	}
	var timeout time.Duration
	if req.TimeoutSeconds > 0 {
		timeout = time.Duration(req.TimeoutSeconds) * time.Second
	}

	info, startErr := ae.handle.StartProcess(ctx, req.Name, runtime.ExecOptions{
		Command:     req.Command,
		Shell:       shell,
		WorkDir:     workDir,
		Env:         mergeEnvMaps(ae.defaultEnv, req.Env),
		Stdin:       req.Stdin,
		User:        req.User,
		Timeout:     timeout,
		Interactive: req.Interactive,
		TTY:         req.TTY,
		Cols:        req.Cols,
		Rows:        req.Rows,
	})

	m.mu.Lock()
	if cur, exists := m.envs[ae.id]; exists {
		cur.inFlight--
		cur.info.ExecCount++
		touchEnvLocked(cur)
	}
	m.mu.Unlock()

	if startErr != nil {
		return nil, startErr
	}
	info.EnvID = ae.id
	info.EnvName = ae.name
	return info, nil
}

// WriteProcessStdin writes interactive text or binary bytes to a running background process's stdin pipe,
// and optionally closes stdin (EOF).
func (m *Manager) WriteProcessStdin(_ context.Context, envIDOrName, procIDOrName string, req types.ProcessStdinRequest) (*types.ProcessStdinResult, error) {
	var payload []byte
	if req.DataBase64 != "" {
		decoded, err := base64.StdEncoding.DecodeString(req.DataBase64)
		if err != nil {
			return nil, fmt.Errorf("invalid data_base64: %w", err)
		}
		payload = decoded
	} else {
		payload = []byte(req.Data)
	}
	ae, _, err := acquireEnv[runtime.AsyncProcessHandle](m, envIDOrName, false, true, "touch", "container runtime does not support async/background processes")
	if err != nil {
		return nil, err
	}

	written := 0
	if len(payload) > 0 {
		n, err := ae.handle.WriteProcessStdin(procIDOrName, payload)
		if err != nil {
			return nil, err
		}
		written = n
	}
	if req.CloseStdin {
		if err := ae.handle.CloseProcessStdin(procIDOrName); err != nil {
			return nil, err
		}
	}
	return &types.ProcessStdinResult{
		EnvID:        ae.id,
		EnvName:      ae.name,
		ProcID:       procIDOrName,
		BytesWritten: written,
		StdinClosed:  req.CloseStdin,
	}, nil
}

// ResizeProcessConsole resizes the console dimensions of a running TTY background process.
func (m *Manager) ResizeProcessConsole(envIDOrName, procIDOrName string, cols, rows uint16) error {
	ae, _, err := acquireEnv[runtime.AsyncProcessHandle](m, envIDOrName, false, true, "", "container runtime does not support async/background processes")
	if err != nil {
		return err
	}
	return ae.handle.ResizeProcessConsole(procIDOrName, cols, rows)
}

// InteractiveExecRequest configures an interactive WebSocket exec session inside an environment.
type InteractiveExecRequest struct {
	Command        string
	Shell          types.ShellType
	WorkDir        string
	Env            map[string]string
	User           string
	TimeoutSeconds int
	DestroyAfter   bool
	TTY            bool
	Cols           uint16
	Rows           uint16
}

// ManagedInteractiveExec wraps a live interactive HCS process with Manager lifecycle tracking.
type ManagedInteractiveExec struct {
	mgr           *Manager
	envID         string
	envName       string
	shouldDestroy bool
	session       runtime.InteractiveExecSession
	finishOnce    sync.Once
}

func (s *ManagedInteractiveExec) EnvID() string                   { return s.envID }
func (s *ManagedInteractiveExec) EnvName() string                 { return s.envName }
func (s *ManagedInteractiveExec) PID() uint32                     { return s.session.PID() }
func (s *ManagedInteractiveExec) WriteStdin(p []byte) (int, error) { return s.session.WriteStdin(p) }
func (s *ManagedInteractiveExec) CloseStdin() error               { return s.session.CloseStdin() }
func (s *ManagedInteractiveExec) Resize(cols, rows uint16) error  { return s.session.Resize(cols, rows) }
func (s *ManagedInteractiveExec) Kill(ctx context.Context) error  { return s.session.Kill(ctx) }

func (s *ManagedInteractiveExec) Wait(ctx context.Context) (*types.ExecResult, error) {
	out, execErr := s.session.Wait(ctx)
	destroyed := s.finish(execErr)
	if execErr != nil {
		return nil, execErr
	}
	return &types.ExecResult{
		EnvID:      s.envID,
		EnvName:    s.envName,
		Stdout:     out.Stdout,
		Stderr:     out.Stderr,
		ExitCode:   out.ExitCode,
		TimedOut:   out.TimedOut,
		Truncated:  out.Truncated,
		DurationMS: out.DurationMS,
		Destroyed:  destroyed,
	}, nil
}

func (s *ManagedInteractiveExec) Close() error {
	s.finish(nil)
	return s.session.Close()
}

func (s *ManagedInteractiveExec) finish(execErr error) bool {
	destroyed := false
	s.finishOnce.Do(func() {
		s.mgr.mu.Lock()
		if cur, exists := s.mgr.envs[s.envID]; exists {
			cur.inFlight--
			cur.info.ExecCount++
			touchEnvLocked(cur)
			if execErr != nil {
				cur.info.LastError = execErr.Error()
			}
		}
		s.mgr.mu.Unlock()
		if s.shouldDestroy {
			_ = s.mgr.DestroyEnv(context.Background(), s.envID)
			destroyed = true
		}
	})
	return destroyed
}

// StartInteractiveExec starts a bidirectional interactive exec session inside an environment.
func (m *Manager) StartInteractiveExec(ctx context.Context, envIDOrName string, req InteractiveExecRequest, onChunk func(stream, data string) error) (*ManagedInteractiveExec, error) {
	shell, err := types.NormalizeShellWithDefault(req.Shell, m.cfg.DefaultShell)
	if err != nil {
		return nil, err
	}
	ae, release, err := acquireEnv[runtime.StreamExecHandle](m, envIDOrName, true, false, "executing commands", "container runtime does not support interactive execution")
	if err != nil {
		return nil, err
	}

	workDir := strings.TrimSpace(req.WorkDir)
	if workDir == "" {
		workDir = ae.workDir
	}
	var timeout time.Duration
	if req.TimeoutSeconds > 0 {
		timeout = time.Duration(req.TimeoutSeconds) * time.Second
	}

	sess, err := ae.handle.StartInteractiveExec(ctx, runtime.ExecOptions{
		Command:     req.Command,
		Shell:       shell,
		WorkDir:     workDir,
		Env:         mergeEnvMaps(ae.defaultEnv, req.Env),
		User:        req.User,
		Timeout:     timeout,
		Interactive: true,
		TTY:         req.TTY,
		Cols:        req.Cols,
		Rows:        req.Rows,
	}, onChunk)
	if err != nil {
		release(false)
		return nil, err
	}

	return &ManagedInteractiveExec{
		mgr:           m,
		envID:         ae.id,
		envName:       ae.name,
		shouldDestroy: req.DestroyAfter || ae.lifecycle == types.LifecycleEphemeral,
		session:       sess,
	}, nil
}

// GetProcessLogs returns current status and incremental stdout/stderr logs for a managed process.
func (m *Manager) GetProcessLogs(ctx context.Context, envIDOrName, procIDOrName string, req types.ProcessLogsRequest) (*types.ProcessLogsResult, error) {
	ae, _, err := acquireEnv[runtime.AsyncProcessHandle](m, envIDOrName, false, true, "touch", "container runtime does not support async/background processes")
	if err != nil {
		return nil, err
	}
	var wait time.Duration
	if req.WaitSeconds > 0 {
		wait = time.Duration(req.WaitSeconds) * time.Second
	}
	res, err := ae.handle.GetProcessLogs(ctx, procIDOrName, req.StdoutOffset, req.StderrOffset, wait)
	if err != nil {
		return nil, err
	}
	res.Process.EnvID = ae.id
	res.Process.EnvName = ae.name
	return res, nil
}

// StreamProcessLogs pushes real-time stdout/stderr chunks and a final "exit" event for a
// managed async/background process to emit until the process terminates or ctx is canceled.
func (m *Manager) StreamProcessLogs(ctx context.Context, envIDOrName, procIDOrName string, stdoutOffset, stderrOffset int64, emit func(types.StreamEvent) error) error {
	ae, _, err := acquireEnv[runtime.AsyncProcessHandle](m, envIDOrName, false, true, "touch", "container runtime does not support async/background processes")
	if err != nil {
		return err
	}
	return ae.handle.StreamProcessLogs(ctx, procIDOrName, stdoutOffset, stderrOffset, func(ev types.StreamEvent) error {
		if ev.Process != nil {
			ev.Process.EnvID = ae.id
			ev.Process.EnvName = ae.name
		}
		return emit(ev)
	})
}

// ListProcesses returns all async and background processes tracked for an environment.
func (m *Manager) ListProcesses(envIDOrName string) ([]types.ProcessInfo, error) {
	m.mu.RLock()
	envID, env, ok := m.findEnvLocked(envIDOrName)
	if !ok {
		m.mu.RUnlock()
		return nil, fmt.Errorf("%w: %s", ErrEnvNotFound, envIDOrName)
	}
	ap, ok := env.handle.(runtime.AsyncProcessHandle)
	envName := env.info.Name
	m.mu.RUnlock()
	if !ok {
		return nil, nil
	}
	procs := ap.ListProcesses()
	for i := range procs {
		procs[i].EnvID = envID
		procs[i].EnvName = envName
	}
	return procs, nil
}

// KillProcess stops a running async or background process (and its child tree).
func (m *Manager) KillProcess(ctx context.Context, envIDOrName, procIDOrName string) (*types.ProcessInfo, error) {
	ae, _, err := acquireEnv[runtime.AsyncProcessHandle](m, envIDOrName, false, true, "", "container runtime does not support async/background processes")
	if err != nil {
		return nil, err
	}
	info, err := ae.handle.KillProcess(ctx, procIDOrName)
	if err != nil {
		return nil, err
	}
	info.EnvID = ae.id
	info.EnvName = ae.name
	return info, nil
}

// ForwardPort exposes a container TCP port on the host (default 127.0.0.1:<ephemeral>).
func (m *Manager) ForwardPort(ctx context.Context, envIDOrName string, req types.PortForwardRequest) (*types.PortForwardInfo, error) {
	ae, _, err := acquireEnv[runtime.PortForwardHandle](m, envIDOrName, true, true, "", "container runtime does not support port forwarding")
	if err != nil {
		return nil, err
	}
	info, fwdErr := ae.handle.ForwardPort(ctx, req)

	m.mu.Lock()
	if cur, exists := m.envs[ae.id]; exists {
		cur.inFlight--
		touchEnvLocked(cur)
		if fwdErr == nil {
			cur.info.PortForwards = ae.handle.ListPortForwards()
			for i := range cur.info.PortForwards {
				cur.info.PortForwards[i].EnvName = ae.name
			}
		}
	}
	m.mu.Unlock()

	if fwdErr != nil {
		return nil, fwdErr
	}
	info.EnvID = ae.id
	info.EnvName = ae.name
	return info, nil
}

// ListPortForwards returns active host-to-container port forwards for an environment.
func (m *Manager) ListPortForwards(envIDOrName string) ([]types.PortForwardInfo, error) {
	m.mu.RLock()
	envID, env, ok := m.findEnvLocked(envIDOrName)
	if !ok {
		m.mu.RUnlock()
		return nil, fmt.Errorf("%w: %s", ErrEnvNotFound, envIDOrName)
	}
	pf, ok := env.handle.(runtime.PortForwardHandle)
	envName := env.info.Name
	m.mu.RUnlock()
	if !ok {
		return nil, nil
	}
	fwds := pf.ListPortForwards()
	for i := range fwds {
		fwds[i].EnvID = envID
		fwds[i].EnvName = envName
	}
	return fwds, nil
}

// UnforwardPort closes and removes an active port forward by ID or container port number.
func (m *Manager) UnforwardPort(ctx context.Context, envIDOrName, idOrContainerPort string) error {
	m.mu.Lock()
	envID, env, ok := m.findEnvLocked(envIDOrName)
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrEnvNotFound, envIDOrName)
	}
	if env.destroying {
		m.mu.Unlock()
		return nil
	}
	pf, ok := env.handle.(runtime.PortForwardHandle)
	if !ok {
		m.mu.Unlock()
		return errors.New("container runtime does not support port forwarding")
	}
	envName := env.info.Name
	m.mu.Unlock()

	if err := pf.UnforwardPort(ctx, idOrContainerPort); err != nil {
		return err
	}

	m.mu.Lock()
	if cur, exists := m.envs[envID]; exists {
		cur.info.PortForwards = pf.ListPortForwards()
		for i := range cur.info.PortForwards {
			cur.info.PortForwards[i].EnvName = envName
		}
	}
	m.mu.Unlock()
	return nil
}

// MountDir dynamically mounts a host directory into an active container environment.
func (m *Manager) MountDir(ctx context.Context, envIDOrName string, req types.MountDirRequest) (*types.MountDirResult, error) {
	if strings.TrimSpace(req.HostPath) == "" {
		return nil, errors.New("host_path cannot be empty")
	}
	if strings.TrimSpace(req.ContainerPath) == "" {
		return nil, errors.New("container_path cannot be empty")
	}
	if err := m.checkHostPathAllowed(req.HostPath, "directory mount"); err != nil {
		return nil, err
	}
	ae, release, err := acquireEnv[runtime.DynamicMountHandle](m, envIDOrName, true, true, "", "container runtime does not support dynamic directory mounting")
	if err != nil {
		return nil, err
	}
	defer release(false)

	spec := types.MountSpec{
		HostPath:      req.HostPath,
		ContainerPath: req.ContainerPath,
		ReadOnly:      req.ReadOnly,
	}
	if err := ae.handle.MountDir(ctx, spec); err != nil {
		return nil, err
	}

	m.mu.Lock()
	var mountsCopy []types.MountSpec
	if e, exists := m.envs[ae.id]; exists {
		e.info.Mounts = append(e.info.Mounts, spec)
		touchEnvLocked(e)
		mountsCopy = append([]types.MountSpec(nil), e.info.Mounts...)
	}
	m.mu.Unlock()

	return &types.MountDirResult{
		EnvID:   ae.id,
		EnvName: ae.name,
		Mounts:  mountsCopy,
	}, nil
}

// UnmountDir dynamically removes a previously mounted directory from an active container environment.
func (m *Manager) UnmountDir(ctx context.Context, envIDOrName string, containerPath string) (*types.MountDirResult, error) {
	if strings.TrimSpace(containerPath) == "" {
		return nil, errors.New("container_path cannot be empty")
	}
	ae, release, err := acquireEnv[runtime.DynamicMountHandle](m, envIDOrName, true, true, "", "container runtime does not support dynamic directory unmounting")
	if err != nil {
		return nil, err
	}
	defer release(false)

	if err := ae.handle.UnmountDir(ctx, containerPath); err != nil {
		return nil, err
	}

	normTarget := strings.ToLower(strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(containerPath), "/", `\`), `\`))
	m.mu.Lock()
	var mountsCopy []types.MountSpec
	if e, exists := m.envs[ae.id]; exists {
		filtered := make([]types.MountSpec, 0, len(e.info.Mounts))
		for _, existing := range e.info.Mounts {
			normExisting := strings.ToLower(strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(existing.ContainerPath), "/", `\`), `\`))
			if normExisting == normTarget {
				continue
			}
			filtered = append(filtered, existing)
		}
		e.info.Mounts = filtered
		touchEnvLocked(e)
		mountsCopy = append([]types.MountSpec(nil), e.info.Mounts...)
	}
	m.mu.Unlock()

	return &types.MountDirResult{
		EnvID:   ae.id,
		EnvName: ae.name,
		Mounts:  mountsCopy,
	}, nil
}

// PauseEnv suspends compute system execution (CPU scheduling) for an active environment.
func (m *Manager) PauseEnv(ctx context.Context, envIDOrName string) (*types.EnvInfo, error) {
	return m.setEnvPaused(ctx, envIDOrName, true)
}

// ResumeEnv resumes execution of a previously paused environment.
func (m *Manager) ResumeEnv(ctx context.Context, envIDOrName string) (*types.EnvInfo, error) {
	return m.setEnvPaused(ctx, envIDOrName, false)
}

func (m *Manager) setEnvPaused(ctx context.Context, envIDOrName string, pause bool) (*types.EnvInfo, error) {
	targetStatus := types.StatusRunning
	if pause {
		targetStatus = types.StatusPaused
	}

	m.mu.Lock()
	envID, env, ok := m.findEnvLocked(envIDOrName)
	if !ok {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrEnvNotFound, envIDOrName)
	}
	if env.destroying {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrEnvDestroyed, envID)
	}
	if env.info.Status == targetStatus {
		cp := cloneEnvInfo(env.info)
		m.mu.Unlock()
		return &cp, nil
	}
	pr, ok := env.handle.(runtime.PauseResumeHandle)
	if !ok {
		m.mu.Unlock()
		return nil, errors.New("unsupported: container runtime does not support pause/resume")
	}
	env.inFlight++
	m.mu.Unlock()

	var opErr error
	if pause {
		opErr = pr.Pause(ctx)
	} else {
		opErr = pr.Resume(ctx)
	}

	m.mu.Lock()
	var out types.EnvInfo
	if cur, exists := m.envs[envID]; exists {
		cur.inFlight--
		if opErr == nil {
			cur.info.Status = targetStatus
			touchEnvLocked(cur)
		}
		out = cloneEnvInfo(cur.info)
	}
	m.mu.Unlock()

	if opErr != nil {
		return nil, opErr
	}
	return &out, nil
}

// UpdateNetworkPolicy hot-updates the active network policy (DNS rules, kernel ACLs, and outbound QoS)
// on a running networked environment without restarting it.
func (m *Manager) UpdateNetworkPolicy(ctx context.Context, envIDOrName string, rawPolicy *types.NetworkPolicy) (*types.EnvInfo, error) {
	if rawPolicy == nil {
		return nil, errors.New("network policy cannot be empty")
	}
	effPolicy, err := netpolicy.ResolveEffectivePolicy(false, rawPolicy)
	if err != nil {
		return nil, fmt.Errorf("invalid network_policy: %w", err)
	}
	if effPolicy.Mode == types.NetworkModeNone {
		return nil, errors.New("unsupported: cannot hot-switch an active networked container to mode=none; recreate the environment instead")
	}

	m.mu.Lock()
	envID, env, ok := m.findEnvLocked(envIDOrName)
	if !ok {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrEnvNotFound, envIDOrName)
	}
	if env.destroying {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrEnvDestroyed, envID)
	}
	if env.info.Status == types.StatusPaused {
		m.mu.Unlock()
		return nil, fmt.Errorf("%w: %s (resume it before updating network policy)", ErrEnvPaused, envIDOrName)
	}
	if env.info.NetworkPolicy == nil || env.info.NetworkPolicy.Mode == types.NetworkModeNone {
		m.mu.Unlock()
		return nil, fmt.Errorf("unsupported: environment %s has no virtual network interface (mode=none); recreate it with networking enabled", envIDOrName)
	}
	nph, ok := env.handle.(runtime.NetworkPolicyHandle)
	if !ok {
		m.mu.Unlock()
		return nil, errors.New("unsupported: container runtime does not support live network policy updates")
	}
	env.inFlight++
	m.mu.Unlock()

	updErr := nph.UpdateNetworkPolicy(ctx, effPolicy)

	m.mu.Lock()
	var out types.EnvInfo
	if cur, exists := m.envs[envID]; exists {
		cur.inFlight--
		if updErr == nil {
			cur.info.NetworkPolicy = cloneNetworkPolicy(effPolicy)
			cur.info.NetworkBandwidthMax = effPolicy.MaxOutboundBandwidthBytes
			touchEnvLocked(cur)
		}
		out = cloneEnvInfo(cur.info)
	}
	m.mu.Unlock()

	if updErr != nil {
		return nil, updErr
	}
	return &out, nil
}

// GetEnvStats queries live HCS v2 + HNS resource utilization statistics for an environment.
func (m *Manager) GetEnvStats(ctx context.Context, envIDOrName string) (*types.EnvStats, error) {
	ae, release, err := acquireEnv[runtime.StatsHandle](m, envIDOrName, true, true, "", "unsupported: container runtime does not support live resource statistics")
	if err != nil {
		return nil, err
	}
	stats, statsErr := ae.handle.Stats(ctx)
	release(false)
	if statsErr != nil {
		return nil, statsErr
	}
	if stats != nil {
		stats.EnvID = ae.id
		stats.EnvName = ae.name
		stats.Isolation = ae.isolation
		stats.Status = ae.status
	}
	return stats, nil
}

// RunEphemeral creates a brand new isolated environment, executes a single command,
// and always destroys the environment before returning.
func (m *Manager) RunEphemeral(ctx context.Context, req types.RunEphemeralRequest) (*types.ExecResult, error) {
	if strings.TrimSpace(req.Command) == "" {
		return nil, errors.New("command cannot be empty")
	}

	env, err := m.CreateEnv(ctx, types.CreateEnvRequest{
		Image:               req.Image,
		Isolation:           req.Isolation,
		Lifecycle:           types.LifecycleEphemeral,
		MemoryMB:            req.MemoryMB,
		CPUCount:            req.CPUCount,
		CPUMaximum:          req.CPUMaximum,
		CPUWeight:           req.CPUWeight,
		ScratchSizeGB:       req.ScratchSizeGB,
		StorageIOPSMax:      req.StorageIOPSMax,
		StorageBandwidthMax: req.StorageBandwidthMax,
		NetworkBandwidthMax: req.NetworkBandwidthMax,
		WorkDir:             req.WorkDir,
		Env:                 req.Env,
		Mounts:              req.Mounts,
		EnableNetwork:       req.EnableNetwork,
		NetworkPolicy:       req.NetworkPolicy,
		EnableGPU:           req.EnableGPU,
		GPUDeviceIDs:        req.GPUDeviceIDs,
	})
	if err != nil {
		return nil, err
	}

	defer func() {
		_ = m.DestroyEnv(context.Background(), env.ID)
	}()

	res, err := m.Exec(ctx, env.ID, types.ExecRequest{
		Command:        req.Command,
		Shell:          req.Shell,
		WorkDir:        req.WorkDir,
		Stdin:          req.Stdin,
		User:           req.User,
		TimeoutSeconds: req.TimeoutSeconds,
		DestroyAfter:   true,
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// GetEnv returns a snapshot of an active environment's metadata by ID or custom name.
func (m *Manager) GetEnv(envIDOrName string) (*types.EnvInfo, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	_, env, ok := m.findEnvLocked(envIDOrName)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrEnvNotFound, envIDOrName)
	}
	cp := cloneEnvInfo(env.info)
	return &cp, nil
}

// ListEnvs returns snapshots of all currently managed environments ordered by creation time.
func (m *Manager) ListEnvs() []types.EnvInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]types.EnvInfo, 0, len(m.envs))
	for _, env := range m.envs {
		out = append(out, cloneEnvInfo(env.info))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.Before(out[j].CreatedAt)
	})
	return out
}

// DestroyEnv terminates and removes an environment (by ID or custom name) and its scratch storage layer.
// When AsyncDestroy is enabled, the environment is detached immediately and HCS teardown runs in the background.
func (m *Manager) DestroyEnv(ctx context.Context, envIDOrName string) error {
	m.mu.Lock()
	envID, env, ok := m.findEnvLocked(envIDOrName)
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrEnvNotFound, envIDOrName)
	}
	if env.destroying {
		m.mu.Unlock()
		return nil
	}
	env.destroying = true
	handle := env.handle
	delete(m.envs, envID)
	async := m.cfg.AsyncDestroy
	m.mu.Unlock()

	if async {
		m.destroyWG.Add(1)
		go func() {
			defer m.destroyWG.Done()
			_ = handle.Destroy(context.Background())
			m.notifyRefill()
		}()
		return nil
	}
	err := handle.Destroy(ctx)
	m.notifyRefill()
	return err
}

// WarmPoolStats returns (configuredTargetSize, currentlyReadyCount).
func (m *Manager) WarmPoolStats() (int, int) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.cfg.WarmPoolSize, len(m.pool)
}

// AsyncDestroyEnabled reports whether container teardown runs asynchronously.
func (m *Manager) AsyncDestroyEnabled() bool {
	return m.cfg.AsyncDestroy
}

func (m *Manager) canUseWarmPool(
	req types.CreateEnvRequest,
	imageRef string,
	isolation types.IsolationMode,
	enableGPU bool,
	memMB int64,
	cpuCount uint32,
	cpuMax, cpuWeight int32,
	scratchGB uint64,
	storageIOPS, storageBW int32,
	effNetPolicy *types.NetworkPolicy,
) bool {
	if m.cfg.WarmPoolSize <= 0 {
		return false
	}
	if !strings.EqualFold(imageRef, m.cfg.DefaultImage) {
		return false
	}
	if isolation != m.cfg.DefaultIsolation {
		return false
	}
	if enableGPU != m.cfg.DefaultEnableGPU || len(req.GPUDeviceIDs) > 0 {
		return false
	}
	if strings.TrimSpace(req.Hostname) != "" {
		return false
	}
	if memMB != m.cfg.DefaultMemoryMB ||
		cpuCount != m.cfg.DefaultCPUCount ||
		cpuMax != m.cfg.DefaultCPUMaximum ||
		cpuWeight != m.cfg.DefaultCPUWeight ||
		scratchGB != m.cfg.DefaultScratchSizeGB ||
		storageIOPS != m.cfg.DefaultStorageIOPSMax ||
		storageBW != m.cfg.DefaultStorageBandwidthMax {
		return false
	}
	if !netpolicy.Equal(effNetPolicy, m.defaultNetPolicy) {
		return false
	}
	return true
}

func (m *Manager) claimWarmContainer() *warmEntry {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.pool) == 0 {
		return nil
	}
	entry := m.pool[0]
	m.pool = m.pool[1:]
	return entry
}

func (m *Manager) returnWarmContainer(entry *warmEntry) {
	if entry == nil {
		return
	}
	m.mu.Lock()
	if m.closed || len(m.pool) >= m.cfg.WarmPoolSize {
		m.mu.Unlock()
		_ = entry.handle.Destroy(context.Background())
		return
	}
	m.pool = append([]*warmEntry{entry}, m.pool...)
	m.mu.Unlock()
}

func (m *Manager) notifyRefill() {
	if m.cfg.WarmPoolSize <= 0 {
		return
	}
	select {
	case m.refillCh <- struct{}{}:
	default:
	}
}

const maxConcurrentWarmRefills = 4

func (m *Manager) warmPoolLoop() {
	defer func() {
		m.poolWG.Wait()
		close(m.poolDone)
	}()
	for {
		select {
		case <-m.poolCtx.Done():
			return
		case <-m.refillCh:
			m.refillConcurrent()
		}
	}
}

func (m *Manager) refillConcurrent() {
	if m.poolCtx.Err() != nil {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	missing := m.cfg.WarmPoolSize - (len(m.pool) + m.poolInFlight)
	if m.cfg.MaxEnvs > 0 {
		headroom := m.cfg.MaxEnvs - (len(m.envs) + len(m.pool) + m.poolInFlight)
		if headroom < missing {
			missing = headroom
		}
	}
	if missing <= 0 {
		m.mu.Unlock()
		return
	}
	slots := maxConcurrentWarmRefills - m.poolInFlight
	if slots <= 0 {
		m.mu.Unlock()
		return
	}
	if missing > slots {
		missing = slots
	}
	m.poolInFlight += missing
	m.mu.Unlock()

	for i := 0; i < missing; i++ {
		m.poolWG.Add(1)
		go func() {
			defer m.poolWG.Done()
			m.createOneWarmContainer()
		}()
	}
}

func (m *Manager) createOneWarmContainer() {
	var created *warmEntry
	var createErr error

	defer func() {
		m.mu.Lock()
		m.poolInFlight--
		shouldDestroy := false
		if created != nil {
			if m.closed || len(m.pool) >= m.cfg.WarmPoolSize {
				shouldDestroy = true
			} else {
				m.pool = append(m.pool, created)
			}
		}
		needMore := !m.closed && (len(m.pool)+m.poolInFlight) < m.cfg.WarmPoolSize
		m.mu.Unlock()

		if shouldDestroy && created != nil {
			_ = created.handle.Destroy(context.Background())
		}
		if createErr != nil && m.poolCtx.Err() == nil {
			// Backoff before retrying a failed warm creation.
			select {
			case <-m.poolCtx.Done():
				return
			case <-time.After(5 * time.Second):
				m.notifyRefill()
			}
			return
		}
		if needMore {
			m.notifyRefill()
		}
	}()

	imgInfo, err := m.images.Ensure(m.poolCtx, m.cfg.DefaultImage)
	if err != nil {
		createErr = err
		return
	}

	envID := "la-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	hostname := runtime.SanitizeHostname("", envID)
	warmNetPolicy := cloneNetworkPolicy(m.defaultNetPolicy)
	handle, err := m.rt.Create(m.poolCtx, runtime.CreateOptions{
		ID:                  envID,
		Image:               imgInfo,
		Isolation:           m.cfg.DefaultIsolation,
		Hostname:            hostname,
		MemoryMB:            m.cfg.DefaultMemoryMB,
		CPUCount:            m.cfg.DefaultCPUCount,
		CPUMaximum:          m.cfg.DefaultCPUMaximum,
		CPUWeight:           m.cfg.DefaultCPUWeight,
		ScratchSizeGB:       m.cfg.DefaultScratchSizeGB,
		StorageIOPSMax:      m.cfg.DefaultStorageIOPSMax,
		StorageBandwidthMax: m.cfg.DefaultStorageBandwidthMax,
		NetworkBandwidthMax: warmNetPolicy.MaxOutboundBandwidthBytes,
		EnableNetwork:       warmNetPolicy.Mode != types.NetworkModeNone,
		NetworkPolicy:       warmNetPolicy,
		EnableGPU:           m.cfg.DefaultEnableGPU,
	})
	if err != nil {
		createErr = err
		return
	}

	created = &warmEntry{
		id:       envID,
		image:    imgInfo.Reference,
		hostname: hostname,
		handle:   handle,
	}
}

func (m *Manager) findEnvLocked(idOrName string) (string, *managedEnv, bool) {
	key := strings.TrimSpace(idOrName)
	if key == "" {
		return "", nil, false
	}
	if env, ok := m.envs[key]; ok {
		return key, env, true
	}
	for id, env := range m.envs {
		if env.info.Name != "" && strings.EqualFold(env.info.Name, key) {
			return id, env, true
		}
	}
	return "", nil, false
}

func (m *Manager) hasNameConflictLocked(name string) bool {
	for id, env := range m.envs {
		if strings.EqualFold(id, name) || (env.info.Name != "" && strings.EqualFold(env.info.Name, name)) {
			return true
		}
	}
	return false
}

func validateEnvName(name string) error {
	if len(name) > 64 {
		return fmt.Errorf("invalid environment name %q: must be <= 64 characters", name)
	}
	for i, r := range name {
		isAlphaNum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if i == 0 && !isAlphaNum {
			return fmt.Errorf("invalid environment name %q: must start with an ASCII letter or digit", name)
		}
		if !isAlphaNum && r != '-' && r != '_' && r != '.' {
			return fmt.Errorf("invalid environment name %q: only letters, digits, '-', '_', and '.' are allowed", name)
		}
	}
	return nil
}

// PullImage downloads and unpacks an OCI Windows image into the local store.
func (m *Manager) PullImage(ctx context.Context, reference string, force bool) (*types.ImageInfo, error) {
	if strings.TrimSpace(reference) == "" {
		reference = m.cfg.DefaultImage
	}
	return m.images.Pull(ctx, reference, force)
}

// DefaultImage returns the manager's default container image reference.
func (m *Manager) DefaultImage() string {
	return m.cfg.DefaultImage
}

// DefaultIsolation returns the manager's configured isolation mode.
func (m *Manager) DefaultIsolation() types.IsolationMode {
	return m.cfg.DefaultIsolation
}

// DefaultShell returns the manager's configured default shell interpreter.
func (m *Manager) DefaultShell() types.ShellType {
	return m.cfg.DefaultShell
}

// DefaultNetworkMode returns the manager's configured default network access mode.
func (m *Manager) DefaultNetworkMode() types.NetworkMode {
	if m.defaultNetPolicy == nil || m.defaultNetPolicy.Mode == "" {
		return types.NetworkModeNone
	}
	return m.defaultNetPolicy.Mode
}

// ListImages lists locally unpacked Windows container images.
func (m *Manager) ListImages() ([]types.ImageInfo, error) {
	return m.images.List()
}

// ListTools returns built-in dev tool recipes that can be baked into base images.
func (m *Manager) ListTools() []types.ToolRecipeInfo {
	if m.cfg.Baker == nil {
		return nil
	}
	return m.cfg.Baker.ListTools()
}

// BakeImage builds a reusable derived Windows HCS image layer with dev tools pre-installed.
func (m *Manager) BakeImage(ctx context.Context, req types.BakeImageRequest) (*types.BakeImageResult, error) {
	if m.cfg.Baker == nil {
		return nil, errors.New("image baking is not configured on this manager")
	}
	if m.cfg.LockIsolation || req.Isolation == "" {
		req.Isolation = m.cfg.DefaultIsolation
	}
	if strings.TrimSpace(req.BaseImage) == "" {
		req.BaseImage = m.cfg.DefaultImage
	}
	return m.cfg.Baker.Bake(ctx, req)
}

// Close stops the background TTL reaper and warm pool, destroys all active and pooled
// environments, and waits for any in-flight asynchronous destructions to finish.
func (m *Manager) Close(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	handles := make([]runtime.ContainerHandle, 0, len(m.envs)+len(m.pool))
	for id, env := range m.envs {
		env.destroying = true
		handles = append(handles, env.handle)
		delete(m.envs, id)
	}
	for _, w := range m.pool {
		handles = append(handles, w.handle)
	}
	m.pool = nil
	m.mu.Unlock()

	m.poolCancel()
	<-m.poolDone

	close(m.stopReaper)
	<-m.reaperDone

	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for _, h := range handles {
		wg.Add(1)
		go func(handle runtime.ContainerHandle) {
			defer wg.Done()
			if err := handle.Destroy(ctx); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}(h)
	}
	wg.Wait()

	// Wait for any in-flight async destructions so no HCS containers or layers leak.
	asyncDone := make(chan struct{})
	go func() {
		m.destroyWG.Wait()
		close(asyncDone)
	}()
	select {
	case <-asyncDone:
	case <-ctx.Done():
		errs = append(errs, ctx.Err())
	}

	if closer, ok := m.rt.(io.Closer); ok {
		if err := closer.Close(); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (m *Manager) reapLoop() {
	defer close(m.reaperDone)
	ticker := time.NewTicker(m.cfg.ReapInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopReaper:
			return
		case now := <-ticker.C:
			m.reapExpired(now.UTC())
		}
	}
}

func (m *Manager) reapExpired(now time.Time) {
	var expiredIDs []string

	m.mu.RLock()
	for id, env := range m.envs {
		if env.destroying || env.inFlight > 0 {
			continue
		}
		if env.info.ExpiresAt != nil && !now.Before(*env.info.ExpiresAt) {
			expiredIDs = append(expiredIDs, id)
		}
	}
	m.mu.RUnlock()

	for _, id := range expiredIDs {
		_ = m.DestroyEnv(context.Background(), id)
	}
}

func mergeEnvMaps(base, override map[string]string) map[string]string {
	if len(base) == 0 && len(override) == 0 {
		return nil
	}
	merged := make(map[string]string, len(base)+len(override))
	maps.Copy(merged, base)
	maps.Copy(merged, override)
	return merged
}

func cloneEnvInfo(in types.EnvInfo) types.EnvInfo {
	cp := in
	if in.ExpiresAt != nil {
		t := *in.ExpiresAt
		cp.ExpiresAt = &t
	}
	cp.DefaultEnv = maps.Clone(in.DefaultEnv)
	cp.Mounts = append([]types.MountSpec(nil), in.Mounts...)
	cp.PortForwards = append([]types.PortForwardInfo(nil), in.PortForwards...)
	cp.NetworkPolicy = cloneNetworkPolicy(in.NetworkPolicy)
	return cp
}

func cloneNetworkPolicy(in *types.NetworkPolicy) *types.NetworkPolicy {
	if in == nil {
		return nil
	}
	np := *in
	np.AllowDomains = append([]string(nil), in.AllowDomains...)
	np.DenyDomains = append([]string(nil), in.DenyDomains...)
	np.AllowCIDRs = append([]string(nil), in.AllowCIDRs...)
	np.DenyCIDRs = append([]string(nil), in.DenyCIDRs...)
	np.AllowPorts = append([]uint16(nil), in.AllowPorts...)
	np.DenyPorts = append([]uint16(nil), in.DenyPorts...)
	np.UpstreamDNS = append([]string(nil), in.UpstreamDNS...)
	return &np
}
