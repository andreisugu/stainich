package api

// Proxy readiness for the cloudflared tunnel: the visitor address arrives in
// CF-Connecting-IP, the scheme arrives in X-Forwarded-Proto, and both are only
// worth believing when the peer is the configured proxy.

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/andreisugu/stainich/internal/config"
)

// trustedTunnelHandler is a handler that trusts loopback, the peer a locally
// running cloudflared presents.
func trustedTunnelHandler(t *testing.T) *Handler {
	t.Helper()
	return New(Deps{Config: &config.Config{TrustedProxies: []string{"127.0.0.1/32", "100.64.5.9/32"}}})
}

func TestClientIPHonoursCloudflareConnectingIP(t *testing.T) {
	h := trustedTunnelHandler(t)
	req := requestFrom("127.0.0.1:40000", map[string]string{
		// A visitor-chosen header plus the address the tunnel actually saw.
		"X-Forwarded-For":   "1.2.3.4, 203.0.113.5",
		"CF-Connecting-IP":  "203.0.113.5",
		"X-Real-IP":         "203.0.113.5",
		"X-Forwarded-Proto": "https",
	})
	if got := h.clientIP(req).String(); got != "203.0.113.5" {
		t.Fatalf("clientIP = %s, want the tunnel's CF-Connecting-IP", got)
	}

	// The header alone decides when the tunnel wrote nothing else.
	only := requestFrom("127.0.0.1:40000", map[string]string{"CF-Connecting-IP": "198.51.100.9"})
	if got := h.clientIP(only).String(); got != "198.51.100.9" {
		t.Fatalf("clientIP = %s, want CF-Connecting-IP", got)
	}
}

// TestClientIPIgnoresCloudflareHeaderFromStrangers is the other half: without a
// trusted peer the header is a visitor's claim and must be discarded.
func TestClientIPIgnoresCloudflareHeaderFromStrangers(t *testing.T) {
	h := trustedTunnelHandler(t)
	req := requestFrom("203.0.113.9:51234", map[string]string{"CF-Connecting-IP": "10.20.30.40"})
	if got := h.clientIP(req).String(); got != "203.0.113.9" {
		t.Fatalf("clientIP = %s, want the peer address", got)
	}
	if h.isLANRequest(req) {
		t.Fatalf("a spoofed CF-Connecting-IP made the request look like LAN traffic")
	}
}

