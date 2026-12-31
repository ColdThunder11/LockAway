//go:build windows

package hcsv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	winio "github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

type hcsNotification uint32

const (
	notifSystemExited          hcsNotification = 0x00000001
	notifSystemCreateCompleted hcsNotification = 0x00000002
	notifSystemStartCompleted  hcsNotification = 0x00000003
	notifSystemPauseCompleted  hcsNotification = 0x00000004
	notifSystemResumeCompleted hcsNotification = 0x00000005
	notifSystemModifyCompleted hcsNotification = 0x0000000C
	notifProcessExited         hcsNotification = 0x00010000
	notifServiceDisconnect     hcsNotification = 0x01000000
)

type notifEvent struct {
	err  error
	data string
}

type callbackEntry struct {
	mu       sync.Mutex
	closed   bool
	channels map[hcsNotification]chan notifEvent
}

var (
	cbNextID atomic.Uintptr
	cbMu     sync.RWMutex
	cbMap    = make(map[uintptr]*callbackEntry)

	globalNotificationCallback = syscall.NewCallback(hcsNotificationCallback)
)

func hcsNotificationCallback(notificationType uint32, callbackNumber uintptr, notificationStatus uintptr, notificationData *uint16) uintptr {
	var ev notifEvent
	if int32(notificationStatus) < 0 {
		ev.err = win32FromHresult(notificationStatus)
	}
	if notificationData != nil {
		ev.data = windows.UTF16PtrToString(notificationData)
	}

	cbMu.RLock()
	entry := cbMap[callbackNumber]
	cbMu.RUnlock()
	if entry == nil {
		return 0
	}

	entry.mu.Lock()
	if !entry.closed {
		if ch, ok := entry.channels[hcsNotification(notificationType)]; ok {
			select {
			case ch <- ev:
			default:
			}
		}
	}
	entry.mu.Unlock()
	return 0
}

func registerCallbackEntry(notifs ...hcsNotification) (uintptr, *callbackEntry) {
	id := cbNextID.Add(1)
	chs := make(map[hcsNotification]chan notifEvent, len(notifs))
	for _, n := range notifs {
		chs[n] = make(chan notifEvent, 1)
	}
	entry := &callbackEntry{channels: chs}
	cbMu.Lock()
	cbMap[id] = entry
	cbMu.Unlock()
	return id, entry
}

func unregisterCallbackEntry(id uintptr) {
	cbMu.Lock()
	entry := cbMap[id]
	delete(cbMap, id)
	cbMu.Unlock()
	if entry != nil {
		entry.mu.Lock()
		entry.closed = true
		entry.mu.Unlock()
	}
}

// System represents a native HCS v2 compute system (Process container or Hyper-V UVM).
type System struct {
	id       string
	handle   HcsSystem
	cbID     uintptr
	cbHandle HcsCallback
	cbEntry  *callbackEntry

	mu     sync.Mutex
	closed bool
}

// CreateComputeSystem creates an HCS v2 compute system from a ComputeSystem document.
func CreateComputeSystem(ctx context.Context, id string, doc *ComputeSystem) (*System, error) {
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("marshal HCS v2 document: %w", err)
	}

	handle, resultJSON, createErr := hcsCreateComputeSystem(id, string(raw), 0)
	if createErr != nil && !IsPending(createErr) {
		return nil, formatHcsError("HcsCreateComputeSystem", createErr, resultJSON)
	}

	cbID, cbEntry := registerCallbackEntry(
		notifSystemCreateCompleted,
		notifSystemStartCompleted,
		notifSystemPauseCompleted,
		notifSystemResumeCompleted,
		notifSystemExited,
		notifSystemModifyCompleted,
		notifServiceDisconnect,
	)
	cbHandle, cbErr := hcsRegisterComputeSystemCallback(handle, globalNotificationCallback, cbID)
	if cbErr != nil {
		unregisterCallbackEntry(cbID)
		_, _ = hcsTerminateComputeSystem(handle, "")
		_ = hcsCloseComputeSystem(handle)
		return nil, fmt.Errorf("HcsRegisterComputeSystemCallback: %w", cbErr)
	}

	sys := &System{
		id:       id,
		handle:   handle,
		cbID:     cbID,
		cbHandle: cbHandle,
		cbEntry:  cbEntry,
	}

	if IsPending(createErr) {
		if err := sys.waitNotification(ctx, notifSystemCreateCompleted, 2*time.Minute); err != nil {
			_ = sys.Terminate(context.Background(), 10*time.Second)
			_ = sys.Close()
			return nil, fmt.Errorf("HcsCreateComputeSystem async wait: %w", err)
		}
	}
	return sys, nil
}

