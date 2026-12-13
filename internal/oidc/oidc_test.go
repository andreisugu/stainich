package oidc

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testClientID = "client-1"
	testSecret   = "secret-1"
	testRedirect = "https://app.example.com/oidc/callback"
)

// fakeClock is a manually advanced clock, so TTL and skew behaviour is tested
// without sleeping.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)}
}

// Now satisfies the Config.Now shape.
func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

// Advance moves the clock forward by d.
func (f *fakeClock) Advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(d)
}

// signingKey is a provider key plus the metadata the JWKS document needs.
type signingKey struct {
	kid string
	alg string
	crv string
	rsa *rsa.PrivateKey
	ec  *ecdsa.PrivateKey
}

// mockCode is one authorization code the mock provider has handed out.
type mockCode struct {
	nonce       string
	challenge   string
	redirectURI string
	overrides   map[string]any
}

// mockProvider is a minimal OpenID provider: discovery, JWKS, token and
// userinfo endpoints, with hooks for the failure modes worth testing.
type mockProvider struct {
	t     *testing.T
	clock *fakeClock

	server *httptest.Server
	issuer string

	mu             sync.Mutex
	keys           map[string]*signingKey
	published      []string
	signing        string
	codes          map[string]*mockCode
	userinfo       map[string]any
	userinfoStatus int
	discoveryIss   string
	plainEndpoints bool
	jwksHits       int
	discoveryHits  int
	userinfoHits   int
	tokenForm      url.Values
}

func newMockProvider(t *testing.T) *mockProvider {
	t.Helper()
	return newMockProviderAt(t, false)
}

func newMockProviderAt(t *testing.T, useTLS bool) *mockProvider {
	t.Helper()
	p := &mockProvider{
		t:        t,
		clock:    newFakeClock(),
		keys:     map[string]*signingKey{},
		codes:    map[string]*mockCode{},
		userinfo: map[string]any{"sub": "user-1", "email": "userinfo@example.com", "email_verified": true, "name": "From UserInfo"},
	}
	p.addKey(t, "rsa-1", "RS256")
	p.addKey(t, "ec-1", "ES256")
	p.published = []string{"rsa-1", "ec-1"}
	p.signing = "rsa-1"

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", p.handleDiscovery)
	mux.HandleFunc("/jwks", p.handleJWKS)
	mux.HandleFunc("/token", p.handleToken)
	mux.HandleFunc("/userinfo", p.handleUserInfo)
	if useTLS {
		p.server = httptest.NewTLSServer(mux)
	} else {
		p.server = httptest.NewServer(mux)
	}
	p.issuer = p.server.URL
	t.Cleanup(p.server.Close)
	return p
}

// client returns a Client wired to this provider and sharing its clock.
func (p *mockProvider) client(t *testing.T) *Client {
	t.Helper()
	c, err := New(Config{
		IssuerURL:    p.issuer,
		ClientID:     testClientID,
		ClientSecret: testSecret,
		Now:          p.clock.Now,
		HTTPClient:   p.server.Client(),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return c
}

func (p *mockProvider) addKey(t *testing.T, kid, alg string) *signingKey {
	t.Helper()
	key := &signingKey{kid: kid, alg: alg}
	switch alg {
	case "RS256":
		generated, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			t.Fatalf("generate RSA key: %v", err)
		}
		key.rsa = generated
	case "ES256":
		generated, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatalf("generate P-256 key: %v", err)
		}
		key.ec, key.crv = generated, "P-256"
	case "ES384":
		generated, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		if err != nil {
			t.Fatalf("generate P-384 key: %v", err)
		}
		key.ec, key.crv = generated, "P-384"
	default:
		t.Fatalf("unsupported test algorithm %q", alg)
	}
	p.mu.Lock()
	p.keys[kid] = key
	p.mu.Unlock()
	return key
}

// rotate publishes a brand new key and signs with it, as a provider does after
// a key rollover.
func (p *mockProvider) rotate(t *testing.T, kid, alg string) {
	t.Helper()
	p.addKey(t, kid, alg)
	p.mu.Lock()
	p.published = []string{kid}
	p.signing = kid
	p.mu.Unlock()
}

func (p *mockProvider) key(kid string) *signingKey {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.keys[kid]
}

func (p *mockProvider) jwksCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.jwksHits
}

func (p *mockProvider) discoveryCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.discoveryHits
}

func (p *mockProvider) setUserInfo(claims map[string]any) {
	p.mu.Lock()
	p.userinfo = claims
	p.mu.Unlock()
}

// setSigning makes the provider sign ID tokens with kid without unpublishing
// the rest of its key set.
func (p *mockProvider) setSigning(kid string) {
	p.mu.Lock()
	p.signing = kid
	p.mu.Unlock()
}

