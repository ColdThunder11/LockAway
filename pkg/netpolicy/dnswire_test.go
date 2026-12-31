package netpolicy

import (
	"encoding/binary"
	"testing"
)

func buildSampleQuery(txid uint16, name string, qtype uint16) []byte {
	msg := make([]byte, 12)
	binary.BigEndian.PutUint16(msg[0:2], txid)
	binary.BigEndian.PutUint16(msg[2:4], 0x0100) // RD=1
	binary.BigEndian.PutUint16(msg[4:6], 1)      // QDCOUNT=1
	for _, label := range splitLabels(name) {
		msg = append(msg, byte(len(label)))
		msg = append(msg, []byte(label)...)
	}
	msg = append(msg, 0) // root
	var tail [4]byte
	binary.BigEndian.PutUint16(tail[0:2], qtype)
	binary.BigEndian.PutUint16(tail[2:4], 1) // IN
	msg = append(msg, tail[:]...)
	return msg
}

func splitLabels(s string) []string {
	var out []string
	start := 0
	for i := 0; i <= len(s); i++ {
		if i == len(s) || s[i] == '.' {
			if i > start {
				out = append(out, s[start:i])
			}
			start = i + 1
		}
	}
	return out
}

func TestDNSWireParseAndErrorResponse(t *testing.T) {
	q := buildSampleQuery(0x1234, "Api.GitHub.com", TypeA)
	name, qtype, qclass, err := ParseDNSQuery(q)
	if err != nil {
		t.Fatalf("ParseDNSQuery error: %v", err)
	}
	if name != "api.github.com" || qtype != TypeA || qclass != 1 {
		t.Fatalf("unexpected query: name=%q qtype=%d qclass=%d", name, qtype, qclass)
	}

	resp := BuildDNSErrorResponse(q, RCodeRefused)
	if len(resp) != len(q) {
		t.Fatalf("unexpected error resp len: got %d want %d", len(resp), len(q))
	}
	if binary.BigEndian.Uint16(resp[0:2]) != 0x1234 {
		t.Fatal("TXID mismatch")
	}
	flags := binary.BigEndian.Uint16(resp[2:4])
	if flags&0x8000 == 0 || uint8(flags&0x0F) != RCodeRefused {
		t.Fatalf("unexpected flags 0x%04x", flags)
	}
}

func TestExtractAnswerIPv4s(t *testing.T) {
	// Build a response with a CNAME answer followed by two compressed-name A records.
	q := buildSampleQuery(0xABCD, "www.example.com", TypeA)
	resp := make([]byte, len(q))
	copy(resp, q)
	binary.BigEndian.PutUint16(resp[2:4], 0x8180) // QR=1, RD=1, RA=1
	binary.BigEndian.PutUint16(resp[6:8], 3)      // ANCOUNT=3

	// Answer 1: CNAME pointing to 0xC00C -> "target.example.com"
	resp = append(resp, 0xC0, 0x0C)
	resp = append(resp, 0x00, 0x05, 0x00, 0x01, 0x00, 0x00, 0x00, 0x3C) // TYPE=CNAME, CLASS=IN, TTL=60
	cnameData := []byte{6, 't', 'a', 'r', 'g', 'e', 't', 0xC0, 0x10}
	resp = append(resp, 0x00, byte(len(cnameData)))
	resp = append(resp, cnameData...)

	// Answer 2: A record 93.184.216.34
	resp = append(resp, 0xC0, 0x0C)
	resp = append(resp, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x3C, 0x00, 0x04)
	resp = append(resp, 93, 184, 216, 34)

	// Answer 3: A record 1.1.1.1
	resp = append(resp, 0xC0, 0x0C)
	resp = append(resp, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00, 0x3C, 0x00, 0x04)
	resp = append(resp, 1, 1, 1, 1)

	ips, err := ExtractAnswerIPv4s(resp)
	if err != nil {
		t.Fatalf("ExtractAnswerIPv4s error: %v", err)
	}
	if len(ips) != 2 || ips[0].String() != "93.184.216.34" || ips[1].String() != "1.1.1.1" {
		t.Fatalf("unexpected extracted IPs: %v", ips)
	}
}
