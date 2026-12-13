// Package web serves Stainich's embedded, zero-build single-page UI.
package web

import (
	"bytes"
	"embed"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strings"
	"time"
)

//go:embed static/*
var embedded embed.FS

// clientRoutePrefixes are the SPA paths that must fall back to index.html so a
// hard refresh (or a shared deep link) keeps working without a server rewrite.
var clientRoutePrefixes = []string{
	"/albums",
	"/people",
	"/share",
	"/search",
	"/favorites",
	"/trash",
	"/admin",
	"/upload",
	"/login",
}

// Handler returns the embedded Web UI handler. Assets are served straight from
// the binary; unknown client routes fall back to index.html for the SPA router.
func Handler() http.Handler {
	sub, err := fs.Sub(embedded, "static")
	if err != nil {
		// The embed directive guarantees the directory exists at build time.
		panic("web: static assets unavailable: " + err.Error())
	}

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

		if data, err := fs.ReadFile(sub, name); err == nil {
			writeAsset(w, r, name, data)
			return
		}

		if isClientRoute(r.URL.Path) {
			data, err := fs.ReadFile(sub, "index.html")
			if err != nil {
				http.Error(w, "web ui unavailable", http.StatusInternalServerError)
				return
			}
			writeAsset(w, r, "index.html", data)
			return
		}

		http.NotFound(w, r)
	})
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

func writeAsset(w http.ResponseWriter, r *http.Request, name string, data []byte) {
	ext := strings.ToLower(path.Ext(name))
	contentType := mime.TypeByExtension(ext)
	switch ext {
	case ".html":
		contentType = "text/html; charset=utf-8"
		w.Header().Set("Cache-Control", "no-cache")
	case ".css":
		contentType = "text/css; charset=utf-8"
		w.Header().Set("Cache-Control", "public, max-age=3600")
	case ".js":
		contentType = "text/javascript; charset=utf-8"
		w.Header().Set("Cache-Control", "public, max-age=3600")
	case ".svg":
		contentType = "image/svg+xml"
		w.Header().Set("Cache-Control", "public, max-age=86400")
	default:
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	if contentType != "" {
		w.Header().Set("Content-Type", contentType)
	}
	if name == "index.html" {
		w.Header().Set("Cache-Control", "no-cache")
	}
	http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(data))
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
