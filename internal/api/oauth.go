package api

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/andreisugu/stainich/internal/oidc"
	"github.com/andreisugu/stainich/internal/store"
)

// The OAuth surface: the authorization-code flow with PKCE run against the
// provider named by oauth.issuer_url. Every route here refuses with the same
// "OAuth is not enabled" answer when this server holds no client, which is the
// shipped default: an unconfigured deployment promises nothing it cannot do.
//
// The identity a provider asserts is bound to an account by users.oauth_id. Two
// things are deliberately conservative. A verified email is required before an
// existing account is linked by address, so a provider that lets its users set
// any email cannot be used to take over an account here. And auto-registration
// is off unless the operator turned it on.

const (
	// oauthMobileRedirectURI is the deep link the Immich mobile app registers.
	// It carries the code and state back as a query string.
	oauthMobileRedirectURI = "app.immich:///oauth-callback"
	// oauthWebCallbackPath is the Web UI page the browser returns to. The
	// provider must have public_url + "/login" registered as a callback.
	oauthWebCallbackPath = "/login"
	// oauthMobileRedirectPath is the server-side hop the app can register
	// instead, which forwards to the deep link above.
	oauthMobileRedirectPath = "/api/oauth/mobile-redirect"
)

// oauthNotEnabled is the single answer every flow route gives when no provider
// is configured. It is a 400 rather than a 404 because the route exists: the
// client is asking for a feature this deployment turned off.
func (h *Handler) oauthNotEnabled(w http.ResponseWriter) {
	writeError(w, http.StatusBadRequest, "OAuth is not enabled")
}

// oauthRedirectAllowed reports whether a caller-supplied callback may be used.
// Only this server's own callbacks are allowed: the mobile deep link, and a
// http(s) URL whose origin is public_url or this request's own host and whose
// path is one of the two callback paths. An arbitrary third-party URL is
// refused, because the authorization code is handed to whatever is named here.
func (h *Handler) oauthRedirectAllowed(raw string, r *http.Request) bool {
	value := strings.TrimSpace(raw)
	if value == "" {
		return false
	}
	if value == oauthMobileRedirectURI {
		return true
	}
	u, err := url.Parse(value)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	// A query or a fragment would make the URI the provider echoes back differ
	// from the one Exchange compares against, so neither is accepted.
	if u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Path != oauthWebCallbackPath && u.Path != oauthMobileRedirectPath {
		return false
	}
	origin := strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host)
	for _, candidate := range h.oauthOwnOrigins(r) {
		if candidate == origin {
			return true
		}
	}
	return false
}

// oauthOwnOrigins lists the origins whose callbacks are trusted: the configured
// public_url and this request's own host, in both schemes when the scheme is
// not knowable. public_url is the canonical one; the request host covers a
// deployment that reaches the server before public_url is set.
func (h *Handler) oauthOwnOrigins(r *http.Request) []string {
	origins := make([]string, 0, 3)
	seen := make(map[string]bool, 3)
	add := func(origin string) {
		origin = strings.TrimRight(strings.ToLower(strings.TrimSpace(origin)), "/")
		if origin != "" && !seen[origin] {
			seen[origin] = true
			origins = append(origins, origin)
		}
	}
	if h.cfg != nil {
		if u, err := url.Parse(strings.TrimSpace(h.cfg.PublicURL)); err == nil && u.Scheme != "" && u.Host != "" {
			add(u.Scheme + "://" + u.Host)
		}
	}
	if r != nil {
		if host := strings.TrimSpace(r.Host); host != "" {
			scheme := "http"
			if h.isHTTPS(r) {
				scheme = "https"
			}
			add(scheme + "://" + host)
		}
	}
	return origins
}

// oauthAuthorizeRequest is the body of POST /api/oauth/authorize.
type oauthAuthorizeRequest struct {
	RedirectURI string `json:"redirectUri"`
}

// handleOAuthAuthorize begins the flow. It returns the URL to send the browser
// to (or the app to open) with 201, matching Immich's OAuthAuthorizeResponse.
func (h *Handler) handleOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	if h.oidc == nil {
		h.oauthNotEnabled(w)
		return
	}
	var body oauthAuthorizeRequest
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	redirectURI := strings.TrimSpace(body.RedirectURI)
	if !h.oauthRedirectAllowed(redirectURI, r) {
		writeError(w, http.StatusBadRequest, "The redirect URI is not allowed")
		return
	}
	authURL, _, err := h.oidc.StartAuth(redirectURI)
	if err != nil {
		writeError(w, http.StatusBadGateway, "Could not reach the identity provider")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"url": authURL})
}

