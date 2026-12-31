package netpolicy

import (
	"net"
	"testing"

	"github.com/coldthunder11/lockaway/pkg/types"
)

func TestMatchDomain(t *testing.T) {
	cases := []struct {
		domain  string
		pattern string
		want    bool
	}{
		{"github.com", "github.com", true},
		{"GitHub.COM.", "github.com", true},
		{"api.github.com", "github.com", false},
		{"api.github.com", "*.github.com", true},
		{"a.b.github.com", "*.github.com", true},
		{"github.com", "*.github.com", true},
		{"evilgithub.com", "*.github.com", false},
		{"anything.org", "*", true},
		{"", "*.github.com", false},
	}
	for _, tc := range cases {
		if got := MatchDomain(tc.domain, tc.pattern); got != tc.want {
			t.Errorf("MatchDomain(%q, %q) = %v, want %v", tc.domain, tc.pattern, got, tc.want)
		}
	}
}

func TestAllowDomainQuery(t *testing.T) {
	allowlist := &types.NetworkPolicy{
		Mode:         types.NetworkModeAllowlist,
		AllowDomains: []string{"*.github.com", "pypi.org"},
		DenyDomains:  []string{"gist.github.com"},
	}
	if !AllowDomainQuery(allowlist, "api.github.com") {
		t.Fatal("expected api.github.com allowed")
	}
	if !AllowDomainQuery(allowlist, "pypi.org") {
		t.Fatal("expected pypi.org allowed")
	}
	if AllowDomainQuery(allowlist, "gist.github.com") {
		t.Fatal("expected explicit deny gist.github.com blocked even under *.github.com")
	}
	if AllowDomainQuery(allowlist, "example.com") {
		t.Fatal("expected unlisted example.com blocked in allowlist mode")
	}

	denylist := &types.NetworkPolicy{
		Mode:        types.NetworkModeDenylist,
		DenyDomains: []string{"*.ads.com", "blocked.org"},
	}
	if AllowDomainQuery(denylist, "sub.ads.com") {
		t.Fatal("expected sub.ads.com blocked")
	}
	if AllowDomainQuery(denylist, "blocked.org") {
		t.Fatal("expected blocked.org blocked")
	}
	if !AllowDomainQuery(denylist, "github.com") {
		t.Fatal("expected github.com allowed in denylist mode")
	}
}

