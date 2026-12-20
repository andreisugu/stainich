package api

// Immich mobile-app conformance test (legacy wire shapes plus the v4 layer). It exercises the real HTTP stack
// (httptest server + SQLite on disk + an in-memory WebDAV server) rather than
// calling handlers directly, so routing, auth and JSON shapes are covered.
//
// This file assumes the Worker 4 server exposes New(Deps) and Handler is an
// http.Handler.

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// ---------------------------------------------------------------------------
// Mock WebDAV server
// ---------------------------------------------------------------------------

type w5MockDAV struct {
	mu    sync.Mutex
	files map[string][]byte
	types map[string]string
	// calls records every request the mock served, method, path and the status
	// it answered with, so a test can count exactly what a code path asked the
	// storage host for instead of inferring it from the file tree.
	calls []w5DAVCall
	// served counts the payload bytes the mock has written, so a test can prove
	// a ranged read stayed bounded instead of downloading the whole object.
	served int64
	// noRanges models a host that advertises no byte-range support, which is the
	// one thing a ranged read has to refuse rather than guess at.
	noRanges bool
	srv      *httptest.Server
}

// servedBytes adds to the payload-byte counter and reports the new total.
func (m *w5MockDAV) servedBytes(n int64) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.served += n
	return m.served
}

// bytesServed reports how many payload bytes the mock has written so far.
func (m *w5MockDAV) bytesServed() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.served
}

