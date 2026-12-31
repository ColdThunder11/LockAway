//go:build windows

package runtime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/coldthunder11/lockaway/pkg/hcsv2"
	"github.com/coldthunder11/lockaway/pkg/types"
)

const (
	// defaultMaxRetainedExitedProcs bounds how many finished process entries remain in a
	// long-lived container's bgProcs map before the oldest finished entries are evicted.
	defaultMaxRetainedExitedProcs = 64
	// defaultExitedProcLogTTL releases in-memory stdout/stderr log buffers of finished
	// processes after this duration while keeping lightweight exit metadata until eviction.
	defaultExitedProcLogTTL = 10 * time.Minute
)

// syncLogBuffer is a thread-safe sliding-window byte buffer that retains the most recent
// maxBytes of output while tracking cumulative stream offsets and broadcasting writes to live streamers.
type syncLogBuffer struct {
	mu         sync.Mutex
	maxBytes   int
	baseOffset int64
	buf        []byte
	truncated  bool
	notifyCh   chan struct{}
}

func newSyncLogBuffer(maxBytes int) *syncLogBuffer {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxOutputBytes
	}
	return &syncLogBuffer{
		maxBytes: maxBytes,
		notifyCh: make(chan struct{}),
	}
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if n == 0 {
		return 0, nil
	}
	if n >= b.maxBytes {
		drop := n - b.maxBytes
		b.baseOffset += int64(len(b.buf)) + int64(drop)
		b.buf = append(b.buf[:0], p[drop:]...)
		b.truncated = true
	} else {
		if len(b.buf)+n > b.maxBytes {
			excess := len(b.buf) + n - b.maxBytes
			copy(b.buf, b.buf[excess:])
			b.buf = b.buf[:len(b.buf)-excess]
			b.baseOffset += int64(excess)
			b.truncated = true
		}
		b.buf = append(b.buf, p...)
	}
	close(b.notifyCh)
	b.notifyCh = make(chan struct{})
	return n, nil
}

func (b *syncLogBuffer) ReadFrom(offset int64) (chunk string, nextOffset, totalBytes int64, truncated bool) {
	chunk, nextOffset, totalBytes, truncated, _ = b.readOrWait(offset)
	return
}

func (b *syncLogBuffer) readOrWait(offset int64) (chunk string, nextOffset, totalBytes int64, truncated bool, waitCh <-chan struct{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	total := b.baseOffset + int64(len(b.buf))
	if offset < 0 {
		offset = 0
	}
	trunc := b.truncated
	if offset < b.baseOffset {
		offset = b.baseOffset
		trunc = true
	}
	if offset >= total {
		return "", total, total, trunc, b.notifyCh
	}
	start := int(offset - b.baseOffset)
	return string(b.buf[start:]), total, total, trunc, b.notifyCh
}

// Clear releases the retained in-memory byte slice for GC while preserving total byte offset.
func (b *syncLogBuffer) Clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.buf) > 0 {
		b.baseOffset += int64(len(b.buf))
		b.truncated = true
	}
	b.buf = nil
}

type managedProcess struct {
	id        string
	name      string
	envID     string
	pid       uint32
	command   string
	shell     types.ShellType
	workDir   string
	startedAt time.Time

	proc   *hcsv2.Process
	stdout *syncLogBuffer
	stderr *syncLogBuffer

	cancel context.CancelFunc
	doneCh chan struct{}

	mu              sync.Mutex
	status          types.ProcessStatus
	exitCode        int
	finishedAt      *time.Time
	killed          bool
	timedOut        bool
	activeStreamers int
	logsCleared     bool
}

func (p *managedProcess) snapshot() types.ProcessInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	var dur time.Duration
	var finCopy *time.Time
	if p.finishedAt != nil {
		t := *p.finishedAt
		finCopy = &t
		dur = t.Sub(p.startedAt)
	} else {
		dur = time.Since(p.startedAt)
	}
	return types.ProcessInfo{
		ID:         p.id,
		Name:       p.name,
		EnvID:      p.envID,
		PID:        p.pid,
		Command:    p.command,
		Shell:      p.shell,
		WorkDir:    p.workDir,
		Status:     p.status,
		ExitCode:   p.exitCode,
		StartedAt:  p.startedAt,
		FinishedAt: finCopy,
		DurationMS: dur.Milliseconds(),
	}
}