func TestResolveEffectivePolicy(t *testing.T) {
	p, err := ResolveEffectivePolicy(false, nil)
	if err != nil || p.Mode != types.NetworkModeAllowAll {
		t.Fatalf("expected default allow_all, got %+v err=%v", p, err)
	}
	p, err = ResolveEffectivePolicy(true, nil)
	if err != nil || p.Mode != types.NetworkModeAllowAll {
		t.Fatalf("expected allow_all, got %+v err=%v", p, err)
	}
	p, err = ResolveEffectivePolicy(false, &types.NetworkPolicy{Mode: types.NetworkModeNone})
	if err != nil || p.Mode != types.NetworkModeNone {
		t.Fatalf("expected explicit none, got %+v err=%v", p, err)
	}
	p, err = ResolveEffectivePolicy(false, &types.NetworkPolicy{
		AllowDomains: []string{"*.GitHub.com."},
		AllowCIDRs:   []string{"1.1.1.1"},
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if p.Mode != types.NetworkModeAllowlist || p.AllowDomains[0] != "*.github.com" || p.AllowCIDRs[0] != "1.1.1.1/32" {
		t.Fatalf("unexpected normalized policy: %+v", p)
	}
	if !NeedsDNSInterceptor(p) {
		t.Fatal("expected NeedsDNSInterceptor=true for allowlist")
	}
	if _, err := ResolveEffectivePolicy(false, &types.NetworkPolicy{Mode: "bogus"}); err == nil {
		t.Fatal("expected error for invalid mode")
	}
	if _, err := ResolveEffectivePolicy(false, &types.NetworkPolicy{Mode: types.NetworkModeDenylist, DenyCIDRs: []string{"not-an-ip"}}); err == nil {
		t.Fatal("expected error for invalid cidr")
	}
}

func TestIsIPDenied(t *testing.T) {
	p := &types.NetworkPolicy{
		Mode:            types.NetworkModeAllowlist,
		DenyCIDRs:       []string{"93.184.216.0/24"},
		BlockPrivateNet: true,
	}
	hostIPs := []net.IP{net.ParseIP("203.0.113.10")}
	if !IsIPDenied(p, net.ParseIP("192.168.1.5"), hostIPs) {
		t.Fatal("expected private IP blocked")
	}
	if !IsIPDenied(p, net.ParseIP("203.0.113.10"), hostIPs) {
		t.Fatal("expected host IP blocked")
	}
	if !IsIPDenied(p, net.ParseIP("93.184.216.34"), hostIPs) {
		t.Fatal("expected deny CIDR blocked")
	}
	if IsIPDenied(p, net.ParseIP("1.1.1.1"), hostIPs) {
		t.Fatal("expected public 1.1.1.1 allowed")
	}
}

func TestEqual(t *testing.T) {
	// nil and explicit Mode=allow_all are equivalent (default is allow_all), and extra fields under Mode=none are ignored.
	if !Equal(nil, &types.NetworkPolicy{Mode: types.NetworkModeAllowAll}) {
		t.Fatal("expected nil == Mode=allow_all")
	}
	if !Equal(&types.NetworkPolicy{Mode: types.NetworkModeNone}, &types.NetworkPolicy{Mode: types.NetworkModeNone, BlockPrivateNet: true, MaxOutboundBandwidthBytes: 1024}) {
		t.Fatal("expected two Mode=none policies to be equal regardless of unused fields")
	}
	if Equal(nil, &types.NetworkPolicy{Mode: types.NetworkModeNone}) {
		t.Fatal("expected allow_all != none")
	}

	// Semantic equality ignores domain case/trailing dot/order/duplicates, CIDR shorthand, and port order.
	a := &types.NetworkPolicy{
		Mode:                      types.NetworkModeAllowlist,
		AllowDomains:              []string{"github.com", "*.pypi.org"},
		AllowCIDRs:                []string{"1.1.1.1/32", "93.184.216.0/24"},
		AllowPorts:                []uint16{80, 443},
		BlockPrivateNet:           true,
		UpstreamDNS:               []string{"223.5.5.5:53", "8.8.8.8:53"},
		MaxOutboundBandwidthBytes: 10_000_000,
	}
	b := &types.NetworkPolicy{
		Mode:                      types.NetworkModeAllowlist,
		AllowDomains:              []string{"*.PYPI.ORG.", "GitHub.com", "github.com"},
		AllowCIDRs:                []string{"93.184.216.0/24", "1.1.1.1"},
		AllowPorts:                []uint16{443, 80, 443, 0},
		BlockPrivateNet:           true,
		UpstreamDNS:               []string{"223.5.5.5", "8.8.8.8:53"},
		MaxOutboundBandwidthBytes: 10_000_000,
	}
	if !Equal(a, b) {
		t.Fatal("expected semantically identical allowlist policies to be equal")
	}

	// Differences in any meaningful field must return false.
	diffDomain := *b
	diffDomain.AllowDomains = []string{"github.com"}
	if Equal(a, &diffDomain) {
		t.Fatal("expected different allow_domains to not be equal")
	}

	diffPrivate := *b
	diffPrivate.BlockPrivateNet = false
	if Equal(a, &diffPrivate) {
		t.Fatal("expected different block_private_net to not be equal")
	}

	diffBW := *b
	diffBW.MaxOutboundBandwidthBytes = 5_000_000
	if Equal(a, &diffBW) {
		t.Fatal("expected different max_outbound_bandwidth_bytes to not be equal")
	}

	diffDNSOrder := *b
	diffDNSOrder.UpstreamDNS = []string{"8.8.8.8:53", "223.5.5.5:53"}
	if Equal(a, &diffDNSOrder) {
		t.Fatal("expected different upstream_dns priority order to not be equal")
	}
}
