// Package storage implements the minimal WebDAV client Stainich needs plus the
// signed-URL redirect contract (see docs/signed-urls.md) and a zero-buffer
// range proxy for hosts that have no signing endpoint.
package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrSigningDisabled is returned when no stream secret is configured.
var ErrSigningDisabled = errors.New("storage: stream signing disabled (no secret)")

// ErrNotFound reports that the requested resource does not exist on the WebDAV
// host, so callers can tell an absent optional directory from a transport or
// authentication failure.
var ErrNotFound = errors.New("storage: not found")

// IsNotFound reports whether err says the resource is absent, whichever backend
// answered: a WebDAV 404/410 or a local os.ErrNotExist both arrive wrapped in
// ErrNotFound.
func IsNotFound(err error) bool { return errors.Is(err, ErrNotFound) }

// ErrUnsignablePath reports that a path cannot be carried by the signed-url
// contract: the router verifier refuses any path containing "..", including a
// trailing ellipsis in a filename. Callers fall back to the streaming proxy.
var ErrUnsignablePath = errors.New("storage: path cannot be signed")

// Retry bounds for idempotent reads (PROPFIND and GET). Three attempts with a
// short exponential backoff absorb a transient server hiccup without turning a
// scan into a retry storm.
const (
	defaultRetryMaxAttempts = 3
	maxRetryMaxAttempts     = 5
	defaultRetryBaseDelay   = 200 * time.Millisecond
	defaultRetryMaxDelay    = 2 * time.Second
)

// RetryPolicy bounds retries for idempotent WebDAV reads. MaxAttempts counts
// the first try. Only transport failures, 5xx and 429 are retried: 401/403/404
// are permanent answers and retrying them only multiplies load on the host.
type RetryPolicy struct {
	MaxAttempts int
	BaseDelay   time.Duration
	MaxDelay    time.Duration
}

// DefaultRetryPolicy is the policy used by NewClient.
func DefaultRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxAttempts: defaultRetryMaxAttempts,
		BaseDelay:   defaultRetryBaseDelay,
		MaxDelay:    defaultRetryMaxDelay,
	}
}

const (
	propfindBody = `<?xml version="1.0" encoding="utf-8"?>` +
		`<d:propfind xmlns:d="DAV:"><d:prop>` +
		`<d:resourcetype/><d:displayname/><d:getcontentlength/>` +
		`<d:getcontenttype/><d:getlastmodified/>` +
		`</d:prop></d:propfind>`

	// maxPropfindBytes is a safety ceiling, not a truncation point. The body is
	// decoded as a stream, so this only bounds a hostile or broken server; a
	// valid listing that reaches it fails that directory with an explicit
	// error instead of being parsed as a half document. At roughly 500 bytes
	// per entry this admits ~500k entries in one directory.
	maxPropfindBytes = 256 << 20

	// defaultPropfindTimeout bounds one directory listing end to end. A host
	// that stalls mid-body must not wedge a scan forever; a timeout is
	// reported for that directory and the walk continues with its siblings.
	defaultPropfindTimeout = 2 * time.Minute

	userAgent = "Stainich/1.0 (WebDAV)"
)

// Entry is one directory item returned by ListDir.
type Entry struct {
	RelPath     string
	Name        string
	IsDir       bool
	Size        int64
	ModTime     time.Time
	ContentType string
}

// DefaultStreamSignPath is the prefix signed when no sign path is configured.
// It matches the original FinLite-style /stream/ endpoint.
const DefaultStreamSignPath = "/stream/"

// Client is a small WebDAV client bound to one base URL.
type Client struct {
	// localRoot switches every method to the native filesystem backend. It is
	// empty for a WebDAV client, which is why the same type serves both: callers
	// hold one handle and never ask which backend is behind it.
	localRoot      string
	baseURL        string
	basePath       string
	user           string
	pass           string
	streamBaseURL  string
	streamSecret   string
	streamSignPath string
	streamTTL      time.Duration
	http           *http.Client
	retry          RetryPolicy

	propfindLimit   int64
	propfindTimeout time.Duration

	// knownDirs is the set of collections this client has already created, so a
	// second upload into the same directory does not spend a MKCOL per path
	// segment. Every upload into one Immich folder otherwise re-asked MKCOL for
	// each of its parents. It is bounded: a cache directory that grows a folder
	// per day would grow this map with it.
	dirsMu    sync.RWMutex
	knownDirs map[string]struct{}
}

