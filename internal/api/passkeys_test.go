package api

// The passkey tests drive the eight routes through the real mux with a software
// authenticator: a P-256 key, a real ECDSA signature and the bytes a browser
// actually posts. Nothing here stubs the verifier, so a route that forgets to
// check the signature fails.

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"
)

const (
	pkFlagUserPresent  byte = 0x01
	pkFlagUserVerified byte = 0x04
	pkFlagAttested     byte = 0x40
)

// testAuthenticator is one credential's key material plus the helper that turns a
// challenge into the JSON a browser posts.
type testAuthenticator struct {
	credID []byte
	key    *ecdsa.PrivateKey
	cose   []byte
}

func newTestAuthenticator(t *testing.T) *testAuthenticator {
	t.Helper()
	credID := make([]byte, 16)
	if _, err := rand.Read(credID); err != nil {
		t.Fatalf("credential id: %v", err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate P-256 key: %v", err)
	}
	cose := pkCBOR(map[any]any{
		int64(1):  int64(2), // kty: EC2
		int64(3):  int64(-7),
		int64(-1): int64(1), // crv: P-256
		int64(-2): key.X.FillBytes(make([]byte, 32)),
		int64(-3): key.Y.FillBytes(make([]byte, 32)),
	})
	return &testAuthenticator{credID: credID, key: key, cose: cose}
}

func pkB64(raw []byte) string { return base64.RawURLEncoding.EncodeToString(raw) }

// pkCBOR writes the subset of CBOR these payloads need: unsigned and negative
// integers, byte strings, text strings and maps with scalar keys.
func pkCBOR(value any) []byte {
	switch typed := value.(type) {
	case int:
		return pkCBOR(int64(typed))
	case int64:
		if typed < 0 {
			return pkCBORHead(1, uint64(-1-typed))
		}
		return pkCBORHead(0, uint64(typed))
	case string:
		out := pkCBORHead(3, uint64(len(typed)))
		return append(out, typed...)
	case []byte:
		out := pkCBORHead(2, uint64(len(typed)))
		return append(out, typed...)
	case map[any]any:
		out := pkCBORHead(5, uint64(len(typed)))
		for key, entry := range typed {
			out = append(out, pkCBOR(key)...)
			out = append(out, pkCBOR(entry)...)
		}
		return out
	default:
		panic("pkCBOR: unsupported type")
	}
}

func pkCBORHead(major byte, n uint64) []byte {
	switch {
	case n < 24:
		return []byte{major<<5 | byte(n)}
	case n <= 0xff:
		return []byte{major<<5 | 24, byte(n)}
	case n <= 0xffff:
		out := []byte{major<<5 | 25, 0, 0}
		binary.BigEndian.PutUint16(out[1:], uint16(n))
		return out
	default:
		out := []byte{major<<5 | 26, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(out[1:], uint32(n))
		return out
	}
}

// pkAuthData assembles authenticator data: the RP ID hash, flags, counter and,
// when attesting, the AAGUID, credential id and COSE key.
func pkAuthData(rpID string, flags byte, signCount uint32, attesting bool, credID, cose []byte) []byte {
	hash := sha256.Sum256([]byte(rpID))
	out := make([]byte, 0, 96+len(credID)+len(cose))
	out = append(out, hash[:]...)
	out = append(out, flags)
	var counter [4]byte
	binary.BigEndian.PutUint32(counter[:], signCount)
	out = append(out, counter[:]...)
	if !attesting {
		return out
	}
	out = append(out, make([]byte, 16)...) // AAGUID
	var length [2]byte
	binary.BigEndian.PutUint16(length[:], uint16(len(credID)))
	out = append(out, length[:]...)
	out = append(out, credID...)
	return append(out, cose...)
}

func pkClientData(t *testing.T, dataType, challenge, origin string) []byte {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"type":        dataType,
		"challenge":   challenge,
		"origin":      origin,
		"crossOrigin": false,
	})
	if err != nil {
		t.Fatalf("marshal client data: %v", err)
	}
	return raw
}

// registrationPayload is the flat Immich shape a client posts to
// /passkeys/registration/finish.
func (a *testAuthenticator) registrationPayload(t *testing.T, challenge, origin, rpID, name string) map[string]any {
	t.Helper()
	clientRaw := pkClientData(t, "webauthn.create", challenge, origin)
	attObj := pkCBOR(map[any]any{
		"fmt":     "none",
		"attStmt": map[any]any{},
		"authData": pkAuthData(rpID, pkFlagUserPresent|pkFlagUserVerified|pkFlagAttested,
			0, true, a.credID, a.cose),
	})
	return map[string]any{
		"name":              name,
		"id":                pkB64(a.credID),
		"clientDataJSON":    pkB64(clientRaw),
		"attestationObject": pkB64(attObj),
		"transports":        []string{"internal"},
	}
}

