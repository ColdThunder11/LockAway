//go:build windows

package netpolicy

import (
	"encoding/binary"
	"encoding/json"
	"testing"

	"github.com/Microsoft/hcsshim/hcn"

	"github.com/coldthunder11/lockaway/pkg/types"
)

func TestBuildInitialACLPolicies(t *testing.T) {
	p, err := ResolveEffectivePolicy(false, &types.NetworkPolicy{
		Mode:            types.NetworkModeAllowlist,
		AllowDomains:    []string{"*.bing.com"},
		AllowPorts:      []uint16{443},
		BlockPrivateNet: true,
	})
	if err != nil {
		t.Fatalf("ResolveEffectivePolicy: %v", err)
	}
	policies := buildInitialACLPolicies(p, "172.27.144.1", true)
	if len(policies) == 0 {
		t.Fatal("expected non-empty HCN ACL policies")
	}

	var sawDNSAllow, sawDNSBlock, sawDefaultBlock bool
	for _, ep := range policies {
		if ep.Type != hcn.ACL {
			t.Fatalf("expected ACL policy type, got %q", ep.Type)
		}
		var acl hcn.AclPolicySetting
		if err := json.Unmarshal(ep.Settings, &acl); err != nil {
			t.Fatalf("unmarshal ACL: %v", err)
		}
		if acl.Priority < 100 {
			t.Fatalf("HCN ACL priority %d must be >= 100", acl.Priority)
		}
		if acl.RuleType != hcn.RuleTypeHost {
			t.Fatalf("expected RuleTypeHost, got %q", acl.RuleType)
		}
		if acl.Action == hcn.ActionTypeAllow && acl.RemoteAddresses == "172.27.144.1/32" && acl.RemotePorts == "53" {
			sawDNSAllow = true
		}
		if acl.Action == hcn.ActionTypeBlock && acl.RemoteAddresses == "0.0.0.0/0" && acl.RemotePorts == "53" {
			sawDNSBlock = true
		}
		if acl.Action == hcn.ActionTypeBlock && acl.RemoteAddresses == "0.0.0.0/0" && acl.RemotePorts == "" && acl.Priority == priorityDefaultAct {
			sawDefaultBlock = true
		}
	}
	if !sawDNSAllow || !sawDNSBlock || !sawDefaultBlock {
		t.Fatalf("missing expected ACL rules: dnsAllow=%v dnsBlock=%v defaultBlock=%v", sawDNSAllow, sawDNSBlock, sawDefaultBlock)
	}
}

func TestBuildInitialHyperVPortACLs(t *testing.T) {
	p, err := ResolveEffectivePolicy(false, &types.NetworkPolicy{
		Mode:            types.NetworkModeAllowlist,
		AllowDomains:    []string{"*.bing.com"},
		AllowPorts:      []uint16{443},
		BlockPrivateNet: true,
	})
	if err != nil {
		t.Fatalf("ResolveEffectivePolicy: %v", err)
	}
	rules, nextAllowWt := buildInitialHyperVPortACLs(p, "172.27.144.1", true)
	if len(rules) == 0 {
		t.Fatal("expected non-empty Hyper-V port ACL rules")
	}
	if nextAllowWt <= hvWeightDefault {
		t.Fatalf("unexpected nextAllowWt=%d", nextAllowWt)
	}

	seenWeights := make(map[int]bool)
	var sawDNSAllow, sawDefaultDeny bool
	for _, r := range rules {
		if r.Weight < 1 || r.Weight > 65500 {
			t.Fatalf("invalid Hyper-V ACL weight %d", r.Weight)
		}
		if seenWeights[r.Weight] {
			t.Fatalf("duplicate Hyper-V ACL weight %d", r.Weight)
		}
		seenWeights[r.Weight] = true
		if r.Action == hvActionDeny && r.Stateful {
			t.Fatalf("Deny rule must not be stateful: %+v", r)
		}
		if r.Action == hvActionAllow && r.RemoteIPAddress == "172.27.144.1/32" && r.RemotePort == "53" {
			sawDNSAllow = true
		}
		if r.Action == hvActionDeny && r.RemoteIPAddress == "ANY" && r.RemotePort == "ANY" && r.Weight == hvWeightDefault {
			sawDefaultDeny = true
		}
	}
	if !sawDNSAllow || !sawDefaultDeny {
		t.Fatalf("missing expected Hyper-V rules: dnsAllow=%v defaultDeny=%v", sawDNSAllow, sawDefaultDeny)
	}
}

