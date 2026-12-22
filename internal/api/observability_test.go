package api

// Tests for the observability endpoints: the unauthenticated health probes and
// the gated Prometheus scrape. The gating tests drive Handler.ServeHTTP
// directly so the peer address and forwarding headers are exactly what the
// case under test needs — a real listener would always show its own address.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

// newObservabilityHandler builds a Handler on a real on-disk store, the shape
// newSearchTestServer uses minus the WebDAV stack the probes never touch.
func newObservabilityHandler(t *testing.T) (*Handler, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	h := New(Deps{Store: st})
	t.Cleanup(h.Close)
	return h, st
}

// doRequest drives one request through the handler with a chosen peer address
// and headers, and returns the recorded response.
func doRequest(t *testing.T, h *Handler, method, target, remoteAddr string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// metricValue parses the sample value of the first line starting with prefix.
func metricValue(t *testing.T, body, prefix string) int64 {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, prefix) {
			fields := strings.Fields(line)
			v, err := strconv.ParseInt(fields[len(fields)-1], 10, 64)
			if err != nil {
				t.Fatalf("metric line %q: bad value: %v", line, err)
			}
			return v
		}
	}
	t.Fatalf("metric %q not found in scrape:\n%s", prefix, body)
	return 0
}

// publicPeer is a documentation-range address (RFC 5737 TEST-NET-3): it routes
// nowhere, which is exactly what a stand-in for the public internet needs.
const publicPeer = "203.0.113.10:1234"

func TestHealthEndpoints(t *testing.T) {
	h, _ := newObservabilityHandler(t)
	for _, path := range []string{"/health", "/healthz"} {
		// Unauthenticated and from a public address: a probe must never need
		// credentials, or the tunnel couldn't ask it.
		rec := doRequest(t, h, http.MethodGet, path, publicPeer, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status = %d, want 200", path, rec.Code)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("GET %s: Cache-Control = %q, want no-store", path, cc)
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("GET %s: decode: %v", path, err)
		}
		if body["status"] != "ok" || body["db"] != "ok" {
			t.Errorf("GET %s: body = %v, want status ok / db ok", path, body)
		}
		if body["version"] != StainichVersion {
			t.Errorf("GET %s: version = %v, want %q", path, body["version"], StainichVersion)
		}
		if len(body) != 3 {
			t.Errorf("GET %s: body has %d keys, want exactly status/db/version: %v", path, len(body), body)
		}
	}
}

func TestHealthDuringMaintenance(t *testing.T) {
	h, st := newObservabilityHandler(t)
	if err := st.SetMeta(maintenanceMetaKey, "1"); err != nil {
		t.Fatalf("set maintenance: %v", err)
	}
	h.reloadMaintenance()
	if !h.maintenanceActive() {
		t.Fatal("maintenance mode did not engage")
	}

	// The probes stay up while the mode is on.
	for _, path := range []string{"/health", "/healthz"} {
		rec := doRequest(t, h, http.MethodGet, path, publicPeer, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s during maintenance: status = %d, want 200", path, rec.Code)
		}
	}
	// Ordinary traffic is refused, proving the mode is really on and the probe
	// answer above is the exemption, not a coincidence.
	rec := doRequest(t, h, http.MethodGet, "/api/albums", publicPeer, nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("GET /api/albums during maintenance: status = %d, want 503", rec.Code)
	}
}

func TestHealthDatabaseDown(t *testing.T) {
	// The store is closed mid-test on purpose, so it is built here rather than
	// through the helper whose cleanup would close it a second time.
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	h := New(Deps{Store: st})
	t.Cleanup(h.Close)
	if err := st.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	for _, path := range []string{"/health", "/healthz"} {
		rec := doRequest(t, h, http.MethodGet, path, publicPeer, nil)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("GET %s with closed DB: status = %d, want 503", path, rec.Code)
			continue
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("GET %s: decode: %v", path, err)
		}
		if body["status"] != "degraded" || body["db"] != "error" {
			t.Errorf("GET %s with closed DB: body = %v, want degraded / error", path, body)
		}
		if body["version"] != StainichVersion {
			t.Errorf("GET %s with closed DB: version = %v, want %q", path, body["version"], StainichVersion)
		}
	}
}

