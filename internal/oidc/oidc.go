// Package oidc implements OpenID Connect sign-in using the authorization-code
// flow with PKCE (RFC 7636) and ID-token verification for the RS256, ES256 and
// ES384 algorithms, on top of the Go standard library alone.
//
// The package owns no configuration storage and no HTTP handlers: a caller
// builds a Config, calls StartAuth to obtain an authorization redirect, checks
// the returned state itself, and finally calls Exchange with the code the
// provider redirected back. Everything the flow remembers between those two
// calls lives in a bounded in-memory StateStore, so a hostile client cannot
// grow the process by opening authorization requests it never finishes.
package oidc

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// DefaultScope is the scope requested when Config.Scope is empty.
const DefaultScope = "openid email profile"

const (
	discoveryPath = "/.well-known/openid-configuration"

	// defaultHTTPTimeout bounds every request made on behalf of the caller. A
	// provider that accepts a connection and then goes quiet must not pin a
	// login goroutine forever.
	defaultHTTPTimeout = 10 * time.Second

	// discoveryTTL and jwksTTL are how long endpoint metadata and signing keys
	// are trusted before they are fetched again.
	discoveryTTL = time.Hour
	jwksTTL      = time.Hour

	// minForcedJWKSRefresh is the floor between two forced key-cache reloads
	// triggered by an unknown key ID. Without it a token naming a random kid
	// would turn every request into a fetch against the provider.
	minForcedJWKSRefresh = 15 * time.Second

	stateTTL  = 10 * time.Minute
	maxStates = 256

	// stateBytesBudget bounds the total bytes of remembered authorization
	// requests, so the store stays small whatever the redirect URI length.
	stateBytesBudget = 64 << 10

	// maxStateEntryBytes rejects a single authorization request that is too
	// large to be a legitimate redirect URI.
	maxStateEntryBytes = 2 << 10

	// maxResponseBytes caps every response body read: discovery documents,
	// JWKS, token responses and userinfo are all small JSON.
	maxResponseBytes = 1 << 20

	// errorBodyBytes caps how much of an unexpected response body is quoted in
	// an error message.
	errorBodyBytes = 256

	// randomTokenBytes is the entropy behind state, nonce and code_verifier.
	randomTokenBytes = 32

	// clockSkew is the tolerance applied to exp and nbf.
	clockSkew = 30 * time.Second
)

// b64 is unpadded base64url, as JOSE (RFC 7515 §2) and PKCE (RFC 7636 §4.2)
// require.
var b64 = base64.RawURLEncoding

// Sentinel errors. Callers distinguish these with errors.Is.
var (
	// ErrNoState reports a state that was never issued, already used, or has
	// expired. All three are the same answer to the caller: start over.
	ErrNoState = errors.New("oidc: unknown, expired or already used authorization state")

	// ErrRedirectMismatch reports an Exchange whose redirect URI differs from
	// the one bound to the authorization request.
	ErrRedirectMismatch = errors.New("oidc: redirect URI does not match the authorization request")

	// ErrAuthResponse reports a token endpoint that refused the exchange or
	// answered something that is not a token response.
	ErrAuthResponse = errors.New("oidc: authorization server rejected the request")

	// ErrDiscovery reports a discovery document that is missing endpoints,
	// carries the wrong issuer, or mixes schemes.
	ErrDiscovery = errors.New("oidc: discovery document is not usable")

	// ErrInvalidToken reports a malformed token, a bad signature, an
	// unsupported algorithm, or a rejected claim.
	ErrInvalidToken = errors.New("oidc: invalid ID token")

	// ErrUnknownKey reports that no key in the provider's JWKS matches the
	// token's key ID and algorithm.
	ErrUnknownKey = errors.New("oidc: no verification key for ID token")

	// ErrInvalidUserInfo reports a userinfo response that is unusable or
	// describes a different subject than the ID token.
	ErrInvalidUserInfo = errors.New("oidc: userinfo response is not usable")

	// ErrOversizedState reports an authorization request too large to store.
	ErrOversizedState = errors.New("oidc: authorization request is too large to store")
)

