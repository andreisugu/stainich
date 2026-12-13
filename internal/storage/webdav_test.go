package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSignStreamURL(t *testing.T) {
	secret := "s3cr3t-key"
	ttl := 6 * time.Hour
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)
	c, err := NewClient("http://dav.local", "u", "p", "http://stream.local/stream/", secret, ttl)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if !c.CanSignStream() {
		t.Fatal("CanSignStream = false, want true")
	}
	got, err := c.SignStreamURL("photos/a b/c.jpg", now)
	if err != nil {
		t.Fatalf("SignStreamURL: %v", err)
	}
	encoded := "photos/a%20b/c.jpg"
	exp := now.Add(ttl).Unix()
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "/stream/%s|%d", encoded, exp)
	want := fmt.Sprintf("http://stream.local/stream/%s?exp=%d&sig=%s", encoded, exp, hex.EncodeToString(mac.Sum(nil)))
	if got != want {
		t.Fatalf("SignStreamURL\n got: %s\nwant: %s", got, want)
	}
	if !strings.Contains(got, "exp="+strconv.FormatInt(exp, 10)) {
		t.Fatalf("signed URL missing exp: %s", got)
	}
}

// TestSignStreamURLSignPath pins the generic contract: the prefix in the signed
// message and the prefix in the URL both come from configuration, and the
// default stays byte-identical to the historical "/stream/" form.
func TestSignStreamURLSignPath(t *testing.T) {
	const secret = "s3cr3t-key"
	now := time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC)

	cases := []struct {
		name     string
		baseURL  string
		signPath string
		wantBase string
	}{
		{
			name:     "default path",
			baseURL:  "http://media.example.com:8080/stream",
			wantBase: "http://media.example.com:8080/stream",
		},
		{
			name:     "custom path",
			baseURL:  "https://media.example.com/signed",
			signPath: "/stainich-stream/",
			wantBase: "https://media.example.com/signed/stainich-stream",
		},
		{
			name:     "custom path already in base",
			baseURL:  "https://media.example.com/stainich-stream",
			signPath: "/stainich-stream/",
			wantBase: "https://media.example.com/stainich-stream",
		},
		{
			name:     "base without trailing slash is completed",
			baseURL:  "https://media.example.com",
			signPath: "stream/",
			wantBase: "https://media.example.com/stream",
		},
		{
			name:     "sign path below a base prefix keeps the prefix",
			baseURL:  "https://cdn.example.com/media",
			signPath: "/stream/",
			wantBase: "https://cdn.example.com/media/stream",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewClient("http://dav.local", "u", "p", tc.baseURL, secret, 6*time.Hour)
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			if tc.signPath != "" {
				if err := c.SetStreamSignPath(tc.signPath); err != nil {
					t.Fatalf("SetStreamSignPath(%q): %v", tc.signPath, err)
				}
			}
			got, err := c.SignStreamURL("photos/a b/c.jpg", now)
			if err != nil {
				t.Fatalf("SignStreamURL: %v", err)
			}

			encoded := "photos/a%20b/c.jpg"
			exp := now.Add(6 * time.Hour).Unix()
			mac := hmac.New(sha256.New, []byte(secret))
			fmt.Fprintf(mac, "%s%s|%d", c.StreamSignPath(), encoded, exp)
			want := fmt.Sprintf("%s/%s?exp=%d&sig=%s",
				tc.wantBase, encoded, exp, hex.EncodeToString(mac.Sum(nil)))
			if got != want {
				t.Fatalf("SignStreamURL\n got: %s\nwant: %s", got, want)
			}
			if tc.signPath != "" && !strings.Contains(got, tc.signPath) {
				t.Fatalf("signed URL %s does not use sign path %q", got, tc.signPath)
			}
		})
	}
}

