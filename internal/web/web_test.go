package web

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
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
	// Cloudflare Rocket Loader rewrites <script src> to a made-up type attribute,
	// which the strict script-src CSP then blocks: the page renders and never
	// boots. data-cfasync="false" is the documented opt-out, and it has to be on
	// every script tag Stainich ships.
	for _, tag := range []string{
		`<script data-cfasync="false" src="/thumbhash.js" defer></script>`,
		`<script data-cfasync="false" src="/app.js" defer></script>`,
	} {
		if !strings.Contains(body, tag) {
			t.Errorf("GET /: body missing %q", tag)
		}
	}
}

// TestManifestWebmanifest pins the PWA manifest: served as its own asset with
// a manifest content type (never the SPA shell), valid JSON, and the fields
// the install prompt reads.
func TestManifestWebmanifest(t *testing.T) {
	rec := request(t, Handler(), http.MethodGet, "/manifest.webmanifest")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /manifest.webmanifest: status = %d, want 200", rec.Code)
	}
	ct := rec.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "application/manifest+json") && !strings.HasPrefix(ct, "application/json") {
		t.Errorf("GET /manifest.webmanifest: content-type = %q, want application/manifest+json", ct)
	}
	if strings.Contains(rec.Body.String(), `id="app"`) {
		t.Fatal("GET /manifest.webmanifest: served the SPA shell instead of the manifest")
	}
	var manifest struct {
		Name      string `json:"name"`
		ShortName string `json:"short_name"`
		Display   string `json:"display"`
		StartURL  string `json:"start_url"`
		Icons     []struct {
			Src     string `json:"src"`
			Sizes   string `json:"sizes"`
			Type    string `json:"type"`
			Purpose string `json:"purpose"`
		} `json:"icons"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("GET /manifest.webmanifest: invalid JSON: %v", err)
	}
	if manifest.Name != "Stainich" {
		t.Errorf("manifest name = %q, want %q", manifest.Name, "Stainich")
	}
	if manifest.Display != "standalone" {
		t.Errorf("manifest display = %q, want %q", manifest.Display, "standalone")
	}
	if len(manifest.Icons) != 1 || manifest.Icons[0].Src != "/icon.svg" || manifest.Icons[0].Purpose != "any maskable" {
		t.Errorf("manifest icons = %+v, want a single /icon.svg any-maskable entry", manifest.Icons)
	}
}

func TestIconSVG(t *testing.T) {
	rec := request(t, Handler(), http.MethodGet, "/icon.svg")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /icon.svg: status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "image/svg+xml") {
		t.Errorf("GET /icon.svg: content-type = %q, want image/svg+xml", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "<svg") {
		t.Errorf("GET /icon.svg: body missing <svg")
	}
	if strings.Contains(body, `id="app"`) {
		t.Error("GET /icon.svg: served the SPA shell instead of the icon")
	}
}

func TestIndexDeclaresManifestAndColorScheme(t *testing.T) {
	rec := request(t, Handler(), http.MethodGet, "/")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /: status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`rel="manifest" href="/manifest.webmanifest"`,
		`rel="apple-touch-icon" href="/icon.svg"`,
		`name="color-scheme" content="dark light"`,
		`name="theme-color"`,
	} {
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
	// Every client route in static/app.js: a hard refresh or a shared deep link
	// has to come back as the SPA shell, scripts and all.
	targets := []string{
		"/albums/123",
		"/people/123",
		"/share/test-key",
		"/search",
		"/favorites",
		"/trash",
		"/admin",
		"/login",
		"/memories",
		"/archive",
	}
	for _, target := range targets {
		t.Run(target, func(t *testing.T) {
			rec := request(t, Handler(), http.MethodGet, target)
			if rec.Code != http.StatusOK {
				t.Fatalf("GET %s: status = %d, want 200", target, rec.Code)
			}
			if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
				t.Errorf("GET %s: content-type = %q, want text/html", target, ct)
			}
			body := rec.Body.String()
			if !strings.Contains(body, `id="app"`) {
				t.Errorf("GET %s: body is not the SPA shell", target)
			}
			// Rocket Loader rewrites <script src> unless every tag opts out, and
			// the strict script-src CSP then blocks the rewritten type.
			if !strings.Contains(body, `data-cfasync="false"`) {
				t.Errorf("GET %s: body is missing data-cfasync=\"false\"", target)
			}
			if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
				t.Errorf("GET %s: cache-control = %q, want no-cache", target, cc)
			}
		})
	}
}

// appJSGzipBudget caps the compressed UI payload. The whole single-page app is
// fetched before the first photo appears on a phone link, so the number is a
// test rather than a comment.
const appJSGzipBudget = 45 * 1024

func TestAppJSGzipStaysUnderBudget(t *testing.T) {
	rec := getWithHeader(t, Handler(), http.MethodGet, "/app.js", "Accept-Encoding", "gzip")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d, want 200", rec.Code)
	}
	if enc := rec.Header().Get("Content-Encoding"); enc != "gzip" {
		t.Fatalf("GET /app.js: content-encoding = %q, want gzip", enc)
	}
	size := rec.Body.Len()
	t.Logf("app.js gzip = %d bytes (budget %d)", size, appJSGzipBudget)
	if size == 0 {
		t.Fatal("GET /app.js: empty gzip body")
	}
	if size > appJSGzipBudget {
		t.Fatalf("app.js gzip = %d bytes, over the %d-byte budget", size, appJSGzipBudget)
	}
}

// TestAppJSHasNoHTMLSinksOrEval guards the zero-XSS design: the client builds
// every node with createElement and textContent, so no string ever reaches the
// DOM as markup and nothing is evaluated at runtime.
func TestAppJSHasNoHTMLSinksOrEval(t *testing.T) {
	body := request(t, Handler(), http.MethodGet, "/app.js").Body.String()
	if body == "" {
		t.Fatal("GET /app.js: empty body")
	}
	for _, banned := range []string{
		"innerHTML",
		"outerHTML",
		"insertAdjacentHTML",
		"document.write",
		"eval(",
		"new Function",
	} {
		if strings.Contains(body, banned) {
			t.Errorf("GET /app.js: contains %q, which the strict CSP and the zero-XSS design forbid", banned)
		}
	}
	for _, required := range []string{
		// The share page has to keep these constants: album links put their
		// assets on album.assets, and the unlock flow posts the key + password.
		"link.album.assets",
		"/shared-links/login",
		"sharePassword",
	} {
		if !strings.Contains(body, required) {
			t.Errorf("GET /app.js: missing %q", required)
		}
	}
}

// TestAppJSHandlesPinnedAlbumsAndSparseSearch pins the client half of the v4
// contract: album pinning is read from isPinned, the toggle is a PATCH on the
// album, and the search feed follows nextCursor because v4 stopped sending
// nextPage, total, albums and facets.
func TestAppJSHandlesPinnedAlbumsAndSparseSearch(t *testing.T) {
	body := request(t, Handler(), http.MethodGet, "/app.js").Body.String()
	for _, want := range []string{
		"isPinned",
		"album-pin",
		"pin-toggle",
		"nextCursor",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("GET /app.js: missing %q", want)
		}
	}
}

func TestUnknownAssetIsNotFound(t *testing.T) {
	rec := request(t, Handler(), http.MethodGet, "/nope.png")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /nope.png: status = %d, want 404", rec.Code)
	}
}

func TestArchiveRouteServesSPA(t *testing.T) {
	rec := request(t, Handler(), http.MethodGet, "/archive")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /archive: status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("GET /archive: content-type = %q, want text/html", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-cache" {
		t.Errorf("GET /archive: cache-control = %q, want no-cache", cc)
	}
	if !strings.Contains(rec.Body.String(), `id="app"`) {
		t.Error("GET /archive: body is not the SPA shell")
	}
}

func TestAssetETagIsStrongAndStable(t *testing.T) {
	h := Handler()
	first := request(t, h, http.MethodGet, "/app.js").Header().Get("ETag")
	second := request(t, h, http.MethodGet, "/app.js").Header().Get("ETag")
	if first == "" {
		t.Fatal("GET /app.js: missing ETag")
	}
	if first != second {
		t.Fatalf("ETag not stable: %q vs %q", first, second)
	}
	if strings.HasPrefix(first, "W/") {
		t.Fatalf("ETag %q is weak, want strong", first)
	}
	if len(first) < 2 || !strings.HasPrefix(first, `"`) || !strings.HasSuffix(first, `"`) {
		t.Fatalf("ETag %q is not a quoted string", first)
	}
}

func TestConditionalGetReturnsNotModified(t *testing.T) {
	h := Handler()
	etag := request(t, h, http.MethodGet, "/app.js").Header().Get("ETag")
	if etag == "" {
		t.Fatal("GET /app.js: missing ETag")
	}
	cases := []struct {
		name   string
		header string
		want   int
	}{
		{"exact", etag, http.StatusNotModified},
		{"weak", "W/" + etag, http.StatusNotModified},
		{"list", `"other", ` + etag, http.StatusNotModified},
		{"star", "*", http.StatusNotModified},
		{"mismatch", `"0000000000000000000000000000000"`, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/app.js", nil)
			req.Header.Set("If-None-Match", tc.header)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("If-None-Match %q: status = %d, want %d", tc.header, rec.Code, tc.want)
			}
			if tc.want == http.StatusNotModified {
				if rec.Body.Len() != 0 {
					t.Errorf("If-None-Match %q: body = %d bytes, want 0", tc.header, rec.Body.Len())
				}
				if got := rec.Header().Get("ETag"); got != etag {
					t.Errorf("304 ETag = %q, want %q", got, etag)
				}
			}
		})
	}
}

func getWithHeader(t *testing.T, h http.Handler, method, target, name, value string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	req.Header.Set(name, value)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestGzipNegotiationRoundTrips(t *testing.T) {
	h := Handler()
	plain := request(t, h, http.MethodGet, "/app.js")
	if plain.Code != http.StatusOK {
		t.Fatalf("plain GET: status = %d", plain.Code)
	}
	if enc := plain.Header().Get("Content-Encoding"); enc != "" {
		t.Fatalf("plain GET: content-encoding = %q, want empty", enc)
	}

	zipped := getWithHeader(t, h, http.MethodGet, "/app.js", "Accept-Encoding", "gzip")
	if zipped.Code != http.StatusOK {
		t.Fatalf("gzip GET: status = %d", zipped.Code)
	}
	if enc := zipped.Header().Get("Content-Encoding"); enc != "gzip" {
		t.Fatalf("gzip GET: content-encoding = %q, want gzip", enc)
	}
	if vary := zipped.Header().Get("Vary"); vary != "Accept-Encoding" {
		t.Fatalf("gzip GET: vary = %q, want Accept-Encoding", vary)
	}
	if zipped.Body.Len() >= plain.Body.Len() {
		t.Fatalf("gzip payload = %d bytes, want smaller than %d", zipped.Body.Len(), plain.Body.Len())
	}
	if got := zipped.Header().Get("Content-Length"); got != strconv.Itoa(zipped.Body.Len()) {
		t.Fatalf("gzip GET: content-length = %q, want %d", got, zipped.Body.Len())
	}

	zr, err := gzip.NewReader(bytes.NewReader(zipped.Body.Bytes()))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer zr.Close()
	unpacked, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	if !bytes.Equal(unpacked, plain.Body.Bytes()) {
		t.Fatalf("gunzipped body differs: %d vs %d bytes", len(unpacked), plain.Body.Len())
	}
}

func TestGzipRejectedWhenQualityZero(t *testing.T) {
	rec := getWithHeader(t, Handler(), http.MethodGet, "/app.js", "Accept-Encoding", "gzip;q=0")
	if enc := rec.Header().Get("Content-Encoding"); enc != "" {
		t.Fatalf("gzip;q=0: content-encoding = %q, want empty", enc)
	}
	plain := request(t, Handler(), http.MethodGet, "/app.js")
	if rec.Body.Len() != plain.Body.Len() {
		t.Fatalf("gzip;q=0 body = %d bytes, want %d", rec.Body.Len(), plain.Body.Len())
	}
	if !bytes.Equal(rec.Body.Bytes(), plain.Body.Bytes()) {
		t.Fatal("gzip;q=0 body is not the uncompressed asset")
	}
}

func TestHeadReportsLengthWithoutBody(t *testing.T) {
	h := Handler()
	for _, encoding := range []string{"", "gzip"} {
		req := httptest.NewRequest(http.MethodHead, "/app.js", nil)
		if encoding != "" {
			req.Header.Set("Accept-Encoding", encoding)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("HEAD (accept-encoding=%q): status = %d, want 200", encoding, rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("HEAD (accept-encoding=%q): body = %d bytes, want 0", encoding, rec.Body.Len())
		}
		length, err := strconv.Atoi(rec.Header().Get("Content-Length"))
		if err != nil || length <= 0 {
			t.Fatalf("HEAD (accept-encoding=%q): content-length = %q", encoding, rec.Header().Get("Content-Length"))
		}

		get := httptest.NewRequest(http.MethodGet, "/app.js", nil)
		if encoding != "" {
			get.Header.Set("Accept-Encoding", encoding)
		}
		recGet := httptest.NewRecorder()
		h.ServeHTTP(recGet, get)
		if length != recGet.Body.Len() {
			t.Errorf("HEAD (accept-encoding=%q): content-length = %d, GET body = %d", encoding, length, recGet.Body.Len())
		}
		if enc := rec.Header().Get("Content-Encoding"); enc != recGet.Header().Get("Content-Encoding") {
			t.Errorf("HEAD content-encoding = %q, GET = %q", enc, recGet.Header().Get("Content-Encoding"))
		}
	}
}
