package storage

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// This file implements the native local-filesystem backend. It is a mode of
// *Client rather than a second type, so internal/api, internal/scanner and
// every existing caller keep one handle and the same method set: a deployment
// that sets storage_path instead of webdav_base_url differs only in where the
// bytes live, never in the code path that asks for them.

// ErrPathEscapesRoot reports a path that would resolve outside the configured
// storage_path: a ".." segment, an absolute path or a symlink pointing out.
var ErrPathEscapesRoot = errors.New("storage: path escapes the storage root")

// NewLocal builds a storage client rooted at a local directory. root must name
// an existing directory; the URL and signing arguments are the same ones the
// WebDAV constructor takes, so a local deployment can still redirect players to
// a signing host exactly as before.
func NewLocal(root, streamBaseURL, streamSecret string, streamTTL time.Duration) (*Client, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return nil, errors.New("storage: empty local storage path")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("storage: resolve storage path %q: %w", root, err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("storage: storage path %q: %w", root, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("storage: storage path %q is not a directory", root)
	}
	if streamTTL <= 0 {
		streamTTL = 6 * time.Hour
	}
	return &Client{
		localRoot:      abs,
		streamBaseURL:  strings.TrimRight(strings.TrimSpace(streamBaseURL), "/"),
		streamSecret:   streamSecret,
		streamSignPath: DefaultStreamSignPath,
		streamTTL:      streamTTL,
	}, nil
}

// LocalRoot reports the directory a local client is rooted at, or "" for a
// WebDAV client.
func (c *Client) LocalRoot() string { return c.localRoot }

// resolveLocal turns a caller-supplied relative path into an absolute path that
// is provably inside c.localRoot. Four checks run in order: an absolute path is
// refused outright, the lexical cleaning every storage method applies, a
// filepath.Rel that refuses a ".." result, and a symlink resolution of the
// deepest existing ancestor, so a link planted inside the storage tree cannot
// walk the server out of it.
func (c *Client) resolveLocal(rel string, allowEmpty bool) (string, error) {
	// A leading slash means "from the filesystem root" to the caller but
	// "relative to the storage root" to the trimmed path below, so an absolute
	// path is a containment attempt by construction. A bare "/" is the storage
	// root itself and stays allowed.
	trimmed := strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/"))
	if strings.HasPrefix(trimmed, "/") && strings.Trim(trimmed, "/") != "" {
		return "", fmt.Errorf("%w: %q is absolute", ErrPathEscapesRoot, rel)
	}
	clean, err := cleanRelDir(rel)
	if err != nil {
		return "", err
	}
	target := c.localRoot
	if clean != "" {
		target = filepath.Join(c.localRoot, filepath.FromSlash(clean))
	} else if !allowEmpty {
		return "", errors.New("storage: empty path")
	}
	within, err := filepath.Rel(c.localRoot, target)
	if err != nil {
		return "", fmt.Errorf("storage: resolve %q: %w", rel, err)
	}
	if escapes(within) {
		return "", fmt.Errorf("%w: %q", ErrPathEscapesRoot, rel)
	}
	if err := c.checkSymlinks(target, rel); err != nil {
		return "", err
	}
	return target, nil
}

// checkSymlinks verifies that the real path behind the deepest existing ancestor
// of target is still inside the real storage root. Missing components are not
// followed because nothing links them yet; whatever does get created later is
// checked by the call that creates it.
func (c *Client) checkSymlinks(target, rel string) error {
	realRoot, err := filepath.EvalSymlinks(c.localRoot)
	if err != nil {
		return fmt.Errorf("storage: resolve storage root: %w", err)
	}
	existing := target
	for {
		if _, err := os.Lstat(existing); err == nil {
			break
		}
		parent := filepath.Dir(existing)
		if parent == existing {
			break
		}
		existing = parent
	}
	resolved, err := filepath.EvalSymlinks(existing)
	if err != nil {
		// A race removed the ancestor between the two calls; the operation that
		// follows reports the real failure.
		return nil
	}
	within, err := filepath.Rel(realRoot, resolved)
	if err != nil || escapes(within) {
		return fmt.Errorf("%w: %q resolves outside the storage root", ErrPathEscapesRoot, rel)
	}
	return nil
}

// escapes reports whether a filepath.Rel result leaves its base.
func escapes(rel string) bool {
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// listDirLocal reads one directory through os.ReadDir and reports each entry in
// the same shape a PROPFIND listing produces.
func (c *Client) listDirLocal(relDir string, fn func(Entry) error) error {
	dir, err := c.resolveLocal(relDir, true)
	if err != nil {
		return err
	}
	items, err := os.ReadDir(dir)
	if err != nil {
		return localError("readdir", relDir, err)
	}
	// The prefix comes back from the resolved directory, so an entry is named
	// exactly as a PROPFIND href would name it.
	prefix, err := filepath.Rel(c.localRoot, dir)
	if err != nil {
		return err
	}
	if prefix == "." {
		prefix = ""
	}
	prefix = filepath.ToSlash(prefix)
	for _, item := range items {
		rel := item.Name()
		if prefix != "" {
			rel = prefix + "/" + item.Name()
		}
		// A dangling link or a socket has no size and no use here; skipping it
		// keeps the listing equal to what a WebDAV PROPFIND would return.
		info, err := item.Info()
		if err != nil {
			continue
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			continue
		}
		e := Entry{
			RelPath: rel,
			Name:    item.Name(),
			IsDir:   info.IsDir(),
			Size:    info.Size(),
			ModTime: info.ModTime(),
		}
		if e.IsDir {
			e.Size = 0
		} else {
			e.ContentType = contentTypeFor(item.Name())
		}
		if err := fn(e); err != nil {
			return err
		}
	}
	return nil
}

// mkcolAllLocal creates relDir and every missing parent.
func (c *Client) mkcolAllLocal(relDir string) error {
	dir, err := c.resolveLocal(relDir, true)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return localError("mkdir", relDir, err)
	}
	return nil
}

// readRangeLocal reads length bytes at offset from a file. The returned total is
// the file size, matching the Content-Range arithmetic the WebDAV path reports.
func (c *Client) readRangeLocal(relPath string, offset, length int64) ([]byte, int64, error) {
	if offset < 0 {
		offset = 0
	}
	target, err := c.resolveLocal(relPath, false)
	if err != nil {
		return nil, 0, err
	}
	f, err := os.Open(target)
	if err != nil {
		return nil, 0, localError("open", relPath, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, 0, localError("stat", relPath, err)
	}
	if st.IsDir() {
		return nil, 0, fmt.Errorf("%w: %s is a directory", ErrNotFound, relPath)
	}
	size := st.Size()
	if offset >= size {
		return []byte{}, size, nil
	}
	want := size - offset
	if length > 0 && length < want {
		want = length
	}
	buf := make([]byte, want)
	read := int64(0)
	for read < want {
		n, err := f.ReadAt(buf[read:], offset+read)
		read += int64(n)
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return buf[:read], size, localError("read range", relPath, err)
		}
	}
	return buf[:read], size, nil
}

// openRangeLocal opens the file and hands back a RangedReader backed directly by
// it: ReadAt is a pread into the kernel page cache, so a thumbnail decode costs
// no HTTP request at all.
func (c *Client) openRangeLocal(relPath string) (*RangedReader, error) {
	target, err := c.resolveLocal(relPath, false)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(target)
	if err != nil {
		return nil, localError("open", relPath, err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, localError("stat", relPath, err)
	}
	if st.IsDir() {
		f.Close()
		return nil, fmt.Errorf("%w: %s is a directory", ErrNotFound, relPath)
	}
	return &RangedReader{file: f, size: st.Size()}, nil
}

// openStreamLocal opens a file for streaming, reporting its size and a content
// type taken from the extension and then from the leading bytes.
func (c *Client) openStreamLocal(relPath string) (io.ReadCloser, int64, string, error) {
	target, err := c.resolveLocal(relPath, false)
	if err != nil {
		return nil, 0, "", err
	}
	f, err := os.Open(target)
	if err != nil {
		return nil, 0, "", localError("open", relPath, err)
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, "", localError("stat", relPath, err)
	}
	if st.IsDir() {
		f.Close()
		return nil, 0, "", fmt.Errorf("%w: %s is a directory", ErrNotFound, relPath)
	}
	return f, st.Size(), sniffContentType(f, target), nil
}

// putStreamLocal writes r to relPath through a temporary file in the destination
// directory and renames it into place, so a reader never sees a half-written
// original and a failed copy leaves no file behind.
func (c *Client) putStreamLocal(relPath string, r io.Reader, createParents bool) error {
	target, err := c.resolveLocal(relPath, false)
	if err != nil {
		return err
	}
	dir := filepath.Dir(target)
	if createParents {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return localError("mkdir", relPath, err)
		}
	}
	tmp, err := os.CreateTemp(dir, ".stainich-tmp-*")
	if err != nil {
		return localError("create temp", relPath, err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpName)
	}
	bufp := proxyBufPool.Get().(*[]byte)
	defer proxyBufPool.Put(bufp)
	if _, err := io.CopyBuffer(tmp, r, *bufp); err != nil {
		cleanup()
		return fmt.Errorf("storage: write %s: %w", relPath, err)
	}
	if err := tmp.Chmod(0o644); err != nil {
		cleanup()
		return localError("chmod", relPath, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return localError("close", relPath, err)
	}
	if err := os.Rename(tmpName, target); err != nil {
		os.Remove(tmpName)
		return localError("rename", relPath, err)
	}
	return nil
}

// deleteFileLocal removes relPath. A missing file is success, exactly as a 404
// or 410 from the WebDAV host is.
func (c *Client) deleteFileLocal(relPath string) error {
	target, err := c.resolveLocal(relPath, false)
	if err != nil {
		return err
	}
	if err := os.Remove(target); err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return localError("delete", relPath, err)
	}
	return nil
}

// proxyStreamLocal serves the file with net/http's own range machinery:
// 206 Partial Content, Accept-Ranges, If-Modified-Since, HEAD and the
// sendfile(2) fast path all come from ServeContent, not from this package.
func (c *Client) proxyStreamLocal(w http.ResponseWriter, r *http.Request, relPath, contentType string) error {
	target, err := c.resolveLocal(relPath, false)
	if err != nil {
		return err
	}
	f, err := os.Open(target)
	if err != nil {
		return localError("open", relPath, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return localError("stat", relPath, err)
	}
	if st.IsDir() {
		return fmt.Errorf("%w: %s is a directory", ErrNotFound, relPath)
	}
	ct := contentType
	if ct == "" {
		ct = sniffContentType(f, target)
	}
	if ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if w.Header().Get("Cache-Control") == "" {
		// The local backend has no upstream to ask, so the policy is the same
		// one a proxied WebDAV original gets: an original does not change, and
		// a client that keeps it saves the server the whole file next time.
		w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	}
	http.ServeContent(w, r, filepath.Base(target), st.ModTime(), f)
	return nil
}

// contentTypeFor guesses a content type from a file name alone, which is what a
// directory listing needs and all it has.
func contentTypeFor(name string) string {
	if ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(name))); ct != "" {
		return ct
	}
	return ""
}

// sniffContentType prefers the extension and falls back to the leading bytes,
// reading them with ReadAt so the file's offset stays at zero for the caller.
func sniffContentType(f *os.File, name string) string {
	if ct := contentTypeFor(name); ct != "" {
		return ct
	}
	head := make([]byte, 512)
	n, err := f.ReadAt(head, 0)
	if n == 0 && err != nil {
		return "application/octet-stream"
	}
	return http.DetectContentType(head[:n])
}

// localError maps an ordinary filesystem failure onto the sentinel callers
// already branch on, so a missing original is reported exactly as a 404 from a
// WebDAV host is.
func localError(op, rel string, err error) error {
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %s %s", ErrNotFound, op, rel)
	}
	if errors.Is(err, os.ErrPermission) || errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf("storage: %s %s: permission denied", op, rel)
	}
	return fmt.Errorf("storage: %s %s: %w", op, rel, err)
}
