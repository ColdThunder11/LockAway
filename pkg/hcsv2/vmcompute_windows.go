//go:build windows

package hcsv2

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modvmcompute = windows.NewLazySystemDLL("vmcompute.dll")
	modole32     = windows.NewLazySystemDLL("ole32.dll")

	procCoTaskMemFree = modole32.NewProc("CoTaskMemFree")

	procHcsEnumerateComputeSystems       = modvmcompute.NewProc("HcsEnumerateComputeSystems")
	procHcsCreateComputeSystem           = modvmcompute.NewProc("HcsCreateComputeSystem")
	procHcsOpenComputeSystem             = modvmcompute.NewProc("HcsOpenComputeSystem")
	procHcsCloseComputeSystem            = modvmcompute.NewProc("HcsCloseComputeSystem")
	procHcsStartComputeSystem            = modvmcompute.NewProc("HcsStartComputeSystem")
	procHcsShutdownComputeSystem         = modvmcompute.NewProc("HcsShutdownComputeSystem")
	procHcsTerminateComputeSystem        = modvmcompute.NewProc("HcsTerminateComputeSystem")
	procHcsPauseComputeSystem            = modvmcompute.NewProc("HcsPauseComputeSystem")
	procHcsResumeComputeSystem           = modvmcompute.NewProc("HcsResumeComputeSystem")
	procHcsGetComputeSystemProperties    = modvmcompute.NewProc("HcsGetComputeSystemProperties")
	procHcsModifyComputeSystem           = modvmcompute.NewProc("HcsModifyComputeSystem")
	procHcsRegisterComputeSystemCallback = modvmcompute.NewProc("HcsRegisterComputeSystemCallback")
	procHcsUnregisterComputeSystemCB     = modvmcompute.NewProc("HcsUnregisterComputeSystemCallback")

	procHcsCreateProcess             = modvmcompute.NewProc("HcsCreateProcess")
	procHcsCloseProcess              = modvmcompute.NewProc("HcsCloseProcess")
	procHcsTerminateProcess          = modvmcompute.NewProc("HcsTerminateProcess")
	procHcsGetProcessProperties      = modvmcompute.NewProc("HcsGetProcessProperties")
	procHcsModifyProcess             = modvmcompute.NewProc("HcsModifyProcess")
	procHcsRegisterProcessCallback   = modvmcompute.NewProc("HcsRegisterProcessCallback")
	procHcsUnregisterProcessCallback = modvmcompute.NewProc("HcsUnregisterProcessCallback")
	procGrantVmAccess                = modvmcompute.NewProc("GrantVmAccess")
)

// Well-known HCS HRESULT / NTSTATUS-derived error codes.
const (
	errOperationPending      = syscall.Errno(0xC0370103)
	errAlreadyStopped        = syscall.Errno(0x80070426) // ERROR_SERVICE_NOT_ACTIVE
	errVmcomputeAlreadyStop  = syscall.Errno(0xC0370110) // HCS_E_INVALID_STATE
	errVmcomputeSystemNotFnd = syscall.Errno(0x80370105) // HCS_E_SYSTEM_NOT_FOUND
	errVmcomputeTerminated   = syscall.Errno(0x80370111) // HCS_E_TERMINATED
	errHandleInvalid         = syscall.Errno(6)          // ERROR_INVALID_HANDLE
)

// HcsSystem is a native handle to an HCS compute system.
type HcsSystem syscall.Handle

// HcsProcess is a native handle to an HCS process.
type HcsProcess syscall.Handle

// HcsCallback is a native handle to a registered HCS notification callback.
type HcsCallback syscall.Handle

// HcsProcessInformation matches the Win32 HCS_PROCESS_INFORMATION struct layout.
type HcsProcessInformation struct {
	ProcessId uint32
	_         uint32 // padding on 64-bit Windows
	StdInput  syscall.Handle
	StdOutput syscall.Handle
	StdError  syscall.Handle
}

// IsPending reports whether err indicates an asynchronous HCS operation in progress.
func IsPending(err error) bool {
	return errors.Is(err, errOperationPending)
}

// IsAlreadyStopped reports whether err indicates the compute system is already stopped/terminated.
func IsAlreadyStopped(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errAlreadyStopped) || errors.Is(err, errVmcomputeAlreadyStop) ||
		errors.Is(err, errVmcomputeSystemNotFnd) || errors.Is(err, errVmcomputeTerminated) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "already stopped") || strings.Contains(lower, "terminated") || strings.Contains(lower, "not found")
}

// IsAlreadyClosed reports whether err indicates the handle was already closed.
func IsAlreadyClosed(err error) bool {
	return errors.Is(err, errHandleInvalid)
}

func win32FromHresult(hr uintptr) error {
	if int32(hr) >= 0 {
		return nil
	}
	// If facility is FACILITY_WIN32 (7), strip the 0x80070000 prefix to recover standard Win32 errno.
	if hr&0x1fff0000 == 0x00070000 {
		return syscall.Errno(hr & 0xffff)
	}
	return syscall.Errno(hr)
}