// NewClient builds a WebDAV client. baseURL must be absolute (http/https).
// streamTTL defaults to six hours when non-positive.
func NewClient(baseURL, user, pass, streamBaseURL, streamSecret string, streamTTL time.Duration) (*Client, error) {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return nil, errors.New("storage: empty WebDAV base URL")
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("storage: invalid WebDAV base URL %q: %w", baseURL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("storage: unsupported WebDAV scheme %q", u.Scheme)
	}
	if streamTTL <= 0 {
		streamTTL = 6 * time.Hour
	}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		WriteBufferSize:       32 << 10,
		ReadBufferSize:        32 << 10,
	}
	return &Client{
		baseURL:         base,
		basePath:        strings.TrimRight(u.Path, "/"),
		user:            user,
		pass:            pass,
		streamBaseURL:   strings.TrimRight(strings.TrimSpace(streamBaseURL), "/"),
		streamSecret:    streamSecret,
		streamSignPath:  DefaultStreamSignPath,
		streamTTL:       streamTTL,
		http:            &http.Client{Transport: tr},
		retry:           DefaultRetryPolicy(),
		propfindLimit:   maxPropfindBytes,
		propfindTimeout: defaultPropfindTimeout,
	}, nil
}

// setPropfindLimits replaces the listing ceiling and deadline. It exists so
// tests can exercise the failure paths without streaming hundreds of MiB or
// waiting minutes.
func (c *Client) setPropfindLimits(limit int64, timeout time.Duration) {
	if limit > 0 {
		c.propfindLimit = limit
	}
	if timeout > 0 {
		c.propfindTimeout = timeout
	}
}

// RetryPolicy returns the policy applied to idempotent reads.
func (c *Client) RetryPolicy() RetryPolicy {
	if c.retry.MaxAttempts <= 0 {
		return DefaultRetryPolicy()
	}
	return c.retry
}

// SetRetryPolicy replaces the read retry policy, clamping it to sane bounds so
// a typo cannot produce an unbounded retry loop.
func (c *Client) SetRetryPolicy(p RetryPolicy) {
	if p.MaxAttempts < 1 {
		p.MaxAttempts = 1
	}
	if p.MaxAttempts > maxRetryMaxAttempts {
		p.MaxAttempts = maxRetryMaxAttempts
	}
	if p.BaseDelay <= 0 {
		p.BaseDelay = defaultRetryBaseDelay
	}
	if p.MaxDelay <= 0 {
		p.MaxDelay = defaultRetryMaxDelay
	}
	if p.MaxDelay < p.BaseDelay {
		p.MaxDelay = p.BaseDelay
	}
	c.retry = p
}

// CloseIdleConnections releases pooled keep-alive connections. A local client
// holds none, so it has nothing to release.
func (c *Client) CloseIdleConnections() {
	if c.localRoot != "" || c.http == nil {
		return
	}
	c.http.CloseIdleConnections()
}

// CanSignStream reports whether signed redirect URLs can be produced.
func (c *Client) CanSignStream() bool {
	return c.streamSecret != "" && c.streamBaseURL != ""
}

// StreamSignPath returns the prefix covered by the signature.
func (c *Client) StreamSignPath() string {
	if c.streamSignPath == "" {
		return DefaultStreamSignPath
	}
	return c.streamSignPath
}