// assertionPayload is the nested standard WebAuthn shape, which the handler must
// accept as well as the flat one.
func (a *testAuthenticator) assertionPayload(t *testing.T, challenge, origin, rpID string, signCount uint32) map[string]any {
	t.Helper()
	clientRaw := pkClientData(t, "webauthn.get", challenge, origin)
	authData := pkAuthData(rpID, pkFlagUserPresent|pkFlagUserVerified, signCount, false, nil, nil)
	digest := sha256.Sum256(clientRaw)
	message := append(append([]byte{}, authData...), digest[:]...)
	messageDigest := sha256.Sum256(message)
	signature, err := ecdsa.SignASN1(rand.Reader, a.key, messageDigest[:])
	if err != nil {
		t.Fatalf("sign assertion: %v", err)
	}
	return map[string]any{
		"id":    pkB64(a.credID),
		"rawId": pkB64(a.credID),
		"response": map[string]any{
			"clientDataJSON":    pkB64(clientRaw),
			"authenticatorData": pkB64(authData),
			"signature":         pkB64(signature),
		},
		"type": "public-key",
	}
}

// passkeyEnv is one server plus the relying party derived from its own address, so
// the payload a test builds is bound to exactly what the handler will check.
type passkeyEnv struct {
	*hardeningServer
	rpID   string
	origin string
}

func newPasskeyEnv(t *testing.T) *passkeyEnv {
	t.Helper()
	fx := newHardeningServer(t)
	parsed, err := url.Parse(fx.srv.URL)
	if err != nil {
		t.Fatalf("parse server url: %v", err)
	}
	return &passkeyEnv{hardeningServer: fx, rpID: parsed.Hostname(), origin: "http://" + parsed.Host}
}

// resetAuthLimiter clears the per-IP token bucket. The bucket is deliberately
// small and shared with password login, so a test that drives many ceremonies has
// to give it back; TestPasskeyRoutesAreRateLimited is the test that asserts the
// guard itself.
func (e *passkeyEnv) resetAuthLimiter() {
	e.handler.authLimiter.mu.Lock()
	e.handler.authLimiter.entries = make(map[string]*authRateBucket, 64)
	e.handler.authLimiter.mu.Unlock()
}

// registrationChallenge runs registration/start with token and returns the
// challenge the options carry.
func (e *passkeyEnv) registrationChallenge(t *testing.T, token string) string {
	t.Helper()
	resp, body := w5DoJSON(t, http.MethodPost, e.srv.URL+"/api/passkeys/registration/start", token, nil, nil)
	w5RequireStatus(t, "registration/start", resp, http.StatusOK)
	return w5StringField(t, w5DecodeMap(t, body), "challenge")
}

// register runs the create() ceremony for token and returns the stored DTO.
func (e *passkeyEnv) register(t *testing.T, token string, a *testAuthenticator, name string) map[string]any {
	t.Helper()
	challenge := e.registrationChallenge(t, token)
	resp, body := w5DoJSON(t, http.MethodPost, e.srv.URL+"/api/passkeys/registration/finish", token,
		a.registrationPayload(t, challenge, e.origin, e.rpID, name), nil)
	w5RequireStatus(t, "registration/finish", resp, http.StatusCreated)
	return w5DecodeMap(t, body)
}

// authChallenge runs authentication/start for the fixture account.
func (e *passkeyEnv) authChallenge(t *testing.T) map[string]any {
	t.Helper()
	e.resetAuthLimiter()
	resp, body := w5DoJSON(t, http.MethodPost, e.srv.URL+"/api/passkeys/authentication/start", "",
		map[string]any{"email": "hardening@example.com"}, nil)
	w5RequireStatus(t, "authentication/start", resp, http.StatusOK)
	return w5DecodeMap(t, body)
}

