package api

// End-to-end coverage for the optional OpenID Connect sign-in: a mock provider
// in this process, the real /api/oauth routes behind it, and the real store.
//
// Nothing here reaches the network beyond the loopback listener httptest opens.

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/oidc"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// idpClientID is the client registration the mock provider expects.
const idpClientID = "stainich-test"

// idpCode is one authorization code the mock provider has handed out, with
// everything the token endpoint must check before it signs an ID token.
type idpCode struct {
	nonce       string
	challenge   string
	redirectURI string
	subject     string
	email       string
	verified    bool
	name        string
}

// mockIdP is a minimal OpenID provider: discovery, JWKS and a token endpoint
// that enforces the PKCE verifier and the redirect URI, so the flow under test
// is the one a real provider runs rather than a shortcut past it.
type mockIdP struct {
	t        *testing.T
	srv      *httptest.Server
	key      *rsa.PrivateKey
	kid      string
	clientID string

	mu    sync.Mutex
	codes map[string]*idpCode
}

func newMockIdP(t *testing.T, clientID string) *mockIdP {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate signing key: %v", err)
	}
	p := &mockIdP{
		t:        t,
		key:      key,
		kid:      "test-key-1",
		clientID: clientID,
		codes:    map[string]*idpCode{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", p.handleDiscovery)
	mux.HandleFunc("/jwks", p.handleJWKS)
	mux.HandleFunc("/token", p.handleToken)
	mux.HandleFunc("/authorize", p.handleAuthorize)
	p.srv = httptest.NewServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

func (p *mockIdP) issuer() string { return p.srv.URL }

func (p *mockIdP) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	writeJSONBody(w, map[string]any{
		"issuer":                 p.srv.URL,
		"authorization_endpoint": p.srv.URL + "/authorize",
		"token_endpoint":         p.srv.URL + "/token",
		"jwks_uri":               p.srv.URL + "/jwks",
	})
}

func (p *mockIdP) handleJWKS(w http.ResponseWriter, r *http.Request) {
	writeJSONBody(w, map[string]any{"keys": []any{map[string]any{
		"kty": "RSA",
		"kid": p.kid,
		"use": "sig",
		"alg": "RS256",
		"n":   idpB64(p.key.PublicKey.N.Bytes()),
		"e":   idpB64(big.NewInt(int64(p.key.PublicKey.E)).Bytes()),
	}}})
}

// handleAuthorize is where a real provider asks the user to sign in. The test
// stands in for the user, so it records nothing here: issue() is called with the
// authorization URL instead, which is the same information.
func (p *mockIdP) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (p *mockIdP) handleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if err := r.ParseForm(); err != nil {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid_request"})
		return
	}
	form := r.PostForm
	p.mu.Lock()
	code, ok := p.codes[form.Get("code")]
	delete(p.codes, form.Get("code"))
	p.mu.Unlock()
	if !ok {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "unknown code"})
		return
	}
	if form.Get("grant_type") != "authorization_code" || form.Get("client_id") != p.clientID {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid_client"})
		return
	}
	if form.Get("redirect_uri") != code.redirectURI {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "redirect_uri mismatch"})
		return
	}
	digest := sha256.Sum256([]byte(form.Get("code_verifier")))
	if idpB64(digest[:]) != code.challenge {
		writeJSONStatus(w, http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "bad code_verifier"})
		return
	}
	now := time.Now()
	writeJSONBody(w, map[string]any{
		"access_token": "access-token",
		"token_type":   "Bearer",
		"expires_in":   3600,
		"id_token": idpSignJWT(p.t, p.key, p.kid, map[string]any{
			"iss":            p.srv.URL,
			"sub":            code.subject,
			"aud":            p.clientID,
			"exp":            now.Add(5 * time.Minute).Unix(),
			"iat":            now.Unix(),
			"nonce":          code.nonce,
			"email":          code.email,
			"email_verified": code.verified,
			"name":           code.name,
		}),
	})
}

