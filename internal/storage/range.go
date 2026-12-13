package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
)

// RangedReader reads a remote file through HTTP Range requests, so a caller that
// needs a few kilobytes from the middle of a 100 MB video does not download the
// whole thing. The video thumbnailer is exactly that caller: an MP4 keeps its
// index in moov and its first frame a few hundred kilobytes in, and an MKV keeps
// both at the front.
//
// It is deliberately small: fixed 256 KiB blocks, a handful cached, and a total
// byte budget that fails loudly rather than reading a file nobody meant to read.
type RangedReader struct {
	client *Client
	ctx    context.Context
	url    string
	size   int64

	// file backs a reader opened from local storage. When it is set there is no
	// network at all: ReadAt is a pread into the kernel page cache and Close
	// releases the descriptor.
	file *os.File

	// Limit caps the bytes fetched over the network; 0 means defaultRangeLimit.
	Limit int64

	mu      sync.Mutex
	blocks  map[int64][]byte
	order   []int64
	fetched int64
}

const (
	// rangedBlockSize is deliberately small: every resident block is memory the
	// video decode in flight cannot use, and a decoder walks the file in small
	// sequential runs, so 256KiB blocks cost few extra requests and cap the
	// reader at 2MiB instead of 8MiB.
	rangedBlockSize     = 256 << 10
	rangedCachedBlocks  = 8
	defaultRangeLimit   = 8 << 20
	rangeRequestTimeout = "the server ignores Range requests"
)

// OpenRange stats relPath and returns a reader over it. It fails when the server
// does not advertise byte ranges, so callers can fall back to a plain read.
func (c *Client) OpenRange(ctx context.Context, relPath string) (*RangedReader, error) {
	if c.localRoot != "" {
		return c.openRangeLocal(relPath)
	}
	clean, err := cleanRelPath(relPath)
	if err != nil {
		return nil, err
	}
	resp, err := c.doRead(ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodHead, c.pathURL(clean), nil)
		if err != nil {
			return nil, err
		}
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("storage: HEAD %s: %s", clean, resp.Status)
	}
	size := resp.ContentLength
	if size < 0 {
		return nil, errors.New("storage: server did not report a length")
	}
	if !strings.Contains(strings.ToLower(resp.Header.Get("Accept-Ranges")), "bytes") {
		return nil, errors.New("storage: server does not support byte ranges")
	}
	return &RangedReader{
		client: c,
		ctx:    ctx,
		url:    c.pathURL(clean),
		size:   size,
		blocks: make(map[int64][]byte, rangedCachedBlocks),
	}, nil
}

// Size is the length of the remote file in bytes.
func (r *RangedReader) Size() int64 { return r.size }

func (r *RangedReader) ReadAt(p []byte, off int64) (int, error) {
	if r.file != nil {
		return r.file.ReadAt(p, off)
	}
	if off < 0 {
		return 0, errors.New("storage: negative offset")
	}
	if off >= r.size {
		return 0, io.EOF
	}
	want := int64(len(p))
	if rem := r.size - off; want > rem {
		want = rem
	}
	read := int64(0)
	for read < want {
		blockStart := (off + read) / rangedBlockSize * rangedBlockSize
		block, err := r.block(blockStart)
		if err != nil {
			return int(read), err
		}
		inner := (off + read) - blockStart
		if inner >= int64(len(block)) {
			return int(read), io.ErrUnexpectedEOF
		}
		copied := copy(p[read:want], block[inner:])
		if copied == 0 {
			return int(read), io.ErrUnexpectedEOF
		}
		read += int64(copied)
	}
	if read < int64(len(p)) {
		return int(read), io.EOF
	}
	return int(read), nil
}

// block returns one aligned block, fetching it at most once while it is cached.
func (r *RangedReader) block(start int64) ([]byte, error) {
	r.mu.Lock()
	if data, ok := r.blocks[start]; ok {
		r.mu.Unlock()
		return data, nil
	}
	r.mu.Unlock()

	end := start + rangedBlockSize - 1
	if end > r.size-1 {
		end = r.size - 1
	}
	resp, err := r.client.doRead(r.ctx, func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(r.ctx, http.MethodGet, r.url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		return req, nil
	})
	if err != nil {
		return nil, err
	}
	defer drainAndClose(resp.Body)
	if resp.StatusCode != http.StatusPartialContent {
		return nil, fmt.Errorf("storage: range request answered %s, %s",
			resp.Status, rangeRequestTimeout)
	}
	limit := r.Limit
	if limit <= 0 {
		limit = defaultRangeLimit
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, rangedBlockSize+1))
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.fetched += int64(len(body))
	if r.fetched > limit {
		return nil, fmt.Errorf("storage: range budget of %d bytes exceeded; refusing to read further", limit)
	}
	// Evict oldest when the cache is full.
	for len(r.order) >= rangedCachedBlocks {
		oldest := r.order[0]
		r.order = r.order[1:]
		delete(r.blocks, oldest)
	}
	r.blocks[start] = body
	r.order = append(r.order, start)
	return body, nil
}

// Close releases the cached blocks, or the file descriptor in local mode.
// Nothing is held open on the remote side. The descriptor is kept, not cleared,
// so a read after Close reports the closed file instead of falling through to
// the network path.
func (r *RangedReader) Close() error {
	if r.file != nil {
		return r.file.Close()
	}
	r.mu.Lock()
	r.blocks = nil
	r.order = nil
	r.mu.Unlock()
	return nil
}

// BytesFetched reports how much this reader pulled over the network.
func (r *RangedReader) BytesFetched() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fetched
}

// drain closes a response body, reading a little so the connection can be reused.
func drain(resp *http.Response) {
	if resp == nil || resp.Body == nil {
		return
	}
	_, _ = io.CopyN(io.Discard, resp.Body, 4096)
	_ = resp.Body.Close()
}
