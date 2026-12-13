package media

import (
	"bytes"
	"image"
	"image/color"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// writeCacheFile writes a file of size bytes inside the cache directory and
// stamps it with the given mtime, so eviction order is set by the test rather
// than by how fast the filesystem hands out timestamps.
func writeCacheFile(t *testing.T, dir, name string, size int, mod time.Time) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir for %s: %v", name, err)
	}
	if err := os.WriteFile(p, bytes.Repeat([]byte("x"), size), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	if err := os.Chtimes(p, mod, mod); err != nil {
		t.Fatalf("chtimes %s: %v", name, err)
	}
	return p
}

func totalCacheBytes(t *testing.T, dir string) int64 {
	t.Helper()
	var total int64
	err := filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return total
}

// TestPruneDisabledIsNoOp: an unconfigured cache must behave exactly as it did
// before eviction existed, and an empty dir must not panic.
func TestPruneDisabledIsNoOp(t *testing.T) {
	dir := t.TempDir()
	old := time.Now().Add(-48 * time.Hour)
	for _, name := range []string{"aa/bb/aa01-thumbnail.jpg", "aa/bb/aa02-thumbnail.jpg"} {
		writeCacheFile(t, dir, name, 4096, old)
	}

	cache := NewThumbCache(dir)
	if got := cache.MaxBytes(); got != 0 {
		t.Fatalf("default MaxBytes = %d, want 0", got)
	}
	removed, freed, err := cache.Prune()
	if err != nil || removed != 0 || freed != 0 {
		t.Fatalf("Prune on unbounded cache = (%d, %d, %v), want (0, 0, nil)", removed, freed, err)
	}
	if total := totalCacheBytes(t, dir); total != 2*4096 {
		t.Fatalf("cache size = %d, want %d", total, 2*4096)
	}

	cache.SetMaxBytes(-1)
	if got := cache.MaxBytes(); got != 0 {
		t.Fatalf("MaxBytes after SetMaxBytes(-1) = %d, want 0", got)
	}
	if removed, _, err := cache.Prune(); removed != 0 || err != nil {
		t.Fatalf("Prune with negative limit = (%d, %v), want (0, nil)", removed, err)
	}

	empty := NewThumbCache("")
	empty.SetMaxBytes(1024)
	if removed, freed, err := empty.Prune(); removed != 0 || freed != 0 || err != nil {
		t.Fatalf("Prune on dir-less cache = (%d, %d, %v), want (0, 0, nil)", removed, freed, err)
	}
}

// TestPruneUnderLimitKeepsEverything: nothing is evicted while the cache fits.
func TestPruneUnderLimitKeepsEverything(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	for i := 0; i < 5; i++ {
		writeCacheFile(t, dir, filepath.Join("aa", "bb", "a"+string(rune('0'+i))+"-thumbnail.jpg"), 1000, now.Add(time.Duration(i)*time.Minute))
	}
	cache := NewThumbCache(dir)
	cache.SetMaxBytes(5 * 1000)

	removed, freed, err := cache.Prune()
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if removed != 0 || freed != 0 {
		t.Fatalf("Prune at exactly the limit = (%d, %d), want (0, 0)", removed, freed)
	}
	if total := totalCacheBytes(t, dir); total != 5000 {
		t.Fatalf("cache size = %d, want 5000", total)
	}
}