// issue turns an authorization URL the server handed out into a code, exactly as
// a provider would once the user has signed in. The nonce, PKCE challenge and
// redirect URI are taken from that URL, so the exchange that follows has to
// match what was really requested.
func (p *mockIdP) issue(authURL, subject, email string, verified bool, name string) string {
	p.t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		p.t.Fatalf("parse authorization URL %q: %v", authURL, err)
	}
	q := u.Query()
	id := "code-" + subject + "-" + q.Get("state")
	p.mu.Lock()
	p.codes[id] = &idpCode{
		nonce:       q.Get("nonce"),
		challenge:   q.Get("code_challenge"),
		redirectURI: q.Get("redirect_uri"),
		subject:     subject,
		email:       email,
		verified:    verified,
		name:        name,
	}
	p.mu.Unlock()
	return id
}

// client builds the oidc.Client the server under test holds.
func (p *mockIdP) client(t *testing.T) *oidc.Client {
	t.Helper()
	client, err := oidc.New(oidc.Config{
		IssuerURL:  p.srv.URL,
		ClientID:   p.clientID,
		HTTPClient: p.srv.Client(),
	})
	if err != nil {
		t.Fatalf("new oidc client: %v", err)
	}
	return client
}

// ---- helpers that do not exist elsewhere in this package's tests ----

func idpB64(raw []byte) string { return base64.RawURLEncoding.EncodeToString(raw) }

func idpSignJWT(t *testing.T, key *rsa.PrivateKey, kid string, payload map[string]any) string {
	t.Helper()
	headerJSON, err := json.Marshal(map[string]any{"alg": "RS256", "kid": kid, "typ": "JWT"})
	if err != nil {
		t.Fatalf("marshal header: %v", err)
	}
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	signingInput := idpB64(headerJSON) + "." + idpB64(payloadJSON)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		t.Fatalf("sign ID token: %v", err)
	}
	return signingInput + "." + idpB64(sig)
}

func writeJSONBody(w http.ResponseWriter, body any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(body)
}

