package api

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

// Observability endpoints: unauthenticated health probes (/health, /healthz)
// and a zero-dependency Prometheus scrape (/metrics) written directly in the
// text exposition format, so go.mod never grows for a monitoring endpoint.
//
// The per-handler state — the /metrics gate and the HTTP request counters —
// hangs off the route mux (see routeMux in handler.go), which New creates once
// per Handler. Every counter is atomic: the request hot path takes no lock and
// allocates nothing, and the store and runtime are only read when /metrics is
// actually scraped. There are no background goroutines.

// metricsContentType is the Prometheus text exposition format version 0.0.4.
const metricsContentType = "text/plain; version=0.0.4; charset=utf-8"

// observabilityState is one handler's metrics state: the /metrics gate and the
// HTTP request counters. All fields are atomic so serving a request never
// blocks on another request's accounting.
type observabilityState struct {
	metricsEnabled atomic.Bool
	inFlight       atomic.Int64
	requests2xx    atomic.Uint64
	requests3xx    atomic.Uint64
	requests4xx    atomic.Uint64
	requests5xx    atomic.Uint64
}

// obsState returns this handler's observability state, or nil when the handler
// was built without a mux.
func (h *Handler) obsState() *observabilityState {
	if h == nil || h.mux == nil {
		return nil
	}
	return &h.mux.obs
}

// SetMetricsEnabled turns the unauthenticated local-scrape path of /metrics on
// or off. Admin credentials always pass regardless of the flag; the flag only
// decides whether a direct loopback scrape without credentials is allowed. The
// default is off, so a public tunnel never leaks runtime metrics by accident.
func (h *Handler) SetMetricsEnabled(enabled bool) {
	if obs := h.obsState(); obs != nil {
		obs.metricsEnabled.Store(enabled)
	}
}

// metricsEnabled reports whether the unauthenticated local-scrape path of
// /metrics is open.
func (h *Handler) metricsEnabled() bool {
	obs := h.obsState()
	return obs != nil && obs.metricsEnabled.Load()
}

// recordStatus adds one completed request to its status-class counter. A
// handler that wrote nothing at all answered an implicit 200.
func (o *observabilityState) recordStatus(status int) {
	if status == 0 {
		status = http.StatusOK
	}
	switch {
	case status < 300:
		// The only sub-200 final status is 101 Switching Protocols, which this
		// polling-only server never sends.
		o.requests2xx.Add(1)
	case status < 400:
		o.requests3xx.Add(1)
	case status < 500:
		o.requests4xx.Add(1)
	default:
		o.requests5xx.Add(1)
	}
}

// statusRecorder captures the final status code a handler writes so the
// status-class counters can count it. It forwards Flush and Unwrap so streaming
// responses and http.ResponseController keep working through the wrap.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

// statusRecorderPool recycles the recorders so wrapping a request allocates
// nothing in steady state, the same way gzipWriterPool recycles compressors.
var statusRecorderPool = sync.Pool{New: func() any { return new(statusRecorder) }}

func acquireStatusRecorder(w http.ResponseWriter) *statusRecorder {
	s := statusRecorderPool.Get().(*statusRecorder)
	s.ResponseWriter = w
	s.status = 0
	return s
}

func releaseStatusRecorder(s *statusRecorder) {
	s.ResponseWriter = nil
	s.status = 0
	statusRecorderPool.Put(s)
}

func (s *statusRecorder) WriteHeader(code int) {
	// An informational status is not the final one; keep waiting for the real
	// one, exactly like the gzip wrapper does.
	if code >= 100 && code < 200 && code != http.StatusSwitchingProtocols {
		s.ResponseWriter.WriteHeader(code)
		return
	}
	if s.status == 0 {
		s.status = code
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(p)
}

func (s *statusRecorder) Flush() {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	if f, ok := s.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the real writer through the wrap.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// healthResponse is the /health and /healthz payload.
type healthResponse struct {
	Status  string `json:"status"`
	DB      string `json:"db"`
	Version string `json:"version"`
}

// handleHealth serves GET /health and /healthz, the unauthenticated probe a
// load balancer, tunnel or uptime check asks. It stays reachable while
// maintenance mode is on (see maintenanceExempt) — that is exactly when a probe
// matters — and answers 503 the moment the database stops responding, so a
// proxy stops routing to a half-dead process.
func (h *Handler) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	resp := healthResponse{Status: "ok", DB: "ok", Version: StainichVersion}
	status := http.StatusOK
	// CountUsers is the lightweight read-only check: one COUNT(*) over the
	// users table, which is tiny next to the asset library.
	if h.st == nil {
		resp.DB = "error"
	} else if _, err := h.st.CountUsers(); err != nil {
		resp.DB = "error"
	}
	if resp.DB != "ok" {
		resp.Status = "degraded"
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, resp)
}

// handleMetrics serves the Prometheus scrape. Access is safe by default: an
// authenticated admin always passes; anyone else needs the metrics flag and a
// direct loopback scrape. Everything else gets the same 404 an unknown path
// gets, so a scanner probing a public tunnel learns nothing about the endpoint.
func (h *Handler) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if !h.metricsAllowed(r) {
		writeError(w, http.StatusNotFound, "Not found")
		return
	}
	w.Header().Set("Content-Type", metricsContentType)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, h.renderMetrics())
}

