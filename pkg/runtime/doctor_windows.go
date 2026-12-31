//go:build windows

package runtime

import (
	"fmt"
	"os/exec"
	"strings"

	"github.com/Microsoft/hcsshim/pkg/cimfs"
	"golang.org/x/sys/windows"

	"github.com/coldthunder11/lockaway/pkg/hcsv2"
	"github.com/coldthunder11/lockaway/pkg/types"
)

// DoctorReport summarizes host readiness for native Windows HCS containers.
type DoctorReport struct {
	HostOS             HostOSInfo         `json:"host_os"`
	OSBuild            uint16             `json:"os_build"`
	HCSEngine          string             `json:"hcs_engine"`
	CimFSSupported     bool               `json:"cimfs_supported"`
	BindFilterReady    bool               `json:"bind_filter_ready"`
	DefaultIsolation   string             `json:"default_isolation"`
	RecommendedImage   string             `json:"recommended_image"`
	ProcessImage       IsolationImagePlan `json:"process_image"`
	HyperVImage        IsolationImagePlan `json:"hyperv_image"`
	IsAdmin            bool               `json:"is_admin"`
	Services           map[string]string  `json:"services"`
	Features           map[string]string  `json:"features"`
	ActiveLockAwayEnvs int                `json:"active_lockaway_envs"`
	HCSQueryError      string             `json:"hcs_query_error,omitempty"`
	ProcessReady       bool               `json:"process_ready"`
	HyperVReady        bool               `json:"hyperv_ready"`
	Recommendations    []string           `json:"recommendations,omitempty"`
}

// DiagnoseHost inspects Windows privileges, HCS/wcifs services, optional features,
// OS compatibility matrix, CimFS/BindFilter capabilities, and HCS API accessibility.
func DiagnoseHost() *DoctorReport {
	host := DetectHostOS()
	defaultIso := DefaultIsolationForHost(host)
	processPlan := PlanIsolationImage(host, types.IsolationProcess)
	hypervPlan := PlanIsolationImage(host, types.IsolationHyperV)

	recommendedImg, err := SelectBaseImage(host, defaultIso)
	if err != nil {
		recommendedImg = RecommendServerCoreImage(host.Build)
	}

	report := &DoctorReport{
		HostOS:           host,
		OSBuild:          host.Build,
		HCSEngine:        "hcs-v2 (process & hyperv)",
		CimFSSupported:   cimfs.IsCimFSSupported(),
		BindFilterReady:  hcsv2.BindFilterAvailable(),
		DefaultIsolation: string(defaultIso),
		RecommendedImage: recommendedImg,
		ProcessImage:     processPlan,
		HyperVImage:      hypervPlan,
		IsAdmin:          IsCurrentProcessAdmin(),
		Services:         make(map[string]string),
		Features:         make(map[string]string),
	}

	for _, name := range []string{"vmcompute", "wcifs", "hns", "vmms", "LockAway"} {
		report.Services[name] = QueryWindowsServiceState(name)
	}

	if props, err := hcsv2.EnumerateComputeSystems(hcsv2.ComputeSystemQuery{Owners: []string{OwnerName}}); err != nil {
		report.HCSQueryError = err.Error()
	} else {
		for _, p := range props {
			if !strings.EqualFold(p.SystemType, "VirtualMachine") {
				report.ActiveLockAwayEnvs++
			}
		}
	}

	// Query Windows optional features best-effort via PowerShell.
	for _, feat := range []string{"Containers", "Microsoft-Hyper-V", "VirtualMachinePlatform"} {
		report.Features[feat] = queryOptionalFeature(feat)
	}

	vmcomputeRunning := report.Services["vmcompute"] == "running"
	wcifsRunning := report.Services["wcifs"] == "running"
	containersEnabled := strings.EqualFold(report.Features["Containers"], "Enabled")
	hypervEnabled := strings.EqualFold(report.Features["Microsoft-Hyper-V"], "Enabled")

	baseReady := report.IsAdmin && vmcomputeRunning && wcifsRunning && containersEnabled
	report.ProcessReady = baseReady && processPlan.Supported
	report.HyperVReady = baseReady && hypervEnabled && hypervPlan.Supported

	if !report.IsAdmin {
		if report.Services["LockAway"] == "running" {
			report.Recommendations = append(report.Recommendations, "LockAway Windows Service is running; non-admin CLI (mcp, run, pull, bake) and HTTP/SDK calls will route through the service automatically.")
		} else {
			report.Recommendations = append(report.Recommendations, "Install and start the background Windows Service once from an elevated Administrator shell (`lockaway service install`), or run LockAway as Administrator.")
		}
	}
	if !containersEnabled {
		report.Recommendations = append(report.Recommendations, "Enable Windows Containers feature and reboot: Enable-WindowsOptionalFeature -Online -FeatureName Containers -All")
	}
	if !hypervEnabled {
		report.Recommendations = append(report.Recommendations, "For Hyper-V isolation, enable Hyper-V feature and reboot: Enable-WindowsOptionalFeature -Online -FeatureName Microsoft-Hyper-V -All")
	}
	if !vmcomputeRunning {
		report.Recommendations = append(report.Recommendations, "Start the Host Compute Service: Start-Service vmcompute")
	}
	if !processPlan.Supported && processPlan.Note != "" {
		report.Recommendations = append(report.Recommendations, processPlan.Note)
	}
	return report
}