func TestHealthAndMetricsWithoutStore(t *testing.T) {
	// A handler built with no store must answer cleanly, not panic: the probe
	// reports the missing database, and the scrape stays shut.
	h := New(Deps{})
	t.Cleanup(h.Close)

	rec := doRequest(t, h, http.MethodGet, "/health", publicPeer, nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("GET /health without store: status = %d, want 503", rec.Code)
	}
	rec = doRequest(t, h, http.MethodGet, "/metrics", "127.0.0.1:1234", nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /metrics without store: status = %d, want 404", rec.Code)
	}

	// Even opened to local scrapes, the endpoint degrades instead of panicking.
	h.SetMetricsEnabled(true)
	rec = doRequest(t, h, http.MethodGet, "/metrics", "127.0.0.1:1234", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics without store, enabled: status = %d, want 200", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "stainich_up 1\n") {
		t.Errorf("scrape without store missing stainich_up:\n%s", rec.Body.String())
	}
}

// createAdminWithKey adds an admin user and returns its raw API key.
func createAdminWithKey(t *testing.T, st *store.Store, email string) (admin *store.User, key string) {
	t.Helper()
	admin, err := st.CreateUser(email, "Observability Admin", "password123", true, "")
	if err != nil {
		t.Fatalf("create admin: %v", err)
	}
	key, _, err = st.CreateAPIKey(admin.ID, "metrics", nil)
	if err != nil {
		t.Fatalf("create admin api key: %v", err)
	}
	return admin, key
}

func TestMetricsGatingDisabled(t *testing.T) {
	h, st := newObservabilityHandler(t)
	admin, adminKey := createAdminWithKey(t, st, "metrics-admin@example.com")
	user, err := st.CreateUser("metrics-user@example.com", "Observability User", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	userKey, _, err := st.CreateAPIKey(user.ID, "metrics", nil)
	if err != nil {
		t.Fatalf("create user api key: %v", err)
	}

	// Default is off: nobody without admin credentials gets in, not even from
	// loopback — the endpoint must not exist for a scanner.
	for _, peer := range []string{"127.0.0.1:1234", publicPeer} {
		rec := doRequest(t, h, http.MethodGet, "/metrics", peer, nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET /metrics unauthenticated from %s: status = %d, want 404", peer, rec.Code)
		}
	}
	rec := doRequest(t, h, http.MethodGet, "/metrics", "127.0.0.1:1234",
		map[string]string{"x-api-key": userKey})
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /metrics as non-admin: status = %d, want 404", rec.Code)
	}

	// A shared-link key resolves to the owning admin but must not count as admin
	// credentials: a link handed to a guest opens nothing.
	link := &store.SharedLink{UserID: admin.ID}
	if err := st.CreateSharedLink(link); err != nil {
		t.Fatalf("create shared link: %v", err)
	}
	rec = doRequest(t, h, http.MethodGet, "/metrics", publicPeer,
		map[string]string{"x-immich-share-key": link.Key})
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /metrics with admin's shared-link key: status = %d, want 404", rec.Code)
	}

	// Admin credentials pass from any address, on every channel authenticate
	// supports: API key, bearer token, session cookie.
	rec = doRequest(t, h, http.MethodGet, "/metrics", publicPeer,
		map[string]string{"x-api-key": adminKey})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics with admin api key: status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != metricsContentType {
		t.Errorf("Content-Type = %q, want %q", ct, metricsContentType)
	}

	token, _, err := st.CreateSession(admin.ID, "Web", "Unknown", "observability-test")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	rec = doRequest(t, h, http.MethodGet, "/metrics", publicPeer,
		map[string]string{"Authorization": "Bearer " + token})
	if rec.Code != http.StatusOK {
		t.Errorf("GET /metrics with admin bearer token: status = %d, want 200", rec.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.RemoteAddr = publicPeer
	req.AddCookie(&http.Cookie{Name: cookieAccessToken, Value: token})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Errorf("GET /metrics with admin session cookie: status = %d, want 200", rec.Code)
	}
}

