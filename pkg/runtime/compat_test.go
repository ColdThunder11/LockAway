package runtime

import (
	"strings"
	"testing"

	"github.com/coldthunder11/lockaway/pkg/types"
)

func TestSelectBaseImage_Windows11AndWindows10Matrix(t *testing.T) {
	tests := []struct {
		name           string
		host           HostOSInfo
		isolation      types.IsolationMode
		wantImage      string
		wantSupported  []string
		wantErrContain string
	}{
		// Windows 11 24H2+ (build >= 26100)
		{
			name:          "Win11 24H2 Hyper-V selects ltsc2025",
			host:          HostOSInfo{Build: 26100, IsClient: true, DisplayVersion: "24H2"},
			isolation:     types.IsolationHyperV,
			wantImage:     ServerCoreLTSC2025,
			wantSupported: []string{ServerCoreLTSC2025, ServerCoreLTSC2022, ServerCoreLTSC2019, ServerCoreLTSC2016},
		},
		{
			name:          "Win11 24H2 Process selects ltsc2025",
			host:          HostOSInfo{Build: 26100, IsClient: true, DisplayVersion: "24H2"},
			isolation:     types.IsolationProcess,
			wantImage:     ServerCoreLTSC2025,
			wantSupported: []string{ServerCoreLTSC2025, ServerCoreLTSC2022},
		},
		{
			name:          "Win11 25H2 Process selects ltsc2025",
			host:          HostOSInfo{Build: 26200, IsClient: true, DisplayVersion: "25H2"},
			isolation:     types.IsolationProcess,
			wantImage:     ServerCoreLTSC2025,
			wantSupported: []string{ServerCoreLTSC2025, ServerCoreLTSC2022},
		},

		// Windows 11 21H2 / 22H2 / 23H2 (22000 <= build < 26100)
		{
			name:          "Win11 23H2 Hyper-V selects ltsc2022",
			host:          HostOSInfo{Build: 22631, IsClient: true, DisplayVersion: "23H2"},
			isolation:     types.IsolationHyperV,
			wantImage:     ServerCoreLTSC2022,
			wantSupported: []string{ServerCoreLTSC2022, ServerCoreLTSC2019, ServerCoreLTSC2016},
		},
		{
			name:          "Win11 23H2 Process selects ltsc2022",
			host:          HostOSInfo{Build: 22631, IsClient: true, DisplayVersion: "23H2"},
			isolation:     types.IsolationProcess,
			wantImage:     ServerCoreLTSC2022,
			wantSupported: []string{ServerCoreLTSC2022},
		},
		{
			name:          "Win11 21H2 Process selects ltsc2022",
			host:          HostOSInfo{Build: 22000, IsClient: true, DisplayVersion: "21H2"},
			isolation:     types.IsolationProcess,
			wantImage:     ServerCoreLTSC2022,
			wantSupported: []string{ServerCoreLTSC2022},
		},

		// Windows 10 (build < 22000)
		{
			name:          "Win10 22H2 Hyper-V selects ltsc2019",
			host:          HostOSInfo{Build: 19045, IsClient: true, DisplayVersion: "22H2"},
			isolation:     types.IsolationHyperV,
			wantImage:     ServerCoreLTSC2019,
			wantSupported: []string{ServerCoreLTSC2019, ServerCoreLTSC2016},
		},
		{
			name:           "Win10 22H2 Process is unsupported",
			host:           HostOSInfo{Build: 19045, IsClient: true, DisplayVersion: "22H2"},
			isolation:      types.IsolationProcess,
			wantErrContain: "--isolation hyperv",
		},
		{
			name:          "Win10 1809 Hyper-V selects ltsc2019",
			host:          HostOSInfo{Build: 17763, IsClient: true, DisplayVersion: "1809"},
			isolation:     types.IsolationHyperV,
			wantImage:     ServerCoreLTSC2019,
			wantSupported: []string{ServerCoreLTSC2019, ServerCoreLTSC2016},
		},
		{
			name:          "Win10 1607 Hyper-V selects ltsc2016",
			host:          HostOSInfo{Build: 14393, IsClient: true, DisplayVersion: "1607"},
			isolation:     types.IsolationHyperV,
			wantImage:     ServerCoreLTSC2016,
			wantSupported: []string{ServerCoreLTSC2016},
		},

		// Windows Server
		{
			name:          "Server 2025 Process selects ltsc2025",
			host:          HostOSInfo{Build: 26100, IsClient: false},
			isolation:     types.IsolationProcess,
			wantImage:     ServerCoreLTSC2025,
			wantSupported: []string{ServerCoreLTSC2025},
		},
		{
			name:          "Server 2022 Process selects ltsc2022",
			host:          HostOSInfo{Build: 20348, IsClient: false},
			isolation:     types.IsolationProcess,
			wantImage:     ServerCoreLTSC2022,
			wantSupported: []string{ServerCoreLTSC2022},
		},
		{
			name:          "Server 2022 Hyper-V selects ltsc2022",
			host:          HostOSInfo{Build: 20348, IsClient: false},
			isolation:     types.IsolationHyperV,
			wantImage:     ServerCoreLTSC2022,
			wantSupported: []string{ServerCoreLTSC2022, ServerCoreLTSC2019, ServerCoreLTSC2016},
		},
		{
			name:          "Server 2019 Process selects ltsc2019",
			host:          HostOSInfo{Build: 17763, IsClient: false},
			isolation:     types.IsolationProcess,
			wantImage:     ServerCoreLTSC2019,
			wantSupported: []string{ServerCoreLTSC2019},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotImg, err := SelectBaseImage(tc.host, tc.isolation)
			if tc.wantErrContain != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got image %q", tc.wantErrContain, gotImg)
				}
				if !strings.Contains(err.Error(), tc.wantErrContain) {
					t.Fatalf("expected error containing %q, got %q", tc.wantErrContain, err.Error())
				}
				return
			}
			if err != nil {
				t.Fatalf("SelectBaseImage unexpected error: %v", err)
			}
			if gotImg != tc.wantImage {
				t.Fatalf("SelectBaseImage = %q, want %q", gotImg, tc.wantImage)
			}

			gotList, err := SupportedBaseImages(tc.host, tc.isolation)
			if err != nil {
				t.Fatalf("SupportedBaseImages unexpected error: %v", err)
			}
			if len(gotList) != len(tc.wantSupported) {
				t.Fatalf("SupportedBaseImages = %v, want %v", gotList, tc.wantSupported)
			}
			for i := range gotList {
				if gotList[i] != tc.wantSupported[i] {
					t.Fatalf("SupportedBaseImages[%d] = %q, want %q", i, gotList[i], tc.wantSupported[i])
				}
			}
		})
	}
}

