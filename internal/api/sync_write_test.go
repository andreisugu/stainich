package api

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// flushCounter records how often the sync stream hands data to the network.
type flushCounter struct {
	http.ResponseWriter
	flushes int
}

func (f *flushCounter) Flush() { f.flushes++ }

// TestSyncStreamCoalescesFlushes keeps the mobile sync from paying one write
// syscall per entity: a 221k-asset library must stream in pages, not in 221k
// separate TCP writes.
func TestSyncStreamCoalescesFlushes(t *testing.T) {
	rec := &flushCounter{ResponseWriter: httptest.NewRecorder()}
	out := newSyncStream(rec)
	defer out.close()
	for i := 0; i < 1000; i++ {
		if err := out.emit("AssetV2", strconv.Itoa(i), map[string]any{"id": i}); err != nil {
			t.Fatalf("emit: %v", err)
		}
	}
	if rec.flushes >= 1000 {
		t.Fatalf("sync stream flushed %d times for 1000 entities", rec.flushes)
	}
	if rec.flushes < 2 {
		t.Fatalf("sync stream flushed %d times for 1000 entities, want periodic progress", rec.flushes)
	}
}
