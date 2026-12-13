package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// newLocalClient builds a local-mode client over an empty temporary root and
// returns both, because the assertions have to look at the filesystem too.
func newLocalClient(t *testing.T) (*Client, string) {
	t.Helper()
	root := t.TempDir()
	c, err := NewLocal(root, "", "", 0)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	if got, want := c.LocalRoot(), root; got != want {
		t.Fatalf("LocalRoot() = %q, want %q", got, want)
	}
	return c, root
}

func writeLocalFile(t *testing.T, dir, rel string, body []byte) string {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// TestNewLocalRejectsBadRoots pins the constructor's contract: the root has to
// be a real directory, and a relative path is resolved against the process
// working directory once instead of on every request.
func TestNewLocalRejectsBadRoots(t *testing.T) {
	if _, err := NewLocal("  ", "", "", 0); err == nil {
		t.Fatal("NewLocal accepted an empty root")
	}
	if _, err := NewLocal(filepath.Join(t.TempDir(), "missing"), "", "", 0); err == nil {
		t.Fatal("NewLocal accepted a directory that does not exist")
	}
	file := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if _, err := NewLocal(file, "", "", 0); err == nil {
		t.Fatal("NewLocal accepted a regular file as the root")
	}

	c, err := NewLocal(".", "", "", 0)
	if err != nil {
		t.Fatalf("NewLocal(.): %v", err)
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if c.LocalRoot() != wd {
		t.Fatalf("LocalRoot() = %q, want the absolute %q", c.LocalRoot(), wd)
	}
	if c.localRoot == "" || c.CanSignStream() {
		t.Fatalf("local client built wrong: root=%q CanSignStream=%v", c.localRoot, c.CanSignStream())
	}
	c.CloseIdleConnections() // a local client holds no connections; must not panic.
}

// TestNewLocalSigningMatchesWebDAV keeps the redirect contract identical on both
// backends: the signed message depends on configuration, not on the backend.
func TestNewLocalSigningMatchesWebDAV(t *testing.T) {
	now := time.Date(2026, time.February, 3, 4, 5, 6, 0, time.UTC)
	root := t.TempDir()
	local, err := NewLocal(root, "https://media.example.com", "s3cret", 6*time.Hour)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	if err := local.SetStreamSignPath("/stream/"); err != nil {
		t.Fatalf("SetStreamSignPath: %v", err)
	}
	dav, err := NewClient("https://storage.example.com", "u", "p", "https://media.example.com", "s3cret", 6*time.Hour)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if err := dav.SetStreamSignPath("/stream/"); err != nil {
		t.Fatalf("SetStreamSignPath: %v", err)
	}
	gotLocal, err := local.SignStreamURL("photos/a b/c.jpg", now)
	if err != nil {
		t.Fatalf("local SignStreamURL: %v", err)
	}
	gotDAV, err := dav.SignStreamURL("photos/a b/c.jpg", now)
	if err != nil {
		t.Fatalf("webdav SignStreamURL: %v", err)
	}
	if gotLocal != gotDAV {
		t.Fatalf("signed URL differs by backend\nlocal:  %s\nwebdav: %s", gotLocal, gotDAV)
	}
}

// TestLocalPutStreamWritesAtomically covers the write contract: parent
// directories appear, the mode is 0644, no temporary file survives, and a copy
// that fails half way leaves neither a target nor a stray temporary file.
func TestLocalPutStreamWritesAtomically(t *testing.T) {
	c, root := newLocalClient(t)
	ctx := context.Background()

	body := []byte("first version of the original")
	if err := c.PutStream(ctx, "immich/library/ab/cd/asset.jpg", bytes.NewReader(body), int64(len(body)), "image/jpeg"); err != nil {
		t.Fatalf("PutStream: %v", err)
	}
	target := filepath.Join(root, "immich", "library", "ab", "cd", "asset.jpg")
	stored, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read stored file: %v", err)
	}
	if !bytes.Equal(stored, body) {
		t.Fatalf("stored %q, want %q", stored, body)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatalf("stat stored file: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Fatalf("mode = %04o, want 0644", got)
	}
	assertNoTempFiles(t, filepath.Dir(target))

	// A second write replaces the content and still leaves no temporary file.
	next := []byte("second version")
	if err := c.PutStream(ctx, "immich/library/ab/cd/asset.jpg", bytes.NewReader(next), int64(len(next)), ""); err != nil {
		t.Fatalf("PutStream replace: %v", err)
	}
	replaced, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read replaced file: %v", err)
	}
	if !bytes.Equal(replaced, next) {
		t.Fatalf("replaced content = %q, want %q", replaced, next)
	}
	assertNoTempFiles(t, filepath.Dir(target))

	// A reader that fails mid-copy must not leave a partial original behind.
	failing := io.MultiReader(bytes.NewReader([]byte("partial")), errReader{})
	if err := c.PutStream(ctx, "immich/library/ab/cd/broken.jpg", failing, 100, ""); err == nil {
		t.Fatal("PutStream with a failing reader returned nil")
	}
	if _, err := os.Stat(filepath.Join(root, "immich", "library", "ab", "cd", "broken.jpg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a failed write left a target behind: %v", err)
	}
	assertNoTempFiles(t, filepath.Join(root, "immich", "library", "ab", "cd"))
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("boom") }

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %s: %v", dir, err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".stainich-tmp-") {
			t.Fatalf("temporary file %q survived in %s", e.Name(), dir)
		}
	}
}