func (p *mockProvider) userInfoCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.userinfoHits
}

// authOptions tweaks what the mock provider binds to a code.
type authOptions struct {
	overrides   map[string]any
	challenge   string
	nonce       string
	redirectURI string
}

// authorize turns an authorization URL into a code, exactly as a provider
// would after the user signed in.
func (p *mockProvider) authorize(t *testing.T, authURL string, opts authOptions) string {
	t.Helper()
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authorization URL %q: %v", authURL, err)
	}
	q := parsed.Query()
	code := &mockCode{
		nonce:       q.Get("nonce"),
		challenge:   q.Get("code_challenge"),
		redirectURI: q.Get("redirect_uri"),
		overrides:   opts.overrides,
	}
	if opts.nonce != "" {
		code.nonce = opts.nonce
	}
	if opts.challenge != "" {
		code.challenge = opts.challenge
	}
	if opts.redirectURI != "" {
		code.redirectURI = opts.redirectURI
	}
	id := "code-" + p.clock.Now().Format("150405.000") + "-" + q.Get("state")
	p.mu.Lock()
	p.codes[id] = code
	p.mu.Unlock()
	return id
}

// startAndAuthorize runs StartAuth and registers the resulting code.
func (p *mockProvider) startAndAuthorize(t *testing.T, c *Client, opts authOptions) (code, state string) {
	t.Helper()
	authURL, state, err := c.StartAuth(testRedirect)
	if err != nil {
		t.Fatalf("StartAuth: %v", err)
	}
	return p.authorize(t, authURL, opts), state
}

func (p *mockProvider) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.discoveryHits++
	issuer := p.issuer
	if p.discoveryIss != "" {
		issuer = p.discoveryIss
	}
	plain := p.plainEndpoints
	p.mu.Unlock()

	base := p.issuer
	if plain {
		base = strings.Replace(base, "https://", "http://", 1)
	}
	writeJSON(w, map[string]any{
		"issuer":                                issuer,
		"authorization_endpoint":                base + "/authorize",
		"token_endpoint":                        base + "/token",
		"userinfo_endpoint":                     base + "/userinfo",
		"jwks_uri":                              base + "/jwks",
		"id_token_signing_alg_values_supported": []string{"RS256", "ES256", "ES384"},
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
	})
}

func (p *mockProvider) handleJWKS(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.jwksHits++
	published := append([]string(nil), p.published...)
	keys := make([]map[string]any, 0, len(published))
	for _, kid := range published {
		key := p.keys[kid]
		if key == nil {
			continue
		}
		if key.rsa != nil {
			keys = append(keys, rsaJWK(key.kid, &key.rsa.PublicKey))
			continue
		}
		size := 32
		if key.crv == "P-384" {
			size = 48
		}
		keys = append(keys, ecJWK(key.kid, key.alg, key.crv, size, &key.ec.PublicKey))
	}
	p.mu.Unlock()
	writeJSON(w, map[string]any{"keys": keys})
}

func (p *mockProvider) handleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		writeOAuthError(w, "invalid_request", "unparsable form body")
		return
	}
	form := url.Values{}
	for name, values := range r.PostForm {
		form[name] = append([]string(nil), values...)
	}
	p.mu.Lock()
	p.tokenForm = form
	code := p.codes[form.Get("code")]
	delete(p.codes, form.Get("code"))
	p.mu.Unlock()

	if code == nil {
		writeOAuthError(w, "invalid_grant", "unknown authorization code")
		return
	}
	if form.Get("grant_type") != "authorization_code" {
		writeOAuthError(w, "unsupported_grant_type", "")
		return
	}
	if form.Get("client_id") != testClientID {
		writeOAuthError(w, "invalid_client", "client_id mismatch")
		return
	}
	if form.Get("client_secret") != testSecret {
		writeOAuthError(w, "invalid_client", "client_secret mismatch")
		return
	}
	if form.Get("redirect_uri") != code.redirectURI {
		writeOAuthError(w, "invalid_grant", "redirect_uri mismatch")
		return
	}
	digest := sha256.Sum256([]byte(form.Get("code_verifier")))
	if base64.RawURLEncoding.EncodeToString(digest[:]) != code.challenge {
		writeOAuthError(w, "invalid_grant", "code_verifier does not match code_challenge")
		return
	}

	now := p.clock.Now()
	payload := map[string]any{
		"iss":                p.issuer,
		"sub":                "user-1",
		"aud":                testClientID,
		"exp":                now.Add(5 * time.Minute).Unix(),
		"iat":                now.Unix(),
		"nonce":              code.nonce,
		"email":              "user@example.com",
		"email_verified":     true,
		"name":               "Ada Lovelace",
		"preferred_username": "ada",
	}
	for claim, value := range code.overrides {
		if value == nil {
			delete(payload, claim)
			continue
		}
		payload[claim] = value
	}
	writeJSON(w, map[string]any{
		"access_token": "access-1",
		"token_type":   "Bearer",
		"expires_in":   3600,
		"id_token":     p.mint(p.t, payload),
	})
}