// SetStreamSignPath replaces the signed prefix. The value needs its leading and
// trailing slash; it is trimmed and completed here so a hand-written config
// still produces the message the verifier expects.
func (c *Client) SetStreamSignPath(p string) error {
	p = strings.TrimSpace(p)
	if p == "" {
		c.streamSignPath = DefaultStreamSignPath
		return nil
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if !strings.HasSuffix(p, "/") {
		p += "/"
	}
	if strings.ContainsAny(p, "?#\\%") || strings.Contains(p, "..") || strings.Contains(p, "//") {
		return fmt.Errorf("storage: invalid stream sign path %q", p)
	}
	c.streamSignPath = p
	return nil
}

// SignStreamURL signs relPath against the configured stream base URL.
func (c *Client) SignStreamURL(relPath string, now time.Time) (string, error) {
	if c.streamBaseURL == "" {
		return "", ErrSigningDisabled
	}
	return c.SignStreamURLWithBase(c.streamBaseURL, relPath, now)
}

// SignStreamURLWithBase implements the signed-URL contract documented in
// docs/signed-urls.md:
//
//	sig = hex(HMAC-SHA256(secret, "<sign path><escaped path>|<exp>"))
//	url = <base>/<escaped path>?exp=<exp>&sig=<sig>
//
// The sign path defaults to "/stream/" and is configuration, so any host that
// validates the same message can serve the bytes.
func (c *Client) SignStreamURLWithBase(baseURL, relPath string, now time.Time) (string, error) {
	if c.streamSecret == "" {
		return "", ErrSigningDisabled
	}
	clean, err := cleanRelPath(relPath)
	if err != nil {
		return "", err
	}
	// The verifier refuses a literal ".." anywhere in the path (traversal
	// defence), so signing one would only produce a guaranteed 403. Report it
	// as unsignable and let auto mode proxy the bytes.
	if strings.Contains(clean, "..") || strings.ContainsRune(clean, 0) {
		return "", fmt.Errorf("%w: %q", ErrUnsignablePath, clean)
	}
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return "", errors.New("storage: empty stream base URL")
	}
	encoded := encodeRelPath(clean)
	exp := now.Add(c.streamTTL).Unix()
	msg := fmt.Sprintf("%s%s|%d", c.StreamSignPath(), encoded, exp)
	mac := hmac.New(sha256.New, []byte(c.streamSecret))
	mac.Write([]byte(msg))
	sig := hex.EncodeToString(mac.Sum(nil))
	return fmt.Sprintf("%s/%s?exp=%d&sig=%s", streamURLPrefix(base, c.StreamSignPath()), encoded, exp, sig), nil
}

// streamURLPrefix makes the configured base URL and the signed prefix agree.
// A base whose path already ends with the sign path is used as written, which
// keeps every existing /stream/ deployment byte-identical; any other base gets
// the sign path appended, so base and message cannot drift apart.
func streamURLPrefix(base, signPath string) string {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	signPath = "/" + strings.Trim(strings.TrimSpace(signPath), "/") + "/"
	if base == "" || signPath == "//" {
		return base
	}
	u, err := url.Parse(base)
	if err != nil {
		return base
	}
	if bp := strings.TrimRight(u.Path, "/"); strings.HasSuffix(bp, strings.TrimRight(signPath, "/")) {
		return base
	}
	return base + strings.TrimRight(signPath, "/")
}

// ListDir lists relDir (Depth: 1). The requested directory itself is skipped.
func (c *Client) ListDir(ctx context.Context, relDir string) ([]Entry, error) {
	out := make([]Entry, 0, 32)
	if err := c.ListDirFunc(ctx, relDir, func(e Entry) error {
		out = append(out, e)
		return nil
	}); err != nil {
		return nil, err
	}
	return out, nil
}

// ListDirFunc lists relDir (Depth: 1) and hands each entry to fn as soon as it
// has been decoded, so a directory with tens of thousands of entries neither
// buffers the whole XML body nor waits for the last byte before processing the
// first entry. fn runs on the caller's goroutine; a returned error stops the
// listing and is returned unchanged.
//
// The body is bounded by a byte ceiling and an overall deadline; hitting either
// fails the whole directory with an explicit error. Callers must treat an error
// as "this directory is not fully known" rather than as a partial success.
func (c *Client) ListDirFunc(ctx context.Context, relDir string, fn func(Entry) error) error {
	if c.localRoot != "" {
		return c.listDirLocal(relDir, fn)
	}
	clean, err := cleanRelDir(relDir)
	if err != nil {
		return err
	}
	timeout := c.propfindTimeout
	if timeout <= 0 {
		timeout = defaultPropfindTimeout
	}
	listCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	build := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(listCtx, "PROPFIND", c.pathURL(clean), strings.NewReader(propfindBody))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Depth", "1")
		req.Header.Set("Content-Type", `application/xml; charset="utf-8"`)
		return req, nil
	}
	resp, err := c.doRead(listCtx, build)
	if err != nil {
		return listingError(err, clean, timeout, ctx)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusMultiStatus && resp.StatusCode != http.StatusOK {
		return c.statusError("PROPFIND", clean, resp)
	}

	limit := c.propfindLimit
	if limit <= 0 {
		limit = maxPropfindBytes
	}
	counted := &countingReader{r: io.LimitReader(resp.Body, limit+1)}
	dec := xml.NewDecoder(counted)
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			if counted.n > limit {
				return propfindCeilingError(clean, limit)
			}
			return nil
		}
		if counted.n > limit {
			return propfindCeilingError(clean, limit)
		}
		if err != nil {
			return listingError(fmt.Errorf("parse PROPFIND %s: %w", clean, err), clean, timeout, ctx)
		}
		start, ok := tok.(xml.StartElement)
		if !ok || start.Name.Local != "response" {
			continue
		}
		var r davResponse
		if err := dec.DecodeElement(&r, &start); err != nil {
			if counted.n > limit {
				return propfindCeilingError(clean, limit)
			}
			return listingError(fmt.Errorf("parse PROPFIND %s: %w", clean, err), clean, timeout, ctx)
		}
		e, ok := c.entryFromResponse(r, clean)
		if !ok {
			continue
		}
		if err := fn(e); err != nil {
			return err
		}
	}
}