// OpenComputeSystem opens an existing compute system by ID.
func OpenComputeSystem(id string) (*System, error) {
	handle, resultJSON, err := hcsOpenComputeSystem(id)
	if err != nil {
		return nil, formatHcsError("HcsOpenComputeSystem", err, resultJSON)
	}
	cbID, cbEntry := registerCallbackEntry(
		notifSystemStartCompleted,
		notifSystemPauseCompleted,
		notifSystemResumeCompleted,
		notifSystemExited,
		notifSystemModifyCompleted,
		notifServiceDisconnect,
	)
	cbHandle, cbErr := hcsRegisterComputeSystemCallback(handle, globalNotificationCallback, cbID)
	if cbErr != nil {
		unregisterCallbackEntry(cbID)
		_ = hcsCloseComputeSystem(handle)
		return nil, fmt.Errorf("HcsRegisterComputeSystemCallback: %w", cbErr)
	}
	return &System{
		id:       id,
		handle:   handle,
		cbID:     cbID,
		cbHandle: cbHandle,
		cbEntry:  cbEntry,
	}, nil
}

// EnumerateComputeSystems returns active HCS compute systems matching the query.
func EnumerateComputeSystems(query ComputeSystemQuery) ([]ComputeSystemProperties, error) {
	rawQ, err := json.Marshal(query)
	if err != nil {
		return nil, err
	}
	systemsJSON, resultJSON, err := hcsEnumerateComputeSystems(string(rawQ))
	if err != nil {
		return nil, formatHcsError("HcsEnumerateComputeSystems", err, resultJSON)
	}
	if systemsJSON == "" {
		return nil, nil
	}
	var props []ComputeSystemProperties
	if err := json.Unmarshal([]byte(systemsJSON), &props); err != nil {
		return nil, fmt.Errorf("unmarshal compute systems: %w", err)
	}
	return props, nil
}

// ID returns the compute system identifier.
func (s *System) ID() string {
	return s.id
}

// Start boots the compute system and waits for completion.
func (s *System) Start(ctx context.Context) error {
	resultJSON, err := hcsStartComputeSystem(s.handle, "")
	if err == nil {
		return nil
	}
	if IsPending(err) {
		return s.waitNotification(ctx, notifSystemStartCompleted, 2*time.Minute)
	}
	return formatHcsError("HcsStartComputeSystem", err, resultJSON)
}

// Shutdown requests a graceful shutdown and waits up to timeout for SystemExited.
func (s *System) Shutdown(ctx context.Context, timeout time.Duration) error {
	resultJSON, err := hcsShutdownComputeSystem(s.handle, "")
	if err == nil {
		return nil
	}
	if IsAlreadyStopped(err) {
		return nil
	}
	if IsPending(err) {
		return s.waitNotification(ctx, notifSystemExited, timeout)
	}
	return formatHcsError("HcsShutdownComputeSystem", err, resultJSON)
}

// Terminate forcefully terminates the compute system and waits up to timeout for SystemExited.
func (s *System) Terminate(ctx context.Context, timeout time.Duration) error {
	resultJSON, err := hcsTerminateComputeSystem(s.handle, "")
	if err == nil {
		return nil
	}
	if IsAlreadyStopped(err) {
		return nil
	}
	if IsPending(err) {
		return s.waitNotification(ctx, notifSystemExited, timeout)
	}
	return formatHcsError("HcsTerminateComputeSystem", err, resultJSON)
}