func (p *mockProvider) handleUserInfo(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.userinfoHits++
	status := p.userinfoStatus
	claims := p.userinfo
	p.mu.Unlock()
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, "Bearer ") || strings.TrimPrefix(header, "Bearer ") == "" {
		writeOAuthError(w, "invalid_token", "missing bearer token")
		return
	}
	if status != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": "temporarily_unavailable"})
		return
	}
	writeJSON(w, claims)
}

// mint signs payload with the provider's current signing key.
func (p *mockProvider) mint(t *testing.T, payload map[string]any) string {
	t.Helper()
	p.mu.Lock()
	kid := p.signing
	p.mu.Unlock()
	key := p.key(kid)
	header := map[string]any{"alg": key.alg, "kid": kid, "typ": "JWT"}
	return signJWT(t, key, key.alg, header, payload)
}

func rsaJWK(kid string, pub *rsa.PublicKey) map[string]any {
	return map[string]any{
		"kty": "RSA",
		"kid": kid,
		"use": "sig",
		"alg": "RS256",
		"n":   b64.EncodeToString(pub.N.Bytes()),
		"e":   b64.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}
}

func ecJWK(kid, alg, crv string, size int, pub *ecdsa.PublicKey) map[string]any {
	x := make([]byte, size)
	y := make([]byte, size)
	pub.X.FillBytes(x)
	pub.Y.FillBytes(y)
	return map[string]any{
		"kty": "EC",
		"kid": kid,
		"use": "sig",
		"alg": alg,
		"crv": crv,
		"x":   b64.EncodeToString(x),
		"y":   b64.EncodeToString(y),
	}
}

// signJWT builds a compact JWS. alg drives the primitive, so a test can sign
// with a key of the wrong type, or with HMAC, and watch the verifier refuse.
func signJWT(t *testing.T, key *signingKey, alg string, header, payload map[string]any) string {
	t.Helper()
	headerJSON, err := json.Marshal(header)
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	signingInput := b64.EncodeToString(headerJSON) + "." + b64.EncodeToString(payloadJSON)
	if alg == "none" {
		return signingInput + "."
	}
	var sig []byte
	switch alg {
	case "RS256":
		if key == nil || key.rsa == nil {
			t.Fatalf("RS256 needs an RSA key")
		}
		digest := sha256.Sum256([]byte(signingInput))
		sig, err = rsa.SignPKCS1v15(rand.Reader, key.rsa, crypto.SHA256, digest[:])
	case "ES256", "ES384":
		if key == nil || key.ec == nil {
			t.Fatalf("%s needs an EC key", alg)
		}
		size := 32
		var digest []byte
		if alg == "ES256" {
			sum := sha256.Sum256([]byte(signingInput))
			digest = sum[:]
		} else {
			size = 48
			sum := sha512.Sum384([]byte(signingInput))
			digest = sum[:]
		}
		var r, s *big.Int
		r, s, err = ecdsa.Sign(rand.Reader, key.ec, digest)
		if err == nil {
			sig = make([]byte, 2*size)
			r.FillBytes(sig[:size])
			s.FillBytes(sig[size:])
		}
	case "HS256":
		mac := hmac.New(sha256.New, []byte(testSecret))
		mac.Write([]byte(signingInput))
		sig = mac.Sum(nil)
	default:
		t.Fatalf("unsupported test algorithm %q", alg)
	}
	if err != nil {
		t.Fatalf("sign %s: %v", alg, err)
	}
	return signingInput + "." + b64.EncodeToString(sig)
}

func writeJSON(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(body); err != nil {
		http.Error(w, "encode response", http.StatusInternalServerError)
	}
}

func writeOAuthError(w http.ResponseWriter, code, description string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	body := map[string]any{"error": code}
	if description != "" {
		body["error_description"] = description
	}
	_ = json.NewEncoder(w).Encode(body)
}