// countingReader reports how many body bytes the decoder has consumed, which is
// what the ceiling is enforced against.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func propfindCeilingError(dir string, limit int64) error {
	return fmt.Errorf("storage: PROPFIND %s: listing exceeds the %d MiB safety ceiling; refusing to parse a truncated listing",
		dir, limit>>20)
}

// listingError turns a deadline or transport failure while listing one directory
// into a message that says which directory failed and why, so the scan reports
// it instead of dropping the subtree.
func listingError(err error, dir string, timeout time.Duration, parent context.Context) error {
	if parent.Err() != nil {
		return parent.Err()
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("storage: PROPFIND %s: listing timed out after %s: %w", dir, timeout, err)
	}
	return err
}

// maxKnownDirs bounds the created-directory cache. The set is dropped whole when
// it fills rather than tracked as an LRU: the directories behind it still exist,
// so forgetting them only means the next upload re-asks, and a 409 or 404 on PUT
// re-creates a directory that was removed behind our back (see putStream).
const maxKnownDirs = 4096

// markDirKnown records that relDir exists remotely.
func (c *Client) markDirKnown(dir string) {
	if dir == "" {
		return
	}
	c.dirsMu.Lock()
	if c.knownDirs == nil {
		c.knownDirs = make(map[string]struct{}, 64)
	}
	if len(c.knownDirs) >= maxKnownDirs {
		c.knownDirs = make(map[string]struct{}, 64)
	}
	c.knownDirs[dir] = struct{}{}
	c.dirsMu.Unlock()
}

// dirKnown reports whether relDir has already been created by this client.
func (c *Client) dirKnown(dir string) bool {
	c.dirsMu.RLock()
	_, ok := c.knownDirs[dir]
	c.dirsMu.RUnlock()
	return ok
}

// forgetDirChain drops dir and every ancestor from the cache, which is what a PUT
// answered with 404/409 tells us: a collection in the chain is gone even though
// this client made it. Re-asking for the whole chain costs one MKCOL per level on
// the retry, which is cheaper than tracking which level the host removed.
func (c *Client) forgetDirChain(dir string) {
	if dir == "" {
		return
	}
	c.dirsMu.Lock()
	for d := dir; d != "" && d != "." && d != "/"; d = path.Dir(d) {
		delete(c.knownDirs, d)
	}
	c.dirsMu.Unlock()
}

// MkcolAll creates relDir and every missing parent (201/200/301/405 are OK).
//
// A directory this client already created is skipped, so uploading into the same
// folder again costs no MKCOL at all. An external delete is handled by the caller
// evicting the parent and retrying (see putStream).
func (c *Client) MkcolAll(ctx context.Context, relDir string) error {
	if c.localRoot != "" {
		return c.mkcolAllLocal(relDir)
	}
	clean, err := cleanRelDir(relDir)
	if err != nil {
		return err
	}
	if clean == "" || c.dirKnown(clean) {
		return nil
	}
	segs := strings.Split(clean, "/")
	current := ""
	for _, seg := range segs {
		if current == "" {
			current = seg
		} else {
			current += "/" + seg
		}
		if c.dirKnown(current) {
			continue
		}
		req, err := http.NewRequestWithContext(ctx, "MKCOL", c.pathURL(current), nil)
		if err != nil {
			return err
		}
		resp, err := c.do(req)
		if err != nil {
			return err
		}
		resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusCreated, http.StatusOK, http.StatusNoContent, http.StatusMovedPermanently, http.StatusMethodNotAllowed:
			// Created, or already there (405 is what a WebDAV host answers for an
			// existing collection): either way the directory exists now.
			c.markDirKnown(current)
		case http.StatusConflict:
			return fmt.Errorf("storage: MKCOL %s: parent still missing (409)", current)
		default:
			return fmt.Errorf("storage: MKCOL %s: unexpected status %d", current, resp.StatusCode)
		}
	}
	return nil
}

