package netpolicy

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"
)

// Standard RFC 1035 DNS constants.
const (
	RCodeNoError  uint8 = 0
	RCodeServFail uint8 = 2
	RCodeNXDomain uint8 = 3
	RCodeRefused  uint8 = 5

	TypeA     uint16 = 1
	TypeCNAME uint16 = 5
	TypeAAAA  uint16 = 28
)

// ParseDNSQuery extracts the first question's QNAME, QTYPE, and QCLASS from an RFC 1035 DNS packet.
func ParseDNSQuery(msg []byte) (qname string, qtype uint16, qclass uint16, err error) {
	if len(msg) < 12 {
		return "", 0, 0, errors.New("dns packet shorter than 12-byte header")
	}
	qdCount := binary.BigEndian.Uint16(msg[4:6])
	if qdCount == 0 {
		return "", 0, 0, errors.New("dns query has zero questions")
	}
	name, next, err := decodeDNSName(msg, 12)
	if err != nil {
		return "", 0, 0, err
	}
	if next+4 > len(msg) {
		return "", 0, 0, errors.New("dns question truncated")
	}
	qtype = binary.BigEndian.Uint16(msg[next : next+2])
	qclass = binary.BigEndian.Uint16(msg[next+2 : next+4])
	return name, qtype, qclass, nil
}

// BuildDNSErrorResponse constructs a valid RFC 1035 error response (e.g. REFUSED / NXDOMAIN / SERVFAIL)
// echoing the query's transaction ID and question section.
func BuildDNSErrorResponse(query []byte, rcode uint8) []byte {
	if len(query) < 12 {
		return nil
	}
	// Preserve header + first question section (strip any EDNS OPT from additional section cleanly).
	qEnd := 12
	qdCount := binary.BigEndian.Uint16(query[4:6])
	actualQD := uint16(0)
	for i := uint16(0); i < qdCount; i++ {
		_, next, err := decodeDNSName(query, qEnd)
		if err != nil || next+4 > len(query) {
			break
		}
		qEnd = next + 4
		actualQD++
	}

	resp := make([]byte, qEnd)
	copy(resp, query[:qEnd])

	// Flags: QR=1 (0x8000), preserve OPCODE (0x7800) and RD (0x0100), set RA=1 (0x0080), set RCODE.
	origFlags := binary.BigEndian.Uint16(query[2:4])
	flags := uint16(0x8000) | (origFlags & 0x7900) | 0x0080 | uint16(rcode&0x0F)
	binary.BigEndian.PutUint16(resp[2:4], flags)
	binary.BigEndian.PutUint16(resp[4:6], actualQD)
	binary.BigEndian.PutUint16(resp[6:8], 0)   // ANCOUNT
	binary.BigEndian.PutUint16(resp[8:10], 0)  // NSCOUNT
	binary.BigEndian.PutUint16(resp[10:12], 0) // ARCOUNT
	return resp
}

// ExtractAnswerIPv4s parses all IPv4 A records from the Answer section of a DNS wire response.
func ExtractAnswerIPv4s(resp []byte) ([]net.IP, error) {
	if len(resp) < 12 {
		return nil, errors.New("dns response shorter than 12 bytes")
	}
	qdCount := int(binary.BigEndian.Uint16(resp[4:6]))
	anCount := int(binary.BigEndian.Uint16(resp[6:8]))

	off := 12
	for i := 0; i < qdCount; i++ {
		_, next, err := decodeDNSName(resp, off)
		if err != nil {
			return nil, fmt.Errorf("skip question %d: %w", i, err)
		}
		if next+4 > len(resp) {
			return nil, errors.New("truncated question in dns response")
		}
		off = next + 4
	}

	var ips []net.IP
	seen := make(map[string]bool)
	for i := 0; i < anCount; i++ {
		_, next, err := decodeDNSName(resp, off)
		if err != nil {
			return ips, fmt.Errorf("parse answer %d name: %w", i, err)
		}
		if next+10 > len(resp) {
			return ips, errors.New("truncated answer header in dns response")
		}
		rType := binary.BigEndian.Uint16(resp[next : next+2])
		rdLen := int(binary.BigEndian.Uint16(resp[next+8 : next+10]))
		rdataStart := next + 10
		rdataEnd := rdataStart + rdLen
		if rdataEnd > len(resp) {
			return ips, errors.New("truncated answer rdata in dns response")
		}
		if rType == TypeA && rdLen == 4 {
			ip := net.IPv4(resp[rdataStart], resp[rdataStart+1], resp[rdataStart+2], resp[rdataStart+3])
			key := ip.String()
			if !seen[key] {
				seen[key] = true
				ips = append(ips, ip)
			}
		}
		off = rdataEnd
	}
	return ips, nil
}

