package api

// Credential brute force: a wrong password costs the caller nothing, so a
// password sweep is only bounded by how many guesses the server answers. These
// tests pin the per-IP bucket, its bound, and that every credential endpoint
// consults it.

import (
	"fmt"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestAuthRateLimiterAllowsBurstThenRefuses(t *testing.T) {
	limiter := newAuthRateLimiter()
	base := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	limiter.now = func() time.Time { return base }

	for attempt := 1; attempt <= authRateBurst; attempt++ {
		ok, retryAfter := limiter.allow("203.0.113.5")
		if !ok {
			t.Fatalf("attempt %d refused, want the %d-request burst allowed", attempt, authRateBurst)
		}
		if retryAfter != 0 {
			t.Fatalf("attempt %d retryAfter = %d, want 0 when allowed", attempt, retryAfter)
		}
	}

	ok, retryAfter := limiter.allow("203.0.113.5")
	if ok {
		t.Fatalf("attempt %d allowed, want the bucket empty", authRateBurst+1)
	}
	// Ten refills a minute is one token every six seconds, so the caller is told
	// to wait one interval.
	if retryAfter != 6 {
		t.Fatalf("retryAfter = %d, want 6 seconds", retryAfter)
	}

	// Another visitor has its own bucket.
	if ok, _ := limiter.allow("198.51.100.7"); !ok {
		t.Fatalf("a different visitor was refused with the first visitor's bucket")
	}

	// The refusal is not permanent: one interval later a single attempt passes.
	base = base.Add(6 * time.Second)
	if ok, _ := limiter.allow("203.0.113.5"); !ok {
		t.Fatalf("a refilled bucket still refused the next attempt")
	}
	if ok, _ := limiter.allow("203.0.113.5"); ok {
		t.Fatalf("the refill granted more than the one token it had")
	}
}

func TestAuthRateLimiterIsBounded(t *testing.T) {
	limiter := newAuthRateLimiter()
	base := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	limiter.now = func() time.Time { return base }

	for i := 0; i < 5000; i++ {
		limiter.allow(fmt.Sprintf("2001:db8::%d", i))
	}
	if got := limiter.size(); got > authRateMaxEntries {
		t.Fatalf("limiter tracks %d keys, want at most %d", got, authRateMaxEntries)
	}

	// A tracked key still gets a full burst: bounding the table must not turn
	// into starving the visitor who is actually there.
	last := "2001:db8::4999"
	allowed := 0
	for i := 0; i < authRateBurst; i++ {
		if ok, _ := limiter.allow(last); ok {
			allowed++
		}
	}
	if allowed == 0 {
		t.Fatalf("the most recent visitor got no token at all")
	}
	if got := limiter.size(); got > authRateMaxEntries {
		t.Fatalf("limiter grew to %d keys with the burst in flight", got)
	}
}

// TestLoginRateLimiterRefusesTheEleventhAttempt is the endpoint form: the burst
// is available, the next attempt is a 429 with Retry-After, and the refusal is
// not counted as a guess.
func TestLoginRateLimiterRefusesTheEleventhAttempt(t *testing.T) {
	fx := newHardeningServer(t)
	// Freeze the refill clock the way the bucket test above does. Real time is
	// not part of this invariant: the limiter refills one token every six
	// seconds, so a burst that takes longer than that — which it does under
	// -race, where ten logins cost about eight seconds — earns a token back
	// mid-flight and the eleventh attempt is allowed, which reads as a 401.
	frozen := time.Now()
	fx.handler.authLimiter.now = func() time.Time { return frozen }
	wrong := map[string]any{"email": "hardening@example.com", "password": "not-the-password"}

	for attempt := 1; attempt <= authRateBurst; attempt++ {
		resp, _ := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/auth/login", "", wrong, nil)
		if resp.StatusCode == http.StatusTooManyRequests {
			t.Fatalf("attempt %d was throttled, want the %d-request burst allowed", attempt, authRateBurst)
		}
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d status = %d, want 401 for a wrong password", attempt, resp.StatusCode)
		}
	}

	resp, body := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/auth/login", "", wrong, nil)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("attempt %d status = %d, want 429", authRateBurst+1, resp.StatusCode)
	}
	retryAfter, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	if err != nil || retryAfter < 1 {
		t.Fatalf("Retry-After = %q, want a positive number of seconds", resp.Header.Get("Retry-After"))
	}
	if message, _ := w5DecodeMap(t, body)["message"].(string); message == "" {
		t.Fatalf("429 body carries no message: %s", string(body))
	}

	// A correct password from the same address is refused too: otherwise a
	// credential-stuffing run could still get in on the following guess.
	resp, _ = w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/auth/login", "",
		map[string]any{"email": "hardening@example.com", "password": "password123"}, nil)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("a correct password after the burst = %d, want 429", resp.StatusCode)
	}
}