func TestDefaultIsolationForHost(t *testing.T) {
	if got := DefaultIsolationForHost(HostOSInfo{Build: 19045, IsClient: true}); got != types.IsolationHyperV {
		t.Fatalf("Windows 10 default isolation = %q, want %q", got, types.IsolationHyperV)
	}
	if got := DefaultIsolationForHost(HostOSInfo{Build: 22631, IsClient: true}); got != types.IsolationProcess {
		t.Fatalf("Windows 11 23H2 default isolation = %q, want %q", got, types.IsolationProcess)
	}
	if got := DefaultIsolationForHost(HostOSInfo{Build: 26100, IsClient: true}); got != types.IsolationProcess {
		t.Fatalf("Windows 11 24H2 default isolation = %q, want %q", got, types.IsolationProcess)
	}
	if got := DefaultIsolationForHost(HostOSInfo{Build: 20348, IsClient: false}); got != types.IsolationProcess {
		t.Fatalf("Windows Server 2022 default isolation = %q, want %q", got, types.IsolationProcess)
	}
}

func TestCheckImageCompatibility(t *testing.T) {
	win11_24H2 := HostOSInfo{Build: 26100, IsClient: true, DisplayVersion: "24H2"}
	win11_23H2 := HostOSInfo{Build: 22631, IsClient: true, DisplayVersion: "23H2"}
	win10_22H2 := HostOSInfo{Build: 19045, IsClient: true, DisplayVersion: "22H2"}

	cases := []struct {
		name      string
		host      HostOSInfo
		isolation types.IsolationMode
		imgOSVer  string
		wantOK    bool
	}{
		// Windows 11 24H2
		{"Win11 24H2 + HyperV + 2025", win11_24H2, types.IsolationHyperV, "10.0.26100.2033", true},
		{"Win11 24H2 + Process + 2025", win11_24H2, types.IsolationProcess, "10.0.26100.2033", true},
		{"Win11 24H2 + HyperV + 2022", win11_24H2, types.IsolationHyperV, "10.0.20348.6019", true},
		{"Win11 24H2 + Process + 2022", win11_24H2, types.IsolationProcess, "10.0.20348.6019", true},
		{"Win11 24H2 + HyperV + 2019", win11_24H2, types.IsolationHyperV, "10.0.17763.6000", true},
		{"Win11 24H2 + Process + 2019", win11_24H2, types.IsolationProcess, "10.0.17763.6000", false},
		{"Win11 24H2 + HyperV + 2016", win11_24H2, types.IsolationHyperV, "10.0.14393.7000", true},
		{"Win11 24H2 + Process + 2016", win11_24H2, types.IsolationProcess, "10.0.14393.7000", false},

		// Windows 11 23H2
		{"Win11 23H2 + HyperV + 2025", win11_23H2, types.IsolationHyperV, "10.0.26100.2033", false},
		{"Win11 23H2 + Process + 2025", win11_23H2, types.IsolationProcess, "10.0.26100.2033", false},
		{"Win11 23H2 + HyperV + 2022", win11_23H2, types.IsolationHyperV, "10.0.20348.6019", true},
		{"Win11 23H2 + Process + 2022", win11_23H2, types.IsolationProcess, "10.0.20348.6019", true},
		{"Win11 23H2 + HyperV + 2019", win11_23H2, types.IsolationHyperV, "10.0.17763.6000", true},
		{"Win11 23H2 + Process + 2019", win11_23H2, types.IsolationProcess, "10.0.17763.6000", false},
		{"Win11 23H2 + HyperV + 2016", win11_23H2, types.IsolationHyperV, "10.0.14393.7000", true},
		{"Win11 23H2 + Process + 2016", win11_23H2, types.IsolationProcess, "10.0.14393.7000", false},

		// Windows 10 22H2
		{"Win10 22H2 + HyperV + 2022", win10_22H2, types.IsolationHyperV, "10.0.20348.6019", false},
		{"Win10 22H2 + Process + 2022", win10_22H2, types.IsolationProcess, "10.0.20348.6019", false},
		{"Win10 22H2 + HyperV + 2019", win10_22H2, types.IsolationHyperV, "10.0.17763.6000", true},
		{"Win10 22H2 + Process + 2019", win10_22H2, types.IsolationProcess, "10.0.17763.6000", false},
		{"Win10 22H2 + HyperV + 2016", win10_22H2, types.IsolationHyperV, "10.0.14393.7000", true},
		{"Win10 22H2 + Process + 2016", win10_22H2, types.IsolationProcess, "10.0.14393.7000", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := CheckImageCompatibility(tc.host, tc.isolation, tc.imgOSVer)
			if tc.wantOK && err != nil {
				t.Fatalf("expected compatible, got error: %v", err)
			}
			if !tc.wantOK && err == nil {
				t.Fatalf("expected incompatible error, got nil")
			}
		})
	}
}