// ReadRange fetches length bytes at offset. It returns the bytes and the total
// object size (from Content-Range when the server honours the range).
func (c *Client) ReadRange(ctx context.Context, relPath string, offset, length int64) ([]byte, int64, error) {
	if c.localRoot != "" {
		return c.readRangeLocal(relPath, offset, length)
	}
	clean, err := cleanRelPath(relPath)
	if err != nil {
		return nil, 0, err
	}
	if offset < 0 {
		offset = 0
	}
	rangeHeader := fmt.Sprintf("bytes=%d-", offset)
	if length > 0 {
		rangeHeader = fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
	}
	build := func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.pathURL(clean), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Range", rangeHeader)
		return req, nil
	}
	resp, err := c.doRead(ctx, build)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		return nil, 0, c.statusError("GET range", clean, resp)
	}

	start, _, total, haveRange := parseContentRange(resp.Header.Get("Content-Range"))
	if !haveRange {
		total = resp.ContentLength
		if total < 0 {
			total = 0
		}
		start = 0
	}

	limit := length
	if limit < 0 {
		limit = 0
	}
	if resp.StatusCode == http.StatusOK && start == 0 && offset > 0 {
		// Server ignored the range: skip to the requested offset without
		// buffering the whole object.
		if _, err := io.CopyN(io.Discard, resp.Body, offset); err != nil && !errors.Is(err, io.EOF) {
			return nil, total, fmt.Errorf("storage: skip to offset %d: %w", offset, err)
		}
	}
	var reader io.Reader = resp.Body
	if limit > 0 {
		reader = io.LimitReader(resp.Body, limit)
	}
	buf, err := io.ReadAll(reader)
	if err != nil {
		return nil, total, fmt.Errorf("storage: read range %s: %w", clean, err)
	}
	if total == 0 && resp.StatusCode == http.StatusOK {
		total = int64(len(buf))
	}
	return buf, total, nil
}

// OpenStream opens a streaming GET of relPath. Only the response head is
// retried: once the body is handed to the caller a retry cannot restart it.
func (c *Client) OpenStream(ctx context.Context, relPath string) (io.ReadCloser, int64, string, error) {
	if c.localRoot != "" {
		return c.openStreamLocal(relPath)
	}
	clean, err := cleanRelPath(relPath)
	if err != nil {
		return nil, 0, "", err
	}
	build := func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, c.pathURL(clean), nil)
	}
	resp, err := c.doRead(ctx, build)
	if err != nil {
		return nil, 0, "", err
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		err := c.statusError("GET", clean, resp)
		resp.Body.Close()
		return nil, 0, "", err
	}
	return resp.Body, resp.ContentLength, resp.Header.Get("Content-Type"), nil
}

// PutStream streams r into relPath, creating parent collections first.
func (c *Client) PutStream(ctx context.Context, relPath string, r io.Reader, size int64, contentType string) error {
	return c.putStream(ctx, relPath, r, size, contentType, true)
}

// PutStreamExisting streams r into relPath without creating the parent
// collections. It is for an object written beside one already stored, where
// MkcolAll would spend a MKCOL per path segment to learn what the caller
// already knows: the directory is there, because the original is in it.
func (c *Client) PutStreamExisting(ctx context.Context, relPath string, r io.Reader, size int64, contentType string) error {
	return c.putStream(ctx, relPath, r, size, contentType, false)
}