// TestPruneEvictsOldestDownToHysteresis: the sweep walks down to 85% of the
// limit, oldest first, and the newest entries survive.
func TestPruneEvictsOldestDownToHysteresis(t *testing.T) {
	dir := t.TempDir()
	base := time.Now().Add(-24 * time.Hour)
	names := make([]string, 20)
	for i := range names {
		names[i] = filepath.Join("ab", "cd", "id"+string(rune('a'+i))+"-thumbnail.jpg")
		writeCacheFile(t, dir, names[i], 1000, base.Add(time.Duration(i)*time.Minute))
	}

	cache := NewThumbCache(dir)
	// 20 000 bytes resident against a 10 000 byte limit: the target is 8 500, so
	// 12 of the oldest 1 000 byte entries have to go.
	cache.SetMaxBytes(10000)

	removed, freed, err := cache.Prune()
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if removed != 12 || freed != 12000 {
		t.Fatalf("Prune = (%d, %d), want (12, 12000)", removed, freed)
	}
	total := totalCacheBytes(t, dir)
	if total != 8000 {
		t.Fatalf("cache size after prune = %d, want 8000", total)
	}
	if total > 10000*85/100 {
		t.Fatalf("cache size after prune = %d, above the 85%% target", total)
	}
	for i, name := range names {
		_, statErr := os.Stat(filepath.Join(dir, name))
		gone := os.IsNotExist(statErr)
		if i < 12 && !gone {
			t.Fatalf("oldest entry %d survived the prune", i)
		}
		if i >= 12 && gone {
			t.Fatalf("newest entry %d was evicted", i)
		}
	}
}

// TestPruneNeverRemovesInFlightTempFiles: a ".tmp-thumb-*" or ".tmp-face-*" file
// is a writer's atomic staging file, not a cache entry. Even an ancient one must
// survive, because deleting it breaks the rename that publishes it.
func TestPruneNeverRemovesInFlightTempFiles(t *testing.T) {
	dir := t.TempDir()
	ancient := time.Now().Add(-30 * 24 * time.Hour)
	tmpThumb := writeCacheFile(t, dir, filepath.Join("aa", "bb", ".tmp-thumb-123456"), 4000, ancient)
	tmpFace := writeCacheFile(t, dir, filepath.Join("aa", "bb", ".tmp-face-abcdef"), 4000, ancient)
	keep := writeCacheFile(t, dir, filepath.Join("aa", "bb", "recent-thumbnail.jpg"), 1000, time.Now().Add(-time.Minute))
	doomed := writeCacheFile(t, dir, filepath.Join("aa", "bb", "older-thumbnail.jpg"), 1000, time.Now().Add(-time.Hour))

	cache := NewThumbCache(dir)
	// Only the two real entries count against the limit: 2 000 bytes resident
	// against a 1 500 byte limit, target 1 275, so exactly one 1 000 byte entry
	// goes and the survivor still fits.
	cache.SetMaxBytes(1500)

	removed, _, err := cache.Prune()
	if err != nil {
		t.Fatalf("Prune: %v", err)
	}
	if removed != 1 {
		t.Fatalf("removed = %d, want 1 (only the real entry)", removed)
	}
	for _, p := range []string{tmpThumb, tmpFace, keep} {
		if _, statErr := os.Stat(p); statErr != nil {
			t.Fatalf("%s was removed by the prune: %v", filepath.Base(p), statErr)
		}
	}
	if _, statErr := os.Stat(doomed); !os.IsNotExist(statErr) {
		t.Fatalf("oldest real entry survived the prune")
	}
	// The temp files still add up, which is expected: they are not reclaimed by
	// eviction but by the writer that owns them.
	if total := totalCacheBytes(t, dir); total != 9000 {
		t.Fatalf("cache size = %d, want 9000 (one entry evicted)", total)
	}
}

// TestNotifyWriteBlockedWhileSweepRunning: TryLock is what bounds automatic
// pruning, so a write that arrives while a sweep holds the lock must not start a
// second walk.
func TestNotifyWriteBlockedWhileSweepRunning(t *testing.T) {
	dir := t.TempDir()
	writeCacheFile(t, dir, filepath.Join("aa", "bb", "aa01-thumbnail.jpg"), 8000, time.Now().Add(-time.Hour))

	cache := NewThumbCache(dir)
	cache.SetMaxBytes(2000)
	cache.pruneThreshold.Store(1)
	cache.pruneMinInterval.Store(1)

	cache.pruneMu.Lock()
	cache.NotifyWrite(4096)
	cache.pruneMu.Unlock()
	// Nothing ran: the claim failed, so the bytes are still accounted for.
	if got := cache.bytesSincePrune.Load(); got != 4096 {
		t.Fatalf("bytesSincePrune = %d after a blocked trigger, want 4096", got)
	}
	if total := totalCacheBytes(t, dir); total != 8000 {
		t.Fatalf("cache size = %d, want 8000", total)
	}
}

