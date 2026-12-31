//go:build windows

package netpolicy

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows/registry"

	"github.com/coldthunder11/lockaway/pkg/types"
)

const (
	maxDNSCacheEntries   = 2048
	maxConcurrentDNSUDP  = 256
	dnsUpstreamUDPTimeout = 1800 * time.Millisecond
)

type dnsCacheEntry struct {
	raw       []byte
	expiresAt time.Time
}

type containerDNSEntry struct {
	policy     *types.NetworkPolicy
	hostIPs    []net.IP
	upstreams  []string
	allowIPsFn func(ips []string) error
}

// DNSInterceptor is a lightweight host-side UDP+TCP DNS proxy bound to the HNS NAT gateway IP
// on port 53. It identifies each container by source IP, enforces domain allowlist/denylist rules,
// protects against DNS rebinding, caches valid upstream answers by TTL, races primary/secondary
// upstreams for low latency, and dynamically opens resolved IPv4 addresses in the container's
// HCN v2 / Hyper-V ACL before returning the DNS answer.
type DNSInterceptor struct {
	listenIP string

	mu               sync.RWMutex
	started          bool
	udpConn          net.PacketConn
	tcpLn            net.Listener
	defaultUpstreams []string
	hostIPs          []net.IP
	entries          map[string]*containerDNSEntry // container IPv4 -> entry
	closed           bool

	cacheMu sync.RWMutex
	cache   map[string]dnsCacheEntry
	udpSem  chan struct{}
}

// NewDNSInterceptor creates an unstarted DNSInterceptor targeting listenIP:53.
func NewDNSInterceptor(listenIP string) *DNSInterceptor {
	return &DNSInterceptor{
		listenIP: listenIP,
		entries:  make(map[string]*containerDNSEntry),
		cache:    make(map[string]dnsCacheEntry),
		udpSem:   make(chan struct{}, maxConcurrentDNSUDP),
	}
}

// ListenIP returns the IPv4 address on which this interceptor serves DNS (port 53).
func (d *DNSInterceptor) ListenIP() string {
	return d.listenIP
}

// EnsureStarted lazily binds UDP and TCP port 53 on listenIP and begins serving DNS queries.
func (d *DNSInterceptor) EnsureStarted() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.started {
		return nil
	}
	if d.closed {
		return fmt.Errorf("DNS interceptor is closed")
	}

	addr := net.JoinHostPort(d.listenIP, "53")
	udpConn, err := net.ListenPacket("udp4", addr)
	if err != nil {
		return fmt.Errorf("bind built-in DNS UDP on %s (ensure no other DNS server occupies port 53 on this NAT interface): %w", addr, err)
	}
	tcpLn, err := net.Listen("tcp4", addr)
	if err != nil {
		_ = udpConn.Close()
		return fmt.Errorf("bind built-in DNS TCP on %s: %w", addr, err)
	}

	d.udpConn = udpConn
	d.tcpLn = tcpLn
	d.hostIPs = collectHostIPv4s()
	d.defaultUpstreams = discoverHostUpstreamDNS(d.listenIP)
	d.started = true

	go d.serveUDP(udpConn)
	go d.serveTCP(tcpLn)
	return nil
}

// Close stops both UDP and TCP DNS listeners.
func (d *DNSInterceptor) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	d.started = false
	var firstErr error
	if d.udpConn != nil {
		if err := d.udpConn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		d.udpConn = nil
	}
	if d.tcpLn != nil {
		if err := d.tcpLn.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		d.tcpLn = nil
	}
	return firstErr
}

// RegisterContainer binds a container's endpoint IPv4 to its NetworkPolicy and dynamic ACL opener.
func (d *DNSInterceptor) RegisterContainer(containerIP string, policy *types.NetworkPolicy, allowIPsFn func(ips []string) error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	upstreams := policy.UpstreamDNS
	if len(upstreams) == 0 {
		upstreams = d.defaultUpstreams
	}
	d.entries[containerIP] = &containerDNSEntry{
		policy:     policy,
		hostIPs:    append([]net.IP(nil), d.hostIPs...),
		upstreams:  append([]string(nil), upstreams...),
		allowIPsFn: allowIPsFn,
	}
}