func writeJSONStatus(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// newOAuthTestServer is newSearchTestServer plus an OIDC client and an oauth
// config block, so the routes run against a real store and a real http.Client.
func newOAuthTestServer(t *testing.T, idp *mockIdP, oauth config.OAuthConfig) (*httptest.Server, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{
		DataDir:           dir,
		UploadPrefix:      "immich/library",
		StreamBaseURL:     "https://media.example.com/stream",
		StreamTTLSeconds:  21600,
		DefaultStreamMode: "auto",
		OAuth:             oauth,
	}
	secrets := config.Secrets{WebDAVUser: "stainich", WebDAVPass: "secret"}
	if err := cfg.SaveSecrets(secrets); err != nil {
		t.Fatalf("save secrets: %v", err)
	}
	mock := w5NewMockDAV()
	t.Cleanup(mock.close)
	dav, err := storage.NewClient(mock.srv.URL, secrets.WebDAVUser, secrets.WebDAVPass,
		cfg.StreamBaseURL, "test-stream-secret", 6*time.Hour)
	if err != nil {
		t.Fatalf("new webdav client: %v", err)
	}
	var oidcClient *oidc.Client
	if idp != nil {
		oidcClient = idp.client(t)
	}
	handler := New(Deps{
		Config:  cfg,
		Secrets: &secrets,
		Store:   st,
		Storage: dav,
		Thumbs:  media.NewThumbCache(filepath.Join(dir, "thumbs")),
		OIDC:    oidcClient,
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv, st
}

// startOAuth runs authorize for a redirect URI and returns the provider URL and
// the state bound to it.
func startOAuth(t *testing.T, base, redirectURI string) (authURL, state string) {
	t.Helper()
	resp, body := w5DoJSON(t, http.MethodPost, base+"/api/oauth/authorize", "",
		map[string]any{"redirectUri": redirectURI}, nil)
	w5RequireStatus(t, "oauth authorize", resp, http.StatusCreated, http.StatusOK)
	authURL = w5StringField(t, w5DecodeMap(t, body), "url")
	parsed, err := url.Parse(authURL)
	if err != nil {
		t.Fatalf("parse authorization URL: %v", err)
	}
	state = parsed.Query().Get("state")
	if state == "" {
		t.Fatalf("authorization URL carries no state: %s", authURL)
	}
	return authURL, state
}

// oauthCallbackURL is the response URL a browser or the app would hand back.
func oauthCallbackURL(redirectURI, code, state string) string {
	sep := "?"
	if strings.Contains(redirectURI, "?") {
		sep = "&"
	}
	return redirectURI + sep + "code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(state)
}

// ---- the advert ----

// TestOIDCFeatureFlagFollowsClient pins what the client reads: the flag and the
// button label exist only when a provider is configured, so no client offers a
// sign-in option this deployment cannot run.
func TestOIDCFeatureFlagFollowsClient(t *testing.T) {
	withoutOAuth, _ := newOAuthTestServer(t, nil, config.OAuthConfig{})
	features, body := w5DoJSON(t, http.MethodGet, withoutOAuth.URL+"/api/server/features", "", nil, nil)
	w5RequireStatus(t, "features", features, http.StatusOK)
	flags := w5DecodeMap(t, body)
	if flags["oauth"] != false {
		t.Fatalf("features.oauth = %#v, want false with no client", flags["oauth"])
	}
	if flags["oauthAutoLaunch"] != false {
		t.Fatalf("features.oauthAutoLaunch = %#v, want false", flags["oauthAutoLaunch"])
	}
	_, body = w5DoJSON(t, http.MethodGet, withoutOAuth.URL+"/api/server/config", "", nil, nil)
	if text, _ := w5DecodeMap(t, body)["oauthButtonText"].(string); text != "" {
		t.Fatalf("oauthButtonText = %q, want empty with no client", text)
	}

	idp := newMockIdP(t, idpClientID)
	withOAuth, _ := newOAuthTestServer(t, idp, config.OAuthConfig{
		Enabled:    true,
		IssuerURL:  idp.issuer(),
		ClientID:   idpClientID,
		ButtonText: "Sign in with Example",
		AutoLaunch: true,
	})
	_, body = w5DoJSON(t, http.MethodGet, withOAuth.URL+"/api/server/features", "", nil, nil)
	flags = w5DecodeMap(t, body)
	if flags["oauth"] != true {
		t.Fatalf("features.oauth = %#v, want true with a client", flags["oauth"])
	}
	if flags["oauthAutoLaunch"] != true {
		t.Fatalf("features.oauthAutoLaunch = %#v, want true", flags["oauthAutoLaunch"])
	}
	_, body = w5DoJSON(t, http.MethodGet, withOAuth.URL+"/api/server/config", "", nil, nil)
	if text, _ := w5DecodeMap(t, body)["oauthButtonText"].(string); text != "Sign in with Example" {
		t.Fatalf("oauthButtonText = %q, want the configured label", text)
	}
}

// TestOAuthAuthorizeRejectsUntrustedRedirect covers the one place a caller
// chooses where an authorization code is delivered, so the allowlist is what
// stops a third party from collecting it.
func TestOAuthAuthorizeRejectsUntrustedRedirect(t *testing.T) {
	idp := newMockIdP(t, idpClientID)
	srv, _ := newOAuthTestServer(t, idp, config.OAuthConfig{
		Enabled: true, IssuerURL: idp.issuer(), ClientID: idpClientID,
	})

	for _, rejected := range []string{
		"https://evil.example.com/callback",
		"https://evil.example.com/login",
		"",
		"not a url",
	} {
		resp, _ := w5DoJSON(t, http.MethodPost, srv.URL+"/api/oauth/authorize", "",
			map[string]any{"redirectUri": rejected}, nil)
		w5RequireStatus(t, "authorize "+rejected, resp, http.StatusBadRequest)
	}
	// This server's own origin, but a path that is not a callback.
	resp, _ := w5DoJSON(t, http.MethodPost, srv.URL+"/api/oauth/authorize", "",
		map[string]any{"redirectUri": srv.URL + "/admin"}, nil)
	w5RequireStatus(t, "authorize own origin, wrong path", resp, http.StatusBadRequest)

	// Both real callbacks are accepted, and the URL names the provider.
	for _, allowed := range []string{srv.URL + "/login", "app.immich:///oauth-callback"} {
		authURL, state := startOAuth(t, srv.URL, allowed)
		if !strings.HasPrefix(authURL, idp.issuer()+"/authorize?") {
			t.Fatalf("authorization URL %q does not point at the provider", authURL)
		}
		parsed, err := url.Parse(authURL)
		if err != nil {
			t.Fatalf("parse authorization URL: %v", err)
		}
		q := parsed.Query()
		if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
			t.Fatalf("authorization URL has no PKCE S256 challenge: %s", authURL)
		}
		if q.Get("redirect_uri") != allowed {
			t.Fatalf("redirect_uri = %q, want %q", q.Get("redirect_uri"), allowed)
		}
		if state == "" || q.Get("nonce") == "" {
			t.Fatalf("authorization URL is missing state or nonce: %s", authURL)
		}
	}
}

// ---- the flow ----

// TestOAuthLoginFlow runs the whole dance for the web callback and for the mobile
// deep link, and then uses the returned token on a real endpoint.
func TestOAuthLoginFlow(t *testing.T) {
	idp := newMockIdP(t, idpClientID)
	srv, st := newOAuthTestServer(t, idp, config.OAuthConfig{
		Enabled: true, IssuerURL: idp.issuer(), ClientID: idpClientID,
	})
	_, adminID := signUpAdmin(t, srv.URL)

	// The provider asserts the admin's address and marks it verified, so the
	// existing account is matched and linked without any auto-registration.
	for _, redirectURI := range []string{srv.URL + "/login", "app.immich:///oauth-callback"} {
		authURL, state := startOAuth(t, srv.URL, redirectURI)
		code := idp.issue(authURL, "subject-admin", "search@example.com", true, "Admin")

		resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/oauth/callback", "",
			map[string]any{"url": oauthCallbackURL(redirectURI, code, state)}, nil)
		w5RequireStatus(t, "oauth callback for "+redirectURI, resp, http.StatusCreated, http.StatusOK)
		payload := w5DecodeMap(t, body)
		token := w5StringField(t, payload, "accessToken")

		resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/users/me", token, nil, nil)
		w5RequireStatus(t, "users/me with the oauth session", resp, http.StatusOK)
		me := w5DecodeMap(t, body)
		if me["id"] != adminID {
			t.Fatalf("users/me id = %v, want the linked admin %s", me["id"], adminID)
		}
		if me["oauthId"] != "subject-admin" {
			t.Fatalf("users/me oauthId = %#v, want subject-admin", me["oauthId"])
		}
	}

	// The link is stored, and a second sign-in resolves by subject alone.
	user, err := st.GetUserByOAuthID("subject-admin")
	if err != nil {
		t.Fatalf("GetUserByOAuthID: %v", err)
	}
	if user.ID != adminID {
		t.Fatalf("bound user = %s, want %s", user.ID, adminID)
	}
}

// TestOAuthUnverifiedEmailDoesNotLink is the account-takeover guard: a provider
// that lets its users set any address must not be able to claim an account here
// by naming that address without verification.
func TestOAuthUnverifiedEmailDoesNotLink(t *testing.T) {
	idp := newMockIdP(t, idpClientID)
	srv, st := newOAuthTestServer(t, idp, config.OAuthConfig{
		Enabled: true, IssuerURL: idp.issuer(), ClientID: idpClientID,
	})
	_, adminID := signUpAdmin(t, srv.URL)

	authURL, state := startOAuth(t, srv.URL, srv.URL+"/login")
	code := idp.issue(authURL, "subject-attacker", "search@example.com", false, "Attacker")
	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/oauth/callback", "",
		map[string]any{"url": oauthCallbackURL(srv.URL+"/login", code, state)}, nil)
	w5RequireStatus(t, "unverified email callback", resp, http.StatusUnauthorized)
	if message, _ := w5DecodeMap(t, body)["message"].(string); !strings.Contains(message, "No account linked") {
		t.Fatalf("refusal message = %q, want the no-account answer", message)
	}
	user, err := st.GetUserByID(adminID)
	if err != nil {
		t.Fatalf("GetUserByID: %v", err)
	}
	if user.OAuthID != "" {
		t.Fatalf("admin oauth_id = %q after an unverified claim, want empty", user.OAuthID)
	}
}