func TestNewValidatesConfig(t *testing.T) {
	clock := newFakeClock()
	cases := []struct {
		name   string
		config Config
	}{
		{"no issuer", Config{ClientID: testClientID}},
		{"relative issuer", Config{IssuerURL: "id.example.com", ClientID: testClientID}},
		{"wrong scheme", Config{IssuerURL: "ftp://id.example.com", ClientID: testClientID}},
		{"issuer with query", Config{IssuerURL: "https://id.example.com/?a=1", ClientID: testClientID}},
		{"no client id", Config{IssuerURL: "https://id.example.com"}},
	}
	for _, tc := range cases {
		if _, err := New(tc.config); err == nil {
			t.Errorf("%s: New accepted an invalid config", tc.name)
		}
	}

	client, err := New(Config{IssuerURL: "https://id.example.com/", ClientID: testClientID, Now: clock.Now})
	if err != nil {
		t.Fatalf("New with defaults: %v", err)
	}
	if client.scope != DefaultScope {
		t.Errorf("default scope = %q, want %q", client.scope, DefaultScope)
	}
	if client.issuer != "https://id.example.com" {
		t.Errorf("normalised issuer = %q", client.issuer)
	}
	if client.httpClient.Timeout != defaultHTTPTimeout {
		t.Errorf("default HTTP timeout = %s, want %s", client.httpClient.Timeout, defaultHTTPTimeout)
	}
}

func TestStartAuthBuildsPKCERequest(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)

	authURL, state, err := c.StartAuth(testRedirect)
	if err != nil {
		t.Fatalf("StartAuth: %v", err)
	}
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authorization URL: %v", err)
	}
	if got, want := parsed.Path, "/authorize"; got != want {
		t.Errorf("authorization path = %q, want %q", got, want)
	}
	q := parsed.Query()
	expected := map[string]string{
		"response_type":         "code",
		"client_id":             testClientID,
		"redirect_uri":          testRedirect,
		"scope":                 DefaultScope,
		"state":                 state,
		"code_challenge_method": "S256",
	}
	for name, want := range expected {
		if got := q.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	for _, name := range []string{"nonce", "code_challenge"} {
		if got := len(q.Get(name)); got != 43 {
			t.Errorf("len(%s) = %d, want 43 (32 bytes base64url)", name, got)
		}
	}
	if state == "" || len(state) != 43 {
		t.Errorf("state %q is not 32 bytes of base64url", state)
	}
	if !strings.Contains(q.Get("scope"), "openid") {
		t.Errorf("scope %q does not request openid", q.Get("scope"))
	}
	if got := c.states.Len(); got != 1 {
		t.Errorf("state store holds %d entries, want 1", got)
	}
}

func TestExchangeRS256StringAudience(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)

	code, state := p.startAndAuthorize(t, c, authOptions{})
	claims, err := c.Exchange(context.Background(), code, state, testRedirect)
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if claims.Subject != "user-1" {
		t.Errorf("subject = %q", claims.Subject)
	}
	if claims.Email != "user@example.com" || !claims.EmailVerified {
		t.Errorf("email = %q verified = %v", claims.Email, claims.EmailVerified)
	}
	if claims.Name != "Ada Lovelace" {
		t.Errorf("name = %q", claims.Name)
	}
	if claims.PreferredUsername != "ada" {
		t.Errorf("preferred_username = %q", claims.PreferredUsername)
	}

	p.mu.Lock()
	form := p.tokenForm
	p.mu.Unlock()
	if got, want := form.Get("grant_type"), "authorization_code"; got != want {
		t.Errorf("grant_type = %q, want %q", got, want)
	}
	if got := form.Get("code_verifier"); len(got) != 43 {
		t.Errorf("code_verifier %q is not 32 bytes of base64url", got)
	}
	if got := form.Get("client_secret"); got != testSecret {
		t.Errorf("client_secret = %q, want %q", got, testSecret)
	}
	if got := c.states.Len(); got != 0 {
		t.Errorf("state store holds %d entries after Exchange, want 0", got)
	}
}

func TestExchangeES256ArrayAudienceWithAZP(t *testing.T) {
	p := newMockProvider(t)
	p.setSigning("ec-1")
	c := p.client(t)

	code, state := p.startAndAuthorize(t, c, authOptions{
		overrides: map[string]any{
			"aud": []string{testClientID, "other-client"},
			"azp": testClientID,
		},
	})
	claims, err := c.Exchange(context.Background(), code, state, testRedirect)
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if claims.Subject != "user-1" {
		t.Errorf("subject = %q", claims.Subject)
	}
}

func TestExchangeES384(t *testing.T) {
	p := newMockProvider(t)
	p.rotate(t, "ec-384", "ES384")
	c := p.client(t)

	code, state := p.startAndAuthorize(t, c, authOptions{})
	claims, err := c.Exchange(context.Background(), code, state, testRedirect)
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if claims.Subject != "user-1" {
		t.Errorf("subject = %q", claims.Subject)
	}
}

func TestExchangeFillsClaimsFromUserInfo(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)

	code, state := p.startAndAuthorize(t, c, authOptions{
		overrides: map[string]any{"email": nil, "name": nil, "preferred_username": nil},
	})
	claims, err := c.Exchange(context.Background(), code, state, testRedirect)
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if claims.Email != "userinfo@example.com" {
		t.Errorf("email = %q, want the userinfo address", claims.Email)
	}
	if !claims.EmailVerified {
		t.Error("email_verified was not taken from userinfo")
	}
	if claims.Name != "From UserInfo" {
		t.Errorf("name = %q, want the userinfo name", claims.Name)
	}
}