func TestSetStreamSignPathRejectsAmbiguousPrefixes(t *testing.T) {
	c, err := NewClient("http://dav.local", "", "", "", "k", time.Hour)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	for _, p := range []string{"a/../b/", "/a?b/", "/a#b/", `\a\`, "/a%2e%2e/", "//"} {
		if err := c.SetStreamSignPath(p); err == nil {
			t.Fatalf("SetStreamSignPath(%q) = nil error, want rejection", p)
		}
	}
	if got := c.StreamSignPath(); got != DefaultStreamSignPath {
		t.Fatalf("rejected prefix changed the client: %q", got)
	}
	if err := c.SetStreamSignPath("  "); err != nil {
		t.Fatalf("empty prefix: %v", err)
	}
	if got := c.StreamSignPath(); got != DefaultStreamSignPath {
		t.Fatalf("empty prefix = %q, want %q", got, DefaultStreamSignPath)
	}
}

func TestSignStreamURLRejectsTraversal(t *testing.T) {
	c, err := NewClient("http://dav.local", "", "", "http://stream.local/stream", "k", time.Hour)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	for _, p := range []string{"", "/", "../etc/passwd", "a/../../b", "a//b"} {
		if _, err := c.SignStreamURL(p, time.Unix(0, 0)); err == nil {
			t.Fatalf("SignStreamURL(%q) = nil error, want rejection", p)
		}
	}
	noSecret, err := NewClient("http://dav.local", "", "", "", "", time.Hour)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if noSecret.CanSignStream() {
		t.Fatal("CanSignStream = true without secret")
	}
	if _, err := noSecret.SignStreamURL("a.jpg", time.Unix(0, 0)); err == nil {
		t.Fatal("SignStreamURL without secret: want error")
	}
}

func TestListDir(t *testing.T) {
	dav := newFakeDAV()
	dav.addFile("Photos/2024/a.jpg", []byte("aaa"))
	dav.addFile("Photos/2024/b.png", []byte("bbbb"))
	dav.addDir("Photos/2024/Sub")
	dav.addFile("Photos/2024/Sub/c.mp4", []byte("ccccc"))

	srv := httptest.NewServer(dav)
	defer srv.Close()

	c, err := NewClient(srv.URL, "u", "p", "", "", 0)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()
	for _, ns := range []string{"default", "prefixed"} {
		dav.mu.Lock()
		dav.ns = ns
		dav.mu.Unlock()
		entries, err := c.ListDir(ctx, "Photos/2024")
		if err != nil {
			t.Fatalf("[%s] ListDir: %v", ns, err)
		}
		byName := map[string]Entry{}
		for _, e := range entries {
			byName[e.Name] = e
		}
		if len(entries) != 3 {
			t.Fatalf("[%s] got %d entries (%v), want 3", ns, len(entries), names(entries))
		}
		a, ok := byName["a.jpg"]
		if !ok {
			t.Fatalf("[%s] missing a.jpg in %v", ns, names(entries))
		}
		if a.IsDir || a.Size != 3 || a.RelPath != "Photos/2024/a.jpg" {
			t.Fatalf("[%s] a.jpg = %+v", ns, a)
		}
		sub, ok := byName["Sub"]
		if !ok || !sub.IsDir {
			t.Fatalf("[%s] Sub = %+v, ok=%v", ns, sub, ok)
		}
		if sub.Size != 0 {
			t.Fatalf("[%s] dir size = %d, want 0", ns, sub.Size)
		}
		if a.ModTime.IsZero() {
			t.Fatalf("[%s] ModTime not parsed", ns)
		}
	}
}

func TestMkcolAllAndPutStream(t *testing.T) {
	dav := newFakeDAV()
	srv := httptest.NewServer(dav)
	defer srv.Close()

	c, err := NewClient(srv.URL, "u", "p", "", "", time.Hour)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()
	if err := c.MkcolAll(ctx, "a/b/c"); err != nil {
		t.Fatalf("MkcolAll: %v", err)
	}
	for _, d := range []string{"a", "a/b", "a/b/c"} {
		if !dav.hasDir(d) {
			t.Fatalf("directory %q not created", d)
		}
	}
	payload := "streamed-body"
	if err := c.PutStream(ctx, "a/b/c/nested/file.txt", strings.NewReader(payload), int64(len(payload)), "text/plain"); err != nil {
		t.Fatalf("PutStream: %v", err)
	}
	if got := string(dav.file("a/b/c/nested/file.txt")); got != payload {
		t.Fatalf("stored body = %q, want %q", got, payload)
	}
	// Overwriting an existing path must also succeed.
	if err := c.PutStream(ctx, "a/b/c/nested/file.txt", strings.NewReader("v2"), 2, "text/plain"); err != nil {
		t.Fatalf("PutStream overwrite: %v", err)
	}
	if got := string(dav.file("a/b/c/nested/file.txt")); got != "v2" {
		t.Fatalf("overwritten body = %q", got)
	}
	if err := c.DeleteFile(ctx, "a/b/c/nested/file.txt"); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if err := c.DeleteFile(ctx, "a/b/c/nested/file.txt"); err != nil {
		t.Fatalf("DeleteFile missing: %v", err)
	}
}

func TestReadRange(t *testing.T) {
	dav := newFakeDAV()
	dav.addFile("data/blob.bin", []byte("0123456789"))
	srv := httptest.NewServer(dav)
	defer srv.Close()

	c, err := NewClient(srv.URL, "", "", "", "", 0)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	buf, total, err := c.ReadRange(context.Background(), "data/blob.bin", 2, 4)
	if err != nil {
		t.Fatalf("ReadRange: %v", err)
	}
	if string(buf) != "2345" {
		t.Fatalf("ReadRange body = %q, want 2345", buf)
	}
	if total != 10 {
		t.Fatalf("ReadRange total = %d, want 10", total)
	}
	// Open-ended tail range.
	buf, total, err = c.ReadRange(context.Background(), "data/blob.bin", 7, 0)
	if err != nil {
		t.Fatalf("ReadRange tail: %v", err)
	}
	if string(buf) != "789" || total != 10 {
		t.Fatalf("ReadRange tail = %q total=%d", buf, total)
	}
}

func TestProxyStreamPartialContent(t *testing.T) {
	dav := newFakeDAV()
	dav.addFile("video/clip.mp4", []byte("0123456789"))
	srv := httptest.NewServer(dav)
	defer srv.Close()

	c, err := NewClient(srv.URL, "", "", "", "", 0)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	req := httptest.NewRequest(http.MethodGet, "/api/assets/x/original", nil)
	req.Header.Set("Range", "bytes=0-3")
	rec := httptest.NewRecorder()
	if err := c.ProxyStream(rec, req, "video/clip.mp4", "video/mp4"); err != nil {
		t.Fatalf("ProxyStream: %v", err)
	}
	res := rec.Result()
	defer res.Body.Close()
	if res.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", res.StatusCode)
	}
	body, _ := io.ReadAll(res.Body)
	if string(body) != "0123" {
		t.Fatalf("body = %q, want 0123", body)
	}
	if got := res.Header.Get("Content-Range"); got != "bytes 0-3/10" {
		t.Fatalf("Content-Range = %q", got)
	}
	if got := res.Header.Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("Accept-Ranges = %q", got)
	}
	if got := res.Header.Get("Content-Type"); got != "video/mp4" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := res.Header.Get("Content-Length"); got != "4" {
		t.Fatalf("Content-Length = %q", got)
	}
}

func TestProxyStreamFullBody(t *testing.T) {
	const payload = "the whole original, byte for byte"
	dav := newFakeDAV()
	dav.addFile("photos/one.jpg", []byte(payload))
	srv := httptest.NewServer(dav)
	defer srv.Close()

	c, err := NewClient(srv.URL, "", "", "", "", 0)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	rec := httptest.NewRecorder()
	if err := c.ProxyStream(rec, httptest.NewRequest(http.MethodGet, "/api/assets/x/original", nil),
		"photos/one.jpg", "image/jpeg"); err != nil {
		t.Fatalf("ProxyStream: %v", err)
	}
	res := rec.Result()
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	body, _ := io.ReadAll(res.Body)
	if string(body) != payload {
		t.Fatalf("body = %q, want %q", body, payload)
	}
	if got := res.Header.Get("Content-Length"); got != strconv.Itoa(len(payload)) {
		t.Fatalf("Content-Length = %q, want %d", got, len(payload))
	}
	if got := res.Header.Get("Content-Type"); got != "image/jpeg" {
		t.Fatalf("Content-Type = %q, want image/jpeg", got)
	}
	if got := res.Header.Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("Accept-Ranges = %q, want bytes", got)
	}
}

// TestProxyStreamHeadStaysHead pins the upstream method: a proxied HEAD must not
// become a GET, because the WebDAV host would then start streaming an original
// whose body the proxy discards, and the connection could not be reused.
func TestProxyStreamHeadStaysHead(t *testing.T) {
	var mu sync.Mutex
	var methods []string
	const payload = "0123456789"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		methods = append(methods, r.Method)
		mu.Unlock()
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("ETag", `"abc"`)
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			io.WriteString(w, payload)
		}
	}))
	defer upstream.Close()

	c, err := NewClient(upstream.URL, "", "", "", "", 0)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	rec := httptest.NewRecorder()
	if err := c.ProxyStream(rec, httptest.NewRequest(http.MethodHead, "/api/assets/x/original", nil),
		"video/clip.mp4", "video/mp4"); err != nil {
		t.Fatalf("ProxyStream: %v", err)
	}
	mu.Lock()
	got := append([]string(nil), methods...)
	mu.Unlock()
	if len(got) != 1 || got[0] != http.MethodHead {
		t.Fatalf("upstream methods = %v, want [HEAD]", got)
	}

	res := rec.Result()
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", res.StatusCode)
	}
	body, _ := io.ReadAll(res.Body)
	if len(body) != 0 {
		t.Fatalf("HEAD body = %q, want empty", body)
	}
	if got := res.Header.Get("Content-Length"); got != strconv.Itoa(len(payload)) {
		t.Fatalf("Content-Length = %q, want %d", got, len(payload))
	}
	if got := res.Header.Get("ETag"); got != `"abc"` {
		t.Fatalf("ETag = %q, want %q", got, `"abc"`)
	}
	if got := res.Header.Get("Content-Type"); got != "video/mp4" {
		t.Fatalf("Content-Type = %q, want video/mp4", got)
	}
}

func TestProxyStreamMissing(t *testing.T) {
	srv := httptest.NewServer(newFakeDAV())
	defer srv.Close()
	c, err := NewClient(srv.URL, "", "", "", "", 0)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	rec := httptest.NewRecorder()
	err = c.ProxyStream(rec, httptest.NewRequest(http.MethodGet, "/x", nil), "nope.jpg", "image/jpeg")
	if err == nil {
		t.Fatal("ProxyStream missing file: want error")
	}
}

func names(entries []Entry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Name)
	}
	sort.Strings(out)
	return out
}

// fakeDAV is a tiny in-memory WebDAV server good enough for the client tests.
type fakeDAV struct {
	mu    sync.Mutex
	ns    string
	files map[string][]byte
	dirs  map[string]bool
}

func newFakeDAV() *fakeDAV {
	return &fakeDAV{ns: "default", files: map[string][]byte{}, dirs: map[string]bool{"": true}}
}

func (d *fakeDAV) addFile(rel string, body []byte) {
	d.mu.Lock()
	defer d.mu.Unlock()
	rel = strings.Trim(rel, "/")
	d.files[rel] = body
	dir := parentDir(rel)
	for dir != "" {
		d.dirs[dir] = true
		dir = parentDir(dir)
	}
}

func (d *fakeDAV) addDir(rel string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	rel = strings.Trim(rel, "/")
	for rel != "" {
		d.dirs[rel] = true
		rel = parentDir(rel)
	}
}

func (d *fakeDAV) hasDir(rel string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.dirs[strings.Trim(rel, "/")]
}

func (d *fakeDAV) file(rel string) []byte {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.files[strings.Trim(rel, "/")]
}

func parentDir(rel string) string {
	if i := strings.LastIndex(rel, "/"); i > 0 {
		return rel[:i]
	}
	return ""
}

func (d *fakeDAV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rel := strings.Trim(r.URL.Path, "/")
	switch r.Method {
	case "PROPFIND":
		d.propfind(w, rel)
	case "MKCOL":
		d.mkcol(w, rel)
	case http.MethodPut:
		d.put(w, r, rel)
	case http.MethodGet:
		d.get(w, r, rel)
	case http.MethodHead:
		d.get(w, r, rel)
	case http.MethodDelete:
		d.delete(w, rel)
	default:
		http.Error(w, "unsupported", http.StatusMethodNotAllowed)
	}
}

func (d *fakeDAV) propfind(w http.ResponseWriter, rel string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	rel = strings.Trim(rel, "/")
	var items []string
	seenDir := map[string]bool{}
	for f := range d.files {
		if dirOf(f) == rel {
			items = append(items, f)
		}
	}
	for dir := range d.dirs {
		if dir != rel && dirOf(dir) == rel {
			if !seenDir[dir] {
				seenDir[dir] = true
				items = append(items, dir)
			}
		}
	}
	var b strings.Builder
	if d.ns == "prefixed" {
		b.WriteString(`<?xml version="1.0" encoding="utf-8"?><D:multistatus xmlns:D="DAV:">`)
	} else {
		b.WriteString(`<?xml version="1.0" encoding="utf-8"?><multistatus xmlns="DAV:">`)
	}
	writeResp := func(href string, dir bool, size int) {
		p := func(s string) string {
			if d.ns == "prefixed" {
				return "D:" + s
			}
			return s
		}
		b.WriteString("<" + p("response") + "><" + p("href") + ">" + href + "</" + p("href") + ">")
		b.WriteString("<" + p("propstat") + "><" + p("prop") + ">")
		b.WriteString("<" + p("displayname") + ">" + pathBase(href) + "</" + p("displayname") + ">")
		if dir {
			b.WriteString("<" + p("resourcetype") + "><" + p("collection") + "/></" + p("resourcetype") + ">")
		} else {
			b.WriteString("<" + p("resourcetype") + "/>")
			b.WriteString("<" + p("getcontentlength") + ">" + strconv.Itoa(size) + "</" + p("getcontentlength") + ">")
			b.WriteString("<" + p("getcontenttype") + ">application/octet-stream</" + p("getcontenttype") + ">")
		}
		b.WriteString("<" + p("getlastmodified") + ">Wed, 09 Dec 2026 01:00:00 GMT</" + p("getlastmodified") + ">")
		b.WriteString("</" + p("prop") + "><" + p("status") + ">HTTP/1.1 200 OK</" + p("status") + "></" + p("propstat") + ">")
		b.WriteString("</" + p("response") + ">")
	}
	writeResp("/"+rel+"/", true, 0)
	sort.Strings(items)
	for _, it := range items {
		if dir, ok := d.dirs[it]; ok && dir {
			writeResp("/"+it+"/", true, 0)
			continue
		}
		writeResp("/"+it, false, len(d.files[it]))
	}
	if d.ns == "prefixed" {
		b.WriteString("</D:multistatus>")
	} else {
		b.WriteString("</multistatus>")
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.WriteHeader(http.StatusMultiStatus)
	io.WriteString(w, b.String())
}

func (d *fakeDAV) mkcol(w http.ResponseWriter, rel string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.dirs[rel] {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	parent := parentDir(rel)
	if !d.dirs[parent] {
		w.WriteHeader(http.StatusConflict)
		return
	}
	d.dirs[rel] = true
	w.WriteHeader(http.StatusCreated)
}

func (d *fakeDAV) put(w http.ResponseWriter, r *http.Request, rel string) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.dirs[parentDir(rel)] {
		w.WriteHeader(http.StatusConflict)
		return
	}
	_, existed := d.files[rel]
	d.files[rel] = body
	if existed {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (d *fakeDAV) get(w http.ResponseWriter, r *http.Request, rel string) {
	d.mu.Lock()
	body, ok := d.files[rel]
	d.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Accept-Ranges", "bytes")
	if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
		spec := strings.TrimPrefix(rng, "bytes=")
		startStr, endStr, found := strings.Cut(spec, "-")
		if found {
			start, err1 := strconv.ParseInt(startStr, 10, 64)
			end := int64(len(body) - 1)
			var err2 error
			if endStr != "" {
				end, err2 = strconv.ParseInt(endStr, 10, 64)
			}
			if err1 == nil && err2 == nil && start >= 0 && start < int64(len(body)) && end >= start {
				if end > int64(len(body))-1 {
					end = int64(len(body)) - 1
				}
				chunk := body[start : end+1]
				w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(body)))
				w.Header().Set("Content-Length", strconv.Itoa(len(chunk)))
				w.WriteHeader(http.StatusPartialContent)
				if r.Method != http.MethodHead {
					w.Write(chunk)
				}
				return
			}
		}
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		w.Write(body)
	}
}

func (d *fakeDAV) delete(w http.ResponseWriter, rel string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.files[rel]; !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	delete(d.files, rel)
	w.WriteHeader(http.StatusNoContent)
}

// TestListDirMissingIsNotFound pins the contract the scanner relies on to tell
// an absent optional directory from a transport failure.
func TestListDirMissingIsNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "u", "p", "", "", time.Hour)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = c.ListDir(context.Background(), "photos/absent")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("ListDir error = %v, want ErrNotFound", err)
	}
	if err == nil || !strings.Contains(err.Error(), "PROPFIND") {
		t.Fatalf("ListDir error = %v, want it to name the failed operation", err)
	}
}

func dirOf(rel string) string {
	if i := strings.LastIndex(rel, "/"); i >= 0 {
		return rel[:i]
	}
	return ""
}

func pathBase(p string) string {
	p = strings.Trim(p, "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// TestSignedURLContractExample pins the worked example printed in
// docs/signed-urls.md, so the documentation and the signer cannot drift.
func TestSignedURLContractExample(t *testing.T) {
	c, err := NewClient("https://dav.example.com", "", "", "https://media.example.com",
		"example-stream-secret", 0)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := c.SetStreamSignPath("/media/"); err != nil {
		t.Fatalf("SetStreamSignPath: %v", err)
	}
	now := time.Unix(1767225600-6*3600, 0).UTC()
	got, err := c.SignStreamURL("photos/2026/summer trip.jpg", now)
	if err != nil {
		t.Fatalf("SignStreamURL: %v", err)
	}
	want := "https://media.example.com/media/photos/2026/summer%20trip.jpg" +
		"?exp=1767225600&sig=ad14c904707ce20e6b6005ae8d31846ce514e1770253c716b27415bfef2e1b71"
	if got != want {
		t.Fatalf("contract example\n got: %s\nwant: %s", got, want)
	}
}
