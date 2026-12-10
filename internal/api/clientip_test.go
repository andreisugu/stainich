package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"chaonius/piclite/internal/config"
)

func requestFrom(remoteAddr string, headers map[string]string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/server/version", nil)
	req.RemoteAddr = remoteAddr
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	return req
}

// TestClientIPIgnoresForwardedHeaderFromStrangers: anyone can send
// X-Forwarded-For, so with no trusted proxy configured the peer address is the
// only answer.
func TestClientIPIgnoresForwardedHeaderFromStrangers(t *testing.T) {
	h := New(Deps{Config: &config.Config{}})
	req := requestFrom("203.0.113.9:51234", map[string]string{
		"X-Forwarded-For": "10.20.30.40",
		"X-Real-IP":       "10.20.30.40",
	})
	if got := h.clientIP(req).String(); got != "203.0.113.9" {
		t.Fatalf("clientIP = %s, want the peer address", got)
	}
	if h.isLANRequest(req) {
		t.Fatalf("a stranger's spoofed header made the request look like LAN traffic")
	}
}

// TestClientIPHonoursTrustedProxy: behind a proxy that is ours, the rightmost
// entry it wrote is the visitor.
func TestClientIPHonoursTrustedProxy(t *testing.T) {
	h := New(Deps{Config: &config.Config{TrustedProxies: []string{"127.0.0.1"}}})
	req := requestFrom("127.0.0.1:40000", map[string]string{
		"X-Forwarded-For": "10.20.30.40",
	})
	if got := h.clientIP(req).String(); got != "10.20.30.40" {
		t.Fatalf("clientIP = %s, want the forwarded visitor", got)
	}
	if !h.isLANRequest(req) {
		t.Fatalf("a trusted proxy reporting a LAN visitor was not treated as LAN")
	}
}

// TestClientIPWalksPastTrustedHops: entries written by proxies of ours are
// skipped from the right, so a visitor-chosen prefix cannot win.
func TestClientIPWalksPastTrustedHops(t *testing.T) {
	h := New(Deps{Config: &config.Config{
		TrustedProxies: []string{"127.0.0.1/32", "10.9.9.0/24"},
	}})
	req := requestFrom("127.0.0.1:40000", map[string]string{
		// The visitor wrote "1.2.3.4" themselves; our inner proxy appended
		// 198.51.100.4 and our outer proxy appended 10.9.9.9.
		"X-Forwarded-For": "1.2.3.4, 198.51.100.4, 10.9.9.9",
	})
	if got := h.clientIP(req).String(); got != "198.51.100.4" {
		t.Fatalf("clientIP = %s, want the first untrusted hop from the right", got)
	}
}

// TestClientIPFallsBackToRealIPAndPeer covers the two remaining shapes.
func TestClientIPFallsBackToRealIPAndPeer(t *testing.T) {
	h := New(Deps{Config: &config.Config{TrustedProxies: []string{"127.0.0.1"}}})
	req := requestFrom("127.0.0.1:40000", map[string]string{"X-Real-IP": "198.51.100.7"})
	if got := h.clientIP(req).String(); got != "198.51.100.7" {
		t.Fatalf("clientIP = %s, want X-Real-IP when there is no forwarded chain", got)
	}

	bare := requestFrom("127.0.0.1:40000", nil)
	if got := h.clientIP(bare).String(); got != "127.0.0.1" {
		t.Fatalf("clientIP = %s, want the peer when no header is present", got)
	}
	if h.isLANRequest(bare) {
		t.Fatalf("loopback was treated as a LAN visitor")
	}
}

// TestParseTrustedProxies accepts both shapes and ignores nonsense.
func TestParseTrustedProxies(t *testing.T) {
	networks := parseTrustedProxies([]string{"127.0.0.1", "10.0.0.0/8", "", "not-an-address"})
	if len(networks) != 2 {
		t.Fatalf("networks = %d, want the two valid entries", len(networks))
	}
	h := &Handler{trustedProxies: networks}
	if !h.trustedProxy(hostIP("10.5.6.7:1234")) {
		t.Fatalf("10.5.6.7 should be inside 10.0.0.0/8")
	}
	if !h.trustedProxy(hostIP("10.0.0.0")) {
		t.Fatalf("network address should be inside its own range")
	}
	if h.trustedProxy(hostIP("11.0.0.1")) {
		t.Fatalf("11.0.0.1 is not a trusted proxy")
	}
}

// TestIsLANRequestRanges pins the split-horizon ranges: RFC1918 LAN only.
func TestIsLANRequestRanges(t *testing.T) {
	h := New(Deps{Config: &config.Config{}})
	cases := map[string]bool{
		"10.20.30.40:1234": true,
		"10.4.5.6:1234":       true,
		"100.64.0.10:1234":   false, // CGNAT / tailnet is not LAN
		"127.0.0.1:1234":      false, // loopback is not LAN
		"203.0.113.9:1234":    false,
	}
	for addr, want := range cases {
		if got := h.isLANRequest(requestFrom(addr, nil)); got != want {
			t.Fatalf("isLANRequest(%s) = %v, want %v", addr, got, want)
		}
	}
}