// TestGenerateFromReaderPrunesWhenOverBudget: the write path has to charge the
// cache, and with the thresholds lowered the sweep has to happen for real.
func TestGenerateFromReaderPrunesWhenOverBudget(t *testing.T) {
	dir := t.TempDir()
	src := image.NewRGBA(image.Rect(0, 0, 320, 240))
	for y := 0; y < 240; y++ {
		for x := 0; x < 320; x++ {
			src.Set(x, y, color.RGBA{R: uint8(x), G: uint8(y), B: 90, A: 255})
		}
	}
	raw := encodeJPEG(t, src)

	// A limit and threshold nothing can reach keep the write path observable: the
	// bytes it charges must be the bytes that landed on disk.
	cache := NewThumbCache(dir)
	cache.SetMaxBytes(1 << 40)
	cache.pruneThreshold.Store(1 << 40)
	path, _, _, _, err := cache.GenerateFromReader(bytes.NewReader(raw), "asset-charge", "thumbnail", "1")
	if err != nil {
		t.Fatalf("GenerateFromReader: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := cache.bytesSincePrune.Load(); got != st.Size() {
		t.Fatalf("bytesSincePrune = %d, want the written size %d", got, st.Size())
	}

	cache.SetMaxBytes(12 << 10)
	cache.pruneThreshold.Store(1)
	cache.pruneMinInterval.Store(1)
	for i := 0; i < 12; i++ {
		if _, _, _, _, err := cache.GenerateFromReader(bytes.NewReader(raw), "asset-"+string(rune('a'+i)), "thumbnail", "1"); err != nil {
			t.Fatalf("GenerateFromReader: %v", err)
		}
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		if total := totalCacheBytes(t, dir); total <= 12<<10 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("cache never pruned itself under %d bytes", 12<<10)
		}
		// The sweep is asynchronous and one may already be in flight, so nudge the
		// trigger the way the next write would rather than calling Prune.
		cache.NotifyWrite(1)
		time.Sleep(10 * time.Millisecond)
	}
}

// TestNotifyWriteConcurrentNeverRaces: a burst of notifications must converge on
// a pruned cache without panicking, deadlocking or leaking the prune lock. Run
// under -race this also pins the atomics.
func TestNotifyWriteConcurrentNeverRaces(t *testing.T) {
	dir := t.TempDir()
	base := time.Now().Add(-time.Hour)
	for i := 0; i < 20; i++ {
		writeCacheFile(t, dir, filepath.Join("cd", "ef", "id"+string(rune('a'+i))+"-thumbnail.jpg"), 2000, base.Add(time.Duration(i)*time.Second))
	}

	cache := NewThumbCache(dir)
	cache.SetMaxBytes(20000)
	cache.pruneThreshold.Store(1)
	cache.pruneMinInterval.Store(1)

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 8; j++ {
				cache.NotifyWrite(512)
			}
		}()
	}
	wg.Wait()

	// Every background sweep must have released the lock: an explicit prune has
	// to return rather than deadlock.
	done := make(chan struct{})
	go func() {
		if _, _, err := cache.Prune(); err != nil {
			t.Errorf("Prune after a concurrent burst: %v", err)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Prune deadlocked: the prune lock was never released")
	}
	if total := totalCacheBytes(t, dir); total > 20000 {
		t.Fatalf("cache size = %d after concurrent notifications, want <= 20000", total)
	}
}
