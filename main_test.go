package main

import (
	"encoding/binary"
	"net"
	"strings"
	"testing"
)

func TestLookupAddrFallsBackToSystemResolver(t *testing.T) {
	names, err := lookupAddr("127.0.0.1", nil, true)
	if err != nil {
		t.Fatalf("system resolver lookup failed: %v", err)
	}
	if len(names) == 0 {
		t.Fatal("expected at least one name from the system resolver")
	}

	foundLocalhost := false
	for _, name := range names {
		if strings.EqualFold(strings.TrimRight(name, "."), "localhost") {
			foundLocalhost = true
			break
		}
	}
	if !foundLocalhost {
		t.Fatalf("expected localhost in system resolver results, got %v", names)
	}
}

func TestLookupAddrUsesCustomResolver(t *testing.T) {
	port, shutdown := startPTRServer(t, map[string]string{
		"10.0.0.1": "ptr.example.test.",
	})
	defer shutdown()

	origProtocol, origPort := opts.Protocol, opts.Port
	opts.Protocol = "udp"
	opts.Port = port
	defer func() {
		opts.Protocol = origProtocol
		opts.Port = origPort
	}()

	names, err := lookupAddr("10.0.0.1", []string{"127.0.0.1"}, false)
	if err != nil {
		t.Fatalf("custom resolver lookup failed: %v", err)
	}
	if len(names) != 1 || names[0] != "ptr.example.test." {
		t.Fatalf("unexpected names: %v", names)
	}
}

func TestLookupAddrEmptyResolversDoesNotQueryCustomList(t *testing.T) {
	// Default invocation (no -r/-R/-U) must perform lookups via the system resolver.
	_, err := lookupAddr("127.0.0.1", []string{}, true)
	if err != nil {
		t.Fatalf("default invocation should use the system resolver: %v", err)
	}
}

func TestLookupAddrEmptyCustomResolversDoesNotUseSystemResolver(t *testing.T) {
	// -R with an empty file previously produced no output; keep that behavior.
	_, err := lookupAddr("127.0.0.1", []string{}, false)
	if err == nil {
		t.Fatal("empty custom resolver list should not fall back to the system resolver")
	}
}

func startPTRServer(t *testing.T, records map[string]string) (uint16, func()) {
	t.Helper()

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	done := make(chan struct{})
	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				select {
				case <-done:
					return
				default:
					return
				}
			}
			resp := ptrResponse(buf[:n], records)
			if resp != nil {
				_, _ = pc.WriteTo(resp, addr)
			}
		}
	}()

	_, portStr, err := net.SplitHostPort(pc.LocalAddr().String())
	if err != nil {
		pc.Close()
		t.Fatalf("split host port: %v", err)
	}
	port, err := net.LookupPort("udp", portStr)
	if err != nil {
		pc.Close()
		t.Fatalf("parse port: %v", err)
	}

	return uint16(port), func() {
		close(done)
		pc.Close()
	}
}

func ptrResponse(query []byte, records map[string]string) []byte {
	if len(query) < 12 {
		return nil
	}

	qname, rest, ok := readName(query[12:])
	if !ok || len(rest) < 4 {
		return nil
	}
	qtype := binary.BigEndian.Uint16(rest[0:2])
	if qtype != 12 { // PTR
		return nil
	}

	ip := ptrNameToIP(qname)
	answer, exists := records[ip]
	if !exists {
		return nxdomain(query)
	}

	encodedAnswer, err := encodeName(answer)
	if err != nil {
		return nil
	}

	question := query[12 : 12+len(query[12:])-len(rest)+4]
	resp := make([]byte, 12, 12+len(question)+12+len(encodedAnswer))
	copy(resp[:12], query[:12])
	binary.BigEndian.PutUint16(resp[2:4], 0x8180) // QR + RD + RA
	binary.BigEndian.PutUint16(resp[4:6], 1)      // QDCOUNT
	binary.BigEndian.PutUint16(resp[6:8], 1)      // ANCOUNT
	binary.BigEndian.PutUint16(resp[8:10], 0)
	binary.BigEndian.PutUint16(resp[10:12], 0)
	resp = append(resp, question...)
	resp = append(resp, 0xc0, 0x0c)                // pointer to question name
	resp = binary.BigEndian.AppendUint16(resp, 12) // PTR
	resp = binary.BigEndian.AppendUint16(resp, 1)  // IN
	resp = binary.BigEndian.AppendUint32(resp, 60) // TTL
	resp = binary.BigEndian.AppendUint16(resp, uint16(len(encodedAnswer)))
	resp = append(resp, encodedAnswer...)
	return resp
}

func nxdomain(query []byte) []byte {
	resp := make([]byte, len(query))
	copy(resp, query)
	binary.BigEndian.PutUint16(resp[2:4], 0x8183)
	return resp
}

func readName(msg []byte) (string, []byte, bool) {
	var labels []string
	i := 0
	for {
		if i >= len(msg) {
			return "", nil, false
		}
		l := int(msg[i])
		i++
		if l == 0 {
			break
		}
		if l&0xc0 != 0 || i+l > len(msg) {
			return "", nil, false
		}
		labels = append(labels, string(msg[i:i+l]))
		i += l
	}
	return strings.Join(labels, ".") + ".", msg[i:], true
}

func encodeName(name string) ([]byte, error) {
	name = strings.TrimSuffix(name, ".")
	var out []byte
	if name == "" {
		return []byte{0}, nil
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > 63 {
			return nil, errInvalidName
		}
		out = append(out, byte(len(label)))
		out = append(out, label...)
	}
	out = append(out, 0)
	return out, nil
}

func ptrNameToIP(qname string) string {
	qname = strings.TrimSuffix(strings.ToLower(qname), ".")
	const suffix = ".in-addr.arpa"
	if !strings.HasSuffix(qname, suffix) {
		return ""
	}
	parts := strings.Split(strings.TrimSuffix(qname, suffix), ".")
	if len(parts) != 4 {
		return ""
	}
	return parts[3] + "." + parts[2] + "." + parts[1] + "." + parts[0]
}

var errInvalidName = &net.DNSError{Err: "invalid DNS name", IsTemporary: false}
