//go:build windows

package netpolicy

import (
	"encoding/binary"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coldthunder11/lockaway/pkg/types"
)

func buildAResponse(query []byte, ip net.IP, ttl uint32) []byte {
	resp := make([]byte, len(query))
	copy(resp, query)
	binary.BigEndian.PutUint16(resp[2:4], 0x8180) // QR=1, RD=1, RA=1, NOERROR
	binary.BigEndian.PutUint16(resp[6:8], 1)      // ANCOUNT=1
	var rr [16]byte
	rr[0], rr[1] = 0xC0, 0x0C // pointer to QNAME
	binary.BigEndian.PutUint16(rr[2:4], TypeA)
	binary.BigEndian.PutUint16(rr[4:6], 1) // IN
	binary.BigEndian.PutUint32(rr[6:10], ttl)
	binary.BigEndian.PutUint16(rr[10:12], 4)
	copy(rr[12:16], ip.To4())
	return append(resp, rr[:]...)
}

func TestExtractResponseMinTTL(t *testing.T) {
	q := buildSampleQuery(0x1111, "api.example.com", TypeA)
	resp := buildAResponse(q, net.IPv4(93, 184, 216, 34), 45)
	rcode, ttl, ok := ExtractResponseMinTTL(resp)
	if !ok || rcode != RCodeNoError || ttl != 45*time.Second {
		t.Fatalf("unexpected min TTL: rcode=%d ttl=%v ok=%v", rcode, ttl, ok)
	}

	// Clamps very low TTL to 5s.
	respLow := buildAResponse(q, net.IPv4(93, 184, 216, 34), 1)
	if _, ttlLow, ok := ExtractResponseMinTTL(respLow); !ok || ttlLow != 5*time.Second {
		t.Fatalf("expected low TTL clamped to 5s, got %v (ok=%v)", ttlLow, ok)
	}

	// Clamps very high TTL to 300s.
	respHigh := buildAResponse(q, net.IPv4(93, 184, 216, 34), 86400)
	if _, ttlHigh, ok := ExtractResponseMinTTL(respHigh); !ok || ttlHigh != 300*time.Second {
		t.Fatalf("expected high TTL clamped to 300s, got %v (ok=%v)", ttlHigh, ok)
	}
}

