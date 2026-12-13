package media

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// thumbTempPrefix marks a file that is being written atomically. Thumbnail
	// writes use ".tmp-thumb-*" and the face crops in internal/api use
	// ".tmp-face-*"; neither is a cache entry, so eviction must never remove
	// one out from under a writer that is about to rename it into place.
	thumbTempPrefix = ".tmp-"

	// thumbEvictTargetPercent is the fill level a prune walks down to. Evicting
	// exactly to the limit would prune again on the very next write, so each
	// over-limit sweep reclaims 15% of headroom instead.
	thumbEvictTargetPercent = 85

	// thumbPruneMinThreshold floors the write volume that can start a sweep, and
	// thumbPruneMinInterval floors the rate: a burst of small thumbnails must not
	// turn into a directory walk per write on a 2-core host.
	thumbPruneMinThreshold = 16 << 20
	thumbPruneMinInterval  = 5 * time.Minute
)

// SetMaxBytes sets the soft limit for the on-disk cache. A value of zero or less
// disables eviction, which is the default so a cache without a configured limit
// keeps behaving exactly as it did before.
func (c *ThumbCache) SetMaxBytes(max int64) {
	if c == nil {
		return
	}
	if max < 0 {
		max = 0
	}
	c.maxBytes.Store(max)
}

// MaxBytes returns the configured soft limit, or 0 when eviction is disabled.
func (c *ThumbCache) MaxBytes() int64 {
	if c == nil {
		return 0
	}
	return c.maxBytes.Load()
}

// Prune walks the cache directory and deletes the oldest entries until the total
// size is back under 85% of MaxBytes. It is the explicit entry point: it waits
// for any in-flight sweep, so a caller that returns from Prune sees a settled
// directory.
//
// It returns the number of files removed and the bytes they occupied. Errors
// from unreadable paths are reported after the eviction pass, which still runs
// on whatever the walk could see.
func (c *ThumbCache) Prune() (removed int, freed int64, err error) {
	if c == nil || c.MaxBytes() <= 0 || c.dir == "" {
		return 0, 0, nil
	}
	c.pruneMu.Lock()
	defer c.pruneMu.Unlock()
	return c.sweep()
}

// NotifyWrite records that n bytes were written to the cache and starts a
// background sweep when the cache looks over budget.
//
// The sweep is deliberately hard to start: it needs enough accumulated writes,
// enough elapsed time, and the still-free prune lock. TryLock is what bounds the
// work, because it makes "at most one background sweep" a property of the lock
// rather than of the counters, so a burst of concurrent writes cannot fan out
// into a burst of directory walks.
func (c *ThumbCache) NotifyWrite(n int64) {
	if c == nil || n <= 0 {
		return
	}
	max := c.MaxBytes()
	if max <= 0 {
		return
	}
	if c.bytesSincePrune.Add(n) < c.pruneThresholdBytes(max) {
		return
	}
	now := time.Now()
	if now.Sub(time.Unix(0, c.lastPruneUnixNano.Load())) < c.pruneInterval() {
		return
	}
	if !c.pruneMu.TryLock() {
		return
	}
	// Claimed the sweep: reset the counters before walking so writes racing with
	// the goroutine below accumulate towards the next pass instead of queueing
	// another one behind it.
	c.bytesSincePrune.Store(0)
	c.lastPruneUnixNano.Store(now.UnixNano())
	go c.pruneInBackground()
}

// pruneInBackground runs one automatic sweep and releases the lock claimed by
// NotifyWrite. Nothing is logged unless something was actually evicted: a sweep
// on a cache that is merely above the write threshold is normal.
func (c *ThumbCache) pruneInBackground() {
	defer c.pruneMu.Unlock()
	removed, freed, err := c.sweep()
	if err != nil || removed == 0 {
		return
	}
	log.Printf("media: pruned %d thumbnails, freed %s of a %s limit", removed, humanBytes(freed), humanBytes(c.MaxBytes()))
}

// humanBytes renders a byte count in the largest unit that still reads as a
// number, so a log line about a 20KiB test cache and a 10GiB one both make
// sense.
func humanBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KiB", n>>10)
	}
	return fmt.Sprintf("%d B", n)
}

// sweep performs the walk and the eviction. The caller must hold pruneMu.
func (c *ThumbCache) sweep() (removed int, freed int64, err error) {
	max := c.MaxBytes()
	if max <= 0 || c.dir == "" {
		return 0, 0, nil
	}

	// An entry holds the file's path relative to the cache root, not the joined
	// path WalkDir hands out. The joined form repeats the root prefix in every
	// entry — a hundred-odd bytes times every thumbnail in the cache — and the
	// walk allocates that string per file regardless. mtime is kept as UnixNano
	// instead of a time.Time, which is 24 bytes per entry on its own.
	type entry struct {
		rel  string
		size int64
		mod  int64
	}
	files := make([]entry, 0, 128)
	var total int64
	var walkErr error
	walk := func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			// A path that vanished mid-walk is not a failure; anything else is
			// reported once, after the pass, while the rest of the tree is still
			// reclaimed.
			if !errors.Is(err, fs.ErrNotExist) && walkErr == nil {
				walkErr = err
			}
			return nil
		}
		if strings.HasPrefix(d.Name(), thumbTempPrefix) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		rel := strings.TrimPrefix(p, c.dir)
		rel = strings.TrimPrefix(rel, string(filepath.Separator))
		files = append(files, entry{rel: rel, size: info.Size(), mod: info.ModTime().UnixNano()})
		total += info.Size()
		return nil
	}
	if err := filepath.WalkDir(c.dir, walk); err != nil && walkErr == nil && !errors.Is(err, fs.ErrNotExist) {
		walkErr = err
	}
	if total <= max {
		return 0, 0, walkErr
	}

	target := max * thumbEvictTargetPercent / 100
	// Oldest first, path as the tie-break so a prune of equally old entries is
	// deterministic instead of dependent on walk order.
	sort.Slice(files, func(i, j int) bool {
		if files[i].mod == files[j].mod {
			return files[i].rel < files[j].rel
		}
		return files[i].mod < files[j].mod
	})
	for _, f := range files {
		if total <= target {
			break
		}
		rmErr := os.Remove(filepath.Join(c.dir, f.rel))
		if rmErr != nil {
			if errors.Is(rmErr, fs.ErrNotExist) {
				// Already gone, by a concurrent delete; the bytes are reclaimed
				// either way, but another actor gets the credit.
				total -= f.size
				continue
			}
			continue
		}
		total -= f.size
		removed++
		freed += f.size
	}
	return removed, freed, walkErr
}

// pruneThresholdBytes is the un-emitted write volume that may start a sweep:
// 5% of the limit, never less than 16MiB.
func (c *ThumbCache) pruneThresholdBytes(max int64) int64 {
	if v := c.pruneThreshold.Load(); v > 0 {
		return v
	}
	t := max / 20
	if t < thumbPruneMinThreshold {
		t = thumbPruneMinThreshold
	}
	return t
}

// pruneInterval is the minimum spacing between automatic sweeps.
func (c *ThumbCache) pruneInterval() time.Duration {
	if v := c.pruneMinInterval.Load(); v > 0 {
		return time.Duration(v)
	}
	return thumbPruneMinInterval
}