// UnregisterContainer removes a container's DNS policy entry on destroy.
func (d *DNSInterceptor) UnregisterContainer(containerIP string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.entries, containerIP)
}

func (d *DNSInterceptor) serveUDP(pc net.PacketConn) {
	buf := make([]byte, 4096)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		query := make([]byte, n)
		copy(query, buf[:n])
		select {
		case d.udpSem <- struct{}{}:
			go func(q []byte, remote net.Addr) {
				defer func() { <-d.udpSem }()
				srcIP := extractRemoteIPv4(remote)
				resp := d.handleQuery(srcIP, q, false)
				if len(resp) > 0 {
					_, _ = pc.WriteTo(resp, remote)
				}
			}(query, addr)
		default:
			// Shed excess UDP flood traffic cleanly rather than spawning unbounded goroutines.
			if resp := BuildDNSErrorResponse(query, RCodeServFail); len(resp) > 0 {
				_, _ = pc.WriteTo(resp, addr)
			}
		}
	}
}

func (d *DNSInterceptor) serveTCP(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(10 * time.Second))
			srcIP := extractRemoteIPv4(c.RemoteAddr())
			var lenBuf [2]byte
			if _, err := io.ReadFull(c, lenBuf[:]); err != nil {
				return
			}
			qLen := binary.BigEndian.Uint16(lenBuf[:])
			if qLen < 12 || qLen > 16384 {
				return
			}
			q := make([]byte, qLen)
			if _, err := io.ReadFull(c, q); err != nil {
				return
			}
			resp := d.handleQuery(srcIP, q, true)
			if len(resp) == 0 {
				return
			}
			var outLen [2]byte
			binary.BigEndian.PutUint16(outLen[:], uint16(len(resp)))
			_, _ = c.Write(outLen[:])
			_, _ = c.Write(resp)
		}(conn)
	}
}

func (d *DNSInterceptor) handleQuery(srcIP string, query []byte, isTCP bool) []byte {
	d.mu.RLock()
	entry := d.entries[srcIP]
	d.mu.RUnlock()
	if entry == nil {
		return BuildDNSErrorResponse(query, RCodeRefused)
	}

	qname, qtype, _, err := ParseDNSQuery(query)
	if err != nil {
		return BuildDNSErrorResponse(query, RCodeRefused)
	}

	if !AllowDomainQuery(entry.policy, qname) {
		return BuildDNSErrorResponse(query, RCodeRefused)
	}

	// In allowlist mode, kernel ACLs enforce IPv4 only; suppress AAAA queries with an empty
	// NOERROR (NODATA) response so clients immediately use IPv4 A records without IPv6 stalls.
	if entry.policy.Mode == types.NetworkModeAllowlist && qtype == TypeAAAA {
		return BuildDNSErrorResponse(query, RCodeNoError)
	}

	cacheKey := dnsCacheKey(qname, qtype, entry.upstreams)
	var resp []byte
	if !isTCP {
		resp = d.lookupCache(cacheKey, query)
	}
	if resp == nil {
		var fwdErr error
		resp, fwdErr = forwardDNSQuery(query, entry.upstreams, isTCP)
		if fwdErr != nil {
			return BuildDNSErrorResponse(query, RCodeServFail)
		}
		if !isTCP && len(resp) >= 12 {
			if rcode, ttl, ok := ExtractResponseMinTTL(resp); ok && rcode == RCodeNoError {
				d.storeCache(cacheKey, resp, ttl)
			}
		}
	}

	ips, _ := ExtractAnswerIPv4s(resp)
	if len(ips) > 0 {
		var permitted []string
		for _, ip := range ips {
			if IsIPDenied(entry.policy, ip, entry.hostIPs) {
				// Anti-DNS-rebinding: reject answer if a domain resolves to a denied/private IP!
				return BuildDNSErrorResponse(query, RCodeRefused)
			}
			permitted = append(permitted, ip.To4().String())
		}

		// In allowlist mode, open the newly resolved IPv4 addresses in HCN v2 Endpoint ACL
		// BEFORE returning the DNS reply so the container's immediate connect() succeeds!
		if entry.policy.Mode == types.NetworkModeAllowlist && entry.allowIPsFn != nil && len(permitted) > 0 {
			if err := entry.allowIPsFn(permitted); err != nil {
				return BuildDNSErrorResponse(query, RCodeServFail)
			}
		}
	}

	return resp
}