func (c *Client) putStream(ctx context.Context, relPath string, r io.Reader, size int64, contentType string, createParents bool) error {
	if c.localRoot != "" {
		return c.putStreamLocal(relPath, r, createParents)
	}
	clean, err := cleanRelPath(relPath)
	if err != nil {
		return err
	}
	dir := path.Dir(clean)
	if dir == "." || dir == "/" {
		dir = ""
	}
	if createParents && dir != "" {
		if err := c.MkcolAll(ctx, dir); err != nil {
			return err
		}
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	resp, err := c.put(ctx, clean, r, size, contentType)
	if err != nil {
		return err
	}
	if putAccepted(resp.StatusCode) {
		resp.Body.Close()
		return nil
	}
	// A 404 or 409 says the collection this client believed it had created is
	// gone: the host pruned the tree, or something recreated it. Evict the
	// cached answer, recreate the parents once and replay the body — which is
	// what makes the cache safe and why the retry needs a reader that can
	// rewind. Every caller streams from a file or an in-memory buffer.
	if createParents && dir != "" &&
		(resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusConflict) {
		if seeker, ok := r.(io.Seeker); ok {
			drainAndClose(resp.Body)
			c.forgetDirChain(dir)
			if _, err := seeker.Seek(0, io.SeekStart); err != nil {
				return fmt.Errorf("storage: PUT %s: %w", clean, err)
			}
			if err := c.MkcolAll(ctx, dir); err != nil {
				return err
			}
			retry, retryErr := c.put(ctx, clean, r, size, contentType)
			if retryErr != nil {
				return retryErr
			}
			defer retry.Body.Close()
			if putAccepted(retry.StatusCode) {
				return nil
			}
			return c.statusError("PUT", clean, retry)
		}
	}
	defer resp.Body.Close()
	return c.statusError("PUT", clean, resp)
}

// put issues one PUT of r at clean. The caller owns the response body.
func (c *Client) put(ctx context.Context, clean string, r io.Reader, size int64, contentType string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, c.pathURL(clean), r)
	if err != nil {
		return nil, err
	}
	if size >= 0 {
		req.ContentLength = size
	}
	req.Header.Set("Content-Type", contentType)
	return c.do(req)
}

// putAccepted reports whether a PUT's status means the object is stored.
func putAccepted(code int) bool {
	switch code {
	case http.StatusOK, http.StatusCreated, http.StatusNoContent, http.StatusAccepted:
		return true
	}
	return false
}

// DeleteFile removes relPath. A missing file is not an error.
func (c *Client) DeleteFile(ctx context.Context, relPath string) error {
	if c.localRoot != "" {
		return c.deleteFileLocal(relPath)
	}
	clean, err := cleanRelPath(relPath)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.pathURL(clean), nil)
	if err != nil {
		return err
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNoContent, http.StatusNotFound, http.StatusGone:
		return nil
	default:
		return c.statusError("DELETE", clean, resp)
	}
}

// proxyBufPool recycles the 32 KiB copy buffer used by ProxyStream, so a
// seeking player issuing one range request after another does not allocate a
// fresh buffer per request.
var proxyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 32*1024)
		return &buf
	},
}

// ProxyStream forwards relPath to the client with zero buffering, preserving
// range semantics so players and <video> tags can seek.
func (c *Client) ProxyStream(w http.ResponseWriter, r *http.Request, relPath, contentType string) error {
	if c.localRoot != "" {
		return c.proxyStreamLocal(w, r, relPath, contentType)
	}
	clean, err := cleanRelPath(relPath)
	if err != nil {
		return err
	}
	upstreamMethod := http.MethodGet
	if r.Method == http.MethodHead {
		// A proxied HEAD has to stay a HEAD upstream: answering it with a GET
		// makes the WebDAV host start streaming the original, and the body then
		// goes back unread, which costs a connection we could have reused.
		upstreamMethod = http.MethodHead
	}
	req, err := http.NewRequestWithContext(r.Context(), upstreamMethod, c.pathURL(clean), nil)
	if err != nil {
		return err
	}
	if v := r.Header.Get("Range"); v != "" {
		req.Header.Set("Range", v)
	}
	if v := r.Header.Get("If-Range"); v != "" {
		req.Header.Set("If-Range", v)
	}
	resp, err := c.do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return c.statusError("GET proxy", clean, resp)
	}

	h := w.Header()
	ct := resp.Header.Get("Content-Type")
	if ct == "" || ct == "application/octet-stream" {
		if contentType != "" {
			ct = contentType
		}
	}
	if ct != "" {
		h.Set("Content-Type", ct)
	}
	for _, name := range []string{"Content-Length", "Content-Range", "ETag", "Last-Modified"} {
		if v := resp.Header.Get(name); v != "" {
			h.Set(name, v)
		}
	}
	if v := resp.Header.Get("Accept-Ranges"); v != "" {
		h.Set("Accept-Ranges", v)
	} else {
		h.Set("Accept-Ranges", "bytes")
	}
	if v := resp.Header.Get("Cache-Control"); v != "" && h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", v)
	}
	if h.Get("Cache-Control") == "" {
		// These bytes are an original, and an original does not change: the
		// client may keep them for a year, which is what stops the mobile app
		// re-downloading every photo it has already looked at. A caller that
		// set its own policy (a fallback card, a 302 to a signed URL) keeps it,
		// and an upstream that says no-store is believed.
		h.Set("Cache-Control", "private, max-age=31536000, immutable")
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method == http.MethodHead {
		return nil
	}
	bufp := proxyBufPool.Get().(*[]byte)
	defer proxyBufPool.Put(bufp)
	if _, err := io.CopyBuffer(w, resp.Body, *bufp); err != nil {
		return fmt.Errorf("storage: proxy %s: %w", clean, err)
	}
	return nil
}