func TestUserInfoSubjectMismatchRejected(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)
	p.setUserInfo(map[string]any{"sub": "someone-else", "email": "attacker@example.com"})

	code, state := p.startAndAuthorize(t, c, authOptions{
		overrides: map[string]any{"email": nil, "name": nil},
	})
	if _, err := c.Exchange(context.Background(), code, state, testRedirect); !errors.Is(err, ErrInvalidUserInfo) {
		t.Fatalf("Exchange error = %v, want %v", err, ErrInvalidUserInfo)
	}
}

func TestExchangeSkipsUserInfoWhenClaimsAreComplete(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)

	code, state := p.startAndAuthorize(t, c, authOptions{})
	claims, err := c.Exchange(context.Background(), code, state, testRedirect)
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if claims.Email != "user@example.com" {
		t.Errorf("email = %q, want the ID token address", claims.Email)
	}
	if got := p.userInfoCount(); got != 0 {
		t.Errorf("userinfo was called %d times, want 0 when the ID token is complete", got)
	}
}

func TestExchangeReportsUserInfoFailure(t *testing.T) {
	p := newMockProvider(t)
	p.mu.Lock()
	p.userinfoStatus = http.StatusServiceUnavailable
	p.mu.Unlock()
	c := p.client(t)

	code, state := p.startAndAuthorize(t, c, authOptions{
		overrides: map[string]any{"email": nil, "name": nil},
	})
	if _, err := c.Exchange(context.Background(), code, state, testRedirect); err == nil {
		t.Fatal("Exchange succeeded although userinfo was unavailable and the token was thin")
	}
}

func TestJWKSRefreshesOnKeyRotation(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)

	exchange := func(label string) (*Claims, error) {
		code, state := p.startAndAuthorize(t, c, authOptions{})
		claims, err := c.Exchange(context.Background(), code, state, testRedirect)
		if err != nil {
			t.Logf("%s: Exchange error (expected in the rate-limited step): %v", label, err)
		}
		return claims, err
	}

	if _, err := exchange("initial rsa-1"); err != nil {
		t.Fatalf("initial exchange: %v", err)
	}
	fetches := p.jwksCount()

	// The provider rolls its key: the token names a kid the cache has never
	// seen, which must trigger exactly one reload and succeed.
	p.rotate(t, "rsa-2", "RS256")
	if _, err := exchange("after first rotation"); err != nil {
		t.Fatalf("exchange after rotation: %v", err)
	}
	if got := p.jwksCount(); got != fetches+1 {
		t.Fatalf("JWKS fetches after rotation = %d, want %d", got, fetches+1)
	}
	fetches++

	// A second rotation inside the forced-refresh window is rate limited: the
	// cache is not reloaded, so the unknown kid fails instead of hammering the
	// provider.
	p.rotate(t, "rsa-3", "RS256")
	if _, err := exchange("rotation inside the refresh window"); !errors.Is(err, ErrUnknownKey) {
		t.Fatalf("exchange error = %v, want %v", err, ErrUnknownKey)
	}
	if got := p.jwksCount(); got != fetches {
		t.Fatalf("JWKS fetches while rate limited = %d, want %d", got, fetches)
	}

	// Once the window has passed, the next attempt reloads and succeeds.
	p.clock.Advance(minForcedJWKSRefresh + time.Second)
	if _, err := exchange("rotation after the window"); err != nil {
		t.Fatalf("exchange after the refresh window: %v", err)
	}
	if got := p.jwksCount(); got != fetches+1 {
		t.Fatalf("JWKS fetches after the window = %d, want %d", got, fetches+1)
	}
}

func TestDiscoveryIsCachedAndRefreshed(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)

	if _, _, err := c.StartAuth(testRedirect); err != nil {
		t.Fatalf("StartAuth: %v", err)
	}
	if _, _, err := c.StartAuth(testRedirect); err != nil {
		t.Fatalf("StartAuth: %v", err)
	}
	if got := p.discoveryCount(); got != 1 {
		t.Fatalf("discovery fetches = %d, want 1 (cached)", got)
	}

	p.clock.Advance(discoveryTTL + time.Minute)
	if _, _, err := c.StartAuth(testRedirect); err != nil {
		t.Fatalf("StartAuth after TTL: %v", err)
	}
	if got := p.discoveryCount(); got != 2 {
		t.Fatalf("discovery fetches after TTL = %d, want 2", got)
	}
}