func dnsCacheKey(qname string, qtype uint16, upstreams []string) string {
	return strings.ToLower(qname) + "|" + strconv.Itoa(int(qtype)) + "|" + strings.Join(upstreams, ",")
}

func (d *DNSInterceptor) lookupCache(key string, query []byte) []byte {
	if len(query) < 2 || d.cache == nil {
		return nil
	}
	now := time.Now()
	d.cacheMu.RLock()
	ent, ok := d.cache[key]
	d.cacheMu.RUnlock()
	if !ok || now.After(ent.expiresAt) || len(ent.raw) < 12 {
		return nil
	}
	out := make([]byte, len(ent.raw))
	copy(out, ent.raw)
	// Patch the cached response's 2-byte Transaction ID to match the incoming query.
	out[0] = query[0]
	out[1] = query[1]
	return out
}

func (d *DNSInterceptor) storeCache(key string, resp []byte, ttl time.Duration) {
	if len(resp) < 12 || ttl <= 0 {
		return
	}
	cp := make([]byte, len(resp))
	copy(cp, resp)
	now := time.Now()

	d.cacheMu.Lock()
	if d.cache == nil {
		d.cache = make(map[string]dnsCacheEntry)
	}
	if len(d.cache) >= maxDNSCacheEntries {
		// Evict expired entries first; if still full, drop arbitrary entries to cap memory.
		for k, v := range d.cache {
			if now.After(v.expiresAt) {
				delete(d.cache, k)
			}
		}
		for k := range d.cache {
			if len(d.cache) < maxDNSCacheEntries {
				break
			}
			delete(d.cache, k)
		}
	}
	d.cache[key] = dnsCacheEntry{
		raw:       cp,
		expiresAt: now.Add(ttl),
	}
	d.cacheMu.Unlock()
}

func forwardDNSQuery(query []byte, upstreams []string, preferTCP bool) ([]byte, error) {
	if len(upstreams) == 0 {
		upstreams = []string{"8.8.8.8:53", "1.1.1.1:53"}
	}

	// For UDP queries with multiple upstreams, race the first two upstreams concurrently
	// so a stalled primary DNS server never introduces a multi-second timeout stall.
	if !preferTCP && len(upstreams) >= 2 {
		if resp, err := raceUDPUpstreams(query, upstreams[:2]); err == nil {
			return resp, nil
		}
		upstreams = upstreams[2:]
	}

	var lastErr error
	for _, upstream := range upstreams {
		if preferTCP {
			if resp, err := exchangeDNSTCP(upstream, query); err == nil {
				return resp, nil
			} else {
				lastErr = err
			}
		}
		if resp, err := exchangeDNSUDPWithTCPFallback(upstream, query); err == nil {
			return resp, nil
		} else {
			lastErr = err
		}
	}
	return nil, fmt.Errorf("all upstream DNS servers failed: %w", lastErr)
}

func raceUDPUpstreams(query []byte, targets []string) ([]byte, error) {
	type res struct {
		resp []byte
		err  error
	}
	ch := make(chan res, len(targets))
	for _, up := range targets {
		go func(upstream string) {
			resp, err := exchangeDNSUDPWithTCPFallback(upstream, query)
			ch <- res{resp: resp, err: err}
		}(up)
	}
	var lastErr error
	for i := 0; i < len(targets); i++ {
		r := <-ch
		if r.err == nil {
			return r.resp, nil
		}
		lastErr = r.err
	}
	return nil, lastErr
}