func TestMetricsGatingEnabled(t *testing.T) {
	h, st := newObservabilityHandler(t)
	_, adminKey := createAdminWithKey(t, st, "metrics-admin@example.com")
	h.SetMetricsEnabled(true)

	// A direct loopback scrape needs no credentials once the operator opened it.
	for _, peer := range []string{"127.0.0.1:1234", "[::1]:1234"} {
		rec := doRequest(t, h, http.MethodGet, "/metrics", peer, nil)
		if rec.Code != http.StatusOK {
			t.Errorf("GET /metrics from loopback %s: status = %d, want 200", peer, rec.Code)
		}
	}

	// A public peer is refused even with the flag on.
	rec := doRequest(t, h, http.MethodGet, "/metrics", publicPeer, nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /metrics from public peer: status = %d, want 404", rec.Code)
	}

	// The tunnel case: cloudflared connects from loopback and names the real
	// visitor in forwarding headers. Any forwarding header at all disqualifies
	// the request, whatever it claims — a proxied public client must never scrape.
	for _, headers := range []map[string]string{
		{"X-Forwarded-For": "203.0.113.10"},
		{"CF-Connecting-IP": "203.0.113.10"},
		{"X-Real-IP": "203.0.113.10"},
		{"X-Forwarded-For": "127.0.0.1"},
	} {
		rec = doRequest(t, h, http.MethodGet, "/metrics", "127.0.0.1:1234", headers)
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET /metrics via loopback peer with %v: status = %d, want 404", headers, rec.Code)
		}
	}

	// Admin credentials still pass from any address while the flag is on.
	rec = doRequest(t, h, http.MethodGet, "/metrics", publicPeer,
		map[string]string{"x-api-key": adminKey})
	if rec.Code != http.StatusOK {
		t.Errorf("GET /metrics with admin api key from public peer: status = %d, want 200", rec.Code)
	}

	// The setter closes the local path again.
	h.SetMetricsEnabled(false)
	rec = doRequest(t, h, http.MethodGet, "/metrics", "127.0.0.1:1234", nil)
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /metrics from loopback after disabling: status = %d, want 404", rec.Code)
	}
}

// promSampleLine matches one Prometheus sample line: a metric name, optional
// labels, and a numeric value.
var promSampleLine = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*(\{[^}]*\})? [0-9]+$`)

func TestMetricsExposition(t *testing.T) {
	h, st := newObservabilityHandler(t)
	admin, adminKey := createAdminWithKey(t, st, "metrics-admin@example.com")

	// One live asset and one queued job, so the store-derived series have
	// non-zero values to report.
	w, hh := 1000, 1000
	asset := &store.Asset{
		ID: store.NewUUIDv4(), OwnerID: admin.ID, Type: "IMAGE",
		OriginalPath: "immich/library/metrics.jpg", OriginalFileName: "metrics.jpg",
		OriginalMimeType: "image/jpeg", Checksum: "sum", SizeBytes: 10,
		FileCreatedAt: time.Now(), LocalDateTime: time.Now(),
		CreatedAt: time.Now(), UpdatedAt: time.Now(), UpdateID: store.NewUpdateID(),
		Width: &w, Height: &hh, Visibility: "timeline",
	}
	if err := st.UpsertAsset(asset); err != nil {
		t.Fatalf("upsert asset: %v", err)
	}
	if err := st.EnqueueJob("face", asset.ID); err != nil {
		t.Fatalf("enqueue job: %v", err)
	}

	rec := doRequest(t, h, http.MethodGet, "/metrics", publicPeer,
		map[string]string{"x-api-key": adminKey})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics: status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != metricsContentType {
		t.Errorf("Content-Type = %q, want %q", ct, metricsContentType)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", cc)
	}
	body := rec.Body.String()

	wantLines := []string{
		"# TYPE stainich_up gauge\n",
		"stainich_up 1\n",
		"# TYPE stainich_info gauge\n",
		fmt.Sprintf("stainich_info{version=%q,immich_api=%q,feature_level=%q} 1\n",
			StainichVersion,
			fmt.Sprintf("%d.%d.%d", ImmichMajor, ImmichMinor, ImmichPatch),
			strconv.Itoa(ImmichFeatureLevel)),
		"# TYPE stainich_users_total gauge\n",
		"stainich_users_total 1\n",
		"# TYPE stainich_assets_total gauge\n",
		"stainich_assets_total 1\n",
		"# TYPE stainich_db_size_bytes gauge\n",
		"# TYPE stainich_jobs gauge\n",
		"stainich_jobs{type=\"face\",status=\"queued\"} 1\n",
		"stainich_jobs{type=\"face\",status=\"claimed\"} 0\n",
		"# TYPE stainich_http_requests_in_flight gauge\n",
		"# TYPE stainich_http_requests_total counter\n",
		"stainich_http_requests_total{status_class=\"2xx\"} ",
		"stainich_http_requests_total{status_class=\"3xx\"} ",
		"stainich_http_requests_total{status_class=\"4xx\"} ",
		"stainich_http_requests_total{status_class=\"5xx\"} ",
		"# TYPE go_goroutines gauge\n",
		"# TYPE go_memstats_alloc_bytes gauge\n",
		"# TYPE go_memstats_heap_inuse_bytes gauge\n",
		"# TYPE go_memstats_sys_bytes gauge\n",
	}
	for _, want := range wantLines {
		if !strings.Contains(body, want) {
			t.Errorf("scrape missing %q", want)
		}
	}
	for _, line := range strings.Split(body, "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !promSampleLine.MatchString(line) {
			t.Errorf("invalid Prometheus sample line: %q", line)
		}
	}

	if v := metricValue(t, body, "stainich_db_size_bytes "); v <= 0 {
		t.Errorf("stainich_db_size_bytes = %d, want > 0 for an on-disk store", v)
	}
	// The scrape counts itself as in flight, so the gauge is never zero here.
	if v := metricValue(t, body, "stainich_http_requests_in_flight "); v < 1 {
		t.Errorf("stainich_http_requests_in_flight = %d, want >= 1 during the scrape", v)
	}
	if v := metricValue(t, body, "go_goroutines "); v < 1 {
		t.Errorf("go_goroutines = %d, want >= 1", v)
	}
	for _, name := range []string{"go_memstats_alloc_bytes ", "go_memstats_heap_inuse_bytes ", "go_memstats_sys_bytes "} {
		if v := metricValue(t, body, name); v <= 0 {
			t.Errorf("%s = %d, want > 0", strings.TrimSpace(name), v)
		}
	}
}

func TestPromLabelValueEscaping(t *testing.T) {
	// Backslash, double quote and line feed are the characters the exposition
	// format reserves inside a quoted label value.
	got := promLabelValue("a\"b\\c\nd")
	want := `a\"b\\c\nd`
	if got != want {
		t.Errorf("promLabelValue = %q, want %q", got, want)
	}
	if plain := promLabelValue("face"); plain != "face" {
		t.Errorf("promLabelValue(plain) = %q, want unchanged", plain)
	}
}

