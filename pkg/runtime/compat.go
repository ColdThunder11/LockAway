package runtime

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/coldthunder11/lockaway/pkg/types"
)

const (
	// Official Microsoft Container Registry Windows Server Core LTSC base images.
	ServerCoreLTSC2025 = "mcr.microsoft.com/windows/servercore:ltsc2025"
	ServerCoreLTSC2022 = "mcr.microsoft.com/windows/servercore:ltsc2022"
	ServerCoreLTSC2019 = "mcr.microsoft.com/windows/servercore:ltsc2019"
	ServerCoreLTSC2016 = "mcr.microsoft.com/windows/servercore:ltsc2016"

	// Key Windows OS build numbers from the Microsoft Windows container compatibility matrix.
	BuildWin10_1607 = 14393 // Windows 10 1607 / Windows Server 2016
	BuildWin10_1809 = 17763 // Windows 10 1809 / Windows Server 2019
	BuildServer2022 = 20348 // Windows Server 2022
	BuildWin11_21H2 = 22000 // Windows 11 initial release (21H2)
	BuildWin11_24H2 = 26100 // Windows 11 24H2 / Windows Server 2025
)

// HostOSInfo identifies the host Windows edition and build number used to resolve
// container base image and isolation compatibility.
type HostOSInfo struct {
	Build            uint16 `json:"build"`
	IsClient         bool   `json:"is_client"`
	ProductName      string `json:"product_name,omitempty"`
	DisplayVersion   string `json:"display_version,omitempty"`
	InstallationType string `json:"installation_type,omitempty"`
}

// IsWindows11 reports whether the host is a Windows 11 client OS (build >= 22000).
func (h HostOSInfo) IsWindows11() bool {
	return h.IsClient && h.Build >= BuildWin11_21H2
}

// IsWindows11_24H2OrNewer reports whether the host is Windows 11 24H2 or newer (build >= 26100).
func (h HostOSInfo) IsWindows11_24H2OrNewer() bool {
	return h.IsClient && h.Build >= BuildWin11_24H2
}

// IsWindows10 reports whether the host is a Windows 10 client OS (build < 22000).
func (h HostOSInfo) IsWindows10() bool {
	return h.IsClient && h.Build > 0 && h.Build < BuildWin11_21H2
}

// Family returns the canonical Windows OS family name.
func (h HostOSInfo) Family() string {
	if h.IsClient {
		if h.Build >= BuildWin11_21H2 {
			return "Windows 11"
		}
		return "Windows 10"
	}
	switch {
	case h.Build >= BuildWin11_24H2:
		return "Windows Server 2025"
	case h.Build >= BuildServer2022:
		return "Windows Server 2022"
	case h.Build >= BuildWin10_1809:
		return "Windows Server 2019"
	case h.Build >= BuildWin10_1607:
		return "Windows Server 2016"
	default:
		return "Windows Server"
	}
}

// Summary formats a concise human-readable host OS description.
func (h HostOSInfo) Summary() string {
	family := h.Family()
	if h.DisplayVersion != "" {
		return fmt.Sprintf("%s %s (build %d)", family, h.DisplayVersion, h.Build)
	}
	return fmt.Sprintf("%s (build %d)", family, h.Build)
}

// IsolationImagePlan describes the auto-selected and supported Server Core base images
// for a given isolation mode on the detected host OS.
type IsolationImagePlan struct {
	Supported        bool     `json:"supported"`
	RecommendedImage string   `json:"recommended_image,omitempty"`
	SupportedImages  []string `json:"supported_images,omitempty"`
	Note             string   `json:"note,omitempty"`
}

// DefaultIsolationForHost returns the best default isolation mode for the host OS.
// Windows 10 client does not support process isolation for Windows Server Core LTSC
// base images, so it automatically defaults to Hyper-V isolation.
func DefaultIsolationForHost(host HostOSInfo) types.IsolationMode {
	if host.IsWindows10() {
		return types.IsolationHyperV
	}
	return types.IsolationProcess
}