// StartProcess launches an asynchronous command or long-running background daemon inside the container
// and returns immediately while capturing stdout/stderr continuously in the background.
func (c *hcsContainer) StartProcess(ctx context.Context, name string, opts ExecOptions) (*types.ProcessInfo, error) {
	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		return nil, fmt.Errorf("container %s is already destroyed", c.id)
	}
	v2Sys := c.v2System
	c.mu.Unlock()

	params, workDir, err := buildProcessParams(opts, false)
	if err != nil {
		return nil, err
	}

	proc, err := v2Sys.CreateProcess(params)
	if err != nil {
		return nil, fmt.Errorf("hcsv2 CreateProcess (async): %w", err)
	}

	procCtx, cancel := context.WithCancel(context.Background())
	if opts.Timeout > 0 {
		procCtx, cancel = context.WithTimeout(context.Background(), opts.Timeout)
	}

	maxBytes := opts.MaxOutputBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxOutputBytes
	}

	mp := &managedProcess{
		id:        "proc-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		name:      strings.TrimSpace(name),
		envID:     c.id,
		pid:       uint32(proc.Pid()),
		command:   opts.Command,
		shell:     opts.Shell,
		workDir:   workDir,
		startedAt: time.Now().UTC(),
		proc:      proc,
		stdout:    newSyncLogBuffer(maxBytes),
		stderr:    newSyncLogBuffer(maxBytes),
		cancel:    cancel,
		doneCh:    make(chan struct{}),
		status:    types.ProcessRunning,
		exitCode:  -1,
	}

	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		cancel()
		_ = proc.Kill()
		_ = proc.Close()
		return nil, fmt.Errorf("container %s is already destroyed", c.id)
	}
	if c.bgProcs == nil {
		c.bgProcs = make(map[string]*managedProcess)
	}
	c.pruneExitedProcessesLocked(time.Now().UTC())
	c.bgProcs[mp.id] = mp
	c.mu.Unlock()

	stdinPipe, stdoutPipe, stderrPipe := proc.Stdio()
	if opts.Stdin != "" && stdinPipe != nil {
		closeAfter := !opts.Interactive && !opts.TTY
		go func() {
			_, _ = proc.WriteStdin([]byte(opts.Stdin))
			if closeAfter {
				_ = proc.CloseStdin()
			}
		}()
	}

	var pipeWG sync.WaitGroup
	if stdoutPipe != nil {
		pipeWG.Add(1)
		go func() {
			defer pipeWG.Done()
			_, _ = io.Copy(mp.stdout, stdoutPipe)
			_ = stdoutPipe.Close()
		}()
	}
	if stderrPipe != nil {
		pipeWG.Add(1)
		go func() {
			defer pipeWG.Done()
			_, _ = io.Copy(mp.stderr, stderrPipe)
			_ = stderrPipe.Close()
		}()
	}

	// Background reaper goroutine tracks process exit, timeout, and pipe draining.
	go func() {
		defer close(mp.doneCh)
		defer cancel()
		defer proc.Close()

		waitErr := proc.Wait(procCtx)
		if waitErr != nil && procCtx.Err() != nil {
			mp.mu.Lock()
			if !mp.killed && procCtx.Err() == context.DeadlineExceeded {
				mp.timedOut = true
			}
			mp.mu.Unlock()
			_ = proc.Kill()
			killCtx, killCancel := context.WithTimeout(context.Background(), 3*time.Second)
			_ = proc.Wait(killCtx)
			killCancel()
		}

		pipesDone := make(chan struct{})
		go func() {
			pipeWG.Wait()
			close(pipesDone)
		}()
		select {
		case <-pipesDone:
		case <-time.After(pipeDrainGrace):
			if stdoutPipe != nil {
				_ = stdoutPipe.Close()
			}
			if stderrPipe != nil {
				_ = stderrPipe.Close()
			}
		}

		now := time.Now().UTC()
		mp.mu.Lock()
		mp.finishedAt = &now
		switch {
		case mp.killed:
			mp.status = types.ProcessKilled
			mp.exitCode = proc.ExitCode()
		case mp.timedOut:
			mp.status = types.ProcessTimedOut
			mp.exitCode = -1
		default:
			mp.status = types.ProcessExited
			mp.exitCode = proc.ExitCode()
		}
		mp.mu.Unlock()

		c.mu.Lock()
		c.pruneExitedProcessesLocked(now)
		c.mu.Unlock()
	}()

	info := mp.snapshot()
	return &info, nil
}