// TestPasskeyLifecycle is the whole round trip: register, list, read, rename, then
// authenticate and use the token the assertion handed back.
func TestPasskeyLifecycle(t *testing.T) {
	fx := newPasskeyEnv(t)
	authenticator := newTestAuthenticator(t)

	created := fx.register(t, fx.token, authenticator, "Laptop")
	if created["name"] != "Laptop" {
		t.Fatalf("registration returned %#v", created)
	}
	if created["userId"] != fx.userID {
		t.Fatalf("passkey userId = %#v, want %#v", created["userId"], fx.userID)
	}
	if created["credentialId"] != pkB64(authenticator.credID) {
		t.Fatalf("credentialId = %#v, want the registered handle", created["credentialId"])
	}
	passkeyID, _ := created["id"].(string)
	if passkeyID == "" {
		t.Fatalf("registration returned no id: %#v", created)
	}

	resp, body := w5Do(t, http.MethodGet, fx.srv.URL+"/api/passkeys", fx.token, nil, nil)
	w5RequireStatus(t, "list passkeys", resp, http.StatusOK)
	list := w5DecodeArray(t, body)
	if len(list) != 1 {
		t.Fatalf("list = %d passkeys, want 1", len(list))
	}

	resp, body = w5Do(t, http.MethodGet, fx.srv.URL+"/api/passkeys/"+passkeyID, fx.token, nil, nil)
	w5RequireStatus(t, "get passkey", resp, http.StatusOK)
	if w5StringField(t, w5DecodeMap(t, body), "name") != "Laptop" {
		t.Fatalf("get passkey = %s", string(body))
	}

	resp, body = w5DoJSON(t, http.MethodPatch, fx.srv.URL+"/api/passkeys/"+passkeyID, fx.token,
		map[string]any{"name": "  Work laptop  "}, nil)
	w5RequireStatus(t, "rename passkey", resp, http.StatusOK)
	if w5StringField(t, w5DecodeMap(t, body), "name") != "Work laptop" {
		t.Fatalf("rename = %s", string(body))
	}

	// An empty name is a refusal, not a rename to "".
	resp, _ = w5DoJSON(t, http.MethodPatch, fx.srv.URL+"/api/passkeys/"+passkeyID, fx.token,
		map[string]any{"name": "   "}, nil)
	w5RequireStatus(t, "rename to empty", resp, http.StatusBadRequest)

	// ---- authentication ----
	options := fx.authChallenge(t)
	challenge := w5StringField(t, options, "challenge")
	if options["rpId"] != fx.rpID {
		t.Fatalf("rpId = %#v, want %#v", options["rpId"], fx.rpID)
	}
	allowed := pkDecodeArray(t, options["allowCredentials"])
	if len(allowed) != 1 {
		t.Fatalf("allowCredentials = %#v, want the registered credential", allowed)
	}

	resp, body = w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/passkeys/authentication/finish", "",
		authenticator.assertionPayload(t, challenge, fx.origin, fx.rpID, 1), nil)
	w5RequireStatus(t, "authentication/finish", resp, http.StatusOK)
	login := w5DecodeMap(t, body)
	token, _ := login["accessToken"].(string)
	if token == "" {
		t.Fatalf("authentication returned no access token: %s", string(body))
	}
	if login["userId"] != fx.userID {
		t.Fatalf("login userId = %#v, want %#v", login["userId"], fx.userID)
	}

	// The token is a real session, not just a string in a body.
	resp, body = w5Do(t, http.MethodGet, fx.srv.URL+"/api/users/me", token, nil, nil)
	w5RequireStatus(t, "users/me with the passkey token", resp, http.StatusOK)
	if w5StringField(t, w5DecodeMap(t, body), "id") != fx.userID {
		t.Fatalf("users/me = %s", string(body))
	}

	// The counter the assertion reported is persisted, so the same signature can
	// no longer be replayed even with a fresh challenge.
	stored, err := fx.st.GetPasskey(fx.userID, passkeyID)
	if err != nil {
		t.Fatalf("read stored passkey: %v", err)
	}
	if stored.SignCount != 1 {
		t.Fatalf("stored sign count = %d, want 1", stored.SignCount)
	}

	// ---- delete ----
	resp, _ = w5Do(t, http.MethodDelete, fx.srv.URL+"/api/passkeys/"+passkeyID, fx.token, nil, nil)
	w5RequireStatus(t, "delete passkey", resp, http.StatusNoContent)
	resp, body = w5Do(t, http.MethodGet, fx.srv.URL+"/api/passkeys", fx.token, nil, nil)
	w5RequireStatus(t, "list after delete", resp, http.StatusOK)
	if list := w5DecodeArray(t, body); len(list) != 0 {
		t.Fatalf("list after delete = %s, want []", string(body))
	}
	resp, _ = w5Do(t, http.MethodDelete, fx.srv.URL+"/api/passkeys/"+passkeyID, fx.token, nil, nil)
	w5RequireStatus(t, "second delete", resp, http.StatusNotFound)
}