func TestDNSInterceptorCacheAndPerContainerACL(t *testing.T) {
	// Start a fake local UDP upstream DNS server.
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	defer pc.Close()

	var upstreamHits atomic.Int32
	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, rErr := pc.ReadFrom(buf)
			if rErr != nil {
				return
			}
			upstreamHits.Add(1)
			q := append([]byte(nil), buf[:n]...)
			name, _, _, pErr := ParseDNSQuery(q)
			if pErr != nil {
				continue
			}
			ip := net.IPv4(93, 184, 216, 34)
			if name == "internal.rebind.test" {
				ip = net.IPv4(10, 0, 0, 5)
			}
			resp := buildAResponse(q, ip, 60)
			_, _ = pc.WriteTo(resp, addr)
		}
	}()

	d := &DNSInterceptor{
		entries:          make(map[string]*containerDNSEntry),
		defaultUpstreams: []string{pc.LocalAddr().String()},
		cache:            make(map[string]dnsCacheEntry),
		udpSem:           make(chan struct{}, maxConcurrentDNSUDP),
	}

	var acl1Calls, acl2Calls int
	var acl2IPs []string
	pol := &types.NetworkPolicy{
		Mode:            types.NetworkModeAllowlist,
		AllowDomains:    []string{"*.example.com", "internal.rebind.test"},
		BlockPrivateNet: true,
	}
	d.RegisterContainer("172.27.0.10", pol, func(ips []string) error {
		acl1Calls++
		return nil
	})
	d.RegisterContainer("172.27.0.11", pol, func(ips []string) error {
		acl2Calls++
		acl2IPs = append([]string(nil), ips...)
		return nil
	})
	// Container 3 permits private net so it can populate cache for internal.rebind.test.
	d.RegisterContainer("172.27.0.12", &types.NetworkPolicy{
		Mode:            types.NetworkModeAllowlist,
		AllowDomains:    []string{"internal.rebind.test"},
		BlockPrivateNet: false,
	}, nil)

	// Query 1 from container 1 -> cache miss, hits upstream once.
	q1 := buildSampleQuery(0x1122, "api.example.com", TypeA)
	r1 := d.handleQuery("172.27.0.10", q1, false)
	if binary.BigEndian.Uint16(r1[0:2]) != 0x1122 {
		t.Fatalf("r1 TXID mismatch: 0x%04x", binary.BigEndian.Uint16(r1[0:2]))
	}
	if upstreamHits.Load() != 1 || acl1Calls != 1 {
		t.Fatalf("expected 1 upstream hit & 1 acl1 call, got hits=%d acl1=%d", upstreamHits.Load(), acl1Calls)
	}

	// Query 2 from container 2 -> cache hit! Upstream stays 1, TXID patched to 0x3344, and acl2 STILL invoked.
	q2 := buildSampleQuery(0x3344, "api.example.com", TypeA)
	r2 := d.handleQuery("172.27.0.11", q2, false)
	if binary.BigEndian.Uint16(r2[0:2]) != 0x3344 {
		t.Fatalf("r2 TXID mismatch: 0x%04x", binary.BigEndian.Uint16(r2[0:2]))
	}
	if upstreamHits.Load() != 1 {
		t.Fatalf("expected cache hit (upstreamHits=1), got %d", upstreamHits.Load())
	}
	if acl2Calls != 1 || len(acl2IPs) != 1 || acl2IPs[0] != "93.184.216.34" {
		t.Fatalf("expected container 2 ACL opened on cache hit, got calls=%d ips=%v", acl2Calls, acl2IPs)
	}

	// Anti-DNS-rebinding must still run on cache hit!
	qRebindAllow := buildSampleQuery(0x5566, "internal.rebind.test", TypeA)
	rAllow := d.handleQuery("172.27.0.12", qRebindAllow, false)
	if uint8(binary.BigEndian.Uint16(rAllow[2:4])&0x0F) != RCodeNoError {
		t.Fatalf("expected NOERROR for container 3 without BlockPrivateNet")
	}
	qRebindBlock := buildSampleQuery(0x7788, "internal.rebind.test", TypeA)
	rBlock := d.handleQuery("172.27.0.10", qRebindBlock, false)
	if uint8(binary.BigEndian.Uint16(rBlock[2:4])&0x0F) != RCodeRefused {
		t.Fatalf("expected REFUSED on cached private IP for container with BlockPrivateNet=true")
	}
}

func TestRaceUDPUpstreamsFastFailover(t *testing.T) {
	// Upstream 1: blackhole (reads and drops packets).
	blackhole, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("blackhole ListenPacket: %v", err)
	}
	defer blackhole.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			if _, _, rErr := blackhole.ReadFrom(buf); rErr != nil {
				return
			}
		}
	}()

	// Upstream 2: healthy fast responder.
	fast, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("fast ListenPacket: %v", err)
	}
	defer fast.Close()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, addr, rErr := fast.ReadFrom(buf)
			if rErr != nil {
				return
			}
			resp := buildAResponse(buf[:n], net.IPv4(1, 1, 1, 1), 60)
			_, _ = fast.WriteTo(resp, addr)
		}
	}()

	q := buildSampleQuery(0x99AA, "fast.example.com", TypeA)
	start := time.Now()
	resp, err := forwardDNSQuery(q, []string{blackhole.LocalAddr().String(), fast.LocalAddr().String()}, false)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("forwardDNSQuery failed: %v", err)
	}
	ips, _ := ExtractAnswerIPv4s(resp)
	if len(ips) != 1 || ips[0].String() != "1.1.1.1" {
		t.Fatalf("unexpected raced answer IPs: %v", ips)
	}
	if elapsed > 400*time.Millisecond {
		t.Fatalf("expected fast racing failover (<400ms), took %v", elapsed)
	}
}
