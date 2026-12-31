package netpolicy

import (
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/coldthunder11/lockaway/pkg/types"
)

// PrivateCIDRs are RFC1918, CGNAT, loopback, and link-local IPv4 ranges blocked when
// BlockPrivateNet is enabled (anti-SSRF protection for AI sandboxes).
var PrivateCIDRs = []string{
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"169.254.0.0/16",
	"127.0.0.0/8",
	"100.64.0.0/10",
}

// ResolveEffectivePolicy merges legacy EnableNetwork with an explicit NetworkPolicy,
// validates all rules, and returns a normalized copy.
func ResolveEffectivePolicy(enableNetwork bool, raw *types.NetworkPolicy) (*types.NetworkPolicy, error) {
	if raw == nil {
		if enableNetwork {
			return &types.NetworkPolicy{Mode: types.NetworkModeAllowAll}, nil
		}
		return &types.NetworkPolicy{Mode: types.NetworkModeNone}, nil
	}

	p := &types.NetworkPolicy{
		Mode:                      types.NetworkMode(strings.ToLower(strings.TrimSpace(string(raw.Mode)))),
		BlockPrivateNet:           raw.BlockPrivateNet,
		MaxOutboundBandwidthBytes: raw.MaxOutboundBandwidthBytes,
	}

	if p.Mode == "" {
		switch {
		case len(raw.AllowDomains) > 0 || len(raw.AllowCIDRs) > 0:
			p.Mode = types.NetworkModeAllowlist
		case len(raw.DenyDomains) > 0 || len(raw.DenyCIDRs) > 0 || len(raw.DenyPorts) > 0:
			p.Mode = types.NetworkModeDenylist
		case enableNetwork:
			p.Mode = types.NetworkModeAllowAll
		default:
			p.Mode = types.NetworkModeNone
		}
	}
	if err := p.Mode.Validate(); err != nil {
		return nil, err
	}

	for _, d := range raw.AllowDomains {
		norm := NormalizeDomainPattern(d)
		if norm != "" {
			p.AllowDomains = append(p.AllowDomains, norm)
		}
	}
	for _, d := range raw.DenyDomains {
		norm := NormalizeDomainPattern(d)
		if norm != "" {
			p.DenyDomains = append(p.DenyDomains, norm)
		}
	}

	for _, c := range raw.AllowCIDRs {
		norm, err := NormalizeCIDR(c)
		if err != nil {
			return nil, fmt.Errorf("invalid allow_cidr %q: %w", c, err)
		}
		p.AllowCIDRs = append(p.AllowCIDRs, norm)
	}
	for _, c := range raw.DenyCIDRs {
		norm, err := NormalizeCIDR(c)
		if err != nil {
			return nil, fmt.Errorf("invalid deny_cidr %q: %w", c, err)
		}
		p.DenyCIDRs = append(p.DenyCIDRs, norm)
	}

	p.AllowPorts = append([]uint16(nil), raw.AllowPorts...)
	p.DenyPorts = append([]uint16(nil), raw.DenyPorts...)

	for _, dns := range raw.UpstreamDNS {
		if s := normalizeUpstreamDNSAddr(dns); s != "" {
			p.UpstreamDNS = append(p.UpstreamDNS, s)
		}
	}

	return p, nil
}

// NeedsDNSInterceptor reports whether a normalized policy requires routing container DNS
// through LockAway's built-in DNS interceptor.
func NeedsDNSInterceptor(p *types.NetworkPolicy) bool {
	if p == nil || p.Mode == types.NetworkModeNone {
		return false
	}
	switch p.Mode {
	case types.NetworkModeAllowlist:
		// Always intercept DNS in allowlist mode so external DNS bypasses are blocked
		// and allowed domains dynamically open their resolved IPs via HCN ACL.
		return true
	case types.NetworkModeDenylist:
		return len(p.DenyDomains) > 0 || len(p.UpstreamDNS) > 0
	case types.NetworkModeAllowAll:
		return len(p.UpstreamDNS) > 0
	default:
		return false
	}
}

// NormalizeDomainPattern cleans a domain or wildcard pattern (e.g. "*.GitHub.com." -> "*.github.com").
func NormalizeDomainPattern(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = strings.TrimSuffix(s, ".")
	return s
}

// MatchDomain reports whether a queried DNS hostname matches an exact or wildcard pattern.
//
// Rules:
//   - "*" matches every domain.
//   - "*.example.com" matches "example.com", "a.example.com", and "a.b.example.com",
//     but does NOT match "notexample.com".
//   - "example.com" matches only "example.com".
func MatchDomain(domain, pattern string) bool {
	d := NormalizeDomainPattern(domain)
	pat := NormalizeDomainPattern(pattern)
	if d == "" || pat == "" {
		return false
	}
	if pat == "*" {
		return true
	}
	if strings.HasPrefix(pat, "*.") {
		base := pat[2:]
		if base == "" {
			return false
		}
		return d == base || strings.HasSuffix(d, "."+base)
	}
	return d == pat
}

// AllowDomainQuery evaluates whether a DNS query for qname is permitted under policy p.
func AllowDomainQuery(p *types.NetworkPolicy, qname string) bool {
	if p == nil || p.Mode == types.NetworkModeNone {
		return false
	}
	for _, pat := range p.DenyDomains {
		if MatchDomain(qname, pat) {
			return false
		}
	}
	switch p.Mode {
	case types.NetworkModeAllowlist:
		for _, pat := range p.AllowDomains {
			if MatchDomain(qname, pat) {
				return true
			}
		}
		return false
	case types.NetworkModeDenylist, types.NetworkModeAllowAll:
		return true
	default:
		return false
	}
}