func buildTestDNSQuery(txID uint16, name string, qtype uint16) []byte {
	var pkt []byte
	hdr := make([]byte, 12)
	binary.BigEndian.PutUint16(hdr[0:2], txID)
	binary.BigEndian.PutUint16(hdr[2:4], 0x0100) // RD=1
	binary.BigEndian.PutUint16(hdr[4:6], 1)      // QDCOUNT=1
	pkt = append(pkt, hdr...)
	for _, label := range splitTestLabels(name) {
		pkt = append(pkt, byte(len(label)))
		pkt = append(pkt, []byte(label)...)
	}
	pkt = append(pkt, 0)
	tail := make([]byte, 4)
	binary.BigEndian.PutUint16(tail[0:2], qtype)
	binary.BigEndian.PutUint16(tail[2:4], 1) // IN
	return append(pkt, tail...)
}

func splitTestLabels(name string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(name); i++ {
		if i == len(name) || name[i] == '.' {
			if i > start {
				out = append(out, name[start:i])
			}
			start = i + 1
		}
	}
	return out
}

func TestDNSInterceptor_AllowlistSuppressesAAAA(t *testing.T) {
	d := NewDNSInterceptor("172.27.144.1")
	p, err := ResolveEffectivePolicy(false, &types.NetworkPolicy{
		Mode:         types.NetworkModeAllowlist,
		AllowDomains: []string{"*.bing.com"},
	})
	if err != nil {
		t.Fatalf("ResolveEffectivePolicy: %v", err)
	}
	// Register container directly (no upstream dial needed for AAAA suppression / REFUSED paths).
	d.RegisterContainer("172.27.144.10", p, nil)

	// 1. Allowed domain AAAA query -> empty NOERROR (NODATA: RCode=0, ANCOUNT=0).
	qAllowedAAAA := buildTestDNSQuery(0x1234, "cn.bing.com", TypeAAAA)
	resp := d.handleQuery("172.27.144.10", qAllowedAAAA, false)
	if len(resp) < 12 {
		t.Fatalf("expected valid DNS response, got len=%d", len(resp))
	}
	if gotID := binary.BigEndian.Uint16(resp[0:2]); gotID != 0x1234 {
		t.Fatalf("unexpected txID 0x%x", gotID)
	}
	flags := binary.BigEndian.Uint16(resp[2:4])
	if rcode := uint8(flags & 0x0F); rcode != RCodeNoError {
		t.Fatalf("expected RCodeNoError (0) for allowed AAAA in allowlist mode, got %d", rcode)
	}
	if anCount := binary.BigEndian.Uint16(resp[6:8]); anCount != 0 {
		t.Fatalf("expected ANCOUNT=0 (NODATA) for suppressed AAAA, got %d", anCount)
	}

	// 2. Unlisted domain AAAA query -> REFUSED (RCode=5).
	qDeniedAAAA := buildTestDNSQuery(0x5678, "www.baidu.com", TypeAAAA)
	respDenied := d.handleQuery("172.27.144.10", qDeniedAAAA, false)
	flagsDenied := binary.BigEndian.Uint16(respDenied[2:4])
	if rcode := uint8(flagsDenied & 0x0F); rcode != RCodeRefused {
		t.Fatalf("expected RCodeRefused (5) for unlisted AAAA in allowlist mode, got %d", rcode)
	}
}