// Config configures a Client. IssuerURL and ClientID are required; every other
// field has a working default.
type Config struct {
	// IssuerURL is the provider's issuer identifier, for example
	// "https://id.example.com". A trailing slash is tolerated.
	IssuerURL string

	// ClientID is the registered OAuth client identifier.
	ClientID string

	// ClientSecret is optional: public clients that rely on PKCE alone send no
	// secret.
	ClientSecret string

	// Scope is the requested scope, DefaultScope when empty.
	Scope string

	// HTTPClient is used for every provider request. When nil a client with a
	// defaultHTTPTimeout timeout is used.
	HTTPClient *http.Client

	// Now supplies the current time. When nil, time.Now is used. Tests inject a
	// clock to exercise TTLs and clock skew without sleeping.
	Now func() time.Time
}

// Client talks to one OpenID provider on behalf of one client registration.
// It is safe for concurrent use; discovery and key fetching are cached and
// serialised behind their own locks.
type Client struct {
	issuer       string
	secureIssuer bool
	clientID     string
	clientSecret string
	scope        string
	httpClient   *http.Client
	now          func() time.Time
	states       *StateStore

	discMu sync.Mutex
	disc   *discovery
	discAt time.Time

	jwksMu       sync.Mutex
	jwksKeys     []*verificationKey
	jwksURI      string
	jwksAt       time.Time
	jwksForcedAt time.Time
}

