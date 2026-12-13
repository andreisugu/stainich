package api

import (
	"crypto/sha256"
	"sync"
	"time"
)

// authCacheMap holds the callers a credential resolved to, so a thumbnail burst
// does not repeat the lookup for every tile: a cold grid makes 50-100
// authenticated GETs per second and each one used to cost a session (or API
// key) read from SQLite before the thumbnail path even started.
//
// Entries are keyed by the SHA-256 of the raw credential, so the cache never
// holds a usable token, and the TTL is short because a revoked session has to
// stop working quickly. Every credential mutation invalidates the whole map;
// with one to five users on the box that is O(1) and cannot leave a stale entry
// behind, which a targeted delete eventually would.
const (
	authCacheMaxEntries = 64
	authCacheTTL        = 30 * time.Second
)

type authCacheEntry struct {
	auth *AuthContext
	at   time.Time
}

type authCacheMap struct {
	mu      sync.Mutex
	entries map[[sha256.Size]byte]authCacheEntry
}

// get returns the cached caller for a raw credential, or nil on a miss.
func (c *authCacheMap) get(raw string) *AuthContext {
	key := sha256.Sum256([]byte(raw))
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil
	}
	if time.Since(entry.at) >= authCacheTTL {
		delete(c.entries, key)
		return nil
	}
	return entry.auth
}

// put records one resolved caller. The AuthContext it holds is the value the
// store returned, which handlers read and never write, so sharing it between
// requests is safe.
func (c *authCacheMap) put(raw string, auth *AuthContext) {
	if auth == nil {
		return
	}
	key := sha256.Sum256([]byte(raw))
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[[sha256.Size]byte]authCacheEntry, authCacheMaxEntries)
	}
	if len(c.entries) >= authCacheMaxEntries {
		now := time.Now()
		for entryKey, entry := range c.entries {
			if now.Sub(entry.at) >= authCacheTTL {
				delete(c.entries, entryKey)
			}
		}
		// A box this small has a handful of live credentials. Reaching the cap
		// with fresh entries means old ones are stale anyway, and dropping them
		// costs one lookup each rather than an eviction policy to get wrong.
		if len(c.entries) >= authCacheMaxEntries {
			c.entries = make(map[[sha256.Size]byte]authCacheEntry, authCacheMaxEntries)
		}
	}
	c.entries[key] = authCacheEntry{auth: auth, at: time.Now()}
}

// clear forgets every cached caller.
func (c *authCacheMap) clear() {
	c.mu.Lock()
	c.entries = nil
	c.mu.Unlock()
}

// len reports the number of cached entries, for tests and diagnostics.
func (c *authCacheMap) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