// TestOAuthAutoRegister pins the two sides of the registration switch and the
// shape of the account it creates.
func TestOAuthAutoRegister(t *testing.T) {
	idp := newMockIdP(t, idpClientID)

	closed, _ := newOAuthTestServer(t, idp, config.OAuthConfig{
		Enabled: true, IssuerURL: idp.issuer(), ClientID: idpClientID,
	})
	authURL, state := startOAuth(t, closed.URL, closed.URL+"/login")
	code := idp.issue(authURL, "subject-new", "newcomer@example.com", true, "Newcomer")
	resp, _ := w5DoJSON(t, http.MethodPost, closed.URL+"/api/oauth/callback", "",
		map[string]any{"url": oauthCallbackURL(closed.URL+"/login", code, state)}, nil)
	w5RequireStatus(t, "callback with auto_register off", resp, http.StatusUnauthorized)

	open, openStore := newOAuthTestServer(t, idp, config.OAuthConfig{
		Enabled: true, IssuerURL: idp.issuer(), ClientID: idpClientID, AutoRegister: true,
	})
	authURL, state = startOAuth(t, open.URL, open.URL+"/login")
	code = idp.issue(authURL, "subject-new", "newcomer@example.com", true, "Newcomer")
	resp, body := w5DoJSON(t, http.MethodPost, open.URL+"/api/oauth/callback", "",
		map[string]any{"url": oauthCallbackURL(open.URL+"/login", code, state)}, nil)
	w5RequireStatus(t, "callback with auto_register on", resp, http.StatusCreated, http.StatusOK)
	payload := w5DecodeMap(t, body)
	if payload["isAdmin"] != false {
		t.Fatalf("registered user isAdmin = %#v, want false", payload["isAdmin"])
	}
	token := w5StringField(t, payload, "accessToken")
	resp, body = w5DoJSON(t, http.MethodGet, open.URL+"/api/users/me", token, nil, nil)
	w5RequireStatus(t, "users/me for the registered user", resp, http.StatusOK)
	me := w5DecodeMap(t, body)
	if me["email"] != "newcomer@example.com" || me["oauthId"] != "subject-new" {
		t.Fatalf("registered user = %#v, want the asserted identity", me)
	}
	// The account was made for this identity, so it holds no password hash and
	// no password login can ever match it.
	created, err := openStore.GetUserByEmail("newcomer@example.com")
	if err != nil {
		t.Fatalf("GetUserByEmail: %v", err)
	}
	if created.PasswordHash != "" {
		t.Fatalf("auto-registered account holds a password hash; only the OAuth identity should open it")
	}
	resp, _ = w5DoJSON(t, http.MethodPost, open.URL+"/api/auth/login", "",
		map[string]any{"email": "newcomer@example.com", "password": ""}, nil)
	w5RequireStatus(t, "password login on an oauth-only account", resp, http.StatusUnauthorized)
}