// oauthCallbackRequest is the body of POST /api/oauth/callback and /oauth/link.
// The app posts the whole redirect URL back in `url`; the separate fields are
// accepted too, so a caller that already parsed the response needs no rebuild.
type oauthCallbackRequest struct {
	URL         string `json:"url"`
	Code        string `json:"code"`
	State       string `json:"state"`
	RedirectURI string `json:"redirectUri"`
}

// oauthResolveCallback pulls the code, the state and the redirect URI the flow
// was started with out of a callback body. The URI is the response URL with its
// query and fragment removed, because that is exactly what was bound by
// StartAuth; the mobile deep link is recognised by its scheme, since its host
// component is part of the path the app registers.
func oauthResolveCallback(body oauthCallbackRequest) (code, state, redirectURI string, ok bool) {
	code = strings.TrimSpace(body.Code)
	state = strings.TrimSpace(body.State)
	redirectURI = strings.TrimSpace(body.RedirectURI)

	raw := strings.TrimSpace(body.URL)
	if raw != "" {
		u, err := url.Parse(raw)
		if err != nil {
			return "", "", "", false
		}
		query := u.Query()
		if code == "" {
			code = strings.TrimSpace(query.Get("code"))
		}
		if state == "" {
			state = strings.TrimSpace(query.Get("state"))
		}
		if redirectURI == "" {
			if u.Scheme == "app" {
				redirectURI = oauthMobileRedirectURI
			} else {
				u.RawQuery = ""
				u.Fragment = ""
				redirectURI = u.String()
			}
		}
	}
	if code == "" || state == "" || redirectURI == "" {
		return "", "", "", false
	}
	return code, state, redirectURI, true
}

// oauthExchange consumes the code and returns the verified claims, mapping the
// package's sentinels onto the status a client can act on.
func (h *Handler) oauthExchange(w http.ResponseWriter, r *http.Request, body oauthCallbackRequest) (*oidc.Claims, bool) {
	code, state, redirectURI, ok := oauthResolveCallback(body)
	if !ok {
		writeError(w, http.StatusBadRequest, "The sign-in response is not valid")
		return nil, false
	}
	claims, err := h.oidc.Exchange(r.Context(), code, state, redirectURI)
	if err != nil {
		switch {
		case errors.Is(err, oidc.ErrNoState), errors.Is(err, oidc.ErrRedirectMismatch):
			writeError(w, http.StatusBadRequest, "The sign-in attempt expired; start again")
		case errors.Is(err, oidc.ErrInvalidToken), errors.Is(err, oidc.ErrAuthResponse),
			errors.Is(err, oidc.ErrUnknownKey), errors.Is(err, oidc.ErrInvalidUserInfo):
			writeError(w, http.StatusUnauthorized, "The identity provider's answer could not be verified")
		default:
			writeError(w, http.StatusBadGateway, "Could not reach the identity provider")
		}
		return nil, false
	}
	return claims, true
}

// handleOAuthCallback turns a provider response into a session. It is rate
// limited like the password form: it is unauthenticated and it creates a
// session, so it is an endpoint worth hammering.
func (h *Handler) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	if h.oidc == nil {
		h.oauthNotEnabled(w)
		return
	}
	if h.throttleAuth(w, r) {
		return
	}
	var body oauthCallbackRequest
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	claims, ok := h.oauthExchange(w, r, body)
	if !ok {
		return
	}
	user, modified, ok := h.oauthResolveUser(w, claims)
	if !ok {
		return
	}
	if modified {
		h.authCache.clear()
	}

	deviceType := pickNonEmpty(r.Header.Get(headerDeviceType), defaultDeviceType)
	deviceOS := pickNonEmpty(r.Header.Get(headerDeviceOS), defaultDeviceOS)
	appVersion := pickNonEmpty(r.Header.Get(headerAppVersion), defaultAppVersion)
	token, _, err := h.st.CreateSession(user.ID, deviceType, deviceOS, appVersion)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not create session")
		return
	}
	h.setAuthCookies(w, r, token, "oauth")
	writeJSON(w, http.StatusCreated, loginResponseBody(user, token))
}