// metricsAllowed reports whether the request may read /metrics: an
// authenticated admin from anywhere, or — only when the operator enabled it —
// a direct local scrape.
func (h *Handler) metricsAllowed(r *http.Request) bool {
	if h.metricsAdmin(r) {
		return true
	}
	return h.metricsEnabled() && isDirectLocalScrape(r)
}

// metricsAdmin reports whether the request carries admin credentials (API key,
// bearer token or session cookie). Shared-link keys never count: a link handed
// to a guest must not open the metrics of the admin who created it.
func (h *Handler) metricsAdmin(r *http.Request) bool {
	auth, err := h.authenticate(r)
	if err != nil || auth == nil || auth.User == nil || auth.IsSharedLink() {
		return false
	}
	return auth.User.IsAdmin
}

// isDirectLocalScrape reports whether the request came straight from this
// host: a loopback peer and no forwarding headers at all.
//
// The header check is what keeps a public tunnel out. cloudflared also connects
// from 127.0.0.1 and names the real visitor in CF-Connecting-IP and
// X-Forwarded-For, and so does any other local reverse proxy. Resolving the
// client through clientIP alone would not be enough — when the tunnel is not in
// trusted_proxies the peer address wins and a public request would look like a
// local scrape. Any forwarding header therefore disqualifies the request, and
// only a header-less loopback peer counts.
func isDirectLocalScrape(r *http.Request) bool {
	peer := hostIP(r.RemoteAddr)
	if peer == nil || !peer.IsLoopback() {
		return false
	}
	return r.Header.Get("X-Forwarded-For") == "" &&
		r.Header.Get("CF-Connecting-IP") == "" &&
		r.Header.Get("X-Real-IP") == ""
}

// promLabelEscaper escapes the three characters the exposition format reserves
// inside a quoted label value: backslash, double quote and line feed.
var promLabelEscaper = strings.NewReplacer(
	`\`, `\\`,
	`"`, `\"`,
	"\n", `\n`,
)

// promLabelValue escapes one label value for the Prometheus text format.
func promLabelValue(s string) string { return promLabelEscaper.Replace(s) }