// TestOAuthLinkBindsAndRefusesDuplicate covers /oauth/link: a signed-in account
// claims an identity, and a second account cannot claim the same one.
func TestOAuthLinkBindsAndRefusesDuplicate(t *testing.T) {
	idp := newMockIdP(t, idpClientID)
	srv, st := newOAuthTestServer(t, idp, config.OAuthConfig{
		Enabled: true, IssuerURL: idp.issuer(), ClientID: idpClientID,
	})
	token, adminID := signUpAdmin(t, srv.URL)

	authURL, state := startOAuth(t, srv.URL, srv.URL+"/login")
	code := idp.issue(authURL, "subject-linked", "search@example.com", true, "Admin")
	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/oauth/link", token,
		map[string]any{"url": oauthCallbackURL(srv.URL+"/login", code, state)}, nil)
	w5RequireStatus(t, "oauth link", resp, http.StatusOK)
	if got := w5DecodeMap(t, body)["oauthId"]; got != "subject-linked" {
		t.Fatalf("link response oauthId = %#v, want subject-linked", got)
	}
	user, err := st.GetUserByID(adminID)
	if err != nil {
		t.Fatalf("GetUserByID: %v", err)
	}
	if user.OAuthID != "subject-linked" {
		t.Fatalf("stored oauth_id = %q, want subject-linked", user.OAuthID)
	}

	// A second account tries to claim the same identity.
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/users", token,
		map[string]any{"email": "other@example.com", "password": "password123", "name": "Other"}, nil)
	w5RequireStatus(t, "create second user", resp, http.StatusCreated, http.StatusOK)
	otherToken := ""
	if resp, loginBody := w5DoJSON(t, http.MethodPost, srv.URL+"/api/auth/login", "",
		map[string]any{"email": "other@example.com", "password": "password123"}, nil); resp.StatusCode == http.StatusOK ||
		resp.StatusCode == http.StatusCreated {
		otherToken = w5StringField(t, w5DecodeMap(t, loginBody), "accessToken")
	}
	if otherToken == "" {
		t.Fatal("could not sign in as the second user")
	}

	authURL, state = startOAuth(t, srv.URL, srv.URL+"/login")
	code = idp.issue(authURL, "subject-linked", "other@example.com", true, "Other")
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/oauth/link", otherToken,
		map[string]any{"url": oauthCallbackURL(srv.URL+"/login", code, state)}, nil)
	w5RequireStatus(t, "duplicate link", resp, http.StatusConflict)

	// The first binding survived the attempt.
	bound, err := st.GetUserByOAuthID("subject-linked")
	if err != nil {
		t.Fatalf("GetUserByOAuthID after duplicate: %v", err)
	}
	if bound.ID != adminID {
		t.Fatalf("subject-linked is bound to %s, want %s", bound.ID, adminID)
	}
}

