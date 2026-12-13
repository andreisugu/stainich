package passkey

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Challenge kinds. Registration and authentication challenges are not
// interchangeable, and a store that ignored the difference would let a create()
// challenge be replayed as a get() assertion.
const (
	ChallengeKindRegistration   = "registration"
	ChallengeKindAuthentication = "authentication"
	defaultChallengeMaxEntries  = 256
	defaultChallengeTTL         = 2 * time.Minute
	challengeBytes              = 32
)

// ChallengeStore keeps the challenges this process issued and nothing else: no
// user data, no credentials, bounded size and bounded lifetime. It lives in
// memory on purpose, so a restart invalidates every outstanding ceremony, and a
// challenge is good for exactly one use.
type ChallengeStore struct {
	mu      sync.Mutex
	entries map[string]ChallengeRecord
	// order records insertion order so the oldest entry is the one evicted when
	// the store is full.
	order []string
	now   func() time.Time

	// MaxEntries and TTL override the defaults in Issue; zero means the default.
	MaxEntries int
	TTL        time.Duration
}

// ChallengeRecord is one outstanding challenge and who it was issued to.
type ChallengeRecord struct {
	Challenge string
	UserID    string
	Kind      string
	IssuedAt  time.Time
	ExpiresAt time.Time
}

// NewChallengeStore returns a store with the default cap and lifetime.
func NewChallengeStore() *ChallengeStore {
	return NewChallengeStoreWithClock(nil)
}

// NewChallengeStoreWithClock returns a store that reads time from now, which is
// how tests drive expiry without sleeping. A nil clock means time.Now.
func NewChallengeStoreWithClock(now func() time.Time) *ChallengeStore {
	if now == nil {
		now = time.Now
	}
	return &ChallengeStore{
		entries: make(map[string]ChallengeRecord, defaultChallengeMaxEntries),
		now:     now,
	}
}

// Issue mints a 32-byte random challenge, records it against userID and kind and
// returns it base64url encoded, which is the form that travels in the ceremony
// options. Expired entries are dropped first and the oldest is evicted when the
// store is full, so memory stays bounded no matter how many ceremonies a client
// starts.
func (s *ChallengeStore) Issue(userID, kind string) (string, error) {
	raw := make([]byte, challengeBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("passkey: generate challenge: %w", err)
	}
	challenge := base64.RawURLEncoding.EncodeToString(raw)

	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictExpiredLocked(now)

	max := s.maxEntries()
	for len(s.entries) >= max && len(s.order) > 0 {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.entries, oldest)
	}

	s.entries[challenge] = ChallengeRecord{
		Challenge: challenge,
		UserID:    userID,
		Kind:      kind,
		IssuedAt:  now,
		ExpiresAt: now.Add(s.ttl()),
	}
	s.order = append(s.order, challenge)
	return challenge, nil
}

// Consume atomically removes a challenge and reports whether it was live and of
// the expected kind. The entry is deleted on every read, so a replayed response
// finds nothing; a kind mismatch is deleted too, so a challenge cannot be retried
// as a different ceremony.
func (s *ChallengeStore) Consume(challenge, kind string) (ChallengeRecord, bool) {
	if challenge == "" {
		return ChallengeRecord{}, false
	}
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()

	record, ok := s.entries[challenge]
	if !ok {
		return ChallengeRecord{}, false
	}
	delete(s.entries, challenge)
	if !now.Before(record.ExpiresAt) {
		return ChallengeRecord{}, false
	}
	if !strings.EqualFold(record.Kind, kind) {
		return ChallengeRecord{}, false
	}
	return record, true
}

// Len reports how many challenges are outstanding, which is also the size bound
// the store is allowed to hold.
func (s *ChallengeStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

func (s *ChallengeStore) clock() time.Time {
	if s.now == nil {
		return time.Now()
	}
	return s.now()
}

func (s *ChallengeStore) maxEntries() int {
	if s.MaxEntries > 0 {
		return s.MaxEntries
	}
	return defaultChallengeMaxEntries
}

func (s *ChallengeStore) ttl() time.Duration {
	if s.TTL > 0 {
		return s.TTL
	}
	return defaultChallengeTTL
}

// evictExpiredLocked drops expired entries and the order slots that point at
// entries which no longer exist, so the order list cannot grow past the map.
func (s *ChallengeStore) evictExpiredLocked(now time.Time) {
	if len(s.order) == 0 {
		return
	}
	kept := s.order[:0]
	for _, challenge := range s.order {
		record, ok := s.entries[challenge]
		if ok && now.Before(record.ExpiresAt) {
			kept = append(kept, challenge)
			continue
		}
		delete(s.entries, challenge)
	}
	s.order = kept
}