// Pause suspends compute system execution (CPU scheduling) via HcsPauseComputeSystem.
func (s *System) Pause(ctx context.Context) error {
	resultJSON, err := hcsPauseComputeSystem(s.handle, "")
	if err == nil {
		return nil
	}
	if IsPending(err) {
		return s.waitNotification(ctx, notifSystemPauseCompleted, 30*time.Second)
	}
	return formatHcsError("HcsPauseComputeSystem", err, resultJSON)
}

// Resume resumes a previously paused compute system via HcsResumeComputeSystem.
func (s *System) Resume(ctx context.Context) error {
	resultJSON, err := hcsResumeComputeSystem(s.handle, "")
	if err == nil {
		return nil
	}
	if IsPending(err) {
		return s.waitNotification(ctx, notifSystemResumeCompleted, 30*time.Second)
	}
	return formatHcsError("HcsResumeComputeSystem", err, resultJSON)
}

// Modify sends an HCS v2 ModifySettingRequest to the running compute system.
func (s *System) Modify(ctx context.Context, req *ModifySettingRequest) error {
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	resultJSON, err := hcsModifyComputeSystem(s.handle, string(raw))
	if err == nil {
		return nil
	}
	if IsPending(err) {
		return s.waitNotification(ctx, notifSystemModifyCompleted, 30*time.Second)
	}
	return formatHcsError("HcsModifyComputeSystem", err, resultJSON)
}

// Properties fetches current compute system metadata from HCS.
func (s *System) Properties() (*ComputeSystemProperties, error) {
	return s.PropertiesQuery(nil)
}

// PropertiesQuery fetches compute system properties matching query (e.g. Statistics, Memory).
func (s *System) PropertiesQuery(query *PropertyQuery) (*ComputeSystemProperties, error) {
	var rawQ string
	if query != nil {
		b, err := json.Marshal(query)
		if err != nil {
			return nil, fmt.Errorf("marshal property query: %w", err)
		}
		rawQ = string(b)
	}
	propsJSON, resultJSON, err := hcsGetComputeSystemProperties(s.handle, rawQ)
	if err != nil {
		return nil, formatHcsError("HcsGetComputeSystemProperties", err, resultJSON)
	}
	var props ComputeSystemProperties
	if err := json.Unmarshal([]byte(propsJSON), &props); err != nil {
		return nil, fmt.Errorf("unmarshal system properties: %w", err)
	}
	return &props, nil
}

// Close unregisters callbacks and releases the native HCS handle.
func (s *System) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	cbHandle := s.cbHandle
	cbID := s.cbID
	handle := s.handle
	s.mu.Unlock()

	if cbHandle != 0 {
		_ = hcsUnregisterComputeSystemCallback(cbHandle)
	}
	unregisterCallbackEntry(cbID)
	if handle != 0 {
		if err := hcsCloseComputeSystem(handle); err != nil && !IsAlreadyClosed(err) {
			return err
		}
	}
	return nil
}

