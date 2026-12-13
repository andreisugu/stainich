package storage

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// countingDAV wraps the in-memory DAV and counts the MKCOL requests, which is the
// only thing the directory cache is allowed to remove.
type countingDAV struct {
	inner *fakeDAV
	mu    sync.Mutex
	mkcol int
}

func (c *countingDAV) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == "MKCOL" {
		c.mu.Lock()
		c.mkcol++
		c.mu.Unlock()
	}
	c.inner.ServeHTTP(w, r)
}

func (c *countingDAV) reset() {
	c.mu.Lock()
	c.mkcol = 0
	c.mu.Unlock()
}

func (c *countingDAV) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mkcol
}

// TestMkcolCacheSkipsKnownDirectories: uploading into one folder used to spend a
// MKCOL per path segment on every file — the cost that turned a phone backup into
// a stream of no-op collections. Only the first upload may ask.
func TestMkcolCacheSkipsKnownDirectories(t *testing.T) {
	dav := newFakeDAV()
	counted := &countingDAV{inner: dav}
	srv := httptest.NewServer(counted)
	defer srv.Close()

	c, err := NewClient(srv.URL, "u", "p", "", "", time.Hour)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()
	put := func(name string) {
		t.Helper()
		body := "payload-" + name
		if err := c.PutStream(ctx, "library/2024/"+name, strings.NewReader(body),
			int64(len(body)), "text/plain"); err != nil {
			t.Fatalf("PutStream(%s): %v", name, err)
		}
		if got := string(dav.file("library/2024/" + name)); got != body {
			t.Fatalf("stored %q for %s, want %q", got, name, body)
		}
	}

	put("a.jpg")
	// "library" and "library/2024", once each.
	if got := counted.count(); got != 2 {
		t.Fatalf("first upload sent %d MKCOLs, want 2 (one per created segment)", got)
	}

	counted.reset()
	for _, name := range []string{"b.jpg", "c.jpg", "d.jpg", "e.jpg"} {
		put(name)
	}
	if got := counted.count(); got != 0 {
		t.Fatalf("uploads 2-5 sent %d MKCOLs, want none: the directory is already known", got)
	}
}

// TestMkcolCacheRecoversFromExternalDelete: the cache is safe because a PUT that
// finds its collection gone repairs it. The host can prune a folder at any time,
// and a client that trusted its own memory would then fail every upload into it.
func TestMkcolCacheRecoversFromExternalDelete(t *testing.T) {
	dav := newFakeDAV()
	counted := &countingDAV{inner: dav}
	srv := httptest.NewServer(counted)
	defer srv.Close()

	c, err := NewClient(srv.URL, "u", "p", "", "", time.Hour)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ctx := context.Background()
	put := func(name string) {
		t.Helper()
		body := "payload-" + name
		if err := c.PutStream(ctx, "library/2024/"+name, strings.NewReader(body),
			int64(len(body)), "text/plain"); err != nil {
			t.Fatalf("PutStream(%s): %v", name, err)
		}
		if got := string(dav.file("library/2024/" + name)); got != body {
			t.Fatalf("stored %q for %s, want %q", got, name, body)
		}
	}

	put("a.jpg")
	counted.reset()

	// The host drops the whole folder behind the client's back.
	dav.mu.Lock()
	delete(dav.dirs, "library/2024")
	delete(dav.dirs, "library")
	dav.mu.Unlock()

	// The PUT answers 409, the client forgets the chain, recreates it and
	// replays the body.
	put("b.jpg")
	if got := counted.count(); got != 2 {
		t.Fatalf("the retry sent %d MKCOLs, want 2 to recreate the chain", got)
	}

	// The repaired chain is cached again, so the next upload is free.
	counted.reset()
	put("c.jpg")
	if got := counted.count(); got != 0 {
		t.Fatalf("upload after the repair sent %d MKCOLs, want none", got)
	}
}