func TestDiscoveryRejectsIssuerMismatch(t *testing.T) {
	p := newMockProvider(t)
	p.mu.Lock()
	p.discoveryIss = "https://other.example.com"
	p.mu.Unlock()
	c := p.client(t)

	if _, _, err := c.StartAuth(testRedirect); !errors.Is(err, ErrDiscovery) {
		t.Fatalf("StartAuth error = %v, want %v", err, ErrDiscovery)
	}
}

func TestHttpsIssuerRejectsPlaintextEndpoints(t *testing.T) {
	p := newMockProviderAt(t, true)
	p.mu.Lock()
	p.plainEndpoints = true
	p.mu.Unlock()
	c := p.client(t)

	_, _, err := c.StartAuth(testRedirect)
	if !errors.Is(err, ErrDiscovery) {
		t.Fatalf("StartAuth error = %v, want %v", err, ErrDiscovery)
	}
	if !strings.Contains(err.Error(), "https") {
		t.Errorf("error does not mention the scheme downgrade: %v", err)
	}
}

func TestExchangeRejectsUnknownCode(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)

	authURL, state, err := c.StartAuth(testRedirect)
	if err != nil {
		t.Fatalf("StartAuth: %v", err)
	}
	_ = authURL // deliberately no code registered
	if _, err := c.Exchange(context.Background(), "code-never-issued", state, testRedirect); !errors.Is(err, ErrAuthResponse) {
		t.Fatalf("Exchange error = %v, want %v", err, ErrAuthResponse)
	}
}

func TestExchangeRejectsStateReplay(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)

	code, state := p.startAndAuthorize(t, c, authOptions{})
	if _, err := c.Exchange(context.Background(), code, state, testRedirect); err != nil {
		t.Fatalf("first Exchange: %v", err)
	}
	if _, err := c.Exchange(context.Background(), code, state, testRedirect); !errors.Is(err, ErrNoState) {
		t.Fatalf("replayed Exchange error = %v, want %v", err, ErrNoState)
	}
}

func TestExchangeRejectsUnknownState(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)
	p.startAndAuthorize(t, c, authOptions{})

	if _, err := c.Exchange(context.Background(), "code-x", "state-never-issued", testRedirect); !errors.Is(err, ErrNoState) {
		t.Fatalf("Exchange error = %v, want %v", err, ErrNoState)
	}
}

func TestExchangeRejectsRedirectMismatch(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)
	code, state := p.startAndAuthorize(t, c, authOptions{})

	if _, err := c.Exchange(context.Background(), code, state, "https://evil.example.com/callback"); !errors.Is(err, ErrRedirectMismatch) {
		t.Fatalf("Exchange error = %v, want %v", err, ErrRedirectMismatch)
	}
	// The state is consumed by the rejected attempt: a login cannot be retried
	// with a different redirect URI.
	if _, err := c.Exchange(context.Background(), code, state, testRedirect); !errors.Is(err, ErrNoState) {
		t.Fatalf("retried Exchange error = %v, want %v", err, ErrNoState)
	}
}

func TestExchangeRejectsExpiredState(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)
	code, state := p.startAndAuthorize(t, c, authOptions{})

	p.clock.Advance(stateTTL + time.Minute)
	if _, err := c.Exchange(context.Background(), code, state, testRedirect); !errors.Is(err, ErrNoState) {
		t.Fatalf("Exchange error = %v, want %v", err, ErrNoState)
	}
}