// RecommendServerCoreImage maps a Windows host build number to the matching MCR servercore tag.
func RecommendServerCoreImage(build uint16) string {
	if img := serverCoreImageForBuild(build); img != "" {
		return img
	}
	return ServerCoreLTSC2022
}

// IsCurrentProcessAdmin reports whether the current process holds active Windows Administrator privileges
// (true for elevated Administrator shells and LocalSystem Windows Services; false for non-elevated UAC tokens).
func IsCurrentProcessAdmin() bool {
	var sid *windows.SID
	err := windows.AllocateAndInitializeSid(
		&windows.SECURITY_NT_AUTHORITY,
		2,
		windows.SECURITY_BUILTIN_DOMAIN_RID,
		windows.DOMAIN_ALIAS_RID_ADMINS,
		0, 0, 0, 0, 0, 0,
		&sid,
	)
	if err != nil {
		return false
	}
	defer windows.FreeSid(sid)

	token := windows.Token(0)
	member, err := token.IsMember(sid)
	return err == nil && member
}

// QueryWindowsServiceState queries a Windows service state using read-only SCM permissions
// so it succeeds even when called by a non-elevated standard user.
func QueryWindowsServiceState(name string) string {
	scm, err := windows.OpenSCManager(nil, nil, windows.SC_MANAGER_CONNECT)
	if err != nil {
		return "unknown"
	}
	defer windows.CloseServiceHandle(scm)

	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return "unknown"
	}
	svcHandle, err := windows.OpenService(scm, namePtr, windows.SERVICE_QUERY_STATUS)
	if err != nil {
		return "not_installed"
	}
	defer windows.CloseServiceHandle(svcHandle)

	var st windows.SERVICE_STATUS
	if err := windows.QueryServiceStatus(svcHandle, &st); err != nil {
		return "unknown"
	}
	switch st.CurrentState {
	case windows.SERVICE_RUNNING:
		return "running"
	case windows.SERVICE_STOPPED:
		return "stopped"
	case windows.SERVICE_START_PENDING:
		return "start_pending"
	case windows.SERVICE_STOP_PENDING:
		return "stop_pending"
	case windows.SERVICE_PAUSED:
		return "paused"
	default:
		return fmt.Sprintf("state_%d", st.CurrentState)
	}
}

func queryOptionalFeature(featureName string) string {
	cmd := exec.Command("powershell.exe", "-NoLogo", "-NoProfile", "-Command",
		fmt.Sprintf("(Get-WindowsOptionalFeature -Online -FeatureName '%s' -ErrorAction SilentlyContinue).State", featureName))
	out, err := cmd.Output()
	if err != nil {
		return "unknown"
	}
	state := strings.TrimSpace(string(out))
	if state == "" {
		return "unavailable"
	}
	return state
}
