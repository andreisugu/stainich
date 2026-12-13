package api

import (
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Credential endpoints are brute-forceable by nature: a wrong password costs the
// caller nothing, so the only bound is how many guesses a minute the server is
// willing to answer. The limiter is per visitor IP with a small bucket, which
// stops a password sweep without getting in the way of a household that logs in
// a few times in a row.
const (
	// authRateBurst is how many attempts may arrive back to back.
	authRateBurst = 10
	// authRateRefillPerMinute is the sustained rate once the burst is spent: one
	// token every six seconds.
	authRateRefillPerMinute = 10
	// authRateMaxEntries bounds the table. An attacker rotating source
	// addresses must not be able to grow it without limit, so the table is
	// capped and the least recently seen entry is dropped to make room.
	authRateMaxEntries = 1024
)

const authRateRefillPerSecond = float64(authRateRefillPerMinute) / 60

// authRateLimiter is a per-key token bucket table: no goroutine, no timer, and
// refill computed from the clock on each call.
type authRateLimiter struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]*authRateBucket
	// lastSweep bounds how often the whole table is scanned for expired
	// entries, so eviction does not turn every request into an O(n) walk.
	lastSweep time.Time
}

type authRateBucket struct {
	tokens float64
	seen   time.Time
}

func newAuthRateLimiter() *authRateLimiter {
	return &authRateLimiter{
		now:     time.Now,
		entries: make(map[string]*authRateBucket, 64),
	}
}

// allow spends one token for key and reports whether the attempt may proceed.
// When it may not, retryAfterSec is how long the caller should wait, in whole
// seconds and never less than one.
func (l *authRateLimiter) allow(key string) (bool, int) {
	if l == nil {
		return true, 0
	}
	if key == "" {
		key = "unknown"
	}
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.now()
	bucket, ok := l.entries[key]
	if !ok {
		l.makeRoom(now)
		bucket = &authRateBucket{tokens: authRateBurst, seen: now}
		l.entries[key] = bucket
	} else if elapsed := now.Sub(bucket.seen).Seconds(); elapsed > 0 {
		bucket.tokens = math.Min(authRateBurst, bucket.tokens+elapsed*authRateRefillPerSecond)
		bucket.seen = now
	}
	if bucket.tokens >= 1 {
		bucket.tokens--
		return true, 0
	}
	wait := math.Ceil((1 - bucket.tokens) / authRateRefillPerSecond)
	if wait < 1 {
		wait = 1
	}
	return false, int(wait)
}

// makeRoom keeps the table bounded. Entries whose bucket has refilled to the
// burst are indistinguishable from absent ones, so they go first; if none has,
// the least recently seen entry is dropped.
func (l *authRateLimiter) makeRoom(now time.Time) {
	if len(l.entries) < authRateMaxEntries {
		return
	}
	if l.lastSweep.IsZero() || now.Sub(l.lastSweep) >= time.Minute {
		l.lastSweep = now
		for key, bucket := range l.entries {
			if bucket.tokens+now.Sub(bucket.seen).Seconds()*authRateRefillPerSecond >= authRateBurst {
				delete(l.entries, key)
			}
		}
		if len(l.entries) < authRateMaxEntries {
			return
		}
	}
	var oldestKey string
	var oldest time.Time
	for key, bucket := range l.entries {
		if oldestKey == "" || bucket.seen.Before(oldest) {
			oldestKey, oldest = key, bucket.seen
		}
	}
	if oldestKey != "" {
		delete(l.entries, oldestKey)
	}
}

// size reports how many keys are tracked, which is what the bound is about.
func (l *authRateLimiter) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.entries)
}

// authRateKey is the bucket a request is charged to: the visitor's address, or
// one shared bucket when the address cannot be resolved.
func (h *Handler) authRateKey(r *http.Request) string {
	if ip := h.clientIP(r); ip != nil {
		return ip.String()
	}
	return "unknown"
}

// throttleAuth charges one attempt to the caller and writes 429 when the bucket
// is empty. It reports true when the caller was refused, in which case the
// handler must return without touching credentials.
func (h *Handler) throttleAuth(w http.ResponseWriter, r *http.Request) bool {
	ok, retryAfter := h.authLimiter.allow(h.authRateKey(r))
	if ok {
		return false
	}
	if retryAfter < 1 {
		retryAfter = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	writeError(w, http.StatusTooManyRequests, "Too many attempts; try again later")
	return true
}
