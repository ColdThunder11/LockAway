//go:build windows

package netpolicy

import (
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-ole/go-ole"

	"github.com/coldthunder11/lockaway/pkg/types"
)

func TestBuildInitialHyperVPortACLs_Allowlist(t *testing.T) {
	p := &types.NetworkPolicy{
		Mode:            types.NetworkModeAllowlist,
		AllowDomains:    []string{"example.com"},
		BlockPrivateNet: true,
	}
	rules, nextAllowWt := buildInitialHyperVPortACLs(p, "172.27.144.1", true)
	if nextAllowWt != hvWeightAllowStart {
		t.Fatalf("expected nextAllowWt=%d, got %d", hvWeightAllowStart, nextAllowWt)
	}
	seenWeights := make(map[int]bool)
	var hasDNSAllow, hasDNSBlock, hasDefaultDeny bool
	for _, r := range rules {
		if seenWeights[r.Weight] {
			t.Fatalf("duplicate weight %d in outbound rules", r.Weight)
		}
		seenWeights[r.Weight] = true
		if r.Action == hvActionDeny && r.Stateful {
			t.Fatalf("deny rule at weight %d must not be Stateful", r.Weight)
		}
		if r.Action == hvActionAllow && r.RemoteIPAddress == "172.27.144.1/32" && r.RemotePort == "53" {
			hasDNSAllow = true
		}
		if r.Action == hvActionDeny && r.RemotePort == "853" {
			hasDNSBlock = true
		}
		if r.Action == hvActionDeny && r.Weight == hvWeightDefault && r.RemoteIPAddress == "ANY" {
			hasDefaultDeny = true
		}
	}
	if !hasDNSAllow || !hasDNSBlock || !hasDefaultDeny {
		t.Fatalf("missing expected rules: dnsAllow=%v dnsBlock=%v defaultDeny=%v", hasDNSAllow, hasDNSBlock, hasDefaultDeny)
	}
}

// TestHyperVWMIWorker_ConnectAndSerialize verifies that the native COM/WMI worker connects
// to root\virtualization\v2 without spawning powershell.exe and serializes both Stateful Allow
// and Stateless Deny ACL rules cleanly.
func TestHyperVWMIWorker_ConnectAndSerialize(t *testing.T) {
	if os.Getenv("LOCKAWAY_INTEGRATION") != "1" {
		t.Skip("set LOCKAWAY_INTEGRATION=1 to run live Hyper-V WMI COM test")
	}

	type benchRes struct {
		coldConnect time.Duration
		warmBuild   time.Duration
		allowXML    string
		denyXML     string
		err         error
	}
	resCh := make(chan benchRes, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		_ = ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED)
		defer ole.CoUninitialize()

		local := &hvWMIWorker{portPaths: make(map[string]string)}
		defer local.resetSession()

		var out benchRes
		t0 := time.Now()
		if err := local.ensureConnected(); err != nil {
			out.err = err
			resCh <- out
			return
		}
		out.coldConnect = time.Since(t0)

		t1 := time.Now()
		allowXML, err := local.buildACLText(hvExtACLRule{
			Action:          hvActionAllow,
			Direction:       hvDirOutbound,
			Protocol:        "TCP",
			RemoteIPAddress: "93.184.216.34/32",
			RemotePort:      "443",
			Weight:          40000,
			Stateful:        true,
		})
		if err != nil {
			out.err = err
			resCh <- out
			return
		}
		denyXML, err := local.buildACLText(hvExtACLRule{
			Action:          hvActionDeny,
			Direction:       hvDirOutbound,
			Protocol:        "ANY",
			RemoteIPAddress: "ANY",
			RemotePort:      "ANY",
			Weight:          100,
			Stateful:        false,
		})
		if err != nil {
			out.err = err
			resCh <- out
			return
		}
		out.warmBuild = time.Since(t1)
		out.allowXML = allowXML
		out.denyXML = denyXML
		resCh <- out
	}()

	res := <-resCh
	if res.err != nil {
		t.Fatalf("native COM/WMI worker failed: %v", res.err)
	}
	if !strings.Contains(res.allowXML, "Msvm_EthernetSwitchPortExtendedAclSettingData") {
		t.Fatalf("unexpected allow XML: %s", res.allowXML)
	}
	if !strings.Contains(res.denyXML, "IdleSessionTimeout") {
		t.Fatalf("expected IdleSessionTimeout in deny XML: %s", res.denyXML)
	}
	t.Logf("native COM/WMI cold connect=%v, warm clone+serialize(2 rules)=%v", res.coldConnect, res.warmBuild)
}