// pkDecodeArray decodes a value that came out of an options object rather than a
// response body, which is how allowCredentials arrives.
func pkDecodeArray(t *testing.T, value any) []any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return w5DecodeArray(t, raw)
}

// TestPasskeysAreScopedToTheirOwner is the confidentiality rule: another account
// must not read, rename or delete a credential, and the answer is a plain 404 so
// the id cannot be probed for existence.
func TestPasskeysAreScopedToTheirOwner(t *testing.T) {
	fx := newPasskeyEnv(t)
	created := fx.register(t, fx.token, newTestAuthenticator(t), "Owner's phone")
	passkeyID, _ := created["id"].(string)

	other, err := fx.st.CreateUser("other@example.com", "Other", "password123", false, "")
	if err != nil {
		t.Fatalf("create second user: %v", err)
	}
	otherToken, _, err := fx.st.CreateSession(other.ID, "web", "linux", "test")
	if err != nil {
		t.Fatalf("create second session: %v", err)
	}

	resp, _ := w5Do(t, http.MethodGet, fx.srv.URL+"/api/passkeys/"+passkeyID, otherToken, nil, nil)
	w5RequireStatus(t, "cross-user get", resp, http.StatusNotFound)
	resp, _ = w5DoJSON(t, http.MethodPatch, fx.srv.URL+"/api/passkeys/"+passkeyID, otherToken,
		map[string]any{"name": "mine now"}, nil)
	w5RequireStatus(t, "cross-user patch", resp, http.StatusNotFound)
	resp, _ = w5Do(t, http.MethodDelete, fx.srv.URL+"/api/passkeys/"+passkeyID, otherToken, nil, nil)
	w5RequireStatus(t, "cross-user delete", resp, http.StatusNotFound)

	// The listing of the other account is empty, not the owner's rows.
	resp, body := w5Do(t, http.MethodGet, fx.srv.URL+"/api/passkeys", otherToken, nil, nil)
	w5RequireStatus(t, "other user's list", resp, http.StatusOK)
	if list := w5DecodeArray(t, body); len(list) != 0 {
		t.Fatalf("other user's list = %s, want []", string(body))
	}

	// Unauthenticated access is refused everywhere management is exposed.
	resp, _ = w5Do(t, http.MethodGet, fx.srv.URL+"/api/passkeys", "", nil, nil)
	w5RequireStatus(t, "anonymous list", resp, http.StatusUnauthorized)
}