func TestTokenEndpointRejectsWrongVerifier(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)
	code, _ := p.startAndAuthorize(t, c, authOptions{})

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", testRedirect)
	form.Set("client_id", testClientID)
	form.Set("client_secret", testSecret)
	form.Set("code_verifier", strings.Repeat("A", 43))
	resp, err := p.server.Client().PostForm(p.issuer+"/token", form)
	if err != nil {
		t.Fatalf("post token: %v", err)
	}
	defer resp.Body.Close()
	var body struct {
		Error string `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("decode token error: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest || body.Error != "invalid_grant" {
		t.Fatalf("token endpoint answered %d %q, want 400 invalid_grant", resp.StatusCode, body.Error)
	}
}

func TestExchangePropagatesPKCEMismatch(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)
	// A challenge the client's verifier cannot satisfy: the token endpoint
	// refuses, and Exchange must surface that as an auth response error.
	code, state := p.startAndAuthorize(t, c, authOptions{challenge: strings.Repeat("A", 43)})

	if _, err := c.Exchange(context.Background(), code, state, testRedirect); !errors.Is(err, ErrAuthResponse) {
		t.Fatalf("Exchange error = %v, want %v", err, ErrAuthResponse)
	}
}

func TestExchangeRejectsNonceMismatch(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)
	code, state := p.startAndAuthorize(t, c, authOptions{nonce: "nonce-from-another-session"})

	if _, err := c.Exchange(context.Background(), code, state, testRedirect); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("Exchange error = %v, want %v", err, ErrInvalidToken)
	}
}

func TestVerifyIDTokenRequiresNonce(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)
	key := p.key("rsa-1")
	token := signJWT(t, key, "RS256",
		map[string]any{"alg": "RS256", "kid": "rsa-1", "typ": "JWT"},
		map[string]any{"iss": p.issuer, "sub": "user-1", "aud": testClientID, "exp": p.clock.Now().Add(time.Minute).Unix()})

	if _, err := c.VerifyIDToken(context.Background(), token, ""); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("VerifyIDToken error = %v, want %v", err, ErrInvalidToken)
	}
}

func TestVerifyIDTokenRejects(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)
	now := p.clock.Now()
	rsaKey := p.key("rsa-1")
	ecKey := p.key("ec-1")

	base := func() map[string]any {
		return map[string]any{
			"iss":   p.issuer,
			"sub":   "user-1",
			"aud":   testClientID,
			"exp":   now.Add(5 * time.Minute).Unix(),
			"iat":   now.Unix(),
			"nonce": "nonce-1",
			"email": "user@example.com",
		}
	}
	mutate := func(changes map[string]any) map[string]any {
		claims := base()
		for name, value := range changes {
			if value == nil {
				delete(claims, name)
				continue
			}
			claims[name] = value
		}
		return claims
	}
	rsaHeader := func(kid string) map[string]any {
		return map[string]any{"alg": "RS256", "kid": kid, "typ": "JWT"}
	}
	signRS := func(claims map[string]any) string {
		return signJWT(t, rsaKey, "RS256", rsaHeader("rsa-1"), claims)
	}

	valid := signRS(base())
	parts := strings.Split(valid, ".")
	tamperedPayload, err := json.Marshal(mutate(map[string]any{"sub": "attacker"}))
	if err != nil {
		t.Fatalf("marshal tampered payload: %v", err)
	}
	tampered := parts[0] + "." + b64.EncodeToString(tamperedPayload) + "." + parts[2]

	es256 := strings.Split(signJWT(t, ecKey, "ES256", map[string]any{"alg": "ES256", "kid": "ec-1", "typ": "JWT"}, base()), ".")
	shortSig := es256[0] + "." + es256[1] + "." + es256[2][:len(es256[2])-8]

	cases := []struct {
		name  string
		token string
		nonce string
		want  error
	}{
		{"unsecured alg none", signJWT(t, rsaKey, "none", map[string]any{"alg": "none", "kid": "rsa-1"}, base()), "nonce-1", ErrInvalidToken},
		{"symmetric HS256", signJWT(t, rsaKey, "HS256", map[string]any{"alg": "HS256", "kid": "rsa-1"}, base()), "nonce-1", ErrInvalidToken},
		{"tampered payload", tampered, "nonce-1", ErrInvalidToken},
		{"missing signature", parts[0] + "." + parts[1] + ".", "nonce-1", ErrInvalidToken},
		{"malformed token", "not-a-jwt", "nonce-1", ErrInvalidToken},
		{"truncated ES256 signature", shortSig, "nonce-1", ErrInvalidToken},
		{"expired", signRS(mutate(map[string]any{"exp": now.Add(-time.Hour).Unix()})), "nonce-1", ErrInvalidToken},
		{"expired within skew", signRS(mutate(map[string]any{"exp": now.Add(-clockSkew - time.Second).Unix()})), "nonce-1", ErrInvalidToken},
		{"missing exp", signRS(mutate(map[string]any{"exp": nil})), "nonce-1", ErrInvalidToken},
		{"future nbf", signRS(mutate(map[string]any{"nbf": now.Add(10 * time.Minute).Unix()})), "nonce-1", ErrInvalidToken},
		{"wrong issuer", signRS(mutate(map[string]any{"iss": "https://other.example.com"})), "nonce-1", ErrInvalidToken},
		{"missing issuer", signRS(mutate(map[string]any{"iss": nil})), "nonce-1", ErrInvalidToken},
		{"wrong audience", signRS(mutate(map[string]any{"aud": "other-client"})), "nonce-1", ErrInvalidToken},
		{"missing audience", signRS(mutate(map[string]any{"aud": nil})), "nonce-1", ErrInvalidToken},
		{"empty audience array", signRS(mutate(map[string]any{"aud": []string{}})), "nonce-1", ErrInvalidToken},
		{"multiple audiences without azp", signRS(mutate(map[string]any{"aud": []string{testClientID, "other-client"}})), "nonce-1", ErrInvalidToken},
		{"multiple audiences with foreign azp", signRS(mutate(map[string]any{"aud": []string{testClientID, "other-client"}, "azp": "other-client"})), "nonce-1", ErrInvalidToken},
		{"wrong nonce", signRS(base()), "nonce-2", ErrInvalidToken},
		{"missing nonce", signRS(mutate(map[string]any{"nonce": nil})), "nonce-1", ErrInvalidToken},
		{"missing sub", signRS(mutate(map[string]any{"sub": nil})), "nonce-1", ErrInvalidToken},
		{"unknown kid", signJWT(t, rsaKey, "RS256", rsaHeader("rsa-404"), base()), "nonce-1", ErrUnknownKey},
		{"RSA algorithm with an EC key", signJWT(t, rsaKey, "RS256", rsaHeader("ec-1"), base()), "nonce-1", ErrUnknownKey},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			claims, err := c.VerifyIDToken(context.Background(), tc.token, tc.nonce)
			if !errors.Is(err, tc.want) {
				t.Fatalf("VerifyIDToken error = %v, want %v", err, tc.want)
			}
			if claims != nil {
				t.Fatalf("VerifyIDToken returned claims for a rejected token: %+v", claims)
			}
		})
	}

	if _, err := c.VerifyIDToken(context.Background(), valid, "nonce-1"); err != nil {
		t.Fatalf("control token rejected: %v", err)
	}
}

func TestStateStoreEvictsOldestWhenFull(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)

	if _, _, err := c.StartAuth(testRedirect); err != nil {
		t.Fatalf("StartAuth: %v", err)
	}
	firstAuthURL, firstState, err := c.StartAuth(testRedirect)
	if err != nil {
		t.Fatalf("StartAuth: %v", err)
	}
	if state := stateFromURL(t, firstAuthURL); state != firstState {
		t.Fatalf("state %q does not match the returned %q", state, firstState)
	}

	for i := 0; i < maxStates*2; i++ {
		if _, _, err := c.StartAuth(testRedirect); err != nil {
			t.Fatalf("StartAuth %d: %v", i, err)
		}
	}
	if got := c.states.Len(); got > maxStates {
		t.Fatalf("state store holds %d entries, cap is %d", got, maxStates)
	}
	if got := c.states.Bytes(); got > stateBytesBudget {
		t.Fatalf("state store accounts %d bytes, budget is %d", got, stateBytesBudget)
	}
	if _, ok := c.states.consume(firstState); ok {
		t.Fatal("the oldest state survived eviction")
	}
}

func TestStateStoreEvictsByByteBudget(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)
	longRedirect := testRedirect + "?" + strings.Repeat("a", 380)

	for i := 0; i < maxStates; i++ {
		if _, _, err := c.StartAuth(longRedirect); err != nil {
			t.Fatalf("StartAuth %d: %v", i, err)
		}
	}
	if got := c.states.Len(); got >= maxStates {
		t.Fatalf("byte budget did not evict: %d entries, cap is %d", got, maxStates)
	}
	if got := c.states.Bytes(); got > stateBytesBudget {
		t.Fatalf("state store accounts %d bytes, budget is %d", got, stateBytesBudget)
	}
}

func TestStateStoreRejectsOversizedEntry(t *testing.T) {
	p := newMockProvider(t)
	c := p.client(t)
	hugeRedirect := testRedirect + "?" + strings.Repeat("b", maxStateEntryBytes)

	if _, _, err := c.StartAuth(hugeRedirect); !errors.Is(err, ErrOversizedState) {
		t.Fatalf("StartAuth error = %v, want %v", err, ErrOversizedState)
	}
	if got := c.states.Len(); got != 0 {
		t.Fatalf("state store holds %d entries after a rejected request", got)
	}
}

func stateFromURL(t *testing.T, authURL string) string {
	t.Helper()
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authorization URL: %v", err)
	}
	return parsed.Query().Get("state")
}

func TestParseJWKRejectsWeakKeys(t *testing.T) {
	small, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("generate small RSA key: %v", err)
	}
	if _, err := parseJWK(jwk{
		Kty: "RSA",
		Kid: "weak",
		N:   b64.EncodeToString(small.N.Bytes()),
		E:   b64.EncodeToString(big.NewInt(int64(small.E)).Bytes()),
	}); err == nil {
		t.Fatal("parseJWK accepted a 1024-bit RSA key")
	}
	if _, err := parseJWK(jwk{Kty: "EC", Kid: "off-curve", Crv: "P-256", X: "AAAA", Y: "AAAA"}); err == nil {
		t.Fatal("parseJWK accepted a malformed EC point")
	}
	if key, err := parseJWK(jwk{Kty: "oct", Kid: "symmetric"}); key != nil || err != nil {
		t.Fatalf("parseJWK of a symmetric key = (%v, %v), want (nil, nil)", key, err)
	}
}