func convertAndFreeCoTaskMemString(p *uint16) string {
	if p == nil {
		return ""
	}
	s := windows.UTF16PtrToString(p)
	_, _, _ = procCoTaskMemFree.Call(uintptr(unsafe.Pointer(p)))
	return s
}

func formatHcsError(op string, err error, resultJSON string) error {
	if err == nil {
		return nil
	}
	resultJSON = strings.TrimSpace(resultJSON)
	if resultJSON != "" {
		return fmt.Errorf("%s: %w (hcs result: %s)", op, err, resultJSON)
	}
	return fmt.Errorf("%s: %w", op, err)
}

func hcsEnumerateComputeSystems(query string) (string, string, error) {
	qPtr, err := windows.UTF16PtrFromString(query)
	if err != nil {
		return "", "", err
	}
	var systemsPtr, resultPtr *uint16
	r0, _, _ := procHcsEnumerateComputeSystems.Call(
		uintptr(unsafe.Pointer(qPtr)),
		uintptr(unsafe.Pointer(&systemsPtr)),
		uintptr(unsafe.Pointer(&resultPtr)),
	)
	systems := convertAndFreeCoTaskMemString(systemsPtr)
	result := convertAndFreeCoTaskMemString(resultPtr)
	return systems, result, win32FromHresult(r0)
}

func hcsCreateComputeSystem(id, config string, identity syscall.Handle) (HcsSystem, string, error) {
	idPtr, err := windows.UTF16PtrFromString(id)
	if err != nil {
		return 0, "", err
	}
	cfgPtr, err := windows.UTF16PtrFromString(config)
	if err != nil {
		return 0, "", err
	}
	var sys HcsSystem
	var resultPtr *uint16
	r0, _, _ := procHcsCreateComputeSystem.Call(
		uintptr(unsafe.Pointer(idPtr)),
		uintptr(unsafe.Pointer(cfgPtr)),
		uintptr(identity),
		uintptr(unsafe.Pointer(&sys)),
		uintptr(unsafe.Pointer(&resultPtr)),
	)
	result := convertAndFreeCoTaskMemString(resultPtr)
	return sys, result, win32FromHresult(r0)
}

func hcsOpenComputeSystem(id string) (HcsSystem, string, error) {
	idPtr, err := windows.UTF16PtrFromString(id)
	if err != nil {
		return 0, "", err
	}
	var sys HcsSystem
	var resultPtr *uint16
	r0, _, _ := procHcsOpenComputeSystem.Call(
		uintptr(unsafe.Pointer(idPtr)),
		uintptr(unsafe.Pointer(&sys)),
		uintptr(unsafe.Pointer(&resultPtr)),
	)
	result := convertAndFreeCoTaskMemString(resultPtr)
	return sys, result, win32FromHresult(r0)
}

func hcsCloseComputeSystem(sys HcsSystem) error {
	r0, _, _ := procHcsCloseComputeSystem.Call(uintptr(sys))
	return win32FromHresult(r0)
}

func hcsCallSystem(proc *windows.LazyProc, sys HcsSystem, options string) (string, error) {
	var optPtr *uint16
	if options != "" {
		var err error
		optPtr, err = windows.UTF16PtrFromString(options)
		if err != nil {
			return "", err
		}
	}
	var resultPtr *uint16
	r0, _, _ := proc.Call(
		uintptr(sys),
		uintptr(unsafe.Pointer(optPtr)),
		uintptr(unsafe.Pointer(&resultPtr)),
	)
	result := convertAndFreeCoTaskMemString(resultPtr)
	return result, win32FromHresult(r0)
}

func hcsStartComputeSystem(sys HcsSystem, options string) (string, error) {
	return hcsCallSystem(procHcsStartComputeSystem, sys, options)
}

func hcsShutdownComputeSystem(sys HcsSystem, options string) (string, error) {
	return hcsCallSystem(procHcsShutdownComputeSystem, sys, options)
}

func hcsTerminateComputeSystem(sys HcsSystem, options string) (string, error) {
	return hcsCallSystem(procHcsTerminateComputeSystem, sys, options)
}

func hcsPauseComputeSystem(sys HcsSystem, options string) (string, error) {
	return hcsCallSystem(procHcsPauseComputeSystem, sys, options)
}

func hcsResumeComputeSystem(sys HcsSystem, options string) (string, error) {
	return hcsCallSystem(procHcsResumeComputeSystem, sys, options)
}

func hcsGetComputeSystemProperties(sys HcsSystem, query string) (string, string, error) {
	var qPtr *uint16
	if query != "" {
		var err error
		qPtr, err = windows.UTF16PtrFromString(query)
		if err != nil {
			return "", "", err
		}
	}
	var propsPtr, resultPtr *uint16
	r0, _, _ := procHcsGetComputeSystemProperties.Call(
		uintptr(sys),
		uintptr(unsafe.Pointer(qPtr)),
		uintptr(unsafe.Pointer(&propsPtr)),
		uintptr(unsafe.Pointer(&resultPtr)),
	)
	props := convertAndFreeCoTaskMemString(propsPtr)
	result := convertAndFreeCoTaskMemString(resultPtr)
	return props, result, win32FromHresult(r0)
}

