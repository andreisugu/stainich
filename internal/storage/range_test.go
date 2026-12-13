package storage

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// rangeServer serves payload with byte-range support and counts the bytes it
// hands out, so a test can prove a caller read a slice and not the whole file.
func rangeServer(t *testing.T, payload []byte, ranges bool) (*httptest.Server, *int64) {
	t.Helper()
	var served int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ranges {
			w.Header().Set("Accept-Ranges", "bytes")
		}
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			return
		}
		header := r.Header.Get("Range")
		if !ranges || header == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			served += int64(len(payload))
			_, _ = w.Write(payload)
			return
		}
		var start, end int
		if _, err := fmt.Sscanf(header, "bytes=%d-%d", &start, &end); err != nil {
			http.Error(w, "bad range", http.StatusBadRequest)
			return
		}
		if end >= len(payload) {
			end = len(payload) - 1
		}
		chunk := payload[start : end+1]
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
		w.WriteHeader(http.StatusPartialContent)
		served += int64(len(chunk))
		_, _ = w.Write(chunk)
	}))
	t.Cleanup(srv.Close)
	return srv, &served
}

// TestRangedReaderFetchesOnlyRequestedBytes: reading the first 4 KiB and one
// block in the middle must not download the file.
func TestRangedReaderFetchesOnlyRequestedBytes(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 200_000) // 3.2 MB
	srv, served := rangeServer(t, payload, true)
	client, err := NewClient(srv.URL, "u", "p", "", "", 0)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	reader, err := client.OpenRange(context.Background(), "video.mp4")
	if err != nil {
		t.Fatalf("OpenRange: %v", err)
	}
	defer reader.Close()
	if reader.Size() != int64(len(payload)) {
		t.Fatalf("size = %d, want %d", reader.Size(), len(payload))
	}

	head := make([]byte, 4096)
	if _, err := reader.ReadAt(head, 0); err != nil {
		t.Fatalf("ReadAt head: %v", err)
	}
	if !bytes.Equal(head, payload[:4096]) {
		t.Fatalf("head bytes differ from the file")
	}
	if reader.BytesFetched() > rangedBlockSize {
		t.Fatalf("head read fetched %d bytes, want at most one block", reader.BytesFetched())
	}

	// A read that starts mid-block must be served from the aligned block.
	mid := make([]byte, 64)
	if _, err := reader.ReadAt(mid, 2_500_000); err != nil {
		t.Fatalf("ReadAt middle: %v", err)
	}
	if !bytes.Equal(mid, payload[2_500_000:2_500_064]) {
		t.Fatalf("middle bytes differ from the file")
	}
	if *served >= int64(len(payload)) {
		t.Fatalf("server sent %d of %d bytes: the reader downloaded the file", *served, len(payload))
	}

	// Past the end is EOF, not a panic.
	if _, err := reader.ReadAt(make([]byte, 16), int64(len(payload))); err == nil {
		t.Fatalf("ReadAt past the end returned no error")
	}
}

// TestRangedReaderRefusesToReadUnbounded: the budget stops a caller that walks
// the whole file from turning into a download.
func TestRangedReaderRefusesToReadUnbounded(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 4*rangedBlockSize)
	srv, _ := rangeServer(t, payload, true)
	client, err := NewClient(srv.URL, "u", "p", "", "", 0)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	reader, err := client.OpenRange(context.Background(), "video.mp4")
	if err != nil {
		t.Fatalf("OpenRange: %v", err)
	}
	defer reader.Close()
	reader.Limit = rangedBlockSize

	if _, err := reader.ReadAt(make([]byte, 16), 0); err != nil {
		t.Fatalf("first block: %v", err)
	}
	if _, err := reader.ReadAt(make([]byte, 16), 3*rangedBlockSize); err == nil {
		t.Fatalf("reading past the budget returned no error")
	} else if !strings.Contains(err.Error(), "budget") {
		t.Fatalf("error = %v, want the budget message", err)
	}
}

// TestRangedReaderReadsAcrossBlocks: a read larger than one block has to stitch
// them together at the right offsets, which is the arithmetic a smaller block
// size exercises far more often.
func TestRangedReaderReadsAcrossBlocks(t *testing.T) {
	payload := make([]byte, 3_200_000)
	for i := range payload {
		payload[i] = byte(i * 31)
	}
	srv, _ := rangeServer(t, payload, true)
	client, err := NewClient(srv.URL, "u", "p", "", "", 0)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	reader, err := client.OpenRange(context.Background(), "video.mp4")
	if err != nil {
		t.Fatalf("OpenRange: %v", err)
	}
	defer reader.Close()

	// Start and end deliberately off a block boundary, and long enough to cross
	// four of them.
	const off = 1000
	buf := make([]byte, 1<<20)
	n, err := reader.ReadAt(buf, off)
	if err != nil {
		t.Fatalf("ReadAt: %v", err)
	}
	if n != len(buf) {
		t.Fatalf("read %d bytes, want %d", n, len(buf))
	}
	if !bytes.Equal(buf, payload[off:off+int64(len(buf))]) {
		t.Fatal("straddling read returned the wrong bytes")
	}
	if reader.BytesFetched() > int64(len(buf))+4*rangedBlockSize {
		t.Fatalf("fetched %d bytes for a %d byte read", reader.BytesFetched(), len(buf))
	}
}

// TestOpenRangeNeedsServerSupport: without byte ranges the caller must be told,
// so it can fall back to a plain read instead of issuing doomed requests.
func TestOpenRangeNeedsServerSupport(t *testing.T) {
	srv, _ := rangeServer(t, []byte("plain"), false)
	client, err := NewClient(srv.URL, "u", "p", "", "", 0)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if _, err := client.OpenRange(context.Background(), "video.mp4"); err == nil {
		t.Fatalf("OpenRange accepted a server without byte ranges")
	} else if !strings.Contains(err.Error(), "byte ranges") {
		t.Fatalf("error = %v, want the byte-ranges message", err)
	}
}
