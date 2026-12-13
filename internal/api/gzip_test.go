package api

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/andreisugu/stainich/internal/web"
)

// The gzip middleware is a ResponseWriter concern, not an endpoint concern, so
// these tests drive a Handler whose mux serves the shapes the policy branches
// on: JSON, an image, an already encoded body, an empty status, and a handler
// that panics before it commits anything.

const gzipTestPayload = `{"hello":"world","padding":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`

func newGzipTestHandler() *Handler {
	h := &Handler{mux: newRouteMux()}
	h.mux.HandleFunc("/api/json", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"hello": "world", "padding": strings.Repeat("a", 40)})
	})
	// A fixed body with an explicit length, so the tests can prove the
	// middleware drops it: the compressed length is not knowable up front.
	h.mux.HandleFunc("/api/json-fixed", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Length", strconv.Itoa(len(gzipTestPayload)))
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, gzipTestPayload)
	})
	h.mux.HandleFunc("/api/jpeg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10})
	})
	// internal/web serves pre-compressed assets and the backup download is a .gz
	// file: both arrive with Content-Encoding already set.
	h.mux.HandleFunc("/api/precompressed", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(http.StatusOK)
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = io.WriteString(zw, `{"already":"encoded"}`)
		_ = zw.Close()
		_, _ = w.Write(buf.Bytes())
	})
	h.mux.HandleFunc("/api/no-content", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNoContent)
	})
	h.mux.HandleFunc("/api/not-modified", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotModified)
	})
	h.mux.HandleFunc("/api/vary", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Origin")
		w.Header().Add("Vary", "accept-encoding")
		writeJSON(w, http.StatusOK, map[string]string{"ok": "1"})
	})
	h.mux.HandleFunc("/api/boom", func(w http.ResponseWriter, r *http.Request) {
		panic("handler exploded before writing")
	})
	return h
}

// serveGzip sends one request through the full ServeHTTP stack and returns the
// recorder, so the tests see exactly what the client would.
func serveGzip(t *testing.T, h *Handler, method, path, acceptEncoding string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	if acceptEncoding != "" {
		req.Header.Set("Accept-Encoding", acceptEncoding)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// gunzip fails the test unless body is a complete gzip member, and returns what
// it decodes to.
func gunzip(t *testing.T, body io.Reader) []byte {
	t.Helper()
	zr, err := gzip.NewReader(body)
	if err != nil {
		t.Fatalf("response is not a gzip stream: %v", err)
	}
	plain, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip response: %v", err)
	}
	return plain
}

// varyTokens returns every token in the response's Vary header, so a test can
// prove a token appears once rather than once per header line.
func varyTokens(header http.Header) []string {
	out := make([]string, 0, 4)
	for _, line := range header.Values("Vary") {
		for _, token := range strings.Split(line, ",") {
			token = strings.TrimSpace(token)
			if token != "" {
				out = append(out, token)
			}
		}
	}
	return out
}

func TestGzipCompressesJSONIdentically(t *testing.T) {
	h := newGzipTestHandler()
	plain := serveGzip(t, h, http.MethodGet, "/api/json", "", nil)
	compressed := serveGzip(t, h, http.MethodGet, "/api/json", "gzip, deflate, br", nil)

	if got := compressed.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	if got := compressed.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	if got := compressed.Header().Get("Vary"); !strings.Contains(strings.ToLower(got), "accept-encoding") {
		t.Fatalf("Vary = %q, want Accept-Encoding", got)
	}
	decoded := gunzip(t, compressed.Body)
	if !bytes.Equal(decoded, plain.Body.Bytes()) {
		t.Fatalf("compressed body decoded to %q, want %q", decoded, plain.Body.Bytes())
	}
	if len(decoded) == 0 {
		t.Fatalf("empty JSON body")
	}
	if compressed.Body.Len() >= plain.Body.Len() {
		t.Fatalf("compressed %d bytes is not smaller than %d", compressed.Body.Len(), plain.Body.Len())
	}
}

func TestGzipFixedLengthBodyDropsContentLength(t *testing.T) {
	h := newGzipTestHandler()
	plain := serveGzip(t, h, http.MethodGet, "/api/json-fixed", "", nil)
	if got := plain.Header().Get("Content-Length"); got != strconv.Itoa(len(gzipTestPayload)) {
		t.Fatalf("uncompressed Content-Length = %q, want %d", got, len(gzipTestPayload))
	}

	compressed := serveGzip(t, h, http.MethodGet, "/api/json-fixed", "gzip", nil)
	if got := compressed.Header().Get("Content-Length"); got != "" {
		t.Fatalf("compressed Content-Length = %q, want it removed", got)
	}
	if got := string(gunzip(t, compressed.Body)); got != gzipTestPayload {
		t.Fatalf("decoded body = %q, want %q", got, gzipTestPayload)
	}
}

func TestGzipSkipsUnacceptableEncodings(t *testing.T) {
	h := newGzipTestHandler()
	cases := []struct {
		name           string
		acceptEncoding string
	}{
		{"missing header", ""},
		{"refused", "gzip;q=0"},
		{"refused among others", "deflate, gzip; q=0, br"},
		{"other codings only", "deflate, br"},
		{"empty quality is unparsable", "gzip;q="},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := serveGzip(t, h, http.MethodGet, "/api/json", c.acceptEncoding, nil)
			if got := rec.Header().Get("Content-Encoding"); got != "" {
				t.Fatalf("Content-Encoding = %q for Accept-Encoding %q, want none", got, c.acceptEncoding)
			}
			if !json.Valid(rec.Body.Bytes()) {
				t.Fatalf("body = %q, want plain JSON", rec.Body.Bytes())
			}
			if !bytes.Contains(rec.Body.Bytes(), []byte(`"hello":"world"`)) {
				t.Fatalf("body = %q, want the plain JSON payload", rec.Body.Bytes())
			}
		})
	}
}

