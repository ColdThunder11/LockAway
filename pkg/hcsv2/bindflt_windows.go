//go:build windows

package hcsv2

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modbindfltapi      = windows.NewLazySystemDLL("bindfltapi.dll")
	procBfSetupFilter  = modbindfltapi.NewProc("BfSetupFilter")
	procBfRemoveMap    = modbindfltapi.NewProc("BfRemoveMapping")
)

const (
	BindFltFlagReadOnlyMapping       uint32 = 0x00000001
	BindFltFlagMergedBindMapping     uint32 = 0x00000002
	BindFltFlagUseCurrentSiloMapping uint32 = 0x00000004
)

// BindFilterAvailable reports whether bindfltapi.dll exposes BfSetupFilter and BfRemoveMapping.
func BindFilterAvailable() bool {
	return procBfSetupFilter.Find() == nil && procBfRemoveMap.Find() == nil
}

// SetupBindFilter dynamically binds hostTargetPath into virtRootPath on a running
// Process-isolated container volume without restarting the container.
func SetupBindFilter(virtRootPath, hostTargetPath string, readOnly bool) error {
	if err := procBfSetupFilter.Find(); err != nil {
		return fmt.Errorf("bindfltapi.BfSetupFilter unavailable: %w", err)
	}
	rootPtr, err := windows.UTF16PtrFromString(virtRootPath)
	if err != nil {
		return err
	}
	targetPtr, err := windows.UTF16PtrFromString(hostTargetPath)
	if err != nil {
		return err
	}
	var flags uint32
	if readOnly {
		flags |= BindFltFlagReadOnlyMapping
	}
	r0, _, _ := procBfSetupFilter.Call(
		0, // JobHandle = NULL (applies to volume root path)
		uintptr(flags),
		uintptr(unsafe.Pointer(rootPtr)),
		uintptr(unsafe.Pointer(targetPtr)),
		0, // VirtualizationExceptionPaths
		0, // VirtualizationExceptionPathCount
	)
	if hrErr := win32FromHresult(r0); hrErr != nil {
		return fmt.Errorf("BfSetupFilter(%q -> %q, ro=%v): %w", virtRootPath, hostTargetPath, readOnly, hrErr)
	}
	return nil
}

// RemoveBindFilter dynamically removes a previously added Bind Filter directory mapping.
func RemoveBindFilter(virtRootPath string) error {
	if err := procBfRemoveMap.Find(); err != nil {
		return fmt.Errorf("bindfltapi.BfRemoveMapping unavailable: %w", err)
	}
	rootPtr, err := windows.UTF16PtrFromString(virtRootPath)
	if err != nil {
		return err
	}
	r0, _, _ := procBfRemoveMap.Call(
		0, // JobHandle = NULL
		uintptr(unsafe.Pointer(rootPtr)),
	)
	if hrErr := win32FromHresult(r0); hrErr != nil {
		return fmt.Errorf("BfRemoveMapping(%q): %w", virtRootPath, hrErr)
	}
	return nil
}
