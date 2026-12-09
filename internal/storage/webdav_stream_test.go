package storage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// writeListingHeader starts a multistatus body. The caller appends responses.
func writeListingHeader(w *strings.Builder) {
	w.WriteString(`<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:">`)
	w.WriteString(`<d:response><d:href>/lib/</d:href><d:propstat><d:prop>`)
	w.WriteString(`<d:displayname>lib</d:displayname><d:resourcetype><d:collection/></d:resourcetype>`)
	w.WriteString(`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
}

func writeListingEntry(b *strings.Builder, i int) {
	name := fmt.Sprintf("WhatsApp Image 2023-11-%02d at 09.14.%02d (%d).jpeg", i%28+1, i%60, i)
	b.WriteString(`<d:response><d:href>/lib/` + name + `</d:href><d:propstat><d:prop>`)
	b.WriteString(`<d:displayname>` + name + `</d:displayname><d:resourcetype/>`)
	b.WriteString(`<d:getcontentlength>204800</d:getcontentlength>`)
	b.WriteString(`<d:getcontenttype>image/jpeg</d:getcontenttype>`)
	b.WriteString(`<d:getlastmodified>Wed, 09 Dec 2026 01:00:00 GMT</d:getlastmodified>`)
	b.WriteString(`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`)
}

// TestListDirLargeListingCompletes pins the production WhatsApp directory: a
// single PROPFIND of tens of thousands of entries, far beyond the old 16 MiB
// cap, must be parsed to the last entry instead of failing with an XML EOF
// error that silently dropped the subtree.
func TestListDirLargeListingCompletes(t *testing.T) {
	const entries = 45000
	var written atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PROPFIND" {
			http.Error(w, "method", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
		w.WriteHeader(http.StatusMultiStatus)
		var b strings.Builder
		b.Grow(1 << 20)
		writeListingHeader(&b)
		n, err := w.Write([]byte(b.String()))
		if err != nil {
			return
		}
		written.Add(int64(n))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		for i := 0; i < entries; i += 1000 {
			b.Reset()
			for j := i; j < i+1000 && j < entries; j++ {
				writeListingEntry(&b, j)
			}
			n, err := w.Write([]byte(b.String()))
			if err != nil {
				return
			}
			written.Add(int64(n))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
		}
		_, _ = w.Write([]byte(`</d:multistatus>`))
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "u", "p", "", "", 0)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	entriesOut, err := c.ListDir(context.Background(), "lib")
	if err != nil {
		t.Fatalf("ListDir on a %d-byte listing: %v", written.Load(), err)
	}
	if got := written.Load(); got <= 16<<20 {
		t.Fatalf("fixture wrote %d bytes, want more than the old 16 MiB cap", got)
	}
	if len(entriesOut) != entries {
		t.Fatalf("ListDir returned %d entries, want %d", len(entriesOut), entries)
	}
	last := fmt.Sprintf("WhatsApp Image 2023-11-%02d at 09.14.%02d (%d).jpeg",
		(entries-1)%28+1, (entries-1)%60, entries-1)
	if entriesOut[len(entriesOut)-1].Name != last {
		t.Fatalf("last entry = %q, want %q", entriesOut[len(entriesOut)-1].Name, last)
	}
}

// TestListDirFuncIsIncremental proves the body is decoded as it arrives: the
// handler withholds the rest of the listing until the callback has seen the
// first entry, so a client that buffers the whole response cannot pass.
func TestListDirFuncIsIncremental(t *testing.T) {
	release := make(chan struct{})
	gotFirst := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
		w.WriteHeader(http.StatusMultiStatus)
		var b strings.Builder
		writeListingHeader(&b)
		writeListingEntry(&b, 0)
		_, _ = w.Write([]byte(b.String()))
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-time.After(5 * time.Second):
		}
		b.Reset()
		for i := 1; i < 5; i++ {
			writeListingEntry(&b, i)
		}
		b.WriteString(`</d:multistatus>`)
		_, _ = w.Write([]byte(b.String()))
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "u", "p", "", "", 0)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		var seen int
		done <- c.ListDirFunc(context.Background(), "lib", func(e Entry) error {
			seen++
			if seen == 1 {
				gotFirst <- e.Name
			}
			return nil
		})
	}()

	select {
	case name := <-gotFirst:
		if name == "" {
			t.Fatal("first streamed entry had an empty name")
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("first entry was not delivered before the response finished: listing is buffered")
	}
	close(release)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ListDirFunc: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ListDirFunc did not finish after the body ended")
	}
}

// TestListDirCeilingFailsExplicitly requires a genuine limit hit to surface as a
// directory error naming the ceiling, never as a truncated but successful
// listing.
func TestListDirCeilingFailsExplicitly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
		w.WriteHeader(http.StatusMultiStatus)
		var b strings.Builder
		writeListingHeader(&b)
		for i := 0; i < 2000; i++ {
			writeListingEntry(&b, i)
		}
		b.WriteString(`</d:multistatus>`)
		_, _ = w.Write([]byte(b.String()))
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "u", "p", "", "", 0)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	c.setPropfindLimits(32<<10, time.Minute)
	got := 0
	err = c.ListDirFunc(context.Background(), "lib", func(Entry) error {
		got++
		return nil
	})
	if err == nil {
		t.Fatalf("ListDirFunc accepted %d entries past the 32 KiB ceiling", got)
	}
	if !strings.Contains(err.Error(), "ceiling") || !strings.Contains(err.Error(), "PROPFIND") {
		t.Fatalf("ceiling error = %v, want it to name PROPFIND and the ceiling", err)
	}
}

// TestListDirTimeoutIsExplicit covers the overall listing deadline: a host that
// keeps the body open must produce a clear timeout for that directory.
func TestListDirTimeoutIsExplicit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
		w.WriteHeader(http.StatusMultiStatus)
		var b strings.Builder
		writeListingHeader(&b)
		_, _ = w.Write([]byte(b.String()))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()

	c, err := NewClient(srv.URL, "u", "p", "", "", 0)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	c.setPropfindLimits(maxPropfindBytes, 150*time.Millisecond)
	started := time.Now()
	err = c.ListDirFunc(context.Background(), "lib", func(Entry) error { return nil })
	if err == nil {
		t.Fatal("ListDirFunc on a stalled body: want a timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) && !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("timeout error = %v, want it to name the deadline", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("listing took %v to report the 150ms deadline", elapsed)
	}
}