// GetProcessLogs returns current status and incremental stdout/stderr logs for a managed process,
// optionally waiting up to wait duration for the process to exit (long-poll).
func (c *hcsContainer) GetProcessLogs(ctx context.Context, procIDOrName string, stdoutOffset, stderrOffset int64, wait time.Duration) (*types.ProcessLogsResult, error) {
	mp, err := c.findProcess(procIDOrName)
	if err != nil {
		return nil, err
	}

	if wait > 0 {
		if wait > 60*time.Second {
			wait = 60 * time.Second
		}
		timer := time.NewTimer(wait)
		select {
		case <-mp.doneCh:
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
		timer.Stop()
	}

	stdoutChunk, nextOut, totalOut, truncOut := mp.stdout.ReadFrom(stdoutOffset)
	stderrChunk, nextErr, totalErr, truncErr := mp.stderr.ReadFrom(stderrOffset)
	return &types.ProcessLogsResult{
		Process:          mp.snapshot(),
		Stdout:           stdoutChunk,
		Stderr:           stderrChunk,
		NextStdoutOffset: nextOut,
		NextStderrOffset: nextErr,
		StdoutTotalBytes: totalOut,
		StderrTotalBytes: totalErr,
		StdoutTruncated:  truncOut,
		StderrTruncated:  truncErr,
	}, nil
}

// StreamProcessLogs pushes stdout/stderr chunks to emit in real time as they arrive,
// ending with a final "exit" event once the process finishes (or returning when ctx cancels).
func (c *hcsContainer) StreamProcessLogs(ctx context.Context, procIDOrName string, stdoutOffset, stderrOffset int64, emit func(types.StreamEvent) error) error {
	mp, err := c.findProcess(procIDOrName)
	if err != nil {
		return err
	}

	mp.mu.Lock()
	mp.activeStreamers++
	mp.mu.Unlock()
	defer func() {
		mp.mu.Lock()
		if mp.activeStreamers > 0 {
			mp.activeStreamers--
		}
		mp.mu.Unlock()
	}()

	outOff := stdoutOffset
	errOff := stderrOffset

	for {
		outChunk, nextOut, _, _, outCh := mp.stdout.readOrWait(outOff)
		errChunk, nextErr, _, _, errCh := mp.stderr.readOrWait(errOff)

		emitted := false
		if outChunk != "" {
			outOff = nextOut
			emitted = true
			if err := emit(types.StreamEvent{
				Type:   "stdout",
				Data:   outChunk,
				Offset: outOff,
			}); err != nil {
				return err
			}
		}
		if errChunk != "" {
			errOff = nextErr
			emitted = true
			if err := emit(types.StreamEvent{
				Type:   "stderr",
				Data:   errChunk,
				Offset: errOff,
			}); err != nil {
				return err
			}
		}
		if emitted {
			continue
		}

		select {
		case <-mp.doneCh:
			// Final drain of any bytes flushed right before doneCh closed.
			if remOut, nOut, _, _ := mp.stdout.ReadFrom(outOff); remOut != "" {
				if err := emit(types.StreamEvent{Type: "stdout", Data: remOut, Offset: nOut}); err != nil {
					return err
				}
			}
			if remErr, nErr, _, _ := mp.stderr.ReadFrom(errOff); remErr != "" {
				if err := emit(types.StreamEvent{Type: "stderr", Data: remErr, Offset: nErr}); err != nil {
					return err
				}
			}
			finalInfo := mp.snapshot()
			return emit(types.StreamEvent{
				Type:    "exit",
				Process: &finalInfo,
			})
		case <-outCh:
		case <-errCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// ExecStream runs a command inside the container and invokes onChunk("stdout"|"stderr", chunk)
// in real time as output arrives, while still returning the bounded final ExecOutput.
func (c *hcsContainer) ExecStream(ctx context.Context, opts ExecOptions, onChunk func(stream, data string) error) (*ExecOutput, error) {
	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		return nil, fmt.Errorf("container %s is already destroyed", c.id)
	}
	v2Sys := c.v2System
	c.mu.Unlock()

	params, _, err := buildProcessParams(opts, false)
	if err != nil {
		return nil, err
	}

	start := time.Now()
	proc, err := v2Sys.CreateProcess(params)
	if err != nil {
		return nil, fmt.Errorf("hcsv2 CreateProcess (stream): %w", err)
	}
	defer func() {
		_ = proc.Close()
	}()

	stdinPipe, stdoutPipe, stderrPipe := proc.Stdio()
	if opts.Stdin != "" && stdinPipe != nil {
		closeAfter := !opts.Interactive && !opts.TTY
		go func() {
			_, _ = proc.WriteStdin([]byte(opts.Stdin))
			if closeAfter {
				_ = proc.CloseStdin()
			}
		}()
	}

	maxBytes := opts.MaxOutputBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxOutputBytes
	}
	stdoutBuf := newLimitedBuffer(maxBytes)
	stderrBuf := newLimitedBuffer(maxBytes)

	var pipeWG sync.WaitGroup
	startStreamPumps(&pipeWG, stdoutPipe, stderrPipe, stdoutBuf, stderrBuf, onChunk)

	exitCode, timedOut, err := waitProcessAndDrain(ctx, proc, &pipeWG, stdoutPipe, stderrPipe, opts.Timeout, nil)
	if err != nil {
		return nil, fmt.Errorf("hcsv2 Process.Wait (stream): %w", err)
	}

	return &ExecOutput{
		Stdout:     stdoutBuf.String(),
		Stderr:     stderrBuf.String(),
		ExitCode:   exitCode,
		TimedOut:   timedOut,
		Truncated:  stdoutBuf.Truncated() || stderrBuf.Truncated(),
		DurationMS: time.Since(start).Milliseconds(),
	}, nil
}

// ListProcesses returns all running and finished background/async processes ordered by start time.
func (c *hcsContainer) ListProcesses() []types.ProcessInfo {
	c.mu.Lock()
	procs := make([]*managedProcess, 0, len(c.bgProcs))
	for _, p := range c.bgProcs {
		procs = append(procs, p)
	}
	c.mu.Unlock()

	out := make([]types.ProcessInfo, 0, len(procs))
	for _, p := range procs {
		out = append(out, p.snapshot())
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].StartedAt.Before(out[j].StartedAt)
	})
	return out
}

