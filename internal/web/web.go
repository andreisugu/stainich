// Package web serves Stainich's embedded, zero-build single-page UI.
package web

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
)

//go:embed static/*
var embedded embed.FS

// clientRoutePrefixes are the SPA paths that must fall back to index.html so a
// hard refresh (or a shared deep link) keeps working without a server rewrite.
// Every client route in static/app.js has to be listed here, otherwise the
// browser sends a GET the router answers with 404.
var clientRoutePrefixes = []string{
	"/archive",
	"/albums",
	"/memories",
	"/people",
	"/share",
	"/search",
	"/favorites",
	"/trash",
	"/admin",
	"/upload",
	"/login",
}

// compressibleExtensions are the asset types worth pre-compressing. Images and
// fonts are already compressed, so gzipping them would only cost CPU and RAM.
var compressibleExtensions = map[string]bool{
	".html":        true,
	".css":         true,
	".js":          true,
	".svg":         true,
	".json":        true,
	".webmanifest": true,
}

// staticAsset is one embedded file prepared at startup: the raw bytes, the
// optional pre-compressed copy, and the precomputed response headers. Serving
// a request is then a map lookup plus two writes, with no per-request CPU spent
// on gzip or hashing.
type staticAsset struct {
	raw          []byte
	gz           []byte
	etag         string
	contentType  string
	cacheControl string
}

// Handler returns the embedded Web UI handler. Assets are served straight from
// the binary; unknown client routes fall back to index.html for the SPA router.
func Handler() http.Handler {
	sub, err := fs.Sub(embedded, "static")
	if err != nil {
		// The embed directive guarantees the directory exists at build time.
		panic("web: static assets unavailable: " + err.Error())
	}
	assets, err := loadAssets(sub)
	if err != nil {
		panic("web: static assets unavailable: " + err.Error())
	}
	index := assets["index.html"]

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		setSecurityHeaders(w)

		name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
		if name == "" {
			name = "index.html"
		}

		asset := assets[name]
		if asset == nil && isClientRoute(r.URL.Path) {
			asset = index
		}
		if asset == nil {
			http.NotFound(w, r)
			return
		}
		writeAsset(w, r, asset)
	})
}

// loadAssets walks the embedded tree once and returns the immutable serving
// table. Each entry is compressed and hashed a single time for the process.
func loadAssets(sub fs.FS) (map[string]*staticAsset, error) {
	assets := make(map[string]*staticAsset, 8)
	err := fs.WalkDir(sub, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		raw, err := fs.ReadFile(sub, name)
		if err != nil {
			return err
		}
		asset := &staticAsset{raw: raw}
		sum := sha256.Sum256(raw)
		asset.etag = fmt.Sprintf("%q", hex.EncodeToString(sum[:16]))
		asset.contentType, asset.cacheControl = describeAsset(name)
		if compressibleExtensions[strings.ToLower(path.Ext(name))] {
			if gz, err := gzipBytes(raw); err == nil && len(gz) < len(raw) {
				asset.gz = gz
			}
		}
		assets[name] = asset
		return nil
	})
	if err != nil {
		return nil, err
	}
	return assets, nil
}

func gzipBytes(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(raw); err != nil {
		zw.Close()
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// describeAsset returns the response headers a file extension (and, for the
// shell, the exact file name) has always carried.
func describeAsset(name string) (contentType, cacheControl string) {
	ext := strings.ToLower(path.Ext(name))
	cacheControl = "public, max-age=3600"
	switch ext {
	case ".html":
		contentType = "text/html; charset=utf-8"
		cacheControl = "no-cache"
	case ".css":
		contentType = "text/css; charset=utf-8"
	case ".js":
		contentType = "text/javascript; charset=utf-8"
	case ".svg":
		contentType = "image/svg+xml"
		cacheControl = "public, max-age=86400"
	case ".webmanifest":
		contentType = "application/manifest+json"
	default:
		contentType = mime.TypeByExtension(ext)
		if contentType == "" {
			contentType = "application/octet-stream"
		}
	}
	if name == "index.html" {
		cacheControl = "no-cache"
	}
	return contentType, cacheControl
}

func setSecurityHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
	h.Set("X-Frame-Options", "SAMEORIGIN")
	h.Set("Content-Security-Policy",
		"default-src 'self'; "+
			"img-src 'self' data: blob:; "+
			"media-src 'self' blob:; "+
			"style-src 'self' 'unsafe-inline'; "+
			"script-src 'self'; "+
			"connect-src 'self'; "+
			"font-src 'self'; "+
			"object-src 'none'; "+
			"base-uri 'none'; "+
			"form-action 'self'; "+
			"frame-ancestors 'self'")
}

func writeAsset(w http.ResponseWriter, r *http.Request, asset *staticAsset) {
	h := w.Header()
	h.Set("Content-Type", asset.contentType)
	h.Set("Cache-Control", asset.cacheControl)
	h.Set("ETag", asset.etag)
	if len(asset.gz) > 0 {
		h.Set("Vary", "Accept-Encoding")
	}

	if etagMatches(r.Header.Get("If-None-Match"), asset.etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	if len(asset.gz) > 0 && acceptsGzip(r.Header.Get("Accept-Encoding")) {
		h.Set("Content-Encoding", "gzip")
		h.Set("Content-Length", strconv.Itoa(len(asset.gz)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			w.Write(asset.gz)
		}
		return
	}

	h.Set("Content-Length", strconv.Itoa(len(asset.raw)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		w.Write(asset.raw)
	}
}

// etagMatches implements the If-None-Match comparison of RFC 9110 13.1.2: "*"
// matches any existing representation and the comparison is weak, so a "W/"
// prefix on either side does not change the outcome.
func etagMatches(header, etag string) bool {
	header = strings.TrimSpace(header)
	if header == "" {
		return false
	}
	if header == "*" {
		return true
	}
	want := strings.TrimPrefix(etag, "W/")
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		if candidate == "*" {
			return true
		}
		if strings.TrimPrefix(candidate, "W/") == want {
			return true
		}
	}
	return false
}

// acceptsGzip reports whether the header carries an explicit gzip token whose
// quality is above zero, so "gzip;q=0" is a rejection rather than a match.
func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		token := part
		params := ""
		if i := strings.IndexByte(part, ';'); i >= 0 {
			token, params = part[:i], part[i+1:]
		}
		if !strings.EqualFold(strings.TrimSpace(token), "gzip") {
			continue
		}
		quality := 1.0
		for _, param := range strings.Split(params, ";") {
			param = strings.TrimSpace(param)
			if len(param) < 2 || !strings.EqualFold(param[:2], "q=") {
				continue
			}
			parsed, err := strconv.ParseFloat(strings.TrimSpace(param[2:]), 64)
			if err != nil {
				// A malformed quality is treated as acceptable rather than
				// silently disabling compression for a client that asked for it.
				continue
			}
			quality = parsed
		}
		return quality > 0
	}
	return false
}

func isClientRoute(p string) bool {
	p = path.Clean("/" + p)
	for _, prefix := range clientRoutePrefixes {
		if p == prefix || strings.HasPrefix(p, prefix+"/") {
			return true
		}
	}
	return false
}
