package api

// Credentialed CORS. Reflecting any Origin together with
// Access-Control-Allow-Credentials let a third-party page read authenticated
// responses with the visitor's cookies. These tests pin the allowlist, the two
// same-origin shapes (plain HTTP and a TLS-terminating proxy) and the refusal
// that must leave the browser without a usable answer.

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/andreisugu/stainich/internal/config"
)

// corsProbe sends one request through the handler and returns the recorder, so
// a test can read the headers exactly as the browser would.
func corsProbe(t *testing.T, h *Handler, method, origin, host, remoteAddr string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "/api/server/ping", nil)
	req.RemoteAddr = remoteAddr
	if host != "" {
		req.Host = host
	}
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func newCORSHandler(t *testing.T, cfg *config.Config) *Handler {
	t.Helper()
	return New(Deps{Config: cfg})
}

func TestCORSAllowsConfiguredOrigin(t *testing.T) {
	h := newCORSHandler(t, &config.Config{
		AllowedOrigins: []string{"  https://App.Example.com/  "},
	})
	rec := corsProbe(t, h, http.MethodGet, "https://app.example.com", "pics.example.com", "203.0.113.5:1234", nil)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want the allowed origin echoed", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Fatalf("Access-Control-Allow-Credentials = %q, want true for an allowed origin", got)
	}
	if got := rec.Header().Values("Vary"); len(got) == 0 || got[0] != "Origin" {
		t.Fatalf("Vary = %v, want Origin", got)
	}
}

func TestCORSPublicURLOriginIsAllowed(t *testing.T) {
	h := newCORSHandler(t, &config.Config{PublicURL: "https://pics.example.com/"})
	rec := corsProbe(t, h, http.MethodGet, "https://pics.example.com", "127.0.0.1:2283", "203.0.113.5:1234", nil)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://pics.example.com" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want the public_url origin", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
		t.Fatalf("Access-Control-Allow-Credentials = %q, want true", got)
	}
}

// TestCORSSameOrigin covers both same-origin shapes: a direct HTTP visit and a
// visit that arrived over TLS at a trusted proxy, which is what the tunnel does.
func TestCORSSameOrigin(t *testing.T) {
	t.Run("http", func(t *testing.T) {
		h := newCORSHandler(t, &config.Config{})
		rec := corsProbe(t, h, http.MethodGet, "http://pics.example.com", "pics.example.com", "203.0.113.5:1234", nil)
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "http://pics.example.com" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want the request's own origin", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
			t.Fatalf("Access-Control-Allow-Credentials = %q, want true", got)
		}
	})

	t.Run("proxied https", func(t *testing.T) {
		h := newCORSHandler(t, &config.Config{TrustedProxies: []string{"127.0.0.1/32"}})
		rec := corsProbe(t, h, http.MethodGet, "https://pics.example.com", "pics.example.com", "127.0.0.1:40000",
			map[string]string{"X-Forwarded-Proto": "https"})
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://pics.example.com" {
			t.Fatalf("Access-Control-Allow-Origin = %q, want the proxied https origin", got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
			t.Fatalf("Access-Control-Allow-Credentials = %q, want true", got)
		}
	})
}

// TestCORSRejectsArbitraryOrigin is the defect: any origin used to be echoed
// back with credentials enabled. A refused origin must get neither header, so
// the browser lets the page see nothing.
func TestCORSRejectsArbitraryOrigin(t *testing.T) {
	h := newCORSHandler(t, &config.Config{
		AllowedOrigins: []string{"https://app.example.com"},
		PublicURL:      "https://pics.example.com",
	})
	for _, method := range []string{http.MethodGet, http.MethodOptions} {
		rec := corsProbe(t, h, method, "https://evil.example", "pics.example.com", "203.0.113.5:1234", nil)
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Fatalf("%s from a foreign origin = %q, want no Access-Control-Allow-Origin", method, got)
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Fatalf("%s from a foreign origin = %q, want no Access-Control-Allow-Credentials", method, got)
		}
		if got := rec.Header().Values("Vary"); len(got) == 0 || got[0] != "Origin" {
			t.Fatalf("%s Vary = %v, want Origin so a cache cannot serve the refusal to an allowed origin", method, got)
		}
		if method == http.MethodOptions && rec.Code != http.StatusNoContent {
			t.Fatalf("preflight status = %d, want 204", rec.Code)
		}
	}
}

// TestCORSNoOriginKeepsWildcard: non-browser clients send no Origin and get the
// credential-free wildcard they always got.
func TestCORSNoOriginKeepsWildcard(t *testing.T) {
	h := newCORSHandler(t, &config.Config{})
	rec := corsProbe(t, h, http.MethodGet, "", "pics.example.com", "203.0.113.5:1234", nil)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want *", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "" {
		t.Fatalf("Access-Control-Allow-Credentials = %q, want it absent for the wildcard", got)
	}
	if got := rec.Header().Values("Vary"); len(got) != 0 {
		t.Fatalf("Vary = %v, want none when no Origin was sent", got)
	}
}