// discovery is the subset of the provider metadata this package uses.
type discovery struct {
	Issuer                string `json:"issuer"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	UserinfoEndpoint      string `json:"userinfo_endpoint"`
	JWKSURI               string `json:"jwks_uri"`
}

// tokenResponse is the token endpoint's success (and RFC 6749 error) body.
type tokenResponse struct {
	AccessToken      string `json:"access_token"`
	TokenType        string `json:"token_type"`
	IDToken          string `json:"id_token"`
	ExpiresIn        int64  `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// userInfoResponse is the subset of the UserInfo claims this package fills
// from when the ID token is thin.
type userInfoResponse struct {
	Subject           string `json:"sub"`
	Email             string `json:"email"`
	EmailVerified     bool   `json:"email_verified"`
	Name              string `json:"name"`
	PreferredUsername string `json:"preferred_username"`
}

// New validates cfg and returns a Client. It performs no network I/O; the
// first StartAuth, Exchange or VerifyIDToken call fetches discovery.
func New(cfg Config) (*Client, error) {
	issuer := strings.TrimRight(strings.TrimSpace(cfg.IssuerURL), "/")
	if issuer == "" {
		return nil, errors.New("oidc: Config.IssuerURL is required")
	}
	u, err := url.Parse(issuer)
	if err != nil {
		return nil, fmt.Errorf("oidc: Config.IssuerURL: %w", err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return nil, fmt.Errorf("oidc: Config.IssuerURL %q must be an absolute http or https URL", issuer)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("oidc: Config.IssuerURL %q has no host", issuer)
	}
	if u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, fmt.Errorf("oidc: Config.IssuerURL %q must not carry a query, fragment or user info", issuer)
	}
	clientID := strings.TrimSpace(cfg.ClientID)
	if clientID == "" {
		return nil, errors.New("oidc: Config.ClientID is required")
	}
	scope := strings.TrimSpace(cfg.Scope)
	if scope == "" {
		scope = DefaultScope
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	c := &Client{
		issuer:       issuer,
		secureIssuer: u.Scheme == "https",
		clientID:     clientID,
		clientSecret: cfg.ClientSecret,
		scope:        scope,
		httpClient:   httpClient,
		now:          now,
	}
	c.states = newStateStore(maxStates, stateBytesBudget, stateTTL, now)
	return c, nil
}

// Issuer returns the normalised issuer identifier this client trusts.
func (c *Client) Issuer() string { return c.issuer }

// StartAuth begins an authorization-code flow. It returns the URL to redirect
// the browser to and the state that Exchange requires; the caller stores the
// state in the browser session (typically a short-lived cookie).
//
// The request carries a fresh nonce, and a PKCE S256 code challenge derived
// from a fresh verifier. State, nonce and verifier are held in the bounded
// StateStore until they are consumed or expire.
func (c *Client) StartAuth(redirectURI string) (authURL, state string, err error) {
	if strings.TrimSpace(redirectURI) == "" {
		return "", "", errors.New("oidc: redirect URI is required")
	}
	d, err := c.discover(context.Background())
	if err != nil {
		return "", "", err
	}
	state, err = randomToken()
	if err != nil {
		return "", "", err
	}
	nonce, err := randomToken()
	if err != nil {
		return "", "", err
	}
	verifier, err := randomToken()
	if err != nil {
		return "", "", err
	}
	pending := PendingAuth{
		Nonce:        nonce,
		CodeVerifier: verifier,
		RedirectURI:  redirectURI,
	}
	if err := c.states.put(state, pending); err != nil {
		return "", "", err
	}
	u, err := url.Parse(d.AuthorizationEndpoint)
	if err != nil {
		return "", "", fmt.Errorf("oidc: authorization endpoint %q: %w", d.AuthorizationEndpoint, err)
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", c.clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", c.scope)
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", codeChallenge(verifier))
	q.Set("code_challenge_method", "S256")
	u.RawQuery = q.Encode()
	return u.String(), state, nil
}

// Exchange redeems an authorization code. It consumes state atomically, so a
// code or state can be presented exactly once, and it refuses a redirect URI
// that differs from the one bound in StartAuth. The returned claims are those
// of a fully verified ID token, optionally completed from UserInfo.
func (c *Client) Exchange(ctx context.Context, code, state, redirectURI string) (*Claims, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(code) == "" {
		return nil, fmt.Errorf("%w: authorization code is empty", ErrAuthResponse)
	}
	pending, ok := c.states.consume(state)
	if !ok {
		return nil, ErrNoState
	}
	if subtle.ConstantTimeCompare([]byte(pending.RedirectURI), []byte(redirectURI)) != 1 {
		return nil, ErrRedirectMismatch
	}
	d, err := c.discover(ctx)
	if err != nil {
		return nil, err
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("client_id", c.clientID)
	form.Set("code_verifier", pending.CodeVerifier)
	if c.clientSecret != "" {
		form.Set("client_secret", c.clientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("oidc: token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("oidc: token request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("oidc: read token response: %w", err)
	}
	var tr tokenResponse
	decodeErr := json.Unmarshal(body, &tr)
	if resp.StatusCode != http.StatusOK {
		if tr.Error != "" {
			msg := tr.Error
			if tr.ErrorDescription != "" {
				msg += ": " + truncate(tr.ErrorDescription, errorBodyBytes)
			}
			return nil, fmt.Errorf("%w: %s", ErrAuthResponse, msg)
		}
		return nil, fmt.Errorf("%w: token endpoint returned HTTP %d: %s",
			ErrAuthResponse, resp.StatusCode, truncate(string(body), errorBodyBytes))
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("%w: decode token response: %w", ErrAuthResponse, decodeErr)
	}
	if tr.IDToken == "" {
		return nil, fmt.Errorf("%w: token response carries no id_token", ErrAuthResponse)
	}
	claims, err := c.VerifyIDToken(ctx, tr.IDToken, pending.Nonce)
	if err != nil {
		return nil, err
	}
	if (claims.Email == "" || claims.Name == "") && d.UserinfoEndpoint != "" && tr.AccessToken != "" {
		if err := c.fillFromUserInfo(ctx, d.UserinfoEndpoint, tr.AccessToken, claims); err != nil {
			return nil, err
		}
	}
	return claims, nil
}

// fillFromUserInfo completes thin ID-token claims from the UserInfo endpoint.
// The UserInfo subject must be the ID token's subject, per OIDC Core §5.3.2: a
// response describing someone else is an error, never a source of claims.
func (c *Client) fillFromUserInfo(ctx context.Context, endpoint, accessToken string, claims *Claims) error {
	var ui userInfoResponse
	header := http.Header{}
	header.Set("Authorization", "Bearer "+accessToken)
	if err := c.getJSON(ctx, endpoint, header, &ui); err != nil {
		return err
	}
	if ui.Subject == "" {
		return fmt.Errorf("%w: response has no sub", ErrInvalidUserInfo)
	}
	if subtle.ConstantTimeCompare([]byte(ui.Subject), []byte(claims.Subject)) != 1 {
		return fmt.Errorf("%w: sub %q does not match the ID token subject", ErrInvalidUserInfo, truncate(ui.Subject, 64))
	}
	if claims.Email == "" && ui.Email != "" {
		claims.Email = ui.Email
		claims.EmailVerified = ui.EmailVerified
	}
	if claims.Name == "" && ui.Name != "" {
		claims.Name = ui.Name
	}
	if claims.PreferredUsername == "" && ui.PreferredUsername != "" {
		claims.PreferredUsername = ui.PreferredUsername
	}
	return nil
}

// discover returns the cached provider metadata, fetching it when the cache is
// empty or older than discoveryTTL.
func (c *Client) discover(ctx context.Context) (*discovery, error) {
	c.discMu.Lock()
	defer c.discMu.Unlock()
	now := c.now()
	if c.disc != nil && now.Sub(c.discAt) < discoveryTTL {
		return c.disc, nil
	}
	var d discovery
	if err := c.getJSON(ctx, c.issuer+discoveryPath, nil, &d); err != nil {
		return nil, err
	}
	if normaliseIssuer(d.Issuer) != c.issuer {
		return nil, fmt.Errorf("%w: document issuer %q does not match the configured issuer %q",
			ErrDiscovery, normaliseIssuer(d.Issuer), c.issuer)
	}
	if d.AuthorizationEndpoint == "" || d.TokenEndpoint == "" || d.JWKSURI == "" {
		return nil, fmt.Errorf("%w: issuer %q advertises an incomplete endpoint set", ErrDiscovery, c.issuer)
	}
	for _, endpoint := range []string{d.AuthorizationEndpoint, d.TokenEndpoint, d.JWKSURI, d.UserinfoEndpoint} {
		if err := c.checkEndpoint(endpoint); err != nil {
			return nil, err
		}
	}
	c.disc = &d
	c.discAt = now
	return c.disc, nil
}

// checkEndpoint rejects an advertised endpoint that is not an absolute http(s)
// URL, or that would downgrade an https issuer to plaintext.
func (c *Client) checkEndpoint(endpoint string) error {
	if endpoint == "" {
		return nil
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return fmt.Errorf("%w: endpoint %q: %w", ErrDiscovery, endpoint, err)
	}
	if u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("%w: endpoint %q is not an absolute http(s) URL", ErrDiscovery, endpoint)
	}
	if c.secureIssuer && u.Scheme != "https" {
		return fmt.Errorf("%w: endpoint %q is not https but the issuer is", ErrDiscovery, endpoint)
	}
	return nil
}

// getJSON performs a bounded GET and decodes a JSON body. A non-200 status is
// an error carrying a truncated excerpt of the body.
func (c *Client) getJSON(ctx context.Context, rawURL string, header http.Header, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("oidc: request %q: %w", rawURL, err)
	}
	req.Header.Set("Accept", "application/json")
	for name, values := range header {
		req.Header[name] = values
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("oidc: request %q: %w", rawURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return fmt.Errorf("oidc: read %q: %w", rawURL, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("oidc: %q returned HTTP %d: %s", rawURL, resp.StatusCode, truncate(string(body), errorBodyBytes))
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("oidc: decode %q: %w", rawURL, err)
	}
	return nil
}

// normaliseIssuer drops a single trailing slash; issuers differ only in that
// respect between providers, and neither form is more authoritative.
func normaliseIssuer(issuer string) string {
	return strings.TrimRight(strings.TrimSpace(issuer), "/")
}

// codeChallenge derives the PKCE S256 challenge of verifier (RFC 7636 §4.2).
func codeChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return b64.EncodeToString(sum[:])
}

// randomToken returns randomTokenBytes of entropy as unpadded base64url.
func randomToken() (string, error) {
	buf := make([]byte, randomTokenBytes)
	if _, err := io.ReadFull(rand.Reader, buf); err != nil {
		return "", fmt.Errorf("oidc: read random bytes: %w", err)
	}
	return b64.EncodeToString(buf), nil
}

// truncate shortens s to at most n bytes for inclusion in an error message.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// PendingAuth is the server-side half of one authorization request: the values
// that must survive until the browser comes back.
type PendingAuth struct {
	Nonce        string
	CodeVerifier string
	RedirectURI  string
	created      time.Time
}

// size is the accounted footprint of one entry.
func (p *PendingAuth) size(state string) int {
	return len(state) + len(p.Nonce) + len(p.CodeVerifier) + len(p.RedirectURI)
}

// StateStore remembers pending authorization requests between StartAuth and
// Exchange. It is bounded twice over: by entry count and by total bytes. When
// either bound would be exceeded it drops expired entries first, then the
// oldest entry, so an unfinished flow is the thing that is lost.
type StateStore struct {
	mu       sync.Mutex
	entries  map[string]*PendingAuth
	order    []string
	bytes    int
	max      int
	maxBytes int
	ttl      time.Duration
	now      func() time.Time
}

func newStateStore(max, maxBytes int, ttl time.Duration, now func() time.Time) *StateStore {
	if max <= 0 {
		max = maxStates
	}
	if maxBytes <= 0 {
		maxBytes = stateBytesBudget
	}
	return &StateStore{
		entries:  make(map[string]*PendingAuth),
		max:      max,
		maxBytes: maxBytes,
		ttl:      ttl,
		now:      now,
	}
}

// Len reports how many authorization requests are pending.
func (s *StateStore) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// Bytes reports the accounted byte footprint of the pending requests.
func (s *StateStore) Bytes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bytes
}

// put stores a pending request, evicting expired then oldest entries to stay
// inside both bounds.
func (s *StateStore) put(state string, pending PendingAuth) error {
	pending.created = s.now()
	size := pending.size(state)
	if size > maxStateEntryBytes {
		return fmt.Errorf("%w: %d bytes exceeds the %d byte limit", ErrOversizedState, size, maxStateEntryBytes)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for len(s.order) > 0 {
		head := s.entries[s.order[0]]
		if head == nil || !now.Before(head.created.Add(s.ttl)) {
			s.dropFrontLocked()
			continue
		}
		break
	}
	for len(s.order) > 0 && (len(s.order) >= s.max || s.bytes+size > s.maxBytes) {
		s.dropFrontLocked()
	}
	entry := pending
	s.entries[state] = &entry
	s.order = append(s.order, state)
	s.bytes += size
	return nil
}

// consume removes and returns the pending request for state. A returned false
// covers never issued, already consumed, and expired alike.
func (s *StateStore) consume(state string) (PendingAuth, bool) {
	if state == "" {
		return PendingAuth{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entry := s.entries[state]
	if entry == nil {
		return PendingAuth{}, false
	}
	delete(s.entries, state)
	s.bytes -= entry.size(state)
	for i, key := range s.order {
		if key == state {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	if !s.now().Before(entry.created.Add(s.ttl)) {
		return PendingAuth{}, false
	}
	return *entry, true
}

// dropFrontLocked releases the oldest entry. The caller holds mu.
func (s *StateStore) dropFrontLocked() {
	if len(s.order) == 0 {
		return
	}
	state := s.order[0]
	s.order = s.order[1:]
	if entry := s.entries[state]; entry != nil {
		delete(s.entries, state)
		s.bytes -= entry.size(state)
	}
}
