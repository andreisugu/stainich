package api

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	authCodeMaxEntries     = 64
	authCodeTTL            = 2 * time.Minute
	authCodeBytes          = 32
	authCodeChallengeLimit = 256
)

// authCodeRecord is one outstanding phone-browser login code. Codes live only
// in this process; a restart invalidates them just like a passkey ceremony.
type authCodeRecord struct {
	UserID        string
	CodeChallenge string
	ExpiresAt     time.Time
}

// authCodeStore is a lazy, bounded PKCE S256 store. Its map is allocated on the
// first code creation; there is no cleanup goroutine or timer while idle.
type authCodeStore struct {
	mu      sync.Mutex
	entries map[string]authCodeRecord
	order   []string
	now     func() time.Time
}

func (s *authCodeStore) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// canonicalAuthCodeChallenge validates a base64url challenge and returns the
// unpadded form used for the S256 comparison. Both padded and unpadded input
// are accepted, while whitespace and non-base64url characters are rejected.
func canonicalAuthCodeChallenge(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > authCodeChallengeLimit {
		return "", false
	}
	padded := raw
	if remainder := len(raw) % 4; remainder != 0 {
		padded += strings.Repeat("=", 4-remainder)
	}
	decoded, err := base64.URLEncoding.DecodeString(padded)
	if err != nil || len(decoded) == 0 {
		return "", false
	}
	return base64.RawURLEncoding.EncodeToString(decoded), true
}

// issue mints a 32-byte random code and retains it for at most two minutes.
// Expired entries are removed first, then the oldest live entry is evicted when
// the 64-entry bound is reached.
func (s *authCodeStore) issue(userID, codeChallenge string) (string, error) {
	raw := make([]byte, authCodeBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	code := base64.RawURLEncoding.EncodeToString(raw)
	now := s.clock()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]authCodeRecord, authCodeMaxEntries)
	}
	s.evictExpiredLocked(now)
	for len(s.entries) >= authCodeMaxEntries && len(s.order) > 0 {
		s.deleteLocked(s.order[0])
	}
	// The order list normally mirrors the map. Keep the bound true even if a
	// test or a future change leaves an entry without an order slot.
	for len(s.entries) >= authCodeMaxEntries {
		for existing := range s.entries {
			s.deleteLocked(existing)
			if len(s.entries) < authCodeMaxEntries {
				break
			}
		}
	}
	s.entries[code] = authCodeRecord{
		UserID: userID, CodeChallenge: codeChallenge, ExpiresAt: now.Add(authCodeTTL),
	}
	s.order = append(s.order, code)
	return code, nil
}

// consume verifies the PKCE S256 challenge and consumes the code on a match.
// A wrong verifier deliberately leaves the code retryable; the auth rate limiter
// bounds guesses, and a replay after a successful exchange cannot create another
// session. Expired and unknown codes are always rejected.
func (s *authCodeStore) consume(code, codeVerifier string) (string, bool) {
	if code == "" {
		return "", false
	}
	now := s.clock()
	s.mu.Lock()
	defer s.mu.Unlock()
	record, ok := s.entries[code]
	if !ok {
		return "", false
	}
	if !now.Before(record.ExpiresAt) {
		s.deleteLocked(code)
		return "", false
	}
	digest := sha256.Sum256([]byte(codeVerifier))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])
	if subtle.ConstantTimeCompare([]byte(record.CodeChallenge), []byte(challenge)) != 1 {
		return "", false
	}
	s.deleteLocked(code)
	return record.UserID, true
}

func (s *authCodeStore) deleteLocked(code string) {
	delete(s.entries, code)
	for i, ordered := range s.order {
		if ordered == code {
			s.order = append(s.order[:i], s.order[i+1:]...)
			return
		}
	}
}

func (s *authCodeStore) evictExpiredLocked(now time.Time) {
	if len(s.order) == 0 {
		return
	}
	kept := s.order[:0]
	for _, code := range s.order {
		record, ok := s.entries[code]
		if !ok || !now.Before(record.ExpiresAt) {
			delete(s.entries, code)
			continue
		}
		kept = append(kept, code)
	}
	s.order = kept
}

// handleAuthCodeCreate implements POST /api/auth/code for a real user session.
func (h *Handler) handleAuthCodeCreate(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	if auth.Session == nil {
		writeError(w, http.StatusBadRequest, "This endpoint can only be used with a session token")
		return
	}
	var body struct {
		CodeChallenge string `json:"codeChallenge"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	challenge, ok := canonicalAuthCodeChallenge(body.CodeChallenge)
	if !ok {
		writeError(w, http.StatusBadRequest, "Invalid codeChallenge")
		return
	}
	code, err := h.authCodes.issue(auth.User.ID, challenge)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not create auth code")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"code": code})
}

// handleAuthCodeExchange implements POST /api/auth/exchange. It is public by
// design, but shares the login rate limiter and returns the same login DTO as
// password authentication after creating a real session.
func (h *Handler) handleAuthCodeExchange(w http.ResponseWriter, r *http.Request) {
	if h.throttleAuth(w, r) {
		return
	}
	var body struct {
		Code         string `json:"code"`
		CodeVerifier string `json:"codeVerifier"`
		DeviceType   string `json:"deviceType"`
		DeviceOS     string `json:"deviceOS"`
		AppVersion   string `json:"appVersion"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if body.Code == "" || body.CodeVerifier == "" {
		writeError(w, http.StatusBadRequest, "Code and codeVerifier are required")
		return
	}
	userID, ok := h.authCodes.consume(body.Code, body.CodeVerifier)
	if !ok {
		writeError(w, http.StatusUnauthorized, "Invalid code")
		return
	}
	user, err := h.st.GetUserByID(userID)
	if err != nil || user.DeletedAt != nil {
		writeError(w, http.StatusUnauthorized, "Invalid code")
		return
	}
	deviceType := pickNonEmpty(r.Header.Get(headerDeviceType), body.DeviceType, defaultDeviceType)
	deviceOS := pickNonEmpty(r.Header.Get(headerDeviceOS), body.DeviceOS, defaultDeviceOS)
	appVersion := pickNonEmpty(r.Header.Get(headerAppVersion), body.AppVersion, defaultAppVersion)
	token, _, err := h.st.CreateSession(user.ID, deviceType, deviceOS, appVersion)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not create session")
		return
	}
	h.setAuthCookies(w, r, token, "code")
	h.authCache.clear()
	writeJSON(w, http.StatusCreated, loginResponseBody(user, token))
}