func exchangeDNSUDPWithTCPFallback(upstream string, query []byte) ([]byte, error) {
	resp, err := exchangeDNSUDP(upstream, query)
	if err != nil {
		return nil, err
	}
	// If truncated (TC bit = 0x0200), retry over TCP.
	if len(resp) >= 4 && (binary.BigEndian.Uint16(resp[2:4])&0x0200) != 0 {
		if tcpResp, terr := exchangeDNSTCP(upstream, query); terr == nil {
			return tcpResp, nil
		}
	}
	return resp, nil
}

func exchangeDNSUDP(upstream string, query []byte) ([]byte, error) {
	conn, err := net.DialTimeout("udp4", upstream, dnsUpstreamUDPTimeout)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(dnsUpstreamUDPTimeout))
	if _, err := conn.Write(query); err != nil {
		return nil, err
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return nil, err
	}
	return buf[:n], nil
}

func exchangeDNSTCP(upstream string, query []byte) ([]byte, error) {
	conn, err := net.DialTimeout("tcp4", upstream, 3*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	var lenBuf [2]byte
	binary.BigEndian.PutUint16(lenBuf[:], uint16(len(query)))
	if _, err := conn.Write(lenBuf[:]); err != nil {
		return nil, err
	}
	if _, err := conn.Write(query); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
		return nil, err
	}
	rLen := binary.BigEndian.Uint16(lenBuf[:])
	if rLen < 12 || rLen > 65535 {
		return nil, fmt.Errorf("invalid TCP DNS response length %d", rLen)
	}
	resp := make([]byte, rLen)
	if _, err := io.ReadFull(conn, resp); err != nil {
		return nil, err
	}
	return resp, nil
}

func extractRemoteIPv4(addr net.Addr) string {
	switch a := addr.(type) {
	case *net.UDPAddr:
		if v4 := a.IP.To4(); v4 != nil {
			return v4.String()
		}
	case *net.TCPAddr:
		if v4 := a.IP.To4(); v4 != nil {
			return v4.String()
		}
	}
	return ""
}

func collectHostIPv4s() []net.IP {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var ips []net.IP
	for _, a := range addrs {
		ipNet, ok := a.(*net.IPNet)
		if !ok {
			continue
		}
		if v4 := ipNet.IP.To4(); v4 != nil {
			ips = append(ips, v4)
		}
	}
	return ips
}

// discoverHostUpstreamDNS reads configured IPv4 DNS servers from Windows Tcpip interface registry keys,
// excluding loopback and excludeIP (our own NAT gateway), with public DNS fallback.
func discoverHostUpstreamDNS(excludeIP string) []string {
	var found []string
	seen := make(map[string]bool)

	addCandidates := func(raw string) {
		for _, tok := range strings.FieldsFunc(raw, func(r rune) bool {
			return r == ',' || r == ' ' || r == ';'
		}) {
			ip := net.ParseIP(strings.TrimSpace(tok))
			if ip == nil {
				continue
			}
			v4 := ip.To4()
			if v4 == nil || v4.IsLoopback() || v4.String() == excludeIP {
				continue
			}
			addr := net.JoinHostPort(v4.String(), "53")
			if !seen[addr] {
				seen[addr] = true
				found = append(found, addr)
			}
		}
	}

	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Services\Tcpip\Parameters\Interfaces`, registry.READ); err == nil {
		defer k.Close()
		if subkeys, err := k.ReadSubKeyNames(-1); err == nil {
			for _, sub := range subkeys {
				sk, err := registry.OpenKey(k, sub, registry.READ)
				if err != nil {
					continue
				}
				if v, _, err := sk.GetStringValue("NameServer"); err == nil && v != "" {
					addCandidates(v)
				}
				if v, _, err := sk.GetStringValue("DhcpNameServer"); err == nil && v != "" {
					addCandidates(v)
				}
				_ = sk.Close()
			}
		}
	}

	for _, fb := range []string{"223.5.5.5:53", "8.8.8.8:53", "1.1.1.1:53"} {
		if !seen[fb] {
			seen[fb] = true
			found = append(found, fb)
		}
	}
	return found
}