// NormalizeCIDR normalizes an IPv4 address ("1.1.1.1" -> "1.1.1.1/32") or CIDR block.
func NormalizeCIDR(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("empty CIDR/IP")
	}
	if strings.Contains(s, "/") {
		ip, ipNet, err := net.ParseCIDR(s)
		if err != nil {
			return "", err
		}
		if ip.To4() == nil {
			return "", fmt.Errorf("only IPv4 CIDR is supported (got %q)", raw)
		}
		return ipNet.String(), nil
	}
	ip := net.ParseIP(s)
	if ip == nil || ip.To4() == nil {
		return "", fmt.Errorf("invalid IPv4 address %q", raw)
	}
	return ip.To4().String() + "/32", nil
}

// IsIPDenied reports whether an IPv4 address is blocked by DenyCIDRs or BlockPrivateNet
// (used both for HCN rules and anti-DNS-rebinding filtering in the DNS interceptor).
func IsIPDenied(p *types.NetworkPolicy, ip net.IP, hostIPs []net.IP) bool {
	v4 := ip.To4()
	if v4 == nil {
		return true
	}
	for _, c := range p.DenyCIDRs {
		if _, ipNet, err := net.ParseCIDR(c); err == nil && ipNet.Contains(v4) {
			return true
		}
	}
	if p.BlockPrivateNet {
		for _, c := range PrivateCIDRs {
			if _, ipNet, err := net.ParseCIDR(c); err == nil && ipNet.Contains(v4) {
				return true
			}
		}
		for _, hip := range hostIPs {
			if hv4 := hip.To4(); hv4 != nil && hv4.Equal(v4) {
				return true
			}
		}
	}
	return false
}

// Equal reports whether two NetworkPolicies are semantically equivalent.
// Nil policies are treated as Mode=none. Two Mode=none policies are always equal.
// Domain, CIDR, and port lists are compared as canonicalized sets (ignoring order,
// case, trailing dots, and duplicates), while UpstreamDNS preserves priority order.
func Equal(a, b *types.NetworkPolicy) bool {
	na := normalizeForCompare(a)
	nb := normalizeForCompare(b)

	if na.Mode != nb.Mode {
		return false
	}
	if na.Mode == types.NetworkModeNone {
		return true
	}
	if na.BlockPrivateNet != nb.BlockPrivateNet {
		return false
	}
	if na.MaxOutboundBandwidthBytes != nb.MaxOutboundBandwidthBytes {
		return false
	}
	if !slices.Equal(na.AllowDomains, nb.AllowDomains) {
		return false
	}
	if !slices.Equal(na.DenyDomains, nb.DenyDomains) {
		return false
	}
	if !slices.Equal(na.AllowCIDRs, nb.AllowCIDRs) {
		return false
	}
	if !slices.Equal(na.DenyCIDRs, nb.DenyCIDRs) {
		return false
	}
	if !slices.Equal(na.AllowPorts, nb.AllowPorts) {
		return false
	}
	if !slices.Equal(na.DenyPorts, nb.DenyPorts) {
		return false
	}
	if !slices.Equal(na.UpstreamDNS, nb.UpstreamDNS) {
		return false
	}
	return true
}

func normalizeForCompare(p *types.NetworkPolicy) types.NetworkPolicy {
	if p == nil {
		return types.NetworkPolicy{Mode: types.NetworkModeNone}
	}
	mode := types.NetworkMode(strings.ToLower(strings.TrimSpace(string(p.Mode))))
	if mode == "" {
		mode = types.NetworkModeNone
	}
	if mode == types.NetworkModeNone {
		return types.NetworkPolicy{Mode: types.NetworkModeNone}
	}
	return types.NetworkPolicy{
		Mode:                      mode,
		AllowDomains:              canonicalStringSet(p.AllowDomains, NormalizeDomainPattern),
		DenyDomains:               canonicalStringSet(p.DenyDomains, NormalizeDomainPattern),
		AllowCIDRs:                canonicalStringSet(p.AllowCIDRs, normalizeCIDRBestEffort),
		DenyCIDRs:                 canonicalStringSet(p.DenyCIDRs, normalizeCIDRBestEffort),
		AllowPorts:                canonicalPortSet(p.AllowPorts),
		DenyPorts:                 canonicalPortSet(p.DenyPorts),
		BlockPrivateNet:           p.BlockPrivateNet,
		UpstreamDNS:               canonicalUpstreamDNS(p.UpstreamDNS),
		MaxOutboundBandwidthBytes: p.MaxOutboundBandwidthBytes,
	}
}

func normalizeCIDRBestEffort(raw string) string {
	if norm, err := NormalizeCIDR(raw); err == nil {
		return norm
	}
	return strings.TrimSpace(raw)
}

func canonicalStringSet(in []string, normFn func(string) string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		n := normFn(s)
		if n != "" {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func canonicalPortSet(in []uint16) []uint16 {
	if len(in) == 0 {
		return nil
	}
	out := make([]uint16, 0, len(in))
	for _, p := range in {
		if p != 0 {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func normalizeUpstreamDNSAddr(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(s); err != nil {
		return net.JoinHostPort(s, "53")
	}
	return s
}

func canonicalUpstreamDNS(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, dns := range in {
		if s := normalizeUpstreamDNSAddr(dns); s != "" {
			out = append(out, strings.ToLower(s))
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