// internal helpers

func cleanRelPath(rel string) (string, error) {
	rel = strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/"))
	rel = strings.Trim(rel, "/")
	if rel == "" {
		return "", errors.New("storage: empty path")
	}
	segs := strings.Split(rel, "/")
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("storage: illegal path %q", rel)
		}
	}
	return strings.Join(segs, "/"), nil
}

func cleanRelDir(rel string) (string, error) {
	rel = strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/"))
	rel = strings.Trim(rel, "/")
	if rel == "" {
		return "", nil
	}
	return cleanRelPath(rel)
}

func encodeRelPath(clean string) string {
	segs := strings.Split(clean, "/")
	for i, seg := range segs {
		segs[i] = url.PathEscape(seg)
	}
	return strings.Join(segs, "/")
}

func (c *Client) pathURL(clean string) string {
	if clean == "" {
		return c.baseURL + "/"
	}
	return c.baseURL + "/" + encodeRelPath(clean)
}

func (c *Client) do(req *http.Request) (*http.Response, error) {
	if c.user != "" {
		req.SetBasicAuth(c.user, c.pass)
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("storage: %s %s: %w", req.Method, req.URL.Redacted(), err)
	}
	return resp, nil
}

// doRead executes an idempotent request under the retry policy. build is called
// once per attempt so every try carries a fresh body and context. The last
// response is returned as-is: callers keep their own status handling and error
// messages.
func (c *Client) doRead(ctx context.Context, build func() (*http.Request, error)) (*http.Response, error) {
	policy := c.RetryPolicy()
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		req, err := build()
		if err != nil {
			return nil, err
		}
		resp, err := c.do(req)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, err
			}
			if attempt >= policy.MaxAttempts {
				return nil, err
			}
			if err := sleepContext(ctx, backoffDelay(policy, attempt, 0)); err != nil {
				return nil, err
			}
			continue
		}
		if !retryableStatus(resp.StatusCode) {
			return resp, nil
		}
		if attempt >= policy.MaxAttempts {
			return resp, nil
		}
		wait := backoffDelay(policy, attempt, parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()))
		drainAndClose(resp.Body)
		if err := sleepContext(ctx, wait); err != nil {
			return nil, err
		}
	}
}

// retryableStatus lists the transient answers worth another attempt. 401, 403,
// 404, 409 and other 4xx are final.
func retryableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests,
		http.StatusInternalServerError,
		http.StatusBadGateway,
		http.StatusServiceUnavailable,
		http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

// backoffDelay grows exponentially from BaseDelay, honours a server Retry-After
// up to MaxDelay, and adds +/-25% jitter so parallel workers do not retry in
// lockstep.
func backoffDelay(policy RetryPolicy, attempt int, retryAfter time.Duration) time.Duration {
	delay := policy.BaseDelay
	for i := 1; i < attempt && delay < policy.MaxDelay; i++ {
		delay *= 2
	}
	if retryAfter > delay {
		delay = retryAfter
	}
	if delay > policy.MaxDelay {
		delay = policy.MaxDelay
	}
	if delay <= 0 {
		return 0
	}
	jitterSpan := int64(delay) / 2 // +/-25% of the delay
	if jitterSpan > 0 {
		delay += time.Duration(rand.Int63n(jitterSpan) - jitterSpan/2)
	}
	if delay < 0 {
		return 0
	}
	return delay
}

