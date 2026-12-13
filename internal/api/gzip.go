package api

import (
	"compress/gzip"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// Transparent gzip for the JSON-heavy API.
//
// A cold sync of a large library and a search response are megabytes of highly
// repetitive JSON, and the host usually sits behind a link far slower than its
// CPU. Compressing at BestSpeed costs a few percent of one core and takes
// roughly 95% off the bytes on the wire.
//
// What must not be compressed matters just as much, so the middleware only
// wraps requests that explicitly accept gzip and ask for no byte range, decides
// at WriteHeader rather than up front (Content-Encoding, status and Content-Type
// are only all known there), and passes everything outside a small MIME
// allowlist straight through: JPEG, WebP, PNG, video, octet-stream, zip and the
// .gz database backups are already compressed, so gzipping them spends CPU and
// latency to produce a larger response, and re-encoding an already encoded body
// corrupts it.

// gzipCompressibleTypes is the allowlist of MIME types worth compressing. The
// stream type comes first because it is the one that matters: every sync type
// the mobile app asks for is served as application/jsonlines+json.
var gzipCompressibleTypes = map[string]bool{
	"application/jsonlines+json": true,
	"application/json":           true,
	"text/plain":                 true,
	"text/html":                  true,
	"text/css":                   true,
	"text/javascript":            true,
	"application/javascript":     true,
	"image/svg+xml":              true,
}

// gzipWriterPool recycles the compressors. A BestSpeed gzip.Writer holds a few
// hundred KiB of window, so on a memory-capped host they are pooled instead of
// allocated per response, but never shared: one writer serves one response at a
// time.
var gzipWriterPool = sync.Pool{
	New: func() any {
		gz, err := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		if err != nil {
			// BestSpeed is a standard-library constant, so this cannot fire
			// unless a future Go drops the level.
			panic("api: gzip writer: " + err.Error())
		}
		return gz
	},
}

// gzipResponseWriter compresses what the wrapped handler writes, for the
// responses the allowlist covers, and writes everything else unchanged.
type gzipResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
	// gz is nil both before the decision is made and after a response that is
	// not compressed, so Write can switch on it alone.
	gz *gzip.Writer
}

// wrapGzip returns the compressing writer for a request whose response may be
// compressed, or nil to serve the request untouched.
func wrapGzip(w http.ResponseWriter, r *http.Request) *gzipResponseWriter {
	// A HEAD response has no body to compress, and a byte range is meaningless
	// once the bytes are re-encoded: the client asked for offsets in the
	// original representation.
	if r.Method == http.MethodHead || r.Header.Get("Range") != "" {
		return nil
	}
	// The Socket.IO long-poll is text/plain, so the allowlist would cover it,
	// but compressing it is exactly wrong: the poll holds its response open
	// until an event arrives, and a compressor that has buffered 200 bytes
	// would either delay that event or force a flush per event. Passing it
	// through keeps one packet on the wire one packet.
	if strings.HasPrefix(r.URL.Path, "/api/socket.io") {
		return nil
	}
	if !acceptsGzip(r.Header.Get("Accept-Encoding")) {
		return nil
	}
	return &gzipResponseWriter{ResponseWriter: w}
}

// acceptsGzip reports whether an Accept-Encoding header explicitly accepts the
// gzip coding with a non-zero quality. A bare `gzip`, `gzip;q=0.5` and `br,
// gzip` all qualify; `gzip;q=0` and a missing header do not, so a client that
// refused gzip never receives a body it cannot read.
func acceptsGzip(header string) bool {
	for _, entry := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(entry, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		return acceptEncodingQ(strings.TrimSpace(params)) > 0
	}
	return false
}

// acceptEncodingQ reads the q parameter of one Accept-Encoding entry. It
// defaults to 1 when absent, and to 0 when unparsable: a malformed quality is a
// coding this server will not claim to satisfy.
func acceptEncodingQ(params string) float64 {
	for _, param := range strings.Split(params, ";") {
		key, value, ok := strings.Cut(strings.TrimSpace(param), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") {
			continue
		}
		q, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			return 0
		}
		return q
	}
	return 1
}