func (s *System) waitNotification(ctx context.Context, notif hcsNotification, fallbackTimeout time.Duration) error {
	ch := s.cbEntry.channels[notif]
	discCh := s.cbEntry.channels[notifServiceDisconnect]
	var timer *time.Timer
	var timerCh <-chan time.Time
	if fallbackTimeout > 0 {
		timer = time.NewTimer(fallbackTimeout)
		defer timer.Stop()
		timerCh = timer.C
	}
	select {
	case ev := <-ch:
		if ev.err != nil {
			return formatHcsError(fmt.Sprintf("HCS notification 0x%x", uint32(notif)), ev.err, ev.data)
		}
		return nil
	case ev := <-discCh:
		if ev.err != nil {
			return fmt.Errorf("HCS service disconnected: %w", ev.err)
		}
		return errors.New("HCS service disconnected")
	case <-timerCh:
		return fmt.Errorf("timed out waiting for HCS notification 0x%x after %s", uint32(notif), fallbackTimeout)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Process represents a process running inside an HCS v2 compute system.
type Process struct {
	pid      uint32
	handle   HcsProcess
	cbID     uintptr
	cbHandle HcsCallback
	cbEntry  *callbackEntry

	stdin  io.WriteCloser
	stdout io.ReadCloser
	stderr io.ReadCloser

	waitCh   chan struct{}
	exitCode int
	waitErr  error

	mu     sync.Mutex
	closed bool
}

// CreateProcess launches a process inside the compute system using HCS v2 ProcessParameters.
func (s *System) CreateProcess(params *ProcessParameters) (*Process, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, fmt.Errorf("marshal ProcessParameters: %w", err)
	}
	info, procHandle, resultJSON, err := hcsCreateProcess(s.handle, string(raw))
	if err != nil {
		return nil, formatHcsError("HcsCreateProcess", err, resultJSON)
	}

	cbID, cbEntry := registerCallbackEntry(notifProcessExited, notifServiceDisconnect)
	cbHandle, cbErr := hcsRegisterProcessCallback(procHandle, globalNotificationCallback, cbID)
	if cbErr != nil {
		unregisterCallbackEntry(cbID)
		_, _ = hcsTerminateProcess(procHandle)
		_ = hcsCloseProcess(procHandle)
		closeRawHandles(info.StdInput, info.StdOutput, info.StdError)
		return nil, fmt.Errorf("HcsRegisterProcessCallback: %w", cbErr)
	}

	p := &Process{
		pid:      info.ProcessId,
		handle:   procHandle,
		cbID:     cbID,
		cbHandle: cbHandle,
		cbEntry:  cbEntry,
		waitCh:   make(chan struct{}),
		exitCode: -1,
	}

	if info.StdInput != 0 {
		f, fErr := winio.MakeOpenFile(info.StdInput)
		if fErr != nil {
			_ = p.Kill()
			_ = p.Close()
			closeRawHandles(info.StdInput, info.StdOutput, info.StdError)
			return nil, fmt.Errorf("wrap stdin handle: %w", fErr)
		}
		p.stdin = f
	}
	if info.StdOutput != 0 {
		f, fErr := winio.MakeOpenFile(info.StdOutput)
		if fErr != nil {
			_ = p.Kill()
			_ = p.Close()
			closeRawHandles(0, info.StdOutput, info.StdError)
			return nil, fmt.Errorf("wrap stdout handle: %w", fErr)
		}
		p.stdout = f
	}
	if info.StdError != 0 {
		f, fErr := winio.MakeOpenFile(info.StdError)
		if fErr != nil {
			_ = p.Kill()
			_ = p.Close()
			closeRawHandles(0, 0, info.StdError)
			return nil, fmt.Errorf("wrap stderr handle: %w", fErr)
		}
		p.stderr = f
	}

	go p.waitLoop()
	return p, nil
}

func closeRawHandles(hs ...syscall.Handle) {
	for _, h := range hs {
		if h != 0 && h != syscall.InvalidHandle {
			_ = syscall.CloseHandle(h)
		}
	}
}

func (p *Process) waitLoop() {
	defer close(p.waitCh)
	exitCh := p.cbEntry.channels[notifProcessExited]
	discCh := p.cbEntry.channels[notifServiceDisconnect]

	select {
	case ev := <-exitCh:
		if ev.err != nil {
			p.waitErr = ev.err
		}
		if ev.data != "" {
			var status ProcessStatus
			if err := json.Unmarshal([]byte(ev.data), &status); err == nil {
				p.exitCode = int(status.ExitCode)
				return
			}
		}
		if propsJSON, _, err := hcsGetProcessProperties(p.handle); err == nil {
			var status ProcessStatus
			if json.Unmarshal([]byte(propsJSON), &status) == nil {
				p.exitCode = int(status.ExitCode)
			}
		}
	case ev := <-discCh:
		if ev.err != nil {
			p.waitErr = ev.err
		} else {
			p.waitErr = errors.New("HCS service disconnected during process wait")
		}
	}
}

// Pid returns the OS process ID inside the container.
func (p *Process) Pid() int {
	return int(p.pid)
}

// Stdio returns the stdin, stdout, and stderr streams.
func (p *Process) Stdio() (io.WriteCloser, io.ReadCloser, io.ReadCloser) {
	return p.stdin, p.stdout, p.stderr
}

// WriteStdin writes bytes to the process stdin pipe safely under mutex protection.
func (p *Process) WriteStdin(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	p.mu.Lock()
	if p.closed || p.stdin == nil {
		p.mu.Unlock()
		return 0, errors.New("process stdin is closed")
	}
	w := p.stdin
	p.mu.Unlock()
	return w.Write(data)
}

// CloseStdin closes the process stdin handle via HcsModifyProcess so readers see EOF cleanly.
func (p *Process) CloseStdin() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	stdin := p.stdin
	p.stdin = nil
	handle := p.handle
	p.mu.Unlock()

	if stdin != nil {
		_ = stdin.Close()
	}
	if handle == 0 {
		return nil
	}
	req := ProcessModifyRequest{
		Operation:   "CloseHandle",
		CloseHandle: &ProcessCloseHandle{Handle: "StdIn"},
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.handle == 0 {
		return nil
	}
	resultJSON, err := hcsModifyProcess(p.handle, string(raw))
	if err != nil && !IsAlreadyStopped(err) && !IsAlreadyClosed(err) {
		return formatHcsError("HcsModifyProcess(CloseHandle)", err, resultJSON)
	}
	return nil
}

// ResizeConsole updates the emulated console dimensions (columns x rows) of a running TTY process.
func (p *Process) ResizeConsole(cols, rows uint16) error {
	if cols == 0 || rows == 0 {
		return fmt.Errorf("invalid console size %dx%d: cols and rows must be > 0", cols, rows)
	}
	req := ProcessModifyRequest{
		Operation: "ConsoleSize",
		ConsoleSize: &ProcessConsoleSize{
			Height: rows,
			Width:  cols,
		},
	}
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.handle == 0 {
		return errors.New("process is already closed")
	}
	resultJSON, err := hcsModifyProcess(p.handle, string(raw))
	if err != nil && !IsAlreadyStopped(err) && !IsAlreadyClosed(err) {
		return formatHcsError("HcsModifyProcess(ConsoleSize)", err, resultJSON)
	}
	return nil
}

// Wait blocks until the process exits or ctx is canceled.
func (p *Process) Wait(ctx context.Context) error {
	select {
	case <-p.waitCh:
		return p.waitErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ExitCode returns the exit code after the process has exited.
func (p *Process) ExitCode() int {
	<-p.waitCh
	return p.exitCode
}

// Kill forcefully terminates the process if its HCS handle is still open.
func (p *Process) Kill() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.handle == 0 {
		return nil
	}
	resultJSON, err := hcsTerminateProcess(p.handle)
	if err != nil && !IsAlreadyStopped(err) && !IsAlreadyClosed(err) {
		return formatHcsError("HcsTerminateProcess", err, resultJSON)
	}
	return nil
}

// Close releases process callbacks, streams, and the native HCS process handle.
func (p *Process) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	cbHandle := p.cbHandle
	cbID := p.cbID
	handle := p.handle
	p.handle = 0
	stdin := p.stdin
	stdout := p.stdout
	stderr := p.stderr
	p.mu.Unlock()

	if stdin != nil {
		_ = stdin.Close()
	}
	if stdout != nil {
		_ = stdout.Close()
	}
	if stderr != nil {
		_ = stderr.Close()
	}
	if cbHandle != 0 {
		_ = hcsUnregisterProcessCallback(cbHandle)
	}
	unregisterCallbackEntry(cbID)
	if handle != 0 {
		if err := hcsCloseProcess(handle); err != nil && !IsAlreadyClosed(err) {
			return err
		}
	}
	return nil
}