// oauthResolveUser maps verified claims onto an account, reporting whether the
// binding changed so the caller can drop its auth cache.
//
// The order is deliberate. A subject already bound wins, so a provider that
// changes its e-mail claim cannot redirect a session to another account. Only
// then is an existing account matched by address, and only when the provider
// says the address is verified: an unverified address is what any user of the
// provider can claim. Registration comes last and only when configured.
func (h *Handler) oauthResolveUser(w http.ResponseWriter, claims *oidc.Claims) (*store.User, bool, bool) {
	subject := strings.TrimSpace(claims.Subject)
	if subject == "" {
		writeError(w, http.StatusUnauthorized, "No account linked to this OAuth identity")
		return nil, false, false
	}
	if user, err := h.st.GetUserByOAuthID(subject); err == nil {
		return user, false, true
	} else if !errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, "Could not read the account")
		return nil, false, false
	}

	email := strings.TrimSpace(claims.Email)
	if email != "" && claims.EmailVerified {
		if user, err := h.st.GetUserByEmail(email); err == nil {
			if user.DeletedAt != nil {
				writeError(w, http.StatusUnauthorized, "No account linked to this OAuth identity")
				return nil, false, false
			}
			if user.OAuthID == "" {
				if err := h.st.SetUserOAuthID(user.ID, subject); err != nil {
					writeError(w, http.StatusConflict, "That OAuth identity is already linked to another account")
					return nil, false, false
				}
				user.OAuthID = subject
				return user, true, true
			}
			if user.OAuthID != subject {
				writeError(w, http.StatusConflict, "That OAuth identity is already linked to another account")
				return nil, false, false
			}
			return user, false, true
		} else if !errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusInternalServerError, "Could not read the account")
			return nil, false, false
		}
	}

	if h.cfg != nil && h.cfg.OAuth.AutoRegister && email != "" && claims.EmailVerified {
		name := strings.TrimSpace(claims.Name)
		if name == "" {
			name = strings.TrimSpace(claims.PreferredUsername)
		}
		user, err := h.st.CreateUserOAuth(email, name, subject)
		if err != nil {
			writeError(w, http.StatusConflict, "An account already uses this address")
			return nil, false, false
		}
		return user, true, true
	}

	// The plainest honest answer: the provider knows this person, this server
	// does not have an account for them, and nobody said to make one.
	writeError(w, http.StatusUnauthorized, "No account linked to this OAuth identity")
	return nil, false, false
}

// handleOAuthLink binds the signed-in account to a provider identity. The
// exchange is the same as the login one; what differs is that the session is
// already established, so the claims are attached to that account instead of
// resolving to one.
func (h *Handler) handleOAuthLink(w http.ResponseWriter, r *http.Request) {
	if h.oidc == nil {
		h.oauthNotEnabled(w)
		return
	}
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var body oauthCallbackRequest
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	claims, ok := h.oauthExchange(w, r, body)
	if !ok {
		return
	}
	subject := strings.TrimSpace(claims.Subject)
	if subject == "" {
		writeError(w, http.StatusUnauthorized, "The identity provider's answer could not be verified")
		return
	}
	if bound, err := h.st.GetUserByOAuthID(subject); err == nil && bound.ID != auth.User.ID {
		writeError(w, http.StatusConflict, "That OAuth identity is already linked to another account")
		return
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusInternalServerError, "Could not read the account")
		return
	}
	if auth.User.OAuthID != subject {
		if err := h.st.SetUserOAuthID(auth.User.ID, subject); err != nil {
			writeError(w, http.StatusConflict, "Could not link that OAuth identity")
			return
		}
		h.authCache.clear()
	}
	user, err := h.st.GetUserByID(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not read the account")
		return
	}
	writeJSON(w, http.StatusOK, userAdminToDTO(user, h.userUsageBytes(user.ID)))
}

// handleOAuthUnlink removes the binding. It refuses to strand an account that
// would have no way in afterwards: with no password and no passkey, the OAuth
// identity is the only credential, and unlinking it would lock the owner out.
// An account with nothing linked is a successful no-op.
func (h *Handler) handleOAuthUnlink(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	if h.oidc == nil || auth.User.OAuthID == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	passkeys, err := h.st.ListPasskeys(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not read the account's sign-in methods")
		return
	}
	if auth.User.PasswordHash == "" && len(passkeys) == 0 {
		writeError(w, http.StatusBadRequest,
			"Set a password or register a passkey before unlinking: this account would have no way to sign in")
		return
	}
	if err := h.st.SetUserOAuthID(auth.User.ID, ""); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not unlink that OAuth identity")
		return
	}
	h.authCache.clear()
	user, err := h.st.GetUserByID(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not read the account")
		return
	}
	writeJSON(w, http.StatusOK, userAdminToDTO(user, h.userUsageBytes(user.ID)))
}

// handleOAuthMobileRedirect is the POST form: the app has already read the
// response, so there is nothing to hand back.
func (h *Handler) handleOAuthMobileRedirect(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

// handleOAuthMobileRedirectGet answers GET with the deep link the app registers.
// The query string is preserved: without the code and state the app cannot
// finish the flow, and the browser hop would have consumed the code for nothing.
func (h *Handler) handleOAuthMobileRedirectGet(w http.ResponseWriter, r *http.Request) {
	target := oauthMobileRedirectURI
	if raw := strings.TrimSpace(r.URL.RawQuery); raw != "" {
		target += "?" + raw
	}
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusFound)
}