// w5ParseByteRange reads a single "bytes=start-end" range and clips it to size.
// It reports false for an absent or malformed header, which is what makes the
// mock answer a plain GET the way the real host does.
func w5ParseByteRange(header string, size int64) (int64, int64, bool) {
	spec, ok := strings.CutPrefix(strings.TrimSpace(header), "bytes=")
	if !ok {
		return 0, 0, false
	}
	first, last, found := strings.Cut(spec, "-")
	if !found || first == "" {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil || start < 0 {
		return 0, 0, false
	}
	end := size - 1
	if last != "" {
		if end, err = strconv.ParseInt(last, 10, 64); err != nil {
			return 0, 0, false
		}
	}
	if end > size-1 {
		end = size - 1
	}
	return start, end, true
}

// w5DAVCall is one request the mock WebDAV server served.
type w5DAVCall struct {
	Method string
	Path   string
	Status int
}

func w5NewMockDAV() *w5MockDAV {
	mock := &w5MockDAV{files: map[string][]byte{}, types: map[string]string{}}
	mock.srv = httptest.NewServer(http.HandlerFunc(mock.handle))
	return mock
}

func (m *w5MockDAV) handle(w http.ResponseWriter, r *http.Request) {
	recorder := &w5StatusRecorder{ResponseWriter: w, status: http.StatusOK}
	m.serve(recorder, r)
	m.mu.Lock()
	m.calls = append(m.calls, w5DAVCall{Method: r.Method, Path: r.URL.Path, Status: recorder.status})
	m.mu.Unlock()
}

// w5StatusRecorder remembers the status a handler wrote, because the mock needs
// to log a 404 the caller is expected to tolerate.
type w5StatusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *w5StatusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (m *w5MockDAV) serve(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "MKCOL":
		w.WriteHeader(http.StatusCreated)
	case "PUT":
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		m.files[r.URL.Path] = body
		m.types[r.URL.Path] = r.Header.Get("Content-Type")
		m.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
	case "HEAD":
		m.mu.Lock()
		body, ok := m.files[r.URL.Path]
		contentType := m.types[r.URL.Path]
		ranges := !m.noRanges
		m.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if ranges {
			w.Header().Set("Accept-Ranges", "bytes")
		}
		w.WriteHeader(http.StatusOK)
	case "GET":
		m.mu.Lock()
		body, ok := m.files[r.URL.Path]
		contentType := m.types[r.URL.Path]
		ranges := !m.noRanges
		m.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		w.Header().Set("Content-Type", contentType)
		if ranges {
			w.Header().Set("Accept-Ranges", "bytes")
		}
		if start, end, ranged := w5ParseByteRange(r.Header.Get("Range"), int64(len(body))); ranged && ranges {
			if start > int64(len(body)) || start > end {
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			chunk := body[start : end+1]
			w.Header().Set("Content-Range",
				fmt.Sprintf("bytes %d-%d/%d", start, end, len(body)))
			w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
			m.servedBytes(int64(len(chunk)))
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(chunk)
			return
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		m.servedBytes(int64(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	case "DELETE":
		m.mu.Lock()
		_, existed := m.files[r.URL.Path]
		delete(m.files, r.URL.Path)
		delete(m.types, r.URL.Path)
		m.mu.Unlock()
		// A real host answers 404 for an object that is already gone, which is
		// the answer every delete path here has to tolerate.
		if !existed {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case "PROPFIND":
		w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:"></d:multistatus>`)
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func (m *w5MockDAV) countSuffix(suffix string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	count := 0
	for name := range m.files {
		if strings.HasSuffix(name, suffix) {
			count++
		}
	}
	return count
}

// w5Calls returns every request the mock served so far.
func (m *w5MockDAV) w5Calls() []w5DAVCall {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]w5DAVCall, len(m.calls))
	copy(out, m.calls)
	return out
}

// countCalls reports how many requests used method on a path with the suffix.
func (m *w5MockDAV) countCalls(method, suffix string) int {
	count := 0
	for _, call := range m.w5Calls() {
		if call.Method == method && strings.HasSuffix(call.Path, suffix) {
			count++
		}
	}
	return count
}

// file returns one object the mock holds.
func (m *w5MockDAV) file(path string) ([]byte, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	body, ok := m.files[path]
	return body, ok
}

func (m *w5MockDAV) close() { m.srv.Close() }

// ---------------------------------------------------------------------------
// HTTP helpers
// ---------------------------------------------------------------------------

func w5Do(t *testing.T, method, target, token string, body io.Reader, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, target, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("%s %s: read body: %v", method, target, err)
	}
	return resp, data
}

func w5DoJSON(t *testing.T, method, target, token string, payload any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		body = bytes.NewReader(encoded)
	}
	if headers == nil {
		headers = map[string]string{}
	}
	if _, ok := headers["Content-Type"]; !ok {
		headers["Content-Type"] = "application/json"
	}
	return w5Do(t, method, target, token, body, headers)
}

func w5DecodeMap(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode object %s: %v", string(data), err)
	}
	return out
}

func w5DecodeArray(t *testing.T, data []byte) []any {
	t.Helper()
	var out []any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("decode array %s: %v", string(data), err)
	}
	return out
}

func w5RequireStatus(t *testing.T, what string, resp *http.Response, allowed ...int) {
	t.Helper()
	for _, code := range allowed {
		if resp.StatusCode == code {
			return
		}
	}
	t.Fatalf("%s: status %d, want one of %v", what, resp.StatusCode, allowed)
}

// w5AwaitIntegrityIdle polls the integrity summary until the background walk
// reports it has stopped. The trigger answers 202 and walks on a goroutine, so a
// test that read the report list straight afterwards could race the walk; the
// poll is bounded so a walk that never clears the flag fails instead of hanging.
func w5AwaitIntegrityIdle(t *testing.T, baseURL, token string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		resp, body := w5DoJSON(t, http.MethodGet, baseURL+"/api/admin/integrity/summary", token, nil, nil)
		w5RequireStatus(t, "integrity summary while polling", resp, http.StatusOK)
		if running, _ := w5DecodeMap(t, body)["running"].(bool); !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("integrity check still running after 30s: %s", string(body))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func w5StringField(t *testing.T, obj map[string]any, field string) string {
	t.Helper()
	value, _ := obj[field].(string)
	if value == "" {
		t.Fatalf("field %q missing in %#v", field, obj)
	}
	return value
}

// ---------------------------------------------------------------------------
// Media helpers
// ---------------------------------------------------------------------------

func w5JPEG(t *testing.T, r, g, b uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 96, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 96; x++ {
			img.Set(x, y, color.RGBA{R: r, G: g, B: b, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func w5MultipartUpload(t *testing.T, target, token, filename string, created time.Time, data []byte, extra map[string]string) (*http.Response, []byte) {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	fields := map[string]string{
		"deviceAssetId":  "device-asset-" + filename,
		"deviceId":       "device-1",
		"fileCreatedAt":  created.Format(time.RFC3339),
		"fileModifiedAt": created.Format(time.RFC3339),
		"isFavorite":     "false",
		"visibility":     "timeline",
		"filename":       filename,
	}
	for name, value := range fields {
		if err := writer.WriteField(name, value); err != nil {
			t.Fatalf("write field %s: %v", name, err)
		}
	}
	part, err := writer.CreateFormFile("assetData", filename)
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatalf("write file part: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	headers := map[string]string{"Content-Type": writer.FormDataContentType()}
	for name, value := range extra {
		headers[name] = value
	}
	return w5Do(t, http.MethodPost, target, token, bytes.NewReader(buf.Bytes()), headers)
}

// ---------------------------------------------------------------------------
// Sync helpers
// ---------------------------------------------------------------------------

type w5SyncLine struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
	Ack  string         `json:"ack"`
}

func w5ParseSync(t *testing.T, body []byte) []w5SyncLine {
	t.Helper()
	lines := make([]w5SyncLine, 0, 16)
	for _, raw := range strings.Split(strings.TrimSpace(string(body)), "\n") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		var line w5SyncLine
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatalf("decode sync line %q: %v", raw, err)
		}
		lines = append(lines, line)
	}
	return lines
}

func w5FindSync(lines []w5SyncLine, entityType, id string) *w5SyncLine {
	for i := range lines {
		if lines[i].Type != entityType {
			continue
		}
		if id == "" {
			return &lines[i]
		}
		if got, _ := lines[i].Data["id"].(string); got == id {
			return &lines[i]
		}
		if got, _ := lines[i].Data["assetId"].(string); got == id {
			return &lines[i]
		}
	}
	return nil
}

func w5UUIDv7(value string) bool {
	if len(value) != 36 || value[8] != '-' || value[13] != '-' || value[18] != '-' || value[23] != '-' {
		return false
	}
	if value[14] != '7' {
		return false
	}
	switch value[19] {
	case '8', '9', 'a', 'b':
	default:
		return false
	}
	return true
}

// ---------------------------------------------------------------------------
// The test
// ---------------------------------------------------------------------------

func TestImmichV342MobileConformance(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		DataDir:           dir,
		UploadPrefix:      "immich/library",
		StreamBaseURL:     "https://media.example.com/stream",
		LANStreamBaseURL:  "https://lan.media.example.com/stream",
		TrustedProxies:    []string{"127.0.0.1/32"},
		StreamTTLSeconds:  21600,
		DefaultStreamMode: "auto",
	}
	secrets := config.Secrets{WebDAVUser: "stainich", WebDAVPass: "secret"}
	if err := cfg.SaveSecrets(secrets); err != nil {
		t.Fatalf("save secrets: %v", err)
	}

	mock := w5NewMockDAV()
	defer mock.close()
	dav, err := storage.NewClient(mock.srv.URL, secrets.WebDAVUser, secrets.WebDAVPass,
		cfg.StreamBaseURL, "test-stream-secret", 6*time.Hour)
	if err != nil {
		t.Fatalf("new webdav client: %v", err)
	}
	thumbs := media.NewThumbCache(filepath.Join(dir, "thumbs"))

	handler := New(Deps{
		Config:  cfg,
		Secrets: &secrets,
		Store:   st,
		Storage: dav,
		Thumbs:  thumbs,
	})
	server := httptest.NewServer(handler)
	defer server.Close()

	// ---- server discovery -------------------------------------------------
	t.Run("server", func(t *testing.T) {
		resp, body := w5Do(t, http.MethodGet, server.URL+"/api/server/ping", "", nil, nil)
		w5RequireStatus(t, "ping", resp, http.StatusOK)
		if w5DecodeMap(t, body)["res"] != "pong" {
			t.Fatalf("ping body = %q, want res=pong", string(body))
		}
		// The official mobile app resolves the API base path from
		// /.well-known/immich before issuing any /api call. Without it the app
		// keeps the bare origin as its base path, requests /server/version
		// instead of /api/server/version, treats the 404 as "no server version",
		// and blocks the login screen with the compatibility banner.
		resp, body = w5Do(t, http.MethodGet, server.URL+"/.well-known/immich", "", nil, nil)
		w5RequireStatus(t, "well-known immich", resp, http.StatusOK)
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Fatalf("well-known content type = %q, want application/json", ct)
		}
		discovery := w5DecodeMap(t, body)
		api, _ := discovery["api"].(map[string]any)
		if api == nil || api["endpoint"] != "/api" {
			t.Fatalf("well-known immich = %#v, want api.endpoint=/api", discovery)
		}
		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/server/version", "", nil, nil)
		w5RequireStatus(t, "version", resp, http.StatusOK)
		version := w5DecodeMap(t, body)
		if version["major"] != float64(4) || version["minor"] != float64(0) || version["patch"] != float64(0) {
			t.Fatalf("version = %#v", version)
		}
		if version["featureLevel"] != float64(ServerFeatureLevelAlbumPinning) {
			t.Fatalf("featureLevel = %#v, want %d (album pinning routes are registered)", version["featureLevel"], ServerFeatureLevelAlbumPinning)
		}
		resp, _ = w5Do(t, http.MethodGet, server.URL+"/api/server/features", "", nil, nil)
		w5RequireStatus(t, "features", resp, http.StatusOK)
	})

	// ---- auth -------------------------------------------------------------
	var token, userID string
	t.Run("auth", func(t *testing.T) {
		resp, _ := w5DoJSON(t, http.MethodPost, server.URL+"/api/auth/admin-sign-up", "",
			map[string]any{"email": "admin@example.com", "password": "password123", "name": "Admin"}, nil)
		w5RequireStatus(t, "admin sign up", resp, http.StatusCreated, http.StatusOK)

		resp, body := w5DoJSON(t, http.MethodPost, server.URL+"/api/auth/login", "",
			map[string]any{"email": "admin@example.com", "password": "password123"}, nil)
		w5RequireStatus(t, "login", resp, http.StatusCreated, http.StatusOK)
		login := w5DecodeMap(t, body)
		token = w5StringField(t, login, "accessToken")

		resp, body = w5DoJSON(t, http.MethodPost, server.URL+"/api/auth/validateToken", token, nil, nil)
		w5RequireStatus(t, "validate token", resp, http.StatusOK)
		validation := w5DecodeMap(t, body)
		if valid, _ := validation["authStatus"].(bool); !valid {
			t.Fatalf("validateToken = %#v", validation)
		}

		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/users/me", token, nil, nil)
		w5RequireStatus(t, "users/me", resp, http.StatusOK)
		me := w5DecodeMap(t, body)
		userID = w5StringField(t, me, "id")
		if me["email"] != "admin@example.com" {
			t.Fatalf("users/me email = %#v", me["email"])
		}
	})

	// ---- upload + dedup ---------------------------------------------------
	photo := w5JPEG(t, 210, 80, 40)
	createdAt := time.Now().UTC().AddDate(-1, 0, 0).Truncate(time.Second)
	sum := sha1.Sum(photo)
	checksumB64 := base64.StdEncoding.EncodeToString(sum[:])
	checksumHex := hex.EncodeToString(sum[:])

	var assetID string
	t.Run("upload", func(t *testing.T) {
		resp, body := w5MultipartUpload(t, server.URL+"/api/assets", token, "photo.jpg", createdAt, photo, nil)
		w5RequireStatus(t, "upload", resp, http.StatusCreated)
		created := w5DecodeMap(t, body)
		assetID = w5StringField(t, created, "id")
		if created["status"] != "created" {
			t.Fatalf("upload status = %#v", created["status"])
		}
		if mock.countSuffix("photo.jpg") != 1 {
			t.Fatalf("expected upload to reach WebDAV")
		}

		resp, body = w5MultipartUpload(t, server.URL+"/api/assets", token, "photo.jpg", createdAt, photo,
			map[string]string{"x-immich-checksum": checksumB64})
		w5RequireStatus(t, "duplicate upload", resp, http.StatusOK)
		duplicate := w5DecodeMap(t, body)
		if duplicate["status"] != "duplicate" || duplicate["id"] != assetID {
			t.Fatalf("duplicate response = %#v", duplicate)
		}
		// The point of the pre-upload check: the second payload is discarded
		// without another WebDAV write or asset row.
		if got := mock.countSuffix("photo.jpg"); got != 1 {
			t.Fatalf("duplicate upload wrote the file again: %d copies", got)
		}
	})

	t.Run("bulk upload check", func(t *testing.T) {
		otherSum := sha1.Sum([]byte("a different asset"))
		resp, body := w5DoJSON(t, http.MethodPost, server.URL+"/api/assets/bulk-upload-check", token,
			map[string]any{"assets": []map[string]string{
				{"id": "base64-item", "checksum": checksumB64},
				{"id": "hex-item", "checksum": checksumHex},
				{"id": "fresh-item", "checksum": base64.StdEncoding.EncodeToString(otherSum[:])},
			}}, nil)
		w5RequireStatus(t, "bulk check", resp, http.StatusOK)
		// AssetBulkUploadCheckResponseDto: one result per input, in order,
		// echoing id. A reject carries reason + assetId; an accept carries
		// neither, which is what the client's optional fields expect.
		results := w5DecodeMap(t, body)["results"].([]any)
		if len(results) != 3 {
			t.Fatalf("bulk check results = %#v", results)
		}
		wantIDs := []string{"base64-item", "hex-item", "fresh-item"}
		for i, raw := range results {
			item := raw.(map[string]any)
			if item["id"] != wantIDs[i] {
				t.Fatalf("result %d id = %#v, want %q", i, item["id"], wantIDs[i])
			}
			switch item["id"] {
			case "base64-item", "hex-item":
				if item["action"] != "reject" || item["assetId"] != assetID || item["reason"] != "duplicate" {
					t.Fatalf("duplicate result = %#v", item)
				}
			case "fresh-item":
				if item["action"] != "accept" {
					t.Fatalf("fresh result = %#v", item)
				}
				if _, ok := item["reason"]; ok {
					t.Fatalf("accept result carries a reason: %#v", item)
				}
				if _, ok := item["assetId"]; ok {
					t.Fatalf("accept result carries an assetId: %#v", item)
				}
			}
		}
	})

	t.Run("device assets", func(t *testing.T) {
		resp, body := w5DoJSON(t, http.MethodPost, server.URL+"/api/assets/exist", token,
			map[string]any{"deviceId": "device-1", "deviceAssetIds": []string{"device-asset-photo.jpg", "missing"}}, nil)
		w5RequireStatus(t, "assets exist", resp, http.StatusOK)
		existing := w5DecodeMap(t, body)["existingIds"].([]any)
		if len(existing) != 1 || existing[0] != "device-asset-photo.jpg" {
			t.Fatalf("existingIds = %#v", existing)
		}
		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/assets/device/device-1", token, nil, nil)
		w5RequireStatus(t, "device assets", resp, http.StatusOK)
		ids := w5DecodeArray(t, body)
		if len(ids) != 1 || ids[0] != "device-asset-photo.jpg" {
			t.Fatalf("device assets = %#v", ids)
		}
	})

	t.Run("asset get update stats", func(t *testing.T) {
		resp, body := w5Do(t, http.MethodGet, server.URL+"/api/assets/"+assetID, token, nil, nil)
		w5RequireStatus(t, "get asset", resp, http.StatusOK)
		asset := w5DecodeMap(t, body)
		if asset["ownerId"] != userID || asset["type"] != "IMAGE" {
			t.Fatalf("asset = %#v", asset)
		}
		if _, ok := asset["exifInfo"].(map[string]any); !ok {
			t.Fatalf("asset exifInfo missing")
		}

		resp, body = w5DoJSON(t, http.MethodPut, server.URL+"/api/assets/"+assetID, token,
			map[string]any{"isFavorite": true, "latitude": 52.52, "longitude": 13.405, "rating": 5}, nil)
		w5RequireStatus(t, "update asset", resp, http.StatusOK)
		updated := w5DecodeMap(t, body)
		if updated["isFavorite"] != true {
			t.Fatalf("isFavorite = %#v", updated["isFavorite"])
		}
		exif, _ := updated["exifInfo"].(map[string]any)
		if exif == nil || exif["latitude"] != 52.52 || exif["longitude"] != 13.405 {
			t.Fatalf("updated exif = %#v", exif)
		}

		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/assets/statistics", token, nil, nil)
		w5RequireStatus(t, "asset statistics", resp, http.StatusOK)
		stats := w5DecodeMap(t, body)
		if stats["images"] != float64(1) || stats["total"] != float64(1) {
			t.Fatalf("statistics = %#v", stats)
		}
	})

	// ---- albums -----------------------------------------------------------
	var albumID string
	t.Run("albums", func(t *testing.T) {
		resp, body := w5DoJSON(t, http.MethodPost, server.URL+"/api/albums", token,
			map[string]any{"albumName": "Trip", "description": "", "assetIds": []string{assetID}}, nil)
		w5RequireStatus(t, "create album", resp, http.StatusCreated)
		album := w5DecodeMap(t, body)
		albumID = w5StringField(t, album, "id")
		if album["assetCount"] != float64(1) {
			t.Fatalf("album assetCount = %#v", album["assetCount"])
		}

		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/albums/"+albumID, token, nil, nil)
		w5RequireStatus(t, "get album", resp, http.StatusOK)
		got := w5DecodeMap(t, body)
		if got["albumName"] != "Trip" || len(got["assets"].([]any)) != 1 {
			t.Fatalf("album = %#v", got)
		}

		resp, _ = w5DoJSON(t, http.MethodPatch, server.URL+"/api/albums/"+albumID, token,
			map[string]any{"albumName": "Trip 2025"}, nil)
		w5RequireStatus(t, "update album", resp, http.StatusOK)

		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/albums", token, nil, nil)
		w5RequireStatus(t, "list albums", resp, http.StatusOK)
		if len(w5DecodeArray(t, body)) != 1 {
			t.Fatalf("albums = %s", string(body))
		}

		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/albums/statistics", token, nil, nil)
		w5RequireStatus(t, "album statistics", resp, http.StatusOK)
		albumStats := w5DecodeMap(t, body)
		if albumStats["owned"] != float64(1) {
			t.Fatalf("album statistics = %#v", albumStats)
		}

		resp, body = w5DoJSON(t, http.MethodPut, server.URL+"/api/albums/"+albumID+"/assets", token,
			map[string]any{"ids": []string{assetID}}, nil)
		w5RequireStatus(t, "add album assets", resp, http.StatusOK)
		if len(w5DecodeArray(t, body)) != 1 {
			t.Fatalf("add album assets body = %s", string(body))
		}

		resp, _ = w5DoJSON(t, http.MethodDelete, server.URL+"/api/albums/"+albumID+"/assets", token,
			map[string]any{"ids": []string{assetID}}, nil)
		w5RequireStatus(t, "remove album assets", resp, http.StatusOK)

		resp, body = w5DoJSON(t, http.MethodPut, server.URL+"/api/albums/assets", token,
			map[string]any{"albumIds": []string{albumID}, "assetIds": []string{assetID}}, nil)
		w5RequireStatus(t, "bulk album assets", resp, http.StatusOK)
		if w5DecodeMap(t, body)["success"] != true {
			t.Fatalf("bulk album response = %s", string(body))
		}
	})

	// ---- search -----------------------------------------------------------
	t.Run("search", func(t *testing.T) {
		width, height := 96, 64
		lat, lon := 52.52, 13.405
		original := createdAt
		if err := st.UpsertAssetExif(&store.AssetExif{
			AssetID:          assetID,
			City:             "Berlin",
			State:            "Berlin",
			Country:          "Germany",
			Latitude:         &lat,
			Longitude:        &lon,
			DateTimeOriginal: &original,
			ExifImageWidth:   &width,
			ExifImageHeight:  &height,
		}); err != nil {
			t.Fatalf("upsert exif: %v", err)
		}

		resp, body := w5DoJSON(t, http.MethodPost, server.URL+"/api/search/metadata", token,
			map[string]any{"query": "photo", "size": 10}, nil)
		w5RequireStatus(t, "search metadata", resp, http.StatusOK)
		search := w5DecodeMap(t, body)
		assetsBlock := search["assets"].(map[string]any)
		if assetsBlock["total"].(float64) < 1 || assetsBlock["count"].(float64) != 1 {
			t.Fatalf("search assets = %#v", assetsBlock)
		}
		if assetsBlock["facets"] == nil || search["albums"] == nil {
			t.Fatalf("search facets/albums missing")
		}

		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/search/cities", token, nil, nil)
		w5RequireStatus(t, "search cities", resp, http.StatusOK)
		cities := w5DecodeArray(t, body)
		if len(cities) != 1 {
			t.Fatalf("cities = %s", string(body))
		}
		cityExif := cities[0].(map[string]any)["exifInfo"].(map[string]any)
		if cityExif["city"] != "Berlin" {
			t.Fatalf("city = %#v", cityExif)
		}

		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/search/explore", token, nil, nil)
		w5RequireStatus(t, "search explore", resp, http.StatusOK)
		explore := w5DecodeArray(t, body)
		if len(explore) != 1 {
			t.Fatalf("explore = %s", string(body))
		}
		items := explore[0].(map[string]any)["items"].([]any)
		if len(items) != 1 || items[0].(map[string]any)["value"] != "Berlin" {
			t.Fatalf("explore items = %#v", items)
		}

		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/search/places?name=Ber", token, nil, nil)
		w5RequireStatus(t, "search places", resp, http.StatusOK)
		if len(w5DecodeArray(t, body)) != 1 {
			t.Fatalf("places = %s", string(body))
		}

		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/search/suggestions?query=Ber", token, nil, nil)
		w5RequireStatus(t, "search suggestions", resp, http.StatusOK)
		found := false
		for _, raw := range w5DecodeArray(t, body) {
			if raw == "Berlin" {
				found = true
			}
		}
		if !found {
			t.Fatalf("suggestions = %s", string(body))
		}

		resp, body = w5DoJSON(t, http.MethodPost, server.URL+"/api/search/statistics", token,
			map[string]any{"query": "photo"}, nil)
		w5RequireStatus(t, "search statistics", resp, http.StatusOK)
		if w5DecodeMap(t, body)["total"] != float64(1) {
			t.Fatalf("search statistics = %s", string(body))
		}

		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/map/markers", token, nil, nil)
		w5RequireStatus(t, "map markers", resp, http.StatusOK)
		markers := w5DecodeArray(t, body)
		if len(markers) != 1 || markers[0].(map[string]any)["lat"] != 52.52 {
			t.Fatalf("markers = %s", string(body))
		}
	})

	t.Run("memories", func(t *testing.T) {
		resp, body := w5Do(t, http.MethodGet, server.URL+"/api/memories", token, nil, nil)
		w5RequireStatus(t, "memories", resp, http.StatusOK)
		memories := w5DecodeArray(t, body)
		if len(memories) != 1 {
			t.Fatalf("memories = %s", string(body))
		}
		group := memories[0].(map[string]any)
		data := group["data"].(map[string]any)
		if data["year"] != float64(createdAt.Year()) {
			t.Fatalf("memory year = %#v, want %d", data["year"], createdAt.Year())
		}
	})

	// ---- people -----------------------------------------------------------
	var personID string
	t.Run("people", func(t *testing.T) {
		personID = store.NewUUIDv4()
		faceAsset := assetID
		if err := st.UpsertPerson(&store.Person{
			ID: personID, OwnerID: userID, Name: "Alice", FaceAssetID: &faceAsset, Color: "#ff8800",
		}); err != nil {
			t.Fatalf("upsert person: %v", err)
		}
		if err := st.UpsertAssetFace(&store.AssetFace{
			AssetID: assetID, PersonID: &personID, OwnerID: userID,
			ImageWidth: 96, ImageHeight: 64,
			BoundingBoxX1: 10, BoundingBoxY1: 10, BoundingBoxX2: 40, BoundingBoxY2: 40,
			SourceType: "machine-learning", IsVisible: true,
		}); err != nil {
			t.Fatalf("upsert face: %v", err)
		}

		resp, body := w5Do(t, http.MethodGet, server.URL+"/api/people", token, nil, nil)
		w5RequireStatus(t, "list people", resp, http.StatusOK)
		people := w5DecodeMap(t, body)
		if people["total"] != float64(1) || len(people["people"].([]any)) != 1 {
			t.Fatalf("people = %#v", people)
		}

		resp, body = w5DoJSON(t, http.MethodPut, server.URL+"/api/people/"+personID, token,
			map[string]any{"name": "Bob", "isFavorite": true}, nil)
		w5RequireStatus(t, "update person", resp, http.StatusOK)
		if w5DecodeMap(t, body)["name"] != "Bob" {
			t.Fatalf("updated person = %s", string(body))
		}

		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/people/"+personID+"/statistics", token, nil, nil)
		w5RequireStatus(t, "person statistics", resp, http.StatusOK)
		if w5DecodeMap(t, body)["assets"] != float64(1) {
			t.Fatalf("person statistics = %s", string(body))
		}

		resp, _ = w5Do(t, http.MethodGet, server.URL+"/api/people/"+personID+"/thumbnail", token, nil, nil)
		w5RequireStatus(t, "person thumbnail", resp, http.StatusOK)
		if !strings.HasPrefix(resp.Header.Get("Content-Type"), "image/jpeg") {
			t.Fatalf("person thumbnail content-type = %q", resp.Header.Get("Content-Type"))
		}
	})

	// ---- sync stream ------------------------------------------------------
	t.Run("sync", func(t *testing.T) {
		// A second account must not leak into the caller's auth-user stream.
		resp, body := w5DoJSON(t, http.MethodPost, server.URL+"/api/admin/users", token,
			map[string]any{"email": "other@example.com", "password": "password123", "name": "Other"}, nil)
		w5RequireStatus(t, "create other user", resp, http.StatusCreated, http.StatusOK)

		resp, body = w5DoJSON(t, http.MethodPost, server.URL+"/api/sync/stream", token,
			map[string]any{
				"reset": true,
				"types": []string{"AuthUsersV2", "AssetsV2", "AssetExifsV1", "AlbumsV2", "PeopleV1"},
			}, nil)
		w5RequireStatus(t, "sync stream", resp, http.StatusOK)
		if contentType := resp.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "application/jsonlines+json") {
			t.Fatalf("sync content-type = %q", contentType)
		}
		lines := w5ParseSync(t, body)
		if len(lines) == 0 {
			t.Fatalf("empty sync stream")
		}
		for _, required := range []string{"AuthUserV2", "AssetV2", "AssetExifV1", "AlbumV2", "PersonV1", "SyncCompleteV1"} {
			if w5FindSync(lines, required, "") == nil {
				t.Fatalf("sync stream missing %s: %s", required, string(body))
			}
		}
		authUsers := 0
		for _, line := range lines {
			if line.Type != "AuthUserV2" {
				continue
			}
			authUsers++
			if got, _ := line.Data["id"].(string); got != userID {
				t.Fatalf("AuthUserV2 leaked user %s: %s", got, string(body))
			}
		}
		if authUsers != 1 {
			t.Fatalf("AuthUserV2 count = %d, want only the caller: %s", authUsers, string(body))
		}
		assetLine := w5FindSync(lines, "AssetV2", assetID)
		if assetLine == nil {
			t.Fatalf("AssetV2 for %s missing", assetID)
		}
		if duration, ok := assetLine.Data["duration"]; !ok || duration != nil {
			t.Fatalf("AssetV2 duration = %#v (present=%v), want null", duration, ok)
		}
		if exifLine := w5FindSync(lines, "AssetExifV1", assetID); exifLine == nil {
			t.Fatalf("AssetExifV1 for %s missing", assetID)
		}
		if albumLine := w5FindSync(lines, "AlbumV2", albumID); albumLine == nil {
			t.Fatalf("AlbumV2 for %s missing", albumID)
		}
		if personLine := w5FindSync(lines, "PersonV1", personID); personLine == nil {
			t.Fatalf("PersonV1 for %s missing", personID)
		}
		complete := w5FindSync(lines, "SyncCompleteV1", "")
		if complete == nil || complete.Ack == "" {
			t.Fatalf("SyncCompleteV1 missing ack")
		}
		ackParts := strings.SplitN(complete.Ack, "|", 2)
		if len(ackParts) != 2 || !w5UUIDv7(ackParts[1]) {
			t.Fatalf("sync complete ack = %q, want UUIDv7", complete.Ack)
		}

		acks := make([]string, 0, len(lines))
		for _, line := range lines {
			if line.Ack != "" {
				acks = append(acks, line.Ack)
			}
		}
		resp, _ = w5DoJSON(t, http.MethodPost, server.URL+"/api/sync/ack", token,
			map[string]any{"acks": acks}, nil)
		w5RequireStatus(t, "sync ack", resp, http.StatusNoContent, http.StatusOK)

		resp, body = w5DoJSON(t, http.MethodPost, server.URL+"/api/sync/stream", token,
			map[string]any{
				"reset": false,
				"types": []string{"AuthUsersV2", "AssetsV2", "AssetExifsV1", "AlbumsV2", "PeopleV1"},
			}, nil)
		w5RequireStatus(t, "incremental sync", resp, http.StatusOK)
		incremental := w5ParseSync(t, body)
		if len(incremental) != 1 || incremental[0].Type != "SyncCompleteV1" {
			t.Fatalf("incremental sync = %s", string(body))
		}
	})

	// ---- thumbnails + originals ------------------------------------------
	t.Run("media", func(t *testing.T) {
		thumbPath := thumbs.PathFor(assetID, "thumbnail")
		_ = os.Remove(thumbPath)
		resp, first := w5Do(t, http.MethodGet, server.URL+"/api/assets/"+assetID+"/thumbnail", token, nil, nil)
		w5RequireStatus(t, "thumbnail", resp, http.StatusOK)
		if !strings.HasPrefix(resp.Header.Get("Content-Type"), "image/jpeg") {
			t.Fatalf("thumbnail content-type = %q", resp.Header.Get("Content-Type"))
		}
		if cache := resp.Header.Get("Cache-Control"); !strings.Contains(cache, "immutable") {
			t.Fatalf("thumbnail cache-control = %q", cache)
		}
		if len(first) < 2 || first[0] != 0xFF || first[1] != 0xD8 {
			t.Fatalf("thumbnail is not a JPEG")
		}
		resp, second := w5Do(t, http.MethodGet, server.URL+"/api/assets/"+assetID+"/thumbnail", token, nil, nil)
		w5RequireStatus(t, "cached thumbnail", resp, http.StatusOK)
		if !bytes.Equal(first, second) {
			t.Fatalf("cached thumbnail differs")
		}
		resp, _ = w5Do(t, http.MethodGet, server.URL+"/api/assets/"+assetID+"/thumbnail?size=preview", token, nil, nil)
		w5RequireStatus(t, "preview thumbnail", resp, http.StatusOK)

		client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		}}
		req, _ := http.NewRequest(http.MethodGet, server.URL+"/api/assets/"+assetID+"/original", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Forwarded-For", "10.0.0.5")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("original: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("original status = %d, want 302", resp.StatusCode)
		}
		location := resp.Header.Get("Location")
		signed, err := url.Parse(location)
		if err != nil {
			t.Fatalf("parse signed url %q: %v", location, err)
		}
		if signed.Host != "lan.media.example.com" {
			t.Fatalf("signed url host = %q, want LAN stream host (LAN split-horizon)", signed.Host)
		}
		query := signed.Query()
		expiry, err := strconv.ParseInt(query.Get("exp"), 10, 64)
		if err != nil || expiry < time.Now().Add(5*time.Hour).Unix() {
			t.Fatalf("signed expiry = %q (%v)", query.Get("exp"), err)
		}
		mac := hmac.New(sha256.New, []byte("test-stream-secret"))
		mac.Write([]byte(signed.EscapedPath() + "|" + query.Get("exp")))
		wantSignature := hex.EncodeToString(mac.Sum(nil))
		if !hmac.Equal([]byte(query.Get("sig")), []byte(wantSignature)) {
			t.Fatalf("signed url signature = %q, want %q", query.Get("sig"), wantSignature)
		}

		resp, proxied := w5Do(t, http.MethodGet, server.URL+"/api/assets/"+assetID+"/original?proxy=1", token, nil, nil)
		w5RequireStatus(t, "proxied original", resp, http.StatusOK)
		if !bytes.Equal(proxied, photo) {
			t.Fatalf("proxied original differs from upload (%d vs %d bytes)", len(proxied), len(photo))
		}
	})

	// ---- shared links -----------------------------------------------------
	var sharedLinkID, sharedLinkKey string
	t.Run("shared links", func(t *testing.T) {
		resp, body := w5DoJSON(t, http.MethodPost, server.URL+"/api/shared-links", token,
			map[string]any{
				"type": "INDIVIDUAL", "assetIds": []string{assetID},
				"allowDownload": true, "showMetadata": true,
			}, nil)
		w5RequireStatus(t, "create shared link", resp, http.StatusCreated)
		link := w5DecodeMap(t, body)
		sharedLinkID = w5StringField(t, link, "id")
		sharedLinkKey = w5StringField(t, link, "key")
		if len(link["assets"].([]any)) != 1 {
			t.Fatalf("shared link assets = %#v", link["assets"])
		}

		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/shared-links", token, nil, nil)
		w5RequireStatus(t, "list shared links", resp, http.StatusOK)
		if len(w5DecodeArray(t, body)) != 1 {
			t.Fatalf("shared links = %s", string(body))
		}

		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/shared-links/me?key="+url.QueryEscape(sharedLinkKey), "", nil, nil)
		w5RequireStatus(t, "shared link me", resp, http.StatusOK)
		if w5DecodeMap(t, body)["id"] != sharedLinkID {
			t.Fatalf("shared link me = %s", string(body))
		}

		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/assets/"+assetID+"?key="+url.QueryEscape(sharedLinkKey), "", nil, nil)
		w5RequireStatus(t, "shared link asset", resp, http.StatusOK)
		if w5DecodeMap(t, body)["id"] != assetID {
			t.Fatalf("shared link asset = %s", string(body))
		}

		resp, _ = w5Do(t, http.MethodGet, server.URL+"/api/shared-links/"+sharedLinkID, token, nil, nil)
		w5RequireStatus(t, "get shared link", resp, http.StatusOK)
	})

	// ---- trash ------------------------------------------------------------
	t.Run("trash", func(t *testing.T) {
		resp, _ := w5DoJSON(t, http.MethodDelete, server.URL+"/api/assets", token,
			map[string]any{"ids": []string{assetID}, "force": false}, nil)
		w5RequireStatus(t, "trash asset", resp, http.StatusNoContent)

		resp, body := w5Do(t, http.MethodGet, server.URL+"/api/assets/"+assetID, token, nil, nil)
		w5RequireStatus(t, "get trashed asset", resp, http.StatusOK)
		if w5DecodeMap(t, body)["isTrashed"] != true {
			t.Fatalf("asset was not trashed")
		}

		resp, _ = w5DoJSON(t, http.MethodPost, server.URL+"/api/trash/restore/assets", token,
			map[string]any{"ids": []string{assetID}}, nil)
		w5RequireStatus(t, "restore assets", resp, http.StatusOK, http.StatusNoContent)

		resp, body = w5Do(t, http.MethodGet, server.URL+"/api/assets/"+assetID, token, nil, nil)
		w5RequireStatus(t, "get restored asset", resp, http.StatusOK)
		if w5DecodeMap(t, body)["isTrashed"] != false {
			t.Fatalf("asset was not restored")
		}

		resp, _ = w5DoJSON(t, http.MethodDelete, server.URL+"/api/assets", token,
			map[string]any{"ids": []string{assetID}, "force": false}, nil)
		w5RequireStatus(t, "re-trash asset", resp, http.StatusNoContent)
		resp, _ = w5Do(t, http.MethodPost, server.URL+"/api/trash/empty", token, nil, nil)
		w5RequireStatus(t, "empty trash", resp, http.StatusNoContent)
		resp, _ = w5Do(t, http.MethodGet, server.URL+"/api/assets/"+assetID, token, nil, nil)
		w5RequireStatus(t, "get emptied asset", resp, http.StatusNotFound)
	})

	t.Run("force delete", func(t *testing.T) {
		second := w5JPEG(t, 30, 120, 200)
		resp, body := w5MultipartUpload(t, server.URL+"/api/assets", token, "photo2.jpg", time.Now().UTC(), second, nil)
		w5RequireStatus(t, "upload second", resp, http.StatusCreated)
		secondID := w5StringField(t, w5DecodeMap(t, body), "id")
		if mock.countSuffix("photo2.jpg") != 1 {
			t.Fatalf("second upload did not reach WebDAV")
		}
		resp, _ = w5DoJSON(t, http.MethodDelete, server.URL+"/api/assets", token,
			map[string]any{"ids": []string{secondID}, "force": true}, nil)
		w5RequireStatus(t, "force delete", resp, http.StatusNoContent)
		if mock.countSuffix("photo2.jpg") != 0 {
			t.Fatalf("force delete left the original on WebDAV")
		}
		resp, _ = w5Do(t, http.MethodGet, server.URL+"/api/assets/"+secondID+"/thumbnail", token, nil, nil)
		w5RequireStatus(t, "force deleted thumbnail", resp, http.StatusNotFound)
	})

	t.Run("cleanup", func(t *testing.T) {
		resp, _ := w5Do(t, http.MethodDelete, server.URL+"/api/albums/"+albumID, token, nil, nil)
		w5RequireStatus(t, "delete album", resp, http.StatusNoContent)
		resp, _ = w5Do(t, http.MethodDelete, server.URL+"/api/shared-links/"+sharedLinkID, token, nil, nil)
		w5RequireStatus(t, "delete shared link", resp, http.StatusNoContent)
	})
}