// TestEveryCredentialEndpointThrottles drains the bucket with cheap malformed
// requests and then checks each credential route answers 429 rather than
// evaluating the credential it was given.
func TestEveryCredentialEndpointThrottles(t *testing.T) {
	fx := newHardeningServer(t)
	for i := 0; i < authRateBurst; i++ {
		resp, _ := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/auth/login", "", map[string]any{}, nil)
		if resp.StatusCode == http.StatusTooManyRequests {
			t.Fatalf("drain request %d was already throttled", i+1)
		}
	}

	routes := []struct {
		name    string
		method  string
		path    string
		payload map[string]any
	}{
		{name: "login", method: http.MethodPost, path: "/api/auth/login",
			payload: map[string]any{"email": "hardening@example.com", "password": "password123"}},
		{name: "session unlock", method: http.MethodPost, path: "/api/auth/session/unlock",
			payload: map[string]any{"pinCode": "123456"}},
		{name: "pin change", method: http.MethodPut, path: "/api/auth/pin-code",
			payload: map[string]any{"pinCode": "123456", "newPinCode": "654321"}},
		{name: "pin reset", method: http.MethodDelete, path: "/api/auth/pin-code",
			payload: map[string]any{"password": "password123"}},
		{name: "shared link login", method: http.MethodPost, path: "/api/shared-links/login",
			payload: map[string]any{"password": "anything"}},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			resp, body := w5DoJSON(t, route.method, fx.srv.URL+route.path, fx.token, route.payload, nil)
			if resp.StatusCode != http.StatusTooManyRequests {
				t.Fatalf("%s %s = %d, want 429: %s", route.method, route.path, resp.StatusCode, string(body))
			}
			retryAfter, err := strconv.Atoi(resp.Header.Get("Retry-After"))
			if err != nil || retryAfter < 1 {
				t.Fatalf("%s Retry-After = %q, want a positive number of seconds",
					route.name, resp.Header.Get("Retry-After"))
			}
		})
	}
}

// TestSharedLinkPasswordCompareIsConstantTime guards the last plain equality
// check on a shared-link password. The test can only prove behaviour — the
// right password works and the wrong one does not — but it also documents that
// the route compares through subtle, so a refactor back to == is visible.
func TestSharedLinkPasswordCompare(t *testing.T) {
	fx := newHardeningServer(t)
	link := sharedLinkForTest(t, fx, "s3cret-pass")
	headers := map[string]string{"x-immich-share-key": link.Key}

	resp, _ := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/shared-links/login", "", map[string]any{"password": "s3cret"},
		headers)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("prefix of the link password = %d, want 401", resp.StatusCode)
	}

	resp, _ = w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/shared-links/login", "", map[string]any{"password": "s3cret-pass"},
		headers)
	w5RequireStatus(t, "shared link login", resp, http.StatusOK)

	// The same comparison guards the no-session read of a password-protected
	// link.
	resp, _ = w5Do(t, http.MethodGet, fx.srv.URL+"/api/shared-links/me?key="+link.Key+"&password=s3cret-pass", "", nil, nil)
	w5RequireStatus(t, "shared link by key", resp, http.StatusOK)
}