func TestGzipSkipsHeadAndRange(t *testing.T) {
	h := newGzipTestHandler()

	head := serveGzip(t, h, http.MethodHead, "/api/json", "gzip", nil)
	if got := head.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("HEAD Content-Encoding = %q, want none", got)
	}

	ranged := serveGzip(t, h, http.MethodGet, "/api/json", "gzip", map[string]string{"Range": "bytes=0-15"})
	if got := ranged.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("ranged Content-Encoding = %q, want none", got)
	}
	if !bytes.Contains(ranged.Body.Bytes(), []byte(`"hello":"world"`)) {
		t.Fatalf("ranged body = %q, want the plain JSON payload", ranged.Body.Bytes())
	}
}

func TestGzipSkipsAlreadyCompressedMedia(t *testing.T) {
	h := newGzipTestHandler()

	jpeg := serveGzip(t, h, http.MethodGet, "/api/jpeg", "gzip", nil)
	if got := jpeg.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("JPEG Content-Encoding = %q, want none", got)
	}
	if got := jpeg.Header().Get("Content-Length"); got != "" {
		t.Fatalf("JPEG Content-Length = %q, want the recorder's untouched value", got)
	}

	precompressed := serveGzip(t, h, http.MethodGet, "/api/precompressed", "gzip", nil)
	if got := precompressed.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("pre-compressed Content-Encoding = %q, want the handler's gzip", got)
	}
	// Decoding once must yield the handler's JSON: a second gzip layer would
	// leave a gzip stream behind after one decode.
	if got := string(gunzip(t, precompressed.Body)); got != `{"already":"encoded"}` {
		t.Fatalf("pre-compressed body decoded to %q after one pass, want it double-encoded", got)
	}
}

func TestGzipSkipsEmptyStatuses(t *testing.T) {
	h := newGzipTestHandler()
	for _, path := range []string{"/api/no-content", "/api/not-modified"} {
		rec := serveGzip(t, h, http.MethodGet, path, "gzip", nil)
		if got := rec.Header().Get("Content-Encoding"); got != "" {
			t.Fatalf("%s Content-Encoding = %q, want none", path, got)
		}
		if rec.Body.Len() != 0 {
			t.Fatalf("%s wrote %d body bytes, want none", path, rec.Body.Len())
		}
	}
}

func TestGzipVaryHasNoDuplicateTokens(t *testing.T) {
	h := newGzipTestHandler()
	rec := serveGzip(t, h, http.MethodGet, "/api/vary", "gzip", nil)
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding = %q, want gzip", got)
	}
	counts := map[string]int{}
	for _, token := range varyTokens(rec.Header()) {
		counts[strings.ToLower(token)]++
	}
	if counts["accept-encoding"] != 1 {
		t.Fatalf("Vary = %q, want exactly one Accept-Encoding token", rec.Header().Values("Vary"))
	}
	if counts["origin"] != 1 {
		t.Fatalf("Vary = %q, want the handler's Origin token kept once", rec.Header().Values("Vary"))
	}
}

func TestGzipPanicBeforeWriteStaysCleanJSON(t *testing.T) {
	h := newGzipTestHandler()
	rec := serveGzip(t, h, http.MethodGet, "/api/boom", "gzip", nil)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q after a panic, want the response unencoded", got)
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("panic body is not plain JSON (%q): %v", rec.Body.Bytes(), err)
	}
	if payload["message"] != "Internal server error" {
		t.Fatalf("panic payload = %#v", payload)
	}
}

// gzipStreamRecorder is a ResponseWriter the streaming test can inspect while
// the handler is still running, which is how it proves the middleware flushes
// compressed bytes instead of holding them until the handler returns.
type gzipStreamRecorder struct {
	mu      sync.Mutex
	header  http.Header
	status  int
	body    []byte
	flushes int
}

