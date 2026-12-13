package api

import (
	"sync"
	"time"
)

// usageCacheMap holds per-user storage usage snapshots.
// /users/me is called on every app resume. The snapshot now comes from the
// asset_usage_counts aggregate rather than a scan of every asset — a primary-key
// lookup of a few rows, so a miss costs under a millisecond and the cache is only
// here to keep that off the read pool. Five minutes: the value changes on
// uploads, deletes, restores and scans, the API write paths invalidate it, and a
// scan that bypasses them is covered by the TTL.
type usageCacheMap struct {
	sync.Map
}

type usageSnapshot struct {
	bytes int64
	at    time.Time
}

const usageCacheTTL = 5 * time.Minute

func (c *usageCacheMap) get(userID string, load func() int64) int64 {
	if v, ok := c.Load(userID); ok {
		snapshot := v.(usageSnapshot)
		if time.Since(snapshot.at) < usageCacheTTL {
			return snapshot.bytes
		}
	}
	bytes := load()
	c.Store(userID, usageSnapshot{bytes: bytes, at: time.Now()})
	return bytes
}

func (c *usageCacheMap) invalidate(userID string) {
	c.Delete(userID)
}

func (h *Handler) cachedUserUsageBytes(userID string) int64 {
	return h.usageCache.get(userID, func() int64 { return h.userUsageBytes(userID) })
}