func TestHTTPStatusClassCounters(t *testing.T) {
	h, st := newObservabilityHandler(t)
	_, adminKey := createAdminWithKey(t, st, "metrics-admin@example.com")

	get := func(target string, headers map[string]string) int {
		t.Helper()
		return doRequest(t, h, http.MethodGet, target, publicPeer, headers).Code
	}

	// Two 2xx: the unauthenticated ping and the health probe.
	if code := get("/api/server/ping", nil); code != http.StatusOK {
		t.Fatalf("GET /api/server/ping: status = %d, want 200", code)
	}
	if code := get("/health", nil); code != http.StatusOK {
		t.Fatalf("GET /health: status = %d, want 200", code)
	}
	// Two 4xx: the gated scrape and an admin route without credentials.
	if code := get("/metrics", nil); code != http.StatusNotFound {
		t.Fatalf("GET /metrics unauthenticated: status = %d, want 404", code)
	}
	if code := get("/api/admin/users", nil); code != http.StatusUnauthorized {
		t.Fatalf("GET /api/admin/users unauthenticated: status = %d, want 401", code)
	}
	// One 5xx: maintenance mode refuses an ordinary route.
	if err := st.SetMeta(maintenanceMetaKey, "1"); err != nil {
		t.Fatalf("set maintenance: %v", err)
	}
	h.reloadMaintenance()
	if code := get("/api/albums", nil); code != http.StatusServiceUnavailable {
		t.Fatalf("GET /api/albums during maintenance: status = %d, want 503", code)
	}
	if err := st.SetMeta(maintenanceMetaKey, "0"); err != nil {
		t.Fatalf("clear maintenance: %v", err)
	}
	h.reloadMaintenance()

	// The scrape renders before its own request is recorded, so the totals are
	// exactly the requests above.
	rec := doRequest(t, h, http.MethodGet, "/metrics", publicPeer,
		map[string]string{"x-api-key": adminKey})
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics: status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	for class, want := range map[string]int64{"2xx": 2, "3xx": 0, "4xx": 2, "5xx": 1} {
		prefix := "stainich_http_requests_total{status_class=\"" + class + "\"} "
		if v := metricValue(t, body, prefix); v != want {
			t.Errorf("%s = %d, want %d", strings.TrimSpace(prefix), v, want)
		}
	}
	if v := metricValue(t, body, "stainich_http_requests_in_flight "); v < 1 {
		t.Errorf("stainich_http_requests_in_flight = %d, want >= 1 during the scrape", v)
	}
}