// ExtractResponseMinTTL extracts the RCODE and minimum Answer RR TTL from a DNS wire response.
// Returns (rcode, clampedTTL, true) on valid packets; clampedTTL is bounded to [5s, 300s].
func ExtractResponseMinTTL(resp []byte) (rcode uint8, ttl time.Duration, ok bool) {
	if len(resp) < 12 {
		return 0, 0, false
	}
	rcode = resp[3] & 0x0F
	qdCount := int(binary.BigEndian.Uint16(resp[4:6]))
	anCount := int(binary.BigEndian.Uint16(resp[6:8]))

	off := 12
	for i := 0; i < qdCount; i++ {
		_, next, err := decodeDNSName(resp, off)
		if err != nil || next+4 > len(resp) {
			return rcode, 0, false
		}
		off = next + 4
	}

	var minSec uint32
	found := false
	for i := 0; i < anCount; i++ {
		_, next, err := decodeDNSName(resp, off)
		if err != nil || next+10 > len(resp) {
			break
		}
		rrTTL := binary.BigEndian.Uint32(resp[next+4 : next+8])
		rdLen := int(binary.BigEndian.Uint16(resp[next+8 : next+10]))
		rdataEnd := next + 10 + rdLen
		if rdataEnd > len(resp) {
			break
		}
		if !found || rrTTL < minSec {
			minSec = rrTTL
			found = true
		}
		off = rdataEnd
	}

	if !found {
		return rcode, 15 * time.Second, true
	}
	d := time.Duration(minSec) * time.Second
	if d < 5*time.Second {
		d = 5 * time.Second
	}
	if d > 300*time.Second {
		d = 300 * time.Second
	}
	return rcode, d, true
}

// decodeDNSName decodes an RFC 1035 domain name (supporting compression pointers) starting at offset.
// It returns the decoded domain name and the offset immediately following the name in the wire buffer.
func decodeDNSName(msg []byte, offset int) (string, int, error) {
	var labels []string
	cur := offset
	endOffset := -1
	jumps := 0

	for {
		if cur >= len(msg) {
			return "", 0, errors.New("dns name exceeds packet bounds")
		}
		length := int(msg[cur])
		if length == 0 {
			if endOffset < 0 {
				endOffset = cur + 1
			}
			break
		}
		// Compression pointer: top two bits are 11 (0xC0).
		if length&0xC0 == 0xC0 {
			if cur+1 >= len(msg) {
				return "", 0, errors.New("truncated dns compression pointer")
			}
			ptr := int(binary.BigEndian.Uint16(msg[cur:cur+2]) & 0x3FFF)
			if endOffset < 0 {
				endOffset = cur + 2
			}
			jumps++
			if jumps > 32 {
				return "", 0, errors.New("dns compression pointer loop")
			}
			cur = ptr
			continue
		}
		if length&0xC0 != 0 {
			return "", 0, fmt.Errorf("invalid dns label flag 0x%x", length)
		}
		cur++
		if cur+length > len(msg) {
			return "", 0, errors.New("dns label exceeds packet bounds")
		}
		labels = append(labels, string(msg[cur:cur+length]))
		cur += length
	}
	return strings.ToLower(strings.Join(labels, ".")), endOffset, nil
}
