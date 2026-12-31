//go:build windows

package runtime

import (
	"strings"

	"github.com/Microsoft/hcsshim/osversion"
	"golang.org/x/sys/windows/registry"
)

// DetectHostOS inspects the local Windows build number and edition metadata from
// the registry (HKLM\SOFTWARE\Microsoft\Windows NT\CurrentVersion) to accurately
// distinguish Windows 10, Windows 11 (including 24H2+), and Windows Server hosts.
func DetectHostOS() HostOSInfo {
	info := HostOSInfo{
		Build: osversion.Build(),
	}

	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE)
	if err == nil {
		defer k.Close()
		if v, _, err := k.GetStringValue("InstallationType"); err == nil {
			info.InstallationType = strings.TrimSpace(v)
		}
		if v, _, err := k.GetStringValue("ProductName"); err == nil {
			info.ProductName = strings.TrimSpace(v)
		}
		if v, _, err := k.GetStringValue("DisplayVersion"); err == nil {
			info.DisplayVersion = strings.TrimSpace(v)
		} else if v, _, err := k.GetStringValue("ReleaseId"); err == nil {
			info.DisplayVersion = strings.TrimSpace(v)
		}
	}

	switch {
	case strings.EqualFold(info.InstallationType, "Client"):
		info.IsClient = true
	case strings.Contains(strings.ToLower(info.InstallationType), "server"):
		info.IsClient = false
	case info.ProductName != "":
		info.IsClient = !strings.Contains(strings.ToLower(info.ProductName), "server")
	default:
		// Build 22000+ is Windows 11 client unless Server 2025 (26100); fall back conservatively.
		info.IsClient = info.Build != BuildServer2022 && info.Build != BuildWin10_1809 && info.Build != BuildWin10_1607
	}

	return info
}