// renderMetrics builds the whole scrape as one string. Store and runtime
// readings happen here and nowhere else, so an idle server pays nothing for
// them; a series whose reading failed is omitted rather than reported as a zero
// that would be a lie (stainich_db_size_bytes is the exception the format asks
// for: it reports 0 when the file cannot be stat'ed).
func (h *Handler) renderMetrics() string {
	var b strings.Builder
	b.Grow(4 << 10)

	b.WriteString("# HELP stainich_up Whether the Stainich HTTP server is serving requests (1 = up).\n")
	b.WriteString("# TYPE stainich_up gauge\n")
	b.WriteString("stainich_up 1\n")

	b.WriteString("# HELP stainich_info Stainich build and Immich compatibility information.\n")
	b.WriteString("# TYPE stainich_info gauge\n")
	fmt.Fprintf(&b, "stainich_info{version=\"%s\",immich_api=\"%s\",feature_level=\"%s\"} 1\n",
		promLabelValue(StainichVersion),
		promLabelValue(fmt.Sprintf("%d.%d.%d", ImmichMajor, ImmichMinor, ImmichPatch)),
		promLabelValue(strconv.Itoa(ImmichFeatureLevel)))

	// The store-derived gauges carry the same semantics as /api/server/statistics:
	// live (non-trashed) assets and non-deleted users, read from the same
	// aggregate tables that endpoint reads.
	if h.st != nil {
		if stats, err := h.st.GetStats(""); err == nil {
			b.WriteString("# HELP stainich_users_total Registered user accounts.\n")
			b.WriteString("# TYPE stainich_users_total gauge\n")
			fmt.Fprintf(&b, "stainich_users_total %d\n", stats.Users)
			b.WriteString("# HELP stainich_assets_total Live (non-trashed) library assets.\n")
			b.WriteString("# TYPE stainich_assets_total gauge\n")
			fmt.Fprintf(&b, "stainich_assets_total %d\n", stats.Photos+stats.Videos)
		}
	}

	var dbSize int64
	if h.st != nil {
		if fi, err := os.Stat(h.st.Path()); err == nil {
			dbSize = fi.Size()
		}
	}
	b.WriteString("# HELP stainich_db_size_bytes Size of the SQLite database file in bytes (0 when unavailable).\n")
	b.WriteString("# TYPE stainich_db_size_bytes gauge\n")
	fmt.Fprintf(&b, "stainich_db_size_bytes %d\n", dbSize)

	if h.st != nil {
		if depths, err := h.st.JobDepths(""); err == nil {
			b.WriteString("# HELP stainich_jobs Offloaded worker jobs by type and status.\n")
			b.WriteString("# TYPE stainich_jobs gauge\n")
			for _, d := range depths {
				fmt.Fprintf(&b, "stainich_jobs{type=\"%s\",status=\"queued\"} %d\n",
					promLabelValue(d.Type), d.Queued)
				fmt.Fprintf(&b, "stainich_jobs{type=\"%s\",status=\"claimed\"} %d\n",
					promLabelValue(d.Type), d.Claimed)
			}
		}
	}

	var inFlight int64
	var c2xx, c3xx, c4xx, c5xx uint64
	if obs := h.obsState(); obs != nil {
		inFlight = obs.inFlight.Load()
		c2xx = obs.requests2xx.Load()
		c3xx = obs.requests3xx.Load()
		c4xx = obs.requests4xx.Load()
		c5xx = obs.requests5xx.Load()
	}
	b.WriteString("# HELP stainich_http_requests_in_flight HTTP requests currently being served.\n")
	b.WriteString("# TYPE stainich_http_requests_in_flight gauge\n")
	fmt.Fprintf(&b, "stainich_http_requests_in_flight %d\n", inFlight)
	b.WriteString("# HELP stainich_http_requests_total HTTP requests completed, by response status class.\n")
	b.WriteString("# TYPE stainich_http_requests_total counter\n")
	fmt.Fprintf(&b, "stainich_http_requests_total{status_class=\"2xx\"} %d\n", c2xx)
	fmt.Fprintf(&b, "stainich_http_requests_total{status_class=\"3xx\"} %d\n", c3xx)
	fmt.Fprintf(&b, "stainich_http_requests_total{status_class=\"4xx\"} %d\n", c4xx)
	fmt.Fprintf(&b, "stainich_http_requests_total{status_class=\"5xx\"} %d\n", c5xx)

	b.WriteString("# HELP go_goroutines Number of goroutines that currently exist.\n")
	b.WriteString("# TYPE go_goroutines gauge\n")
	fmt.Fprintf(&b, "go_goroutines %d\n", runtime.NumGoroutine())
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	b.WriteString("# HELP go_memstats_alloc_bytes Bytes of allocated heap objects still in use.\n")
	b.WriteString("# TYPE go_memstats_alloc_bytes gauge\n")
	fmt.Fprintf(&b, "go_memstats_alloc_bytes %d\n", ms.Alloc)
	b.WriteString("# HELP go_memstats_heap_inuse_bytes Heap bytes in use by the runtime.\n")
	b.WriteString("# TYPE go_memstats_heap_inuse_bytes gauge\n")
	fmt.Fprintf(&b, "go_memstats_heap_inuse_bytes %d\n", ms.HeapInuse)
	b.WriteString("# HELP go_memstats_sys_bytes Bytes of memory obtained from the OS.\n")
	b.WriteString("# TYPE go_memstats_sys_bytes gauge\n")
	fmt.Fprintf(&b, "go_memstats_sys_bytes %d\n", ms.Sys)

	return b.String()
}