// TestLocalPutStreamExistingDoesNotCreateParents pins the difference between the
// two writers: PutStreamExisting is for a sibling of a stored original, so a
// missing directory is an error rather than something to create.
func TestLocalPutStreamExistingDoesNotCreateParents(t *testing.T) {
	c, root := newLocalClient(t)
	ctx := context.Background()

	body := []byte("xmp packet")
	if err := c.PutStreamExisting(ctx, "missing/dir/asset.jpg.xmp", bytes.NewReader(body), int64(len(body)), "application/rdf+xml"); !IsNotFound(err) {
		t.Fatalf("PutStreamExisting into a missing directory = %v, want a not-found error", err)
	}
	if _, err := os.Stat(filepath.Join(root, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("PutStreamExisting created a directory: %v", err)
	}

	if err := c.PutStream(ctx, "library/asset.jpg", bytes.NewReader(body), int64(len(body)), ""); err != nil {
		t.Fatalf("PutStream: %v", err)
	}
	if err := c.PutStreamExisting(ctx, "library/asset.jpg.xmp", bytes.NewReader(body), int64(len(body)), ""); err != nil {
		t.Fatalf("PutStreamExisting beside a stored original: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "library", "asset.jpg.xmp")); err != nil {
		t.Fatalf("sidecar was not written: %v", err)
	}
}

// TestLocalListDir keeps the listing contract equal to a Depth:1 PROPFIND: no
// entry for the directory itself, directories carry no size, files carry their
// size and modification time, and a missing directory is ErrNotFound rather
// than an empty listing.
func TestLocalListDir(t *testing.T) {
	c, root := newLocalClient(t)
	ctx := context.Background()

	writeLocalFile(t, root, "library/a.jpg", []byte("aaaa"))
	writeLocalFile(t, root, "library/sub/b.mp4", []byte("bbbbbb"))
	if err := os.MkdirAll(filepath.Join(root, "library", "emptydir"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	entries, err := c.ListDir(ctx, "library")
	if err != nil {
		t.Fatalf("ListDir: %v", err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	if len(entries) != 3 {
		t.Fatalf("ListDir returned %d entries, want 3: %#v", len(entries), entries)
	}
	byName := make(map[string]Entry, len(entries))
	for _, e := range entries {
		byName[e.Name] = e
	}
	if e := byName["a.jpg"]; e.RelPath != "library/a.jpg" || e.IsDir || e.Size != 4 || e.ModTime.IsZero() {
		t.Fatalf("a.jpg entry = %#v", e)
	}
	if e := byName["sub"]; !e.IsDir || e.Size != 0 || e.RelPath != "library/sub" {
		t.Fatalf("sub entry = %#v", e)
	}
	if e := byName["emptydir"]; !e.IsDir {
		t.Fatalf("emptydir entry = %#v", e)
	}
	if _, ok := byName["library"]; ok {
		t.Fatal("the requested directory itself was listed")
	}

	// The root lists without a leading slash in RelPath.
	top, err := c.ListDir(ctx, "")
	if err != nil {
		t.Fatalf("ListDir root: %v", err)
	}
	if len(top) != 1 || top[0].Name != "library" || top[0].RelPath != "library" {
		t.Fatalf("root listing = %#v", top)
	}

	if _, err := c.ListDir(ctx, "nope"); !IsNotFound(err) {
		t.Fatalf("ListDir(missing) = %v, want not found", err)
	}
}

// TestLocalListDirFuncStopsOnError proves a caller can abort a listing, which is
// how the scanner gives up on a subtree it cannot index.
func TestLocalListDirFuncStopsOnError(t *testing.T) {
	c, root := newLocalClient(t)
	ctx := context.Background()
	for _, name := range []string{"a.jpg", "b.jpg", "c.jpg", "d.jpg"} {
		writeLocalFile(t, root, "library/"+name, []byte("x"))
	}

	seen := 0
	stop := errors.New("stop here")
	err := c.ListDirFunc(ctx, "library", func(Entry) error {
		seen++
		if seen == 2 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) {
		t.Fatalf("ListDirFunc error = %v, want the callback error", err)
	}
	if seen != 2 {
		t.Fatalf("callback ran %d times after stopping, want 2", seen)
	}

	if err := c.ListDirFunc(ctx, "nope", func(Entry) error { return nil }); !IsNotFound(err) {
		t.Fatalf("ListDirFunc(missing) = %v, want not found", err)
	}
}

// TestLocalMkcolAll mirrors the WebDAV writer: every missing segment appears and
// an existing directory is not an error.
func TestLocalMkcolAll(t *testing.T) {
	c, root := newLocalClient(t)
	ctx := context.Background()
	if err := c.MkcolAll(ctx, "external/2024/trips"); err != nil {
		t.Fatalf("MkcolAll: %v", err)
	}
	if info, err := os.Stat(filepath.Join(root, "external", "2024", "trips")); err != nil || !info.IsDir() {
		t.Fatalf("MkcolAll did not create the tree: %v", err)
	}
	if err := c.MkcolAll(ctx, "external/2024/trips"); err != nil {
		t.Fatalf("MkcolAll on an existing tree: %v", err)
	}
	if err := c.MkcolAll(ctx, ""); err != nil {
		t.Fatalf("MkcolAll of the root: %v", err)
	}
}

// TestLocalReadRange pins the scanner's read path: the bytes at an offset, the
// total size, a short read at the end of the file and ErrNotFound when absent.
func TestLocalReadRange(t *testing.T) {
	c, root := newLocalClient(t)
	ctx := context.Background()
	payload := []byte("0123456789abcdefghij")
	writeLocalFile(t, root, "library/head.bin", payload)

	head, total, err := c.ReadRange(ctx, "library/head.bin", 0, 8)
	if err != nil {
		t.Fatalf("ReadRange head: %v", err)
	}
	if total != int64(len(payload)) {
		t.Fatalf("total = %d, want %d", total, len(payload))
	}
	if string(head) != "01234567" {
		t.Fatalf("head = %q, want %q", head, "01234567")
	}

	mid, total, err := c.ReadRange(ctx, "library/head.bin", 10, 4)
	if err != nil {
		t.Fatalf("ReadRange mid: %v", err)
	}
	if string(mid) != "abcd" || total != int64(len(payload)) {
		t.Fatalf("mid = %q total = %d", mid, total)
	}

	// A length of 0 means "to the end", exactly as the WebDAV range header does.
	rest, _, err := c.ReadRange(ctx, "library/head.bin", 16, 0)
	if err != nil {
		t.Fatalf("ReadRange rest: %v", err)
	}
	if string(rest) != "ghij" {
		t.Fatalf("rest = %q, want %q", rest, "ghij")
	}

	// Past the end there is nothing to read, and that is not an error.
	tail, total, err := c.ReadRange(ctx, "library/head.bin", 100, 8)
	if err != nil {
		t.Fatalf("ReadRange past EOF: %v", err)
	}
	if len(tail) != 0 || total != int64(len(payload)) {
		t.Fatalf("past EOF: len = %d total = %d", len(tail), total)
	}

	if _, _, err := c.ReadRange(ctx, "library/missing.bin", 0, 8); !IsNotFound(err) {
		t.Fatalf("ReadRange(missing) = %v, want not found", err)
	}
}

// TestLocalOpenRange pins what the video thumbnailer needs: a size, positional
// reads that do not fetch the file, and a Close that releases the descriptor.
func TestLocalOpenRange(t *testing.T) {
	c, root := newLocalClient(t)
	ctx := context.Background()
	payload := bytes.Repeat([]byte("0123456789abcdef"), 64)
	writeLocalFile(t, root, "library/clip.mp4", payload)

	reader, err := c.OpenRange(ctx, "library/clip.mp4")
	if err != nil {
		t.Fatalf("OpenRange: %v", err)
	}
	if reader.Size() != int64(len(payload)) {
		t.Fatalf("Size() = %d, want %d", reader.Size(), len(payload))
	}
	head := make([]byte, 16)
	if n, err := reader.ReadAt(head, 0); n != 16 || err != nil {
		t.Fatalf("ReadAt head = %d, %v", n, err)
	}
	if !bytes.Equal(head, payload[:16]) {
		t.Fatalf("head = %q, want %q", head, payload[:16])
	}
	// A read that starts in the middle of the file lands on the same bytes a
	// full download would produce.
	mid := make([]byte, 16)
	if _, err := reader.ReadAt(mid, 100); err != nil {
		t.Fatalf("ReadAt mid: %v", err)
	}
	if !bytes.Equal(mid, payload[100:116]) {
		t.Fatalf("mid = %q, want %q", mid, payload[100:116])
	}
	if reader.BytesFetched() != 0 {
		t.Fatalf("BytesFetched() = %d on a local reader, want 0", reader.BytesFetched())
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := reader.ReadAt(head, 0); err == nil {
		t.Fatal("ReadAt after Close succeeded; the descriptor was not released")
	}

	if _, err := c.OpenRange(ctx, "library/missing.mp4"); !IsNotFound(err) {
		t.Fatalf("OpenRange(missing) = %v, want not found", err)
	}
}

// TestLocalOpenStream covers the stream contract: the reader, the size and a
// content type, taken from the extension when there is one and sniffed from the
// leading bytes when there is not.
func TestLocalOpenStream(t *testing.T) {
	c, root := newLocalClient(t)
	ctx := context.Background()
	payload := []byte("full original bytes")
	writeLocalFile(t, root, "library/picture.jpg", payload)
	png := []byte("\x89PNG\r\n\x1a\n" + strings.Repeat("x", 32))
	writeLocalFile(t, root, "library/noextension", png)

	stream, size, ct, err := c.OpenStream(ctx, "library/picture.jpg")
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	defer stream.Close()
	if size != int64(len(payload)) {
		t.Fatalf("size = %d, want %d", size, len(payload))
	}
	if ct != "image/jpeg" {
		t.Fatalf("content type = %q, want image/jpeg", ct)
	}
	got, err := io.ReadAll(stream)
	if err != nil {
		t.Fatalf("read stream: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("stream = %q, want %q", got, payload)
	}

	sniffed, size, ct, err := c.OpenStream(ctx, "library/noextension")
	if err != nil {
		t.Fatalf("OpenStream without an extension: %v", err)
	}
	defer sniffed.Close()
	if size != int64(len(png)) || ct != "image/png" {
		t.Fatalf("size = %d content type = %q, want %d and image/png", size, ct, len(png))
	}

	if _, _, _, err := c.OpenStream(ctx, "library/missing.jpg"); !IsNotFound(err) {
		t.Fatalf("OpenStream(missing) = %v, want not found", err)
	}
}

// TestLocalDeleteFileIsIdempotent pins the WebDAV 404/410 parity: removing an
// absent file succeeds, so a retried purge does not fail on the second pass.
func TestLocalDeleteFileIsIdempotent(t *testing.T) {
	c, root := newLocalClient(t)
	ctx := context.Background()
	writeLocalFile(t, root, "library/gone.jpg", []byte("x"))

	if err := c.DeleteFile(ctx, "library/gone.jpg"); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "library", "gone.jpg")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file still present: %v", err)
	}
	if err := c.DeleteFile(ctx, "library/gone.jpg"); err != nil {
		t.Fatalf("second DeleteFile = %v, want nil", err)
	}
	if err := c.DeleteFile(ctx, "never/existed.jpg"); err != nil {
		t.Fatalf("DeleteFile on a missing path = %v, want nil", err)
	}
}

// TestLocalProxyStreamServesRanges exercises the whole streaming contract
// through net/http: a GET, a HEAD with no body, and a 206 with Content-Range and
// Accept-Ranges so a player can seek.
func TestLocalProxyStreamServesRanges(t *testing.T) {
	c, root := newLocalClient(t)
	payload := []byte("0123456789abcdefghij")
	writeLocalFile(t, root, "library/video.mp4", payload)

	get := func(method, rangeHeader string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, "/stream/library/video.mp4", nil)
		if rangeHeader != "" {
			req.Header.Set("Range", rangeHeader)
		}
		rec := httptest.NewRecorder()
		if err := c.ProxyStream(rec, req, "library/video.mp4", "video/mp4"); err != nil {
			t.Fatalf("%s: ProxyStream: %v", method, err)
		}
		return rec
	}

	full := get(http.MethodGet, "")
	if full.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", full.Code)
	}
	if got := full.Body.Bytes(); !bytes.Equal(got, payload) {
		t.Fatalf("GET body = %q, want %q", got, payload)
	}
	if got := full.Header().Get("Content-Type"); got != "video/mp4" {
		t.Fatalf("GET Content-Type = %q, want video/mp4", got)
	}
	if got := full.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("GET Accept-Ranges = %q, want bytes", got)
	}

	head := get(http.MethodHead, "")
	if head.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", head.Code)
	}
	if head.Body.Len() != 0 {
		t.Fatalf("HEAD body = %q, want none", head.Body.String())
	}
	if got := head.Header().Get("Content-Length"); got != "20" {
		t.Fatalf("HEAD Content-Length = %q, want 20", got)
	}

	partial := get(http.MethodGet, "bytes=4-8")
	if partial.Code != http.StatusPartialContent {
		t.Fatalf("range status = %d, want 206", partial.Code)
	}
	if got := partial.Body.String(); got != "45678" {
		t.Fatalf("range body = %q, want 45678", got)
	}
	if got := partial.Header().Get("Content-Range"); got != "bytes 4-8/20" {
		t.Fatalf("Content-Range = %q, want bytes 4-8/20", got)
	}

	// A content type is sniffed when the caller passes none.
	req := httptest.NewRequest(http.MethodGet, "/stream/library/video.mp4", nil)
	rec := httptest.NewRecorder()
	if err := c.ProxyStream(rec, req, "library/video.mp4", ""); err != nil {
		t.Fatalf("ProxyStream without a content type: %v", err)
	}
	if got := rec.Header().Get("Content-Type"); got == "" {
		t.Fatal("ProxyStream sent no Content-Type")
	}

	req = httptest.NewRequest(http.MethodGet, "/stream/library/missing.mp4", nil)
	rec = httptest.NewRecorder()
	if err := c.ProxyStream(rec, req, "library/missing.mp4", ""); !IsNotFound(err) {
		t.Fatalf("ProxyStream(missing) = %v, want not found", err)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("ProxyStream wrote %q for a missing file", rec.Body.String())
	}
}

// TestLocalRejectsPathTraversal is the first half of the containment contract:
// no relative path may name anything outside the root, whether it climbs with
// "..", arrives absolute, or hides a climb in the middle. The same paths are
// refused by every method, and nothing is created outside the root.
func TestLocalRejectsPathTraversal(t *testing.T) {
	c, root := newLocalClient(t)
	ctx := context.Background()
	outside := t.TempDir()
	writeLocalFile(t, outside, "secret.txt", []byte("do not read me"))

	for _, bad := range []string{"../secret", "/etc/passwd", "a/../../b", "../../etc/passwd", "./../x", "a/../../.."} {
		if _, err := c.resolveLocal(bad, false); err == nil {
			t.Fatalf("resolveLocal(%q) accepted a climbing path", bad)
		}
		if _, _, err := c.ReadRange(ctx, bad, 0, 16); err == nil {
			t.Fatalf("ReadRange(%q) accepted a climbing path", bad)
		}
		if _, _, _, err := c.OpenStream(ctx, bad); err == nil {
			t.Fatalf("OpenStream(%q) accepted a climbing path", bad)
		}
		if _, err := c.OpenRange(ctx, bad); err == nil {
			t.Fatalf("OpenRange(%q) accepted a climbing path", bad)
		}
		if _, err := c.ListDir(ctx, bad); err == nil {
			t.Fatalf("ListDir(%q) accepted a climbing path", bad)
		}
		if err := c.PutStream(ctx, bad, strings.NewReader("x"), 1, ""); err == nil {
			t.Fatalf("PutStream(%q) accepted a climbing path", bad)
		}
		if err := c.DeleteFile(ctx, bad); err == nil {
			t.Fatalf("DeleteFile(%q) accepted a climbing path", bad)
		}
		if err := c.MkcolAll(ctx, bad); err == nil {
			t.Fatalf("MkcolAll(%q) accepted a climbing path", bad)
		}
	}
	// Nothing landed beside the root, and the file the paths aimed at is intact.
	if _, err := os.Stat(filepath.Join(outside, "secret.txt")); err != nil {
		t.Fatalf("the traversal target was touched: %v", err)
	}
	// An absolute path is not rebased into the root either: /etc/passwd does not
	// become <root>/etc/passwd.
	if _, err := os.Stat(filepath.Join(root, "etc")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an absolute path was rebased inside the storage root: %v", err)
	}
	if _, err := c.resolveLocal("", false); err == nil {
		t.Fatal("resolveLocal accepted an empty required path")
	}
	if _, err := c.resolveLocal("", true); err != nil {
		t.Fatalf("resolveLocal(empty, allowEmpty) = %v, want the root", err)
	}
}

// TestLocalRejectsSymlinkEscape is the second half: a symlink planted inside the
// storage tree cannot walk the server out of it, on any method, in either
// direction. A link that stays inside the root keeps working, so the check is
// about the destination and not about links.
func TestLocalRejectsSymlinkEscape(t *testing.T) {
	c, root := newLocalClient(t)
	ctx := context.Background()

	outside := t.TempDir()
	writeLocalFile(t, outside, "secret.txt", []byte("do not read me"))
	if err := os.WriteFile(filepath.Join(outside, "write-target.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}

	if err := os.MkdirAll(filepath.Join(root, "library"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// A directory link and a file link, both pointing out of the root.
	if err := os.Symlink(outside, filepath.Join(root, "library", "leak")); err != nil {
		t.Skipf("symlinks unsupported here: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "library", "leak.txt")); err != nil {
		t.Fatalf("symlink file: %v", err)
	}
	// A link that stays inside the root is legitimate and must keep working.
	writeLocalFile(t, root, "library/real.jpg", []byte("real"))
	if err := os.Symlink(filepath.Join(root, "library", "real.jpg"), filepath.Join(root, "library", "alias.jpg")); err != nil {
		t.Fatalf("symlink inside root: %v", err)
	}

	refused := []string{
		"library/leak/secret.txt",
		"library/leak.txt",
	}
	for _, rel := range refused {
		if _, err := c.resolveLocal(rel, false); !errors.Is(err, ErrPathEscapesRoot) {
			t.Fatalf("resolveLocal(%q) = %v, want ErrPathEscapesRoot", rel, err)
		}
		if _, _, _, err := c.OpenStream(ctx, rel); !errors.Is(err, ErrPathEscapesRoot) {
			t.Fatalf("OpenStream(%q) = %v, want ErrPathEscapesRoot", rel, err)
		}
		if _, _, err := c.ReadRange(ctx, rel, 0, 16); !errors.Is(err, ErrPathEscapesRoot) {
			t.Fatalf("ReadRange(%q) = %v, want ErrPathEscapesRoot", rel, err)
		}
		if _, err := c.OpenRange(ctx, rel); !errors.Is(err, ErrPathEscapesRoot) {
			t.Fatalf("OpenRange(%q) = %v, want ErrPathEscapesRoot", rel, err)
		}
		if err := c.DeleteFile(ctx, rel); !errors.Is(err, ErrPathEscapesRoot) {
			t.Fatalf("DeleteFile(%q) = %v, want ErrPathEscapesRoot", rel, err)
		}
		req := httptest.NewRequest(http.MethodGet, "/stream/"+rel, nil)
		rec := httptest.NewRecorder()
		if err := c.ProxyStream(rec, req, rel, ""); !errors.Is(err, ErrPathEscapesRoot) {
			t.Fatalf("ProxyStream(%q) = %v, want ErrPathEscapesRoot", rel, err)
		}
	}

	// Listing through the escaping link and writing or creating through it are
	// refused too.
	if _, err := c.ListDir(ctx, "library/leak"); !errors.Is(err, ErrPathEscapesRoot) {
		t.Fatalf("ListDir through a symlink = %v, want ErrPathEscapesRoot", err)
	}
	if err := c.PutStream(ctx, "library/leak/new.txt", strings.NewReader("x"), 1, ""); !errors.Is(err, ErrPathEscapesRoot) {
		t.Fatalf("PutStream through a symlink = %v, want ErrPathEscapesRoot", err)
	}
	if err := c.MkcolAll(ctx, "library/leak/newdir"); !errors.Is(err, ErrPathEscapesRoot) {
		t.Fatalf("MkcolAll through a symlink = %v, want ErrPathEscapesRoot", err)
	}
	if err := c.PutStream(ctx, "library/leak.txt", strings.NewReader("overwrite"), 9, ""); !errors.Is(err, ErrPathEscapesRoot) {
		t.Fatalf("PutStream over a symlinked file = %v, want ErrPathEscapesRoot", err)
	}

	// The outside files are untouched.
	if body, err := os.ReadFile(filepath.Join(outside, "secret.txt")); err != nil || string(body) != "do not read me" {
		t.Fatalf("outside file changed: %q, %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(outside, "new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a write escaped the root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "newdir")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a mkdir escaped the root: %v", err)
	}

	// A link inside the root still resolves, because nothing left the tree.
	if _, _, _, err := c.OpenStream(ctx, "library/alias.jpg"); err != nil {
		t.Fatalf("OpenStream through an in-root symlink: %v", err)
	}
}

// TestLocalNotFoundMatchesWebDAV pins the sentinel contract the API and scanner
// branch on: whatever the backend, an absent file is ErrNotFound and
// IsNotFound says so.
func TestLocalNotFoundMatchesWebDAV(t *testing.T) {
	if IsNotFound(nil) {
		t.Fatal("IsNotFound(nil) = true")
	}
	if IsNotFound(errors.New("unrelated")) {
		t.Fatal("IsNotFound(unrelated) = true")
	}
	c, _ := newLocalClient(t)
	ctx := context.Background()
	err := c.DeleteFile(ctx, "library/absent.jpg")
	if err != nil {
		t.Fatalf("DeleteFile(absent) = %v, want nil", err)
	}
	if _, _, _, err := c.OpenStream(ctx, "library/absent.jpg"); !IsNotFound(err) {
		t.Fatalf("OpenStream(absent) = %v, want a not-found error", err)
	}
}