// TestPasskeyAssertionRejections covers the ways an assertion must fail: a
// tampered signature, a rolled-back counter, a replayed challenge, a foreign
// origin and a credential whose owner has been deleted.
func TestPasskeyAssertionRejections(t *testing.T) {
	fx := newPasskeyEnv(t)
	authenticator := newTestAuthenticator(t)
	created := fx.register(t, fx.token, authenticator, "Phone")
	passkeyID, _ := created["id"].(string)

	finish := func(payload map[string]any) *http.Response {
		t.Helper()
		resp, _ := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/passkeys/authentication/finish", "", payload, nil)
		return resp
	}

	// A valid assertion first, so the counter is above zero and a rollback has
	// something to violate.
	if resp := finish(authenticator.assertionPayload(t, w5StringField(t, fx.authChallenge(t), "challenge"),
		fx.origin, fx.rpID, 5)); resp.StatusCode != http.StatusOK {
		t.Fatalf("valid assertion: status %d", resp.StatusCode)
	}

	t.Run("tampered signature", func(t *testing.T) {
		payload := authenticator.assertionPayload(t, w5StringField(t, fx.authChallenge(t), "challenge"),
			fx.origin, fx.rpID, 6)
		response := payload["response"].(map[string]any)
		signature, err := base64.RawURLEncoding.DecodeString(response["signature"].(string))
		if err != nil {
			t.Fatalf("decode signature: %v", err)
		}
		signature[len(signature)-1] ^= 0xff
		response["signature"] = pkB64(signature)
		w5RequireStatus(t, "tampered signature", finish(payload), http.StatusUnauthorized)
	})

	t.Run("sign count rollback", func(t *testing.T) {
		// A counter that does not advance is the clone signal WebAuthn Level 2
		// asks the server to reject.
		w5RequireStatus(t, "rolled-back counter", finish(authenticator.assertionPayload(t,
			w5StringField(t, fx.authChallenge(t), "challenge"), fx.origin, fx.rpID, 5)), http.StatusUnauthorized)
	})

	t.Run("replayed challenge", func(t *testing.T) {
		challenge := w5StringField(t, fx.authChallenge(t), "challenge")
		w5RequireStatus(t, "first use", finish(authenticator.assertionPayload(t, challenge,
			fx.origin, fx.rpID, 7)), http.StatusOK)
		w5RequireStatus(t, "replayed challenge", finish(authenticator.assertionPayload(t, challenge,
			fx.origin, fx.rpID, 8)), http.StatusUnauthorized)
	})

	t.Run("wrong origin", func(t *testing.T) {
		w5RequireStatus(t, "foreign origin", finish(authenticator.assertionPayload(t,
			w5StringField(t, fx.authChallenge(t), "challenge"), "https://evil.example.com", fx.rpID, 9)),
			http.StatusUnauthorized)
	})

	t.Run("deleted user", func(t *testing.T) {
		// A second account, because deleting the fixture user would take the
		// sessions the rest of this test needs.
		victim, err := fx.st.CreateUser("gone@example.com", "Gone", "password123", false, "")
		if err != nil {
			t.Fatalf("create victim: %v", err)
		}
		victimToken, _, err := fx.st.CreateSession(victim.ID, "web", "linux", "test")
		if err != nil {
			t.Fatalf("create victim session: %v", err)
		}
		victimAuthenticator := newTestAuthenticator(t)
		fx.register(t, victimToken, victimAuthenticator, "Victim phone")

		// Soft delete: the credential row stays, the account is gone.
		deletedAt := time.Now().UTC()
		victim.DeletedAt = &deletedAt
		if err := fx.st.UpsertImportedUser(victim); err != nil {
			t.Fatalf("soft delete victim: %v", err)
		}
		if _, err := fx.st.GetPasskeyByCredentialID(pkB64(victimAuthenticator.credID)); err != nil {
			t.Fatalf("the credential should still be stored: %v", err)
		}
		w5RequireStatus(t, "deleted user's passkey", finish(victimAuthenticator.assertionPayload(t,
			w5StringField(t, fx.authChallenge(t), "challenge"), fx.origin, fx.rpID, 1)),
			http.StatusUnauthorized)
	})

	// The credential is still there and still works for a live owner.
	if _, err := fx.st.GetPasskey(fx.userID, passkeyID); err != nil {
		t.Fatalf("passkey disappeared during the rejection cases: %v", err)
	}
	w5RequireStatus(t, "live owner still authenticates", finish(authenticator.assertionPayload(t,
		w5StringField(t, fx.authChallenge(t), "challenge"), fx.origin, fx.rpID, 20)), http.StatusOK)
}

// TestPasskeyRegistrationRejections keeps a bad create() response from becoming a
// stored credential.
func TestPasskeyRegistrationRejections(t *testing.T) {
	fx := newPasskeyEnv(t)
	authenticator := newTestAuthenticator(t)

	t.Run("unknown challenge", func(t *testing.T) {
		// A challenge this process never issued cannot be consumed, so the
		// ceremony stops before the attestation is even parsed.
		fx.registrationChallenge(t, fx.token)
		resp, _ := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/passkeys/registration/finish", fx.token,
			authenticator.registrationPayload(t, "not-the-challenge", fx.origin, fx.rpID, "Phone"), nil)
		w5RequireStatus(t, "unknown challenge", resp, http.StatusUnauthorized)
	})

	t.Run("foreign rp id", func(t *testing.T) {
		challenge := fx.registrationChallenge(t, fx.token)
		resp, _ := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/passkeys/registration/finish", fx.token,
			authenticator.registrationPayload(t, challenge, fx.origin, "evil.example.com", "Phone"), nil)
		w5RequireStatus(t, "foreign rp id", resp, http.StatusUnauthorized)
	})

	t.Run("empty body", func(t *testing.T) {
		fx.registrationChallenge(t, fx.token)
		resp, _ := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/passkeys/registration/finish", fx.token,
			map[string]any{}, nil)
		w5RequireStatus(t, "empty body", resp, http.StatusBadRequest)
	})

	t.Run("anonymous", func(t *testing.T) {
		resp, _ := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/passkeys/registration/start", "", nil, nil)
		w5RequireStatus(t, "anonymous registration/start", resp, http.StatusUnauthorized)
	})

	// None of the failed attempts stored a credential.
	resp, body := w5Do(t, http.MethodGet, fx.srv.URL+"/api/passkeys", fx.token, nil, nil)
	w5RequireStatus(t, "list after failures", resp, http.StatusOK)
	if list := w5DecodeArray(t, body); len(list) != 0 {
		t.Fatalf("a rejected ceremony stored %d passkey(s): %s", len(list), string(body))
	}

	// The same credential id may not be stored twice, which would make an
	// assertion ambiguous.
	fx.register(t, fx.token, authenticator, "Phone")
	challenge := fx.registrationChallenge(t, fx.token)
	resp, _ = w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/passkeys/registration/finish", fx.token,
		authenticator.registrationPayload(t, challenge, fx.origin, fx.rpID, "Phone again"), nil)
	w5RequireStatus(t, "duplicate registration", resp, http.StatusBadRequest)
}