// gzipMediaType lowercases a Content-Type and drops its parameters, so
// "application/json; charset=utf-8" matches the allowlist.
func gzipMediaType(contentType string) string {
	if i := strings.IndexByte(contentType, ';'); i >= 0 {
		contentType = contentType[:i]
	}
	return strings.ToLower(strings.TrimSpace(contentType))
}

// addVaryToken records that the representation depends on a request header,
// without repeating a token a handler or the CORS layer already listed.
func addVaryToken(header http.Header, token string) {
	for _, line := range header.Values("Vary") {
		for _, existing := range strings.Split(line, ",") {
			if strings.EqualFold(strings.TrimSpace(existing), token) {
				return
			}
		}
	}
	header.Add("Vary", token)
}

func (g *gzipResponseWriter) WriteHeader(status int) {
	// An informational status is not the final one; the handler writes the real
	// status afterwards, and the decision belongs to that one.
	if status >= 100 && status < 200 && status != http.StatusSwitchingProtocols {
		g.ResponseWriter.WriteHeader(status)
		return
	}
	if g.wroteHeader {
		return
	}
	g.wroteHeader = true
	if g.compressible(status) {
		header := g.Header()
		// The compressed length is not known before the body is written.
		header.Del("Content-Length")
		header.Set("Content-Encoding", "gzip")
		addVaryToken(header, "Accept-Encoding")
		g.gz = acquireGzipWriter(g.ResponseWriter)
	}
	g.ResponseWriter.WriteHeader(status)
}

// compressible is the whole policy: a status that carries a body the client
// asked for, a body that is not already encoded, and a media type that actually
// shrinks.
func (g *gzipResponseWriter) compressible(status int) bool {
	switch {
	case status >= 100 && status < 200:
		return false
	case status == http.StatusNoContent, status == http.StatusNotModified:
		return false
	case g.Header().Get("Content-Encoding") != "":
		// Pre-compressed already: the web UI can serve .gz assets and the
		// backup download is itself a gzip file. Encoding it twice corrupts it.
		return false
	}
	return gzipCompressibleTypes[gzipMediaType(g.Header().Get("Content-Type"))]
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	if g.gz == nil {
		return g.ResponseWriter.Write(p)
	}
	return g.gz.Write(p)
}

// Flush pushes the compressor's buffers and then the transport's. Without it a
// compressed /api/sync/stream or backup download would arrive as one lump when
// the handler returns instead of progressing.
func (g *gzipResponseWriter) Flush() {
	if !g.wroteHeader {
		g.WriteHeader(http.StatusOK)
	}
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	if flusher, ok := g.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

// Unwrap lets http.ResponseController reach the real writer, so a handler that
// flushes or sets a deadline through the controller still works.
func (g *gzipResponseWriter) Unwrap() http.ResponseWriter { return g.ResponseWriter }

// close ends the compressed stream and recycles the compressor. A handler that
// panicked before committing anything never created a writer, and one that
// panicked after committing finishes the stream so the client can at least
// decompress what arrived; either way the ResponseWriter is left alone, so the
// panic recoverer in ServeHTTP can still answer 500 on a response that was never
// started.
func (g *gzipResponseWriter) close() {
	gz := g.gz
	if gz == nil {
		return
	}
	g.gz = nil
	if g.wroteHeader {
		_ = gz.Close()
	}
	// Reset before pooling so a recycled writer holds neither the previous
	// response's data nor a reference to this ResponseWriter.
	gz.Reset(io.Discard)
	gzipWriterPool.Put(gz)
}

// acquireGzipWriter takes a pooled compressor and points it at w.
func acquireGzipWriter(w io.Writer) *gzip.Writer {
	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(w)
	return gz
}