// SupportedBaseImages returns the officially compatible Windows Server Core LTSC base images
// for the given host OS and isolation mode, ordered from newest (preferred) to oldest.
//
// Compatibility follows Microsoft's official Windows container version compatibility matrix:
//   - Windows 11 24H2+ (build >= 26100):
//       Hyper-V: ltsc2025, ltsc2022, ltsc2019, ltsc2016
//       Process: ltsc2025, ltsc2022
//   - Windows 11 21H2–23H2 (22000 <= build < 26100):
//       Hyper-V: ltsc2022, ltsc2019, ltsc2016
//       Process: ltsc2022
//   - Windows 10 (build < 22000):
//       Hyper-V: ltsc2019 (build >= 17763), ltsc2016 (build >= 14393); ltsc2022 is NOT supported
//       Process: none (Server Core LTSC images are NOT supported in process isolation on Windows 10)
//   - Windows Server:
//       Hyper-V: host LTSC generation and older
//       Process: matching host LTSC generation
func SupportedBaseImages(host HostOSInfo, isolation types.IsolationMode) ([]string, error) {
	if err := isolation.Validate(); err != nil {
		return nil, err
	}

	if host.IsClient {
		if host.Build >= BuildWin11_21H2 {
			// Windows 11
			switch isolation {
			case types.IsolationHyperV:
				if host.Build >= BuildWin11_24H2 {
					return []string{ServerCoreLTSC2025, ServerCoreLTSC2022, ServerCoreLTSC2019, ServerCoreLTSC2016}, nil
				}
				return []string{ServerCoreLTSC2022, ServerCoreLTSC2019, ServerCoreLTSC2016}, nil
			case types.IsolationProcess:
				if host.Build >= BuildWin11_24H2 {
					return []string{ServerCoreLTSC2025, ServerCoreLTSC2022}, nil
				}
				return []string{ServerCoreLTSC2022}, nil
			}
		}

		// Windows 10 (build < 22000)
		switch isolation {
		case types.IsolationHyperV:
			if host.Build >= BuildWin10_1809 {
				return []string{ServerCoreLTSC2019, ServerCoreLTSC2016}, nil
			}
			if host.Build >= BuildWin10_1607 {
				return []string{ServerCoreLTSC2016}, nil
			}
			return nil, nil
		case types.IsolationProcess:
			// Per Microsoft compatibility matrix, Windows 10 does not support process isolation
			// for Windows Server 2016/2019/2022/2025 container base images.
			return nil, nil
		}
	}

	// Windows Server
	switch isolation {
	case types.IsolationHyperV:
		switch {
		case host.Build >= BuildWin11_24H2:
			return []string{ServerCoreLTSC2025, ServerCoreLTSC2022, ServerCoreLTSC2019, ServerCoreLTSC2016}, nil
		case host.Build >= BuildServer2022:
			return []string{ServerCoreLTSC2022, ServerCoreLTSC2019, ServerCoreLTSC2016}, nil
		case host.Build >= BuildWin10_1809:
			return []string{ServerCoreLTSC2019, ServerCoreLTSC2016}, nil
		case host.Build >= BuildWin10_1607:
			return []string{ServerCoreLTSC2016}, nil
		default:
			return nil, nil
		}
	case types.IsolationProcess:
		switch {
		case host.Build >= BuildWin11_24H2:
			return []string{ServerCoreLTSC2025}, nil
		case host.Build >= BuildServer2022:
			return []string{ServerCoreLTSC2022}, nil
		case host.Build >= BuildWin10_1809:
			return []string{ServerCoreLTSC2019}, nil
		case host.Build >= BuildWin10_1607:
			return []string{ServerCoreLTSC2016}, nil
		default:
			return nil, nil
		}
	}

	return nil, nil
}

// SelectBaseImage picks the newest officially compatible Windows Server Core LTSC base image
// for host and isolation. If the host OS does not support the requested isolation mode
// (e.g. process isolation on Windows 10), an actionable error is returned.
func SelectBaseImage(host HostOSInfo, isolation types.IsolationMode) (string, error) {
	supported, err := SupportedBaseImages(host, isolation)
	if err != nil {
		return "", err
	}
	if len(supported) > 0 {
		return supported[0], nil
	}

	if host.IsWindows10() && isolation == types.IsolationProcess {
		hvSupported, _ := SupportedBaseImages(host, types.IsolationHyperV)
		if len(hvSupported) > 0 {
			return "", fmt.Errorf("process isolation is not supported for Windows Server Core base images on %s; use Hyper-V isolation (--isolation hyperv) with %s", host.Summary(), hvSupported[0])
		}
	}
	return "", fmt.Errorf("no compatible Windows Server Core base image is supported on %s with isolation=%s", host.Summary(), isolation)
}

// PlanIsolationImage builds a structured compatibility summary for host + isolation.
func PlanIsolationImage(host HostOSInfo, isolation types.IsolationMode) IsolationImagePlan {
	supported, err := SupportedBaseImages(host, isolation)
	if err != nil {
		return IsolationImagePlan{Supported: false, Note: err.Error()}
	}
	if len(supported) == 0 {
		_, selErr := SelectBaseImage(host, isolation)
		note := ""
		if selErr != nil {
			note = selErr.Error()
		}
		return IsolationImagePlan{
			Supported: false,
			Note:      note,
		}
	}
	return IsolationImagePlan{
		Supported:        true,
		RecommendedImage: supported[0],
		SupportedImages:  supported,
	}
}

// CheckImageCompatibility verifies whether a container image with the given Windows OSVersion
// (e.g. "10.0.20348.6019") is officially supported on host under the requested isolation mode.
// Images without a parseable OSVersion are allowed through without error.
func CheckImageCompatibility(host HostOSInfo, isolation types.IsolationMode, imageOSVersion string) error {
	if host.Build == 0 {
		return nil
	}
	if err := isolation.Validate(); err != nil {
		return err
	}

	supported, err := SupportedBaseImages(host, isolation)
	if err != nil {
		return err
	}
	if len(supported) == 0 {
		_, selErr := SelectBaseImage(host, isolation)
		return selErr
	}

	imgBuild, ok := parseOSBuildNumber(imageOSVersion)
	if !ok {
		return nil
	}
	imgGen := serverCoreImageForBuild(imgBuild)
	if imgGen == "" {
		return nil
	}
	for _, allowed := range supported {
		if allowed == imgGen {
			return nil
		}
	}

	return fmt.Errorf("container image OS %s (%s) is not compatible with %s in %s isolation (supported: %s; recommended: %s)",
		imageOSVersion, imgGen, host.Summary(), isolation, strings.Join(supported, ", "), supported[0])
}

func serverCoreImageForBuild(build uint16) string {
	switch {
	case build >= BuildWin11_24H2:
		return ServerCoreLTSC2025
	case build >= BuildServer2022:
		return ServerCoreLTSC2022
	case build >= BuildWin10_1809:
		return ServerCoreLTSC2019
	case build >= BuildWin10_1607:
		return ServerCoreLTSC2016
	default:
		return ""
	}
}

func parseOSBuildNumber(osVersion string) (uint16, bool) {
	parts := strings.Split(strings.TrimSpace(osVersion), ".")
	if len(parts) < 3 {
		return 0, false
	}
	v, err := strconv.ParseUint(parts[2], 10, 16)
	if err != nil {
		return 0, false
	}
	return uint16(v), true
}