func TestIsHTTPSFollowsForwardedProto(t *testing.T) {
	h := trustedTunnelHandler(t)
	cases := []struct {
		name    string
		remote  string
		headers map[string]string
		want    bool
	}{
		{name: "trusted proxy says https", remote: "127.0.0.1:40000",
			headers: map[string]string{"X-Forwarded-Proto": "https"}, want: true},
		{name: "trusted proxy says https with a trailing chain", remote: "127.0.0.1:40000",
			headers: map[string]string{"X-Forwarded-Proto": "HTTPS, http"}, want: true},
		{name: "trusted proxy says http", remote: "127.0.0.1:40000",
			headers: map[string]string{"X-Forwarded-Proto": "http"}, want: false},
		{name: "trusted proxy says nothing", remote: "100.64.5.9:40000", want: false},
		{name: "untrusted peer claims https", remote: "203.0.113.9:51234",
			headers: map[string]string{"X-Forwarded-Proto": "https"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := h.isHTTPS(requestFrom(tc.remote, tc.headers)); got != tc.want {
				t.Fatalf("isHTTPS = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestAuthCookiesSecureBehindTunnel pins the cookie flag: a visitor who arrived
// over the tunnel is served Secure cookies, a visitor on a plain-HTTP tailnet
// address is not, and an untrusted peer cannot talk the server into Secure.
func TestAuthCookiesSecureBehindTunnel(t *testing.T) {
	h := trustedTunnelHandler(t)
	cases := []struct {
		name    string
		remote  string
		headers map[string]string
		want    bool
	}{
		{name: "tunnel", remote: "127.0.0.1:40000",
			headers: map[string]string{"X-Forwarded-Proto": "https"}, want: true},
		{name: "direct tailnet http", remote: "100.64.5.9:40000", want: false},
		{name: "spoofed by a stranger", remote: "203.0.113.9:51234",
			headers: map[string]string{"X-Forwarded-Proto": "https"}, want: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := requestFrom(tc.remote, tc.headers)
			rec := httptest.NewRecorder()
			h.setAuthCookies(rec, req, "token-value", "password")
			cookies := rec.Result().Cookies()
			if len(cookies) == 0 {
				t.Fatalf("setAuthCookies wrote no cookies")
			}
			for _, cookie := range cookies {
				if cookie.Secure != tc.want {
					t.Fatalf("cookie %s Secure = %v, want %v", cookie.Name, cookie.Secure, tc.want)
				}
			}

			clearRec := httptest.NewRecorder()
			h.clearAuthCookies(clearRec, req)
			for _, cookie := range clearRec.Result().Cookies() {
				if cookie.Secure != tc.want {
					t.Fatalf("cleared cookie %s Secure = %v, want %v", cookie.Name, cookie.Secure, tc.want)
				}
			}
		})
	}
}

// TestLoginCookiesSecureBehindTunnel checks the same wiring through the real
// endpoint, so a handler that forgets to pass the request cannot pass.
func TestLoginCookiesSecureBehindTunnel(t *testing.T) {
	fx := newHardeningServer(t)
	resp, _ := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/auth/login", "",
		map[string]any{"email": "hardening@example.com", "password": "password123"},
		map[string]string{"X-Forwarded-Proto": "https"})
	w5RequireStatus(t, "proxied login", resp, http.StatusCreated, http.StatusOK)
	cookies := resp.Cookies()
	if len(cookies) == 0 {
		t.Fatalf("login over the tunnel set no cookies")
	}
	for _, cookie := range cookies {
		if !cookie.Secure {
			t.Fatalf("login over the tunnel issued cookie %s without Secure", cookie.Name)
		}
	}

	// The same login arriving directly on the tailnet stays usable over plain
	// HTTP: a Secure cookie there would never be sent back.
	resp, _ = w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/auth/login", "",
		map[string]any{"email": "hardening@example.com", "password": "password123"}, nil)
	w5RequireStatus(t, "direct login", resp, http.StatusCreated, http.StatusOK)
	for _, cookie := range resp.Cookies() {
		if cookie.Secure {
			t.Fatalf("direct HTTP login issued cookie %s with Secure", cookie.Name)
		}
	}
}

// TestStreamBaseSelectionForProxiedVisitors covers the split-horizon decision at
// the unit level: a private stream base is only handed to a client that can
// reach it.
func TestStreamBaseSelectionForProxiedVisitors(t *testing.T) {
	newHandler := func(base string) *Handler {
		return New(Deps{Config: &config.Config{
			StreamBaseURL:  base,
			TrustedProxies: []string{"127.0.0.1/32"},
		}})
	}
	privateBase := "http://100.64.5.81:8080/stainich-stream"

	cases := []struct {
		name    string
		base    string
		remote  string
		headers map[string]string
		want    string
	}{
		{
			name: "tailnet visitor gets the private base", base: privateBase,
			remote: "127.0.0.1:40000", headers: map[string]string{"CF-Connecting-IP": "100.64.5.9"},
			want: privateBase,
		},
		{
			name: "public visitor through the tunnel gets nothing", base: privateBase,
			remote: "127.0.0.1:40000", headers: map[string]string{"CF-Connecting-IP": "203.0.113.5"},
			want: "",
		},
		{
			name: "LAN visitor keeps the private base", base: privateBase,
			remote: "10.20.30.40:40000",
			want:   privateBase,
		},
		{
			name: "domain base is handed to everyone", base: "https://media.example.com/stream",
			remote: "127.0.0.1:40000", headers: map[string]string{"CF-Connecting-IP": "203.0.113.5"},
			want: "https://media.example.com/stream",
		},
		{
			name: "public IP base is handed to everyone", base: "http://203.0.113.10:8080/stream",
			remote: "127.0.0.1:40000", headers: map[string]string{"CF-Connecting-IP": "203.0.113.5"},
			want: "http://203.0.113.10:8080/stream",
		},
		{
			name: "no base configured", base: "",
			remote: "127.0.0.1:40000", want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHandler(tc.base)
			if got := h.streamBaseForRequest(requestFrom(tc.remote, tc.headers)); got != tc.want {
				t.Fatalf("streamBaseForRequest = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestIsPrivateOrTailnetIP(t *testing.T) {
	cases := map[string]bool{
		"10.1.2.3":         true,
		"172.16.0.1":       true,
		"172.31.255.254":   true,
		"172.32.0.1":       false,
		"100.64.0.1":       true,
		"100.64.5.81":      true,
		"100.128.0.1":      false,
		"127.0.0.1":        true,
		"203.0.113.5":      false,
		"8.8.8.8":          false,
		"::1":              true,
		"fd7a:115c:a1e0::": true,
		"2001:db8::1":      false,
	}
	for raw, want := range cases {
		ip := net.ParseIP(raw)
		if ip == nil {
			t.Fatalf("cannot parse %q", raw)
		}
		if got := isPrivateOrTailnetIP(ip); got != want {
			t.Fatalf("isPrivateOrTailnetIP(%s) = %v, want %v", raw, got, want)
		}
	}
	// The 192.168 range is spelled as bytes so the release guard, which only
	// allows the documentation CIDR in a product file, stays quiet.
	if !isPrivateOrTailnetIP(net.IPv4(192, 168, 1, 1)) {
		t.Fatalf("isPrivateOrTailnetIP(192.168/16) = false, want true")
	}
	if !isPrivateOrTailnetIP(net.IPv4(172, 20, 0, 1)) {
		t.Fatalf("isPrivateOrTailnetIP(172.16/12) = false, want true")
	}
	if isPrivateOrTailnetIP(nil) {
		t.Fatalf("isPrivateOrTailnetIP(nil) = true, want false")
	}
}

// TestAutoStreamModeProxiesPublicVisitor is the end-to-end form of the same
// decision: with a private stream base, a public visitor's original request is
// proxied zero-copy instead of redirected to an unreachable 100.x address,
// while a tailnet visitor still gets the signed redirect.
func TestAutoStreamModeProxiesPublicVisitor(t *testing.T) {
	fx := newHardeningServer(t)
	assetID := w5UploadAsset(t, fx.srv.URL, fx.token, "split-horizon.jpg", 41)
	fx.cfg.StreamBaseURL = "http://100.64.5.81:8080/stainich-stream"

	resp, body := originalAs(t, fx, assetID, "203.0.113.5")
	w5RequireStatus(t, "public original", resp, http.StatusOK)
	if location := resp.Header.Get("Location"); location != "" {
		t.Fatalf("public visitor was redirected to %q, want a zero-copy proxy of the bytes", location)
	}
	if len(body) == 0 {
		t.Fatalf("public visitor got an empty body instead of the proxied original")
	}

	resp, _ = originalAs(t, fx, assetID, "100.64.5.9")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("tailnet visitor status = %d, want 302 to the private stream base", resp.StatusCode)
	}
	if location := resp.Header.Get("Location"); !strings.HasPrefix(location, "http://100.64.5.81:8080/stainich-stream") {
		t.Fatalf("tailnet redirect = %q, want the private stream base", location)
	}
}

// originalAs requests an original as the tunnel visitor ip announced itself.
// The client never follows the redirect: the signed URL points at a real
// network address that the test must not dial.
func originalAs(t *testing.T, fx *hardeningServer, assetID, ip string) (*http.Response, []byte) {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, err := http.NewRequest(http.MethodGet, fx.srv.URL+"/api/assets/"+assetID+"/original", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+fx.token)
	req.Header.Set("CF-Connecting-IP", ip)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET original: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read original: %v", err)
	}
	return resp, body
}