// parseRetryAfter reads a Retry-After header as delta-seconds or an HTTP date.
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if d := when.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}

func sleepContext(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// drainAndClose releases a discarded response so the connection can be reused,
// reading at most a few KiB.
func drainAndClose(body io.ReadCloser) {
	if body == nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(body, 4<<10))
	_ = body.Close()
}

func (c *Client) statusError(op, rel string, resp *http.Response) error {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	msg := strings.TrimSpace(string(snippet))
	var base error
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		base = fmt.Errorf("%w: %s %s: status %d", ErrNotFound, op, rel, resp.StatusCode)
	} else {
		base = fmt.Errorf("storage: %s %s: status %d", op, rel, resp.StatusCode)
	}
	if msg == "" {
		return base
	}
	return fmt.Errorf("%w: %s", base, msg)
}

func (c *Client) entryFromResponse(r davResponse, dir string) (Entry, bool) {
	href := strings.TrimSpace(r.Href)
	if href == "" {
		return Entry{}, false
	}
	p := href
	if u, err := url.Parse(href); err == nil && u.Path != "" {
		p = u.Path
	}
	if unescaped, err := url.PathUnescape(p); err == nil {
		p = unescaped
	}
	if c.basePath != "" {
		p = strings.TrimPrefix(p, c.basePath)
	}
	rel := strings.Trim(p, "/")
	if rel == "" || rel == dir {
		return Entry{}, false
	}
	e := Entry{RelPath: rel, Name: path.Base(rel)}
	for _, ps := range r.Propstat {
		if !propstatOK(ps.Status) {
			continue
		}
		if ps.Prop.ResourceType.Collection != nil {
			e.IsDir = true
		}
		if name := strings.TrimSpace(ps.Prop.DisplayName); name != "" {
			e.Name = name
		}
		if e.ContentType == "" {
			e.ContentType = strings.TrimSpace(ps.Prop.ContentType)
		}
		if v := strings.TrimSpace(ps.Prop.ContentLength); v != "" {
			if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
				e.Size = n
			}
		}
		if v := strings.TrimSpace(ps.Prop.LastModified); v != "" {
			if t, err := http.ParseTime(v); err == nil {
				e.ModTime = t
			}
		}
	}
	if e.IsDir {
		e.Size = 0
	}
	return e, true
}

func propstatOK(status string) bool {
	status = strings.TrimSpace(status)
	if status == "" {
		return true
	}
	return strings.Contains(status, " 200 ")
}

func parseContentRange(v string) (start, end, total int64, ok bool) {
	v = strings.TrimSpace(v)
	if v == "" || !strings.HasPrefix(v, "bytes ") {
		return 0, 0, 0, false
	}
	v = strings.TrimSpace(strings.TrimPrefix(v, "bytes "))
	rangePart, sizePart, found := strings.Cut(v, "/")
	if !found {
		return 0, 0, 0, false
	}
	if sizePart != "*" {
		n, err := strconv.ParseInt(sizePart, 10, 64)
		if err != nil {
			return 0, 0, 0, false
		}
		total = n
	}
	s, e, found := strings.Cut(rangePart, "-")
	if !found {
		return 0, 0, total, true
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		start = n
	}
	if n, err := strconv.ParseInt(e, 10, 64); err == nil {
		end = n
	}
	return start, end, total, true
}

type davResponse struct {
	Href     string        `xml:"href"`
	Propstat []davPropstat `xml:"propstat"`
}

type davPropstat struct {
	Status string  `xml:"status"`
	Prop   davProp `xml:"prop"`
}

type davProp struct {
	ResourceType  davResourceType `xml:"resourcetype"`
	DisplayName   string          `xml:"displayname"`
	ContentLength string          `xml:"getcontentlength"`
	ContentType   string          `xml:"getcontenttype"`
	LastModified  string          `xml:"getlastmodified"`
}

type davResourceType struct {
	Collection *davCollection `xml:"collection"`
}

type davCollection struct{}