func hcsModifyComputeSystem(sys HcsSystem, config string) (string, error) {
	cfgPtr, err := windows.UTF16PtrFromString(config)
	if err != nil {
		return "", err
	}
	var resultPtr *uint16
	r0, _, _ := procHcsModifyComputeSystem.Call(
		uintptr(sys),
		uintptr(unsafe.Pointer(cfgPtr)),
		uintptr(unsafe.Pointer(&resultPtr)),
	)
	result := convertAndFreeCoTaskMemString(resultPtr)
	return result, win32FromHresult(r0)
}

// GrantVmAccess grants the Hyper-V virtual machine account (NT VIRTUAL MACHINE\<vmID>)
// access to the specified host file or VHDX path.
func GrantVmAccess(vmID, filePath string) error {
	if err := procGrantVmAccess.Find(); err != nil {
		return fmt.Errorf("vmcompute.GrantVmAccess unavailable: %w", err)
	}
	idPtr, err := windows.UTF16PtrFromString(vmID)
	if err != nil {
		return err
	}
	pathPtr, err := windows.UTF16PtrFromString(filePath)
	if err != nil {
		return err
	}
	r0, _, _ := procGrantVmAccess.Call(
		uintptr(unsafe.Pointer(idPtr)),
		uintptr(unsafe.Pointer(pathPtr)),
	)
	if err := win32FromHresult(r0); err != nil {
		return fmt.Errorf("GrantVmAccess(%s, %s): %w", vmID, filePath, err)
	}
	return nil
}

func hcsRegisterComputeSystemCallback(sys HcsSystem, callback, ctx uintptr) (HcsCallback, error) {
	var handle HcsCallback
	r0, _, _ := procHcsRegisterComputeSystemCallback.Call(
		uintptr(sys),
		callback,
		ctx,
		uintptr(unsafe.Pointer(&handle)),
	)
	return handle, win32FromHresult(r0)
}

func hcsUnregisterComputeSystemCallback(cb HcsCallback) error {
	r0, _, _ := procHcsUnregisterComputeSystemCB.Call(uintptr(cb))
	return win32FromHresult(r0)
}

func hcsCreateProcess(sys HcsSystem, params string) (HcsProcessInformation, HcsProcess, string, error) {
	pPtr, err := windows.UTF16PtrFromString(params)
	if err != nil {
		return HcsProcessInformation{}, 0, "", err
	}
	var info HcsProcessInformation
	var proc HcsProcess
	var resultPtr *uint16
	r0, _, _ := procHcsCreateProcess.Call(
		uintptr(sys),
		uintptr(unsafe.Pointer(pPtr)),
		uintptr(unsafe.Pointer(&info)),
		uintptr(unsafe.Pointer(&proc)),
		uintptr(unsafe.Pointer(&resultPtr)),
	)
	result := convertAndFreeCoTaskMemString(resultPtr)
	return info, proc, result, win32FromHresult(r0)
}

func hcsCloseProcess(proc HcsProcess) error {
	r0, _, _ := procHcsCloseProcess.Call(uintptr(proc))
	return win32FromHresult(r0)
}

func hcsTerminateProcess(proc HcsProcess) (string, error) {
	var resultPtr *uint16
	r0, _, _ := procHcsTerminateProcess.Call(
		uintptr(proc),
		uintptr(unsafe.Pointer(&resultPtr)),
	)
	result := convertAndFreeCoTaskMemString(resultPtr)
	return result, win32FromHresult(r0)
}

func hcsGetProcessProperties(proc HcsProcess) (string, string, error) {
	var propsPtr, resultPtr *uint16
	r0, _, _ := procHcsGetProcessProperties.Call(
		uintptr(proc),
		uintptr(unsafe.Pointer(&propsPtr)),
		uintptr(unsafe.Pointer(&resultPtr)),
	)
	props := convertAndFreeCoTaskMemString(propsPtr)
	result := convertAndFreeCoTaskMemString(resultPtr)
	return props, result, win32FromHresult(r0)
}

func hcsModifyProcess(proc HcsProcess, settings string) (string, error) {
	sPtr, err := windows.UTF16PtrFromString(settings)
	if err != nil {
		return "", err
	}
	var resultPtr *uint16
	r0, _, _ := procHcsModifyProcess.Call(
		uintptr(proc),
		uintptr(unsafe.Pointer(sPtr)),
		uintptr(unsafe.Pointer(&resultPtr)),
	)
	result := convertAndFreeCoTaskMemString(resultPtr)
	return result, win32FromHresult(r0)
}

func hcsRegisterProcessCallback(proc HcsProcess, callback, ctx uintptr) (HcsCallback, error) {
	var handle HcsCallback
	r0, _, _ := procHcsRegisterProcessCallback.Call(
		uintptr(proc),
		callback,
		ctx,
		uintptr(unsafe.Pointer(&handle)),
	)
	return handle, win32FromHresult(r0)
}

func hcsUnregisterProcessCallback(cb HcsCallback) error {
	r0, _, _ := procHcsUnregisterProcessCallback.Call(uintptr(cb))
	return win32FromHresult(r0)
}