func newGzipStreamRecorder() *gzipStreamRecorder {
	return &gzipStreamRecorder{header: make(http.Header)}
}

func (r *gzipStreamRecorder) Header() http.Header { return r.header }

func (r *gzipStreamRecorder) WriteHeader(status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.status == 0 {
		r.status = status
	}
}

func (r *gzipStreamRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.body = append(r.body, p...)
	return len(p), nil
}

func (r *gzipStreamRecorder) Flush() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flushes++
}

func (r *gzipStreamRecorder) snapshot() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]byte(nil), r.body...)
}

func (r *gzipStreamRecorder) flushCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.flushes
}

func TestGzipFlushStreamsChunksBeforeHandlerReturns(t *testing.T) {
	const first, second = "first chunk\n", "second chunk\n"

	rec := newGzipStreamRecorder()
	h := &Handler{mux: newRouteMux()}
	release := make(chan struct{})
	sawBeforeReturn := make(chan []byte, 1)
	h.mux.HandleFunc("/api/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, first)
		// The sync stream and the backup download flush on a cadence; whether
		// the client sees progress depends on this call reaching the socket.
		w.(http.Flusher).Flush()
		sawBeforeReturn <- rec.snapshot()
		<-release
		_, _ = io.WriteString(w, second)
	})

	req := httptest.NewRequest(http.MethodGet, "/api/stream", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.ServeHTTP(rec, req)
	}()

	partial := <-sawBeforeReturn
	// What arrived while the handler was still blocked must already be a
	// decodable gzip prefix holding the first chunk.
	zr, err := gzip.NewReader(bytes.NewReader(partial))
	if err != nil {
		close(release)
		<-done
		t.Fatalf("bytes flushed before the handler returned are not gzip: %v", err)
	}
	got := make([]byte, len(first))
	if _, err := io.ReadFull(zr, got); err != nil {
		close(release)
		<-done
		t.Fatalf("first flushed chunk not decodable: %v", err)
	}
	if string(got) != first {
		close(release)
		<-done
		t.Fatalf("flushed chunk = %q, want %q", got, first)
	}

	close(release)
	<-done

	if rec.flushCount() == 0 {
		t.Fatalf("handler flush did not reach the underlying writer")
	}
	if got := string(gunzip(t, bytes.NewReader(rec.snapshot()))); got != first+second {
		t.Fatalf("full stream decoded to %q, want %q", got, first+second)
	}
}

// TestGzipDoesNotAlterPlainResponses guards the pass-through path: a client
// that never asked for gzip gets byte-identical output.
func TestGzipDoesNotAlterPlainResponses(t *testing.T) {
	h := newGzipTestHandler()
	rec := serveGzip(t, h, http.MethodGet, "/api/json-fixed", "", nil)
	if got := rec.Header().Get("Content-Encoding"); got != "" {
		t.Fatalf("Content-Encoding = %q, want none", got)
	}
	if got := string(rec.Body.Bytes()); got != gzipTestPayload {
		t.Fatalf("body = %q, want %q", got, gzipTestPayload)
	}
}

// TestGzipPassesPrecompressedWebUIAsset is the cross-package guard: internal/web
// already stores a BestCompression copy of every static asset and answers /app.js
// with Content-Encoding: gzip, and the API wraps the whole mux in its own
// compressor. The two must not stack — a double-compressed script is not a
// script, and the Web UI's loading screen is exactly where that shows up.
func TestGzipPassesPrecompressedWebUIAsset(t *testing.T) {
	rawRec := httptest.NewRecorder()
	web.Handler().ServeHTTP(rawRec, httptest.NewRequest(http.MethodGet, "/app.js", nil))
	if rawRec.Code != http.StatusOK {
		t.Fatalf("raw /app.js status = %d, want 200", rawRec.Code)
	}
	raw := rawRec.Body.Bytes()
	if len(raw) == 0 {
		t.Fatal("the embedded app.js is empty")
	}

	handler := New(Deps{WebUI: web.Handler()})
	rec := serveGzip(t, handler, http.MethodGet, "/app.js", "gzip, deflate, br", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /app.js: status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("GET /app.js: content-encoding = %q, want gzip", got)
	}
	body := rec.Body.Bytes()

	// Exactly one layer of gzip: the first reader must hand back JavaScript, and
	// the gzip magic that would prove a second layer must not appear.
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("GET /app.js: not a gzip body: %v", err)
	}
	once, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("GET /app.js: gunzip: %v", err)
	}
	if err := zr.Close(); err != nil {
		t.Fatalf("GET /app.js: close reader: %v", err)
	}
	if len(once) >= 2 && once[0] == 0x1f && once[1] == 0x8b {
		t.Fatal("GET /app.js is compressed twice: gunzipping once still leaves a gzip stream")
	}
	if !bytes.Equal(once, raw) {
		t.Fatalf("GET /app.js: %d bytes after one gunzip, the embedded asset is %d", len(once), len(raw))
	}
}
