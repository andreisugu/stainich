package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestRouteRegistration guards the ServeMux table. net/http panics on
// overlapping patterns that are not strictly more specific than each other,
// which would crash the process before the listener ever starts.
func TestRouteRegistration(t *testing.T) {
	defer func() {
		if rec := recover(); rec != nil {
			t.Fatalf("registerRoutes panicked: %v", rec)
		}
	}()
	if New(Deps{}) == nil {
		t.Fatal("New returned a nil handler")
	}
}

// TestAssetSubresourceRouting covers the paths that share the wildcard asset
// pattern. Without a store every handler they reach answers 401, so a 404 means
// the request was dispatched to the fallback instead of the intended handler.
func TestAssetSubresourceRouting(t *testing.T) {
	h := New(Deps{})
	cases := []struct {
		target string
		want   int
	}{
		{"/api/assets/device/device-1", http.StatusUnauthorized},
		{"/api/assets/abc/thumbnail", http.StatusUnauthorized},
		{"/api/assets/abc/original", http.StatusUnauthorized},
		{"/api/assets/abc/video/playback", http.StatusUnauthorized},
		{"/api/assets/abc/not-a-subresource", http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.target, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.target, nil))
			if rec.Code != tc.want {
				t.Fatalf("GET %s: status = %d, want %d", tc.target, rec.Code, tc.want)
			}
		})
	}
}