// KillProcess terminates a running background/async process and its child process tree.
func (c *hcsContainer) KillProcess(ctx context.Context, procIDOrName string) (*types.ProcessInfo, error) {
	mp, err := c.findProcess(procIDOrName)
	if err != nil {
		return nil, err
	}

	mp.mu.Lock()
	alreadyDone := mp.status != types.ProcessRunning
	if !alreadyDone {
		mp.killed = true
	}
	pid := mp.pid
	mp.mu.Unlock()

	if !alreadyDone {
		// Best-effort tree kill inside the container so child servers (e.g. python/node spawned by PowerShell) also exit.
		if pid > 0 {
			_, _ = c.Exec(ctx, ExecOptions{
				Command: fmt.Sprintf("taskkill.exe /F /T /PID %d", pid),
				Shell:   types.ShellRaw,
				WorkDir: `C:\`,
				Timeout: 3 * time.Second,
			})
		}
		mp.cancel()
		_ = mp.proc.Kill()

		select {
		case <-mp.doneCh:
		case <-time.After(3 * time.Second):
		case <-ctx.Done():
		}
	}

	info := mp.snapshot()
	return &info, nil
}

// WriteProcessStdin writes interactive bytes to a running background process's stdin pipe.
func (c *hcsContainer) WriteProcessStdin(procIDOrName string, data []byte) (int, error) {
	mp, err := c.findProcess(procIDOrName)
	if err != nil {
		return 0, err
	}
	mp.mu.Lock()
	running := mp.status == types.ProcessRunning
	mp.mu.Unlock()
	if !running {
		return 0, fmt.Errorf("process %s is no longer running", mp.id)
	}
	return mp.proc.WriteStdin(data)
}

// CloseProcessStdin closes a running background process's stdin handle so it observes EOF.
func (c *hcsContainer) CloseProcessStdin(procIDOrName string) error {
	mp, err := c.findProcess(procIDOrName)
	if err != nil {
		return err
	}
	mp.mu.Lock()
	running := mp.status == types.ProcessRunning
	mp.mu.Unlock()
	if !running {
		return nil
	}
	return mp.proc.CloseStdin()
}

// ResizeProcessConsole updates the console dimensions of a running TTY background process.
func (c *hcsContainer) ResizeProcessConsole(procIDOrName string, cols, rows uint16) error {
	mp, err := c.findProcess(procIDOrName)
	if err != nil {
		return err
	}
	mp.mu.Lock()
	running := mp.status == types.ProcessRunning
	mp.mu.Unlock()
	if !running {
		return fmt.Errorf("process %s is no longer running", mp.id)
	}
	return mp.proc.ResizeConsole(cols, rows)
}

type hcsInteractiveSession struct {
	ctr        *hcsContainer
	proc       *hcsv2.Process
	pid        uint32
	start      time.Time
	timeout    time.Duration
	stdoutBuf  *limitedBuffer
	stderrBuf  *limitedBuffer
	stdoutPipe io.ReadCloser
	stderrPipe io.ReadCloser
	pipeWG     sync.WaitGroup

	mu     sync.Mutex
	closed bool
}

func (s *hcsInteractiveSession) PID() uint32 {
	return s.pid
}

func (s *hcsInteractiveSession) WriteStdin(data []byte) (int, error) {
	return s.proc.WriteStdin(data)
}

func (s *hcsInteractiveSession) CloseStdin() error {
	return s.proc.CloseStdin()
}

func (s *hcsInteractiveSession) Resize(cols, rows uint16) error {
	return s.proc.ResizeConsole(cols, rows)
}

func (s *hcsInteractiveSession) Kill(ctx context.Context) error {
	if s.pid > 0 && s.ctr != nil {
		_, _ = s.ctr.Exec(ctx, ExecOptions{
			Command: fmt.Sprintf("taskkill.exe /F /T /PID %d", s.pid),
			Shell:   types.ShellRaw,
			WorkDir: `C:\`,
			Timeout: 3 * time.Second,
		})
	}
	return s.proc.Kill()
}

func buildProcessParams(opts ExecOptions, forceInteractive bool) (*hcsv2.ProcessParameters, string, error) {
	var cmdLine string
	var err error
	if forceInteractive || opts.Interactive || opts.TTY || strings.TrimSpace(opts.Command) == "" {
		cmdLine, err = BuildInteractiveCommandLine(opts.Shell, opts.Command)
	} else {
		cmdLine, err = BuildCommandLine(opts.Shell, opts.Command)
	}
	if err != nil {
		return nil, "", err
	}
	workDir := strings.TrimSpace(opts.WorkDir)
	if workDir == "" {
		workDir = `C:\`
	}

	params := &hcsv2.ProcessParameters{
		CommandLine:      cmdLine,
		WorkingDirectory: workDir,
		Environment:      opts.Env,
		User:             opts.User,
		EmulateConsole:   opts.TTY,
		CreateStdInPipe:  true,
		CreateStdOutPipe: true,
		CreateStdErrPipe: !opts.TTY,
	}
	if opts.TTY {
		cols := opts.Cols
		rows := opts.Rows
		if cols == 0 {
			cols = 120
		}
		if rows == 0 {
			rows = 30
		}
		params.ConsoleSize = []int32{int32(rows), int32(cols)}
	}
	return params, workDir, nil
}

func startStreamPumps(pipeWG *sync.WaitGroup, stdoutPipe, stderrPipe io.ReadCloser, stdoutBuf, stderrBuf *limitedBuffer, onChunk func(stream, data string) error) {
	var emitMu sync.Mutex
	pump := func(r io.ReadCloser, dst *limitedBuffer, streamName string) {
		defer pipeWG.Done()
		buf := make([]byte, 8192)
		for {
			n, rerr := r.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				_, _ = dst.Write(chunk)
				if onChunk != nil {
					emitMu.Lock()
					_ = onChunk(streamName, string(chunk))
					emitMu.Unlock()
				}
			}
			if rerr != nil {
				break
			}
		}
		_ = r.Close()
	}
	if stdoutPipe != nil {
		pipeWG.Add(1)
		go pump(stdoutPipe, stdoutBuf, "stdout")
	}
	if stderrPipe != nil {
		pipeWG.Add(1)
		go pump(stderrPipe, stderrBuf, "stderr")
	}
}

func waitProcessAndDrain(ctx context.Context, proc *hcsv2.Process, pipeWG *sync.WaitGroup, stdoutPipe, stderrPipe io.ReadCloser, timeout time.Duration, killFn func()) (exitCode int, timedOut bool, err error) {
	execCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	waitErr := proc.Wait(execCtx)
	if waitErr != nil && (errors.Is(waitErr, context.DeadlineExceeded) || errors.Is(waitErr, context.Canceled) || execCtx.Err() != nil) {
		timedOut = true
		if killFn != nil {
			killFn()
		} else {
			_ = proc.Kill()
		}
		killCtx, killCancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = proc.Wait(killCtx)
		killCancel()
	}

	pipesDone := make(chan struct{})
	go func() {
		pipeWG.Wait()
		close(pipesDone)
	}()
	select {
	case <-pipesDone:
	case <-time.After(pipeDrainGrace):
		if stdoutPipe != nil {
			_ = stdoutPipe.Close()
		}
		if stderrPipe != nil {
			_ = stderrPipe.Close()
		}
	}

	if timedOut {
		return -1, true, nil
	}
	if waitErr != nil {
		return -1, false, waitErr
	}
	return proc.ExitCode(), false, nil
}

func (s *hcsInteractiveSession) Wait(ctx context.Context) (*ExecOutput, error) {
	exitCode, timedOut, err := waitProcessAndDrain(ctx, s.proc, &s.pipeWG, s.stdoutPipe, s.stderrPipe, s.timeout, func() {
		_ = s.Kill(context.Background())
	})
	if err != nil {
		return nil, fmt.Errorf("hcsv2 Process.Wait (interactive): %w", err)
	}
	return &ExecOutput{
		Stdout:     s.stdoutBuf.String(),
		Stderr:     s.stderrBuf.String(),
		ExitCode:   exitCode,
		TimedOut:   timedOut,
		Truncated:  s.stdoutBuf.Truncated() || s.stderrBuf.Truncated(),
		DurationMS: time.Since(s.start).Milliseconds(),
	}, nil
}

func (s *hcsInteractiveSession) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.mu.Unlock()
	return s.proc.Close()
}

// StartInteractiveExec launches an interactive HCS v2 process (pipe or ConPTY mode) whose
// stdout/stderr stream in real time to onChunk while allowing live stdin writes, EOF, and resize.
func (c *hcsContainer) StartInteractiveExec(ctx context.Context, opts ExecOptions, onChunk func(stream, data string) error) (InteractiveExecSession, error) {
	c.mu.Lock()
	if c.isDestroyedLocked() {
		c.mu.Unlock()
		return nil, fmt.Errorf("container %s is already destroyed", c.id)
	}
	v2Sys := c.v2System
	c.mu.Unlock()

	params, _, err := buildProcessParams(opts, true)
	if err != nil {
		return nil, err
	}

	start := time.Now()
	proc, err := v2Sys.CreateProcess(params)
	if err != nil {
		return nil, fmt.Errorf("hcsv2 CreateProcess (interactive): %w", err)
	}

	maxBytes := opts.MaxOutputBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxOutputBytes
	}
	_, stdoutPipe, stderrPipe := proc.Stdio()

	sess := &hcsInteractiveSession{
		ctr:        c,
		proc:       proc,
		pid:        uint32(proc.Pid()),
		start:      start,
		timeout:    opts.Timeout,
		stdoutBuf:  newLimitedBuffer(maxBytes),
		stderrBuf:  newLimitedBuffer(maxBytes),
		stdoutPipe: stdoutPipe,
		stderrPipe: stderrPipe,
	}

	startStreamPumps(&sess.pipeWG, stdoutPipe, stderrPipe, sess.stdoutBuf, sess.stderrBuf, onChunk)

	if opts.Stdin != "" {
		go func() {
			_, _ = proc.WriteStdin([]byte(opts.Stdin))
		}()
	}

	return sess, nil
}

func (c *hcsContainer) findProcess(idOrName string) (*managedProcess, error) {
	key := strings.TrimSpace(idOrName)
	if key == "" {
		return nil, fmt.Errorf("process id cannot be empty")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if mp, ok := c.bgProcs[key]; ok {
		return mp, nil
	}
	for _, mp := range c.bgProcs {
		if mp.name != "" && strings.EqualFold(mp.name, key) {
			return mp, nil
		}
	}
	return nil, fmt.Errorf("process not found: %s", key)
}

func (c *hcsContainer) stopAllProcessesLocked() []*managedProcess {
	procs := make([]*managedProcess, 0, len(c.bgProcs))
	for _, mp := range c.bgProcs {
		mp.mu.Lock()
		running := mp.status == types.ProcessRunning
		if running {
			mp.killed = true
		}
		mp.mu.Unlock()
		if running {
			mp.cancel()
			procs = append(procs, mp)
		}
	}
	c.bgProcs = nil
	return procs
}

// pruneExitedProcessesLocked reclaims in-memory stdout/stderr log buffers of finished processes
// older than exitedProcLogTTL and evicts the oldest finished entries once retained count exceeds
// maxRetainedExitedProcs. Running processes and entries with active SSE/WebSocket streamers are never evicted.
func (c *hcsContainer) pruneExitedProcessesLocked(now time.Time) {
	if len(c.bgProcs) == 0 {
		return
	}
	maxRetained := c.maxRetainedExitedProcs
	if maxRetained <= 0 {
		maxRetained = defaultMaxRetainedExitedProcs
	}
	logTTL := c.exitedProcLogTTL
	if logTTL <= 0 {
		logTTL = defaultExitedProcLogTTL
	}

	type finishedEntry struct {
		id         string
		mp         *managedProcess
		finishedAt time.Time
	}
	var finished []finishedEntry

	for id, mp := range c.bgProcs {
		mp.mu.Lock()
		isRunning := mp.status == types.ProcessRunning
		streamers := mp.activeStreamers
		var fin time.Time
		if mp.finishedAt != nil {
			fin = *mp.finishedAt
		}
		shouldClearLogs := !isRunning && streamers == 0 && !mp.logsCleared && !fin.IsZero() && now.Sub(fin) >= logTTL
		if shouldClearLogs {
			mp.logsCleared = true
		}
		mp.mu.Unlock()

		if shouldClearLogs {
			if mp.stdout != nil {
				mp.stdout.Clear()
			}
			if mp.stderr != nil {
				mp.stderr.Clear()
			}
		}
		if !isRunning && streamers == 0 {
			finished = append(finished, finishedEntry{id: id, mp: mp, finishedAt: fin})
		}
	}

	if len(finished) <= maxRetained {
		return
	}
	sort.Slice(finished, func(i, j int) bool {
		return finished[i].finishedAt.Before(finished[j].finishedAt)
	})
	toEvict := len(finished) - maxRetained
	for i := 0; i < toEvict; i++ {
		e := finished[i]
		if e.mp.stdout != nil {
			e.mp.stdout.Clear()
		}
		if e.mp.stderr != nil {
			e.mp.stderr.Clear()
		}
		delete(c.bgProcs, e.id)
	}
}