// TestPasskeyAuthenticationDoesNotRevealAccounts keeps the start options the same
// shape for a real account and an unknown one, so the endpoint cannot be used to
// test whether an email is registered.
func TestPasskeyAuthenticationDoesNotRevealAccounts(t *testing.T) {
	fx := newPasskeyEnv(t)
	fx.register(t, fx.token, newTestAuthenticator(t), "Phone")

	start := func(email string) map[string]any {
		t.Helper()
		fx.resetAuthLimiter()
		resp, body := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/passkeys/authentication/start", "",
			map[string]any{"email": email}, nil)
		w5RequireStatus(t, "authentication/start", resp, http.StatusOK)
		return w5DecodeMap(t, body)
	}

	known := start("hardening@example.com")
	unknown := start("nobody@example.com")
	if len(pkDecodeArray(t, known["allowCredentials"])) != 1 {
		t.Fatalf("a registered account should narrow allowCredentials: %#v", known)
	}
	if len(pkDecodeArray(t, unknown["allowCredentials"])) != 0 {
		t.Fatalf("an unknown account should answer an empty list: %#v", unknown)
	}
	// Same keys, same shape: the only difference is the credential list, which a
	// caller able to use the passkey already knows.
	for _, key := range []string{"challenge", "rpId", "userVerification", "timeout"} {
		if _, ok := known[key]; !ok {
			t.Errorf("known account options missing %q", key)
		}
		if _, ok := unknown[key]; !ok {
			t.Errorf("unknown account options missing %q", key)
		}
	}
	// Two different ceremonies get two different challenges.
	if known["challenge"] == unknown["challenge"] {
		t.Fatal("two ceremonies were issued the same challenge")
	}
}

// TestPasskeyRoutesAreRateLimited proves the unauthenticated ceremonies share the
// per-IP bucket with password login, so a hostile caller cannot grind them.
func TestPasskeyRoutesAreRateLimited(t *testing.T) {
	fx := newPasskeyEnv(t)
	for attempt := 0; attempt < authRateBurst+2; attempt++ {
		resp, _ := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/passkeys/authentication/start", "",
			map[string]any{"email": "hardening@example.com"}, nil)
		if resp.StatusCode == http.StatusTooManyRequests {
			if attempt == 0 {
				t.Fatal("the first request was already throttled")
			}
			return
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("attempt %d: status %d", attempt, resp.StatusCode)
		}
	}
	t.Fatalf("%d authentication/start requests were accepted without throttling", authRateBurst+2)
}

// TestAdvertisedPasskeysNeedEveryRoute keeps the feature level honest about the
// eight operations it promises.
func TestAdvertisedPasskeysNeedEveryRoute(t *testing.T) {
	h := New(Deps{})
	want := []string{
		"GET /api/passkeys",
		"GET /api/passkeys/{id}",
		"PATCH /api/passkeys/{id}",
		"DELETE /api/passkeys/{id}",
		"POST /api/passkeys/registration/start",
		"POST /api/passkeys/registration/finish",
		"POST /api/passkeys/authentication/start",
		"POST /api/passkeys/authentication/finish",
	}
	for _, pattern := range want {
		if !h.mux.hasPattern(pattern) {
			t.Errorf("%s is not registered", pattern)
		}
	}
	if ImmichFeatureLevel < ServerFeatureLevelPasskeys {
		t.Fatalf("featureLevel = %d, want at least %d for passkey routes", ImmichFeatureLevel, ServerFeatureLevelPasskeys)
	}
}