// TestOAuthUnlinkRefusesLockout keeps a user from removing the only way they can
// sign in, and leaves accounts that still have a password free to unlink.
func TestOAuthUnlinkRefusesLockout(t *testing.T) {
	idp := newMockIdP(t, idpClientID)
	srv, st := newOAuthTestServer(t, idp, config.OAuthConfig{
		Enabled: true, IssuerURL: idp.issuer(), ClientID: idpClientID, AutoRegister: true,
	})
	// The first-run admin claims the server, so this has to happen before
	// auto-registration adds anybody.
	token, adminID := signUpAdmin(t, srv.URL)

	// An account created by auto-registration has no password at all.
	authURL, state := startOAuth(t, srv.URL, srv.URL+"/login")
	code := idp.issue(authURL, "subject-only", "passwordless@example.com", true, "Passwordless")
	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/oauth/callback", "",
		map[string]any{"url": oauthCallbackURL(srv.URL+"/login", code, state)}, nil)
	w5RequireStatus(t, "passwordless callback", resp, http.StatusCreated, http.StatusOK)
	passwordlessToken := w5StringField(t, w5DecodeMap(t, body), "accessToken")

	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/oauth/unlink", passwordlessToken, nil, nil)
	w5RequireStatus(t, "unlink with no other credential", resp, http.StatusBadRequest)
	stillLinked, err := st.GetUserByOAuthID("subject-only")
	if err != nil {
		t.Fatalf("GetUserByOAuthID after refused unlink: %v", err)
	}
	if stillLinked.OAuthID != "subject-only" {
		t.Fatalf("refused unlink still changed the row: oauth_id = %q", stillLinked.OAuthID)
	}

	// The admin has a password, so unlinking is allowed.
	authURL, state = startOAuth(t, srv.URL, srv.URL+"/login")
	code = idp.issue(authURL, "subject-admin", "search@example.com", true, "Admin")
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/oauth/link", token,
		map[string]any{"url": oauthCallbackURL(srv.URL+"/login", code, state)}, nil)
	w5RequireStatus(t, "link before unlink", resp, http.StatusOK)

	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/oauth/unlink", token, nil, nil)
	w5RequireStatus(t, "unlink with a password", resp, http.StatusOK, http.StatusNoContent)
	if resp.StatusCode == http.StatusOK {
		if got := w5DecodeMap(t, body)["oauthId"]; got != "" {
			t.Fatalf("unlink response oauthId = %#v, want empty", got)
		}
	}
	user, err := st.GetUserByID(adminID)
	if err != nil {
		t.Fatalf("GetUserByID after unlink: %v", err)
	}
	if user.OAuthID != "" {
		t.Fatalf("stored oauth_id = %q after unlink, want empty", user.OAuthID)
	}
	// And nothing linked is a successful no-op, as before.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/oauth/unlink", token, nil, nil)
	w5RequireStatus(t, "unlink with nothing linked", resp, http.StatusNoContent, http.StatusOK)
}

// TestOAuthMobileRedirectKeepsQuery is what lets the app finish a flow: the
// forward hop must carry the code and state through to the deep link.
func TestOAuthMobileRedirectKeepsQuery(t *testing.T) {
	idp := newMockIdP(t, idpClientID)
	srv, _ := newOAuthTestServer(t, idp, config.OAuthConfig{
		Enabled: true, IssuerURL: idp.issuer(), ClientID: idpClientID,
	})
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/oauth/mobile-redirect?code=abc&state=xyz", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("mobile redirect: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("mobile redirect status = %d, want 302", resp.StatusCode)
	}
	want := "app.immich:///oauth-callback?code=abc&state=xyz"
	if got := resp.Header.Get("Location"); got != want {
		t.Fatalf("mobile redirect location = %q, want %q", got, want)
	}
}
