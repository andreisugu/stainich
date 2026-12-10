package api

import (
	"sync"
	"time"
)

// usageCacheMap holds short-lived per-user storage usage snapshots.
// /users/me is called on every app resume; recomputing it means a covering
// index scan over every asset (~0.5s on one vCPU). The value only changes on
// uploads, deletes, restores and scans, so cache it briefly and invalidate on
// the API write paths. Scans are outside the API and are covered by the TTL.
type usageCacheMap struct {
	sync.Map
}

type usageSnapshot struct {
	bytes int64
	at    time.Time
}

const usageCacheTTL = 30 * time.Second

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
