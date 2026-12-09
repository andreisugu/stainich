package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func request(t *testing.T, h http.Handler, method, target string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestIndex(t *testing.T) {
	rec := request(t, Handler(), http.MethodGet, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /: status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Fatalf("GET /: content-type = %q, want text/html", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("GET /: cache-control = %q, want no-cache", cc)
	}
	body := rec.Body.String()
	for _, want := range []string{`id="app"`, "/app.js", "/app.css"} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /: body missing %q", want)
		}
	}
}

func TestStaticScriptsAndStyles(t *testing.T) {
	cases := []struct {
		path      string
		mediaType string
		marker    string
	}{
		{"/app.js", "javascript", "use strict"},
		{"/app.css", "text/css", "--accent"},
		{"/thumbhash.js", "javascript", "thumbHashToDataURL"},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			rec := request(t, Handler(), http.MethodGet, tc.path)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s: status = %d, want 200", tc.path, rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, tc.mediaType) {
				t.Errorf("GET %s: content-type = %q, want %q", tc.path, ct, tc.mediaType)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=3600" {
				t.Errorf("GET %s: cache-control = %q, want public, max-age=3600", tc.path, cc)
			}
			if !strings.Contains(rec.Body.String(), tc.marker) {
				t.Errorf("GET %s: body missing %q", tc.path, tc.marker)
			}
		})
	}
}

func TestSPAFallback(t *testing.T) {
	for _, target := range []string{"/albums/123", "/people/abc", "/share/key", "/search", "/favorites", "/trash", "/admin"} {
		t.Run(target, func(t *testing.T) {
			rec := request(t, Handler(), http.MethodGet, target)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s: status = %d, want 200", target, rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
				t.Errorf("GET %s: content-type = %q, want text/html", target, ct)
			}
			if !strings.Contains(rec.Body.String(), `id="app"`) {
				t.Errorf("GET %s: body is not the SPA shell", target)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
				t.Errorf("GET %s: cache-control = %q, want no-cache", target, cc)
			}
		})
	}
}

func TestUnknownAssetIsNotFound(t *testing.T) {
	rec := request(t, Handler(), http.MethodGet, "/nope.png")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /nope.png: status = %d, want 404", rec.Code)
	}
}
