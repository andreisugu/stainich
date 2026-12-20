package api

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"

	"github.com/andreisugu/stainich/internal/store"
)

const (
	cookieAccessToken   = "immich_access_token"
	cookieAuthenticated = "immich_is_authenticated"
	cookieAuthType      = "immich_auth_type"

	headerDeviceType = "x-immich-device-type"
	headerDeviceOS   = "x-immich-device-os"
	headerAppVersion = "x-immich-app-version"

	defaultDeviceType = "Web"
	defaultDeviceOS   = "Unknown"
	defaultAppVersion = "Stainich"
)

// errUnauthorized is returned when no credential channel matched.
var errUnauthorized = errors.New("api: authentication required")

// authenticate resolves the caller across every Immich credential channel in
// priority order: bearer token, Immich token headers, access-token cookie,
// sessionKey query, API key, then shared-link key.
func (h *Handler) authenticate(r *http.Request) (*AuthContext, error) {
	if h.st == nil {
		return nil, errUnauthorized
	}

	if raw := bearerToken(r); raw != "" {
		if ac, err := h.authFromAccessToken(raw); err == nil {
			return ac, nil
		}
	}

	for _, name := range []string{"x-immich-user-token", "x-immich-session-token"} {
		if raw := strings.TrimSpace(r.Header.Get(name)); raw != "" {
			if ac, err := h.authFromAccessToken(raw); err == nil {
				return ac, nil
			}
		}
	}

	if c, err := r.Cookie(cookieAccessToken); err == nil {
		if raw := strings.TrimSpace(c.Value); raw != "" {
			if ac, err := h.authFromAccessToken(raw); err == nil {
				return ac, nil
			}
		}
	}

	if raw := strings.TrimSpace(r.URL.Query().Get("sessionKey")); raw != "" {
		if ac, err := h.authFromAccessToken(raw); err == nil {
			return ac, nil
		}
	}

	rawKey := strings.TrimSpace(r.Header.Get("x-api-key"))
	if rawKey == "" {
		rawKey = strings.TrimSpace(r.URL.Query().Get("apiKey"))
	}
	if rawKey != "" {
		if ac, err := h.authFromAPIKey(rawKey); err == nil {
			return ac, nil
		}
	}

	shareKey := strings.TrimSpace(r.Header.Get("x-immich-share-key"))
	if shareKey == "" {
		shareKey = strings.TrimSpace(r.URL.Query().Get("key"))
	}
	if shareKey != "" {
		if ac, err := h.authFromShareKey(shareKey, r); err == nil {
			return ac, nil
		}
	}

	return nil, errUnauthorized
}

// authFromAccessToken accepts either a session token or an API key, matching
// Immich's bearer-token handling. Resolved callers are cached briefly; every
// path that changes a session, a user, a PIN or an API key clears that cache.
func (h *Handler) authFromAccessToken(raw string) (*AuthContext, error) {
	if cached := h.authCache.get(raw); cached != nil {
		return cached, nil
	}
	if sess, user, err := h.st.LookupSession(raw); err == nil {
		auth := &AuthContext{User: user, Session: sess, RawToken: raw}
		h.authCache.put(raw, auth)
		return auth, nil
	}
	return h.authFromAPIKey(raw)
}

func (h *Handler) authFromAPIKey(raw string) (*AuthContext, error) {
	if cached := h.authCache.get(raw); cached != nil {
		return cached, nil
	}
	key, user, err := h.st.LookupAPIKey(raw)
	if err != nil {
		return nil, errUnauthorized
	}
	if user.DeletedAt != nil {
		return nil, errUnauthorized
	}
	auth := &AuthContext{User: user, APIKey: key, RawToken: raw}
	h.authCache.put(raw, auth)
	return auth, nil
}

func (h *Handler) authFromShareKey(key string, r *http.Request) (*AuthContext, error) {
	// The metadata loader answers the whole request — type, album, password,
	// expiry, download flags — without the link's asset list. A key on a public
	// thumbnail was reading every link row of the link's list to decide access,
	// which SharedLinkContainsAsset answers from the primary key.
	link, err := h.st.GetSharedLinkByKeyMeta(key)
	if err != nil {
		return nil, errUnauthorized
	}
	if link.ExpiresAt != nil && link.ExpiresAt.Before(time.Now().UTC()) {
		return nil, errUnauthorized
	}
	if link.Password != "" {
		supplied := strings.TrimSpace(r.URL.Query().Get("password"))
		if supplied == "" {
			supplied = strings.TrimSpace(r.Header.Get("x-immich-share-password"))
		}
		// The comparison is constant time so the response cannot be timed into
		// revealing how much of a guessed link password was right.
		if supplied == "" || subtle.ConstantTimeCompare([]byte(supplied), []byte(link.Password)) != 1 {
			return nil, errUnauthorized
		}
	}
	owner, err := h.st.GetUserByID(link.UserID)
	if err != nil {
		return nil, errUnauthorized
	}
	return &AuthContext{User: owner, SharedLink: link, RawToken: key}, nil
}

func bearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if auth == "" {
		return ""
	}
	if len(auth) >= 7 && strings.EqualFold(auth[:7], "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

// requireAuth returns the caller or writes a 401 and returns nil.
func (h *Handler) requireAuth(w http.ResponseWriter, r *http.Request) *AuthContext {
	auth, err := h.authenticate(r)
	if err != nil || auth == nil || auth.User == nil {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return nil
	}
	return auth
}

// requireUser is requireAuth plus a rejection of shared-link callers.
func (h *Handler) requireUser(w http.ResponseWriter, r *http.Request) *AuthContext {
	auth := h.requireAuth(w, r)
	if auth == nil {
		return nil
	}
	if auth.IsSharedLink() {
		writeError(w, http.StatusUnauthorized, "Authentication required")
		return nil
	}
	return auth
}

// requireAdmin is requireUser plus an admin check.
func (h *Handler) requireAdmin(w http.ResponseWriter, r *http.Request) *AuthContext {
	auth := h.requireUser(w, r)
	if auth == nil {
		return nil
	}
	if !auth.User.IsAdmin {
		writeError(w, http.StatusForbidden, "Forbidden")
		return nil
	}
	return auth
}

// ---- Login / logout ----

func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	if h.throttleAuth(w, r) {
		return
	}
	var body struct {
		Email      string `json:"email"`
		Password   string `json:"password"`
		DeviceType string `json:"deviceType"`
		DeviceOS   string `json:"deviceOS"`
		AppVersion string `json:"appVersion"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	user, err := h.st.AuthenticateUser(body.Email, body.Password)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "Incorrect email or password")
		return
	}
	if user.DeletedAt != nil {
		writeError(w, http.StatusUnauthorized, "Incorrect email or password")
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
	h.setAuthCookies(w, r, token, "password")

	writeJSON(w, http.StatusCreated, loginResponseBody(user, token))
}

// loginResponseBody is LoginResponseDto, shared by password login and passkey
// login so the two paths cannot drift into returning different session shapes.
func loginResponseBody(user *store.User, token string) map[string]any {
	return map[string]any{
		"accessToken":          token,
		"userId":               user.ID,
		"userEmail":            user.Email,
		"name":                 user.Name,
		"profileImagePath":     publicProfilePath(user),
		"isAdmin":              user.IsAdmin,
		"shouldChangePassword": user.ShouldChangePassword,
		"isOnboarded":          true,
	}
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	if auth, err := h.authenticate(r); err == nil && auth != nil {
		if auth.Session != nil {
			_ = h.st.DeleteSession(auth.Session.ID)
		} else if auth.RawToken != "" {
			_ = h.st.DeleteSessionByToken(auth.RawToken)
		}
	}
	h.authCache.clear()
	h.clearAuthCookies(w, r)
	writeJSON(w, http.StatusOK, map[string]any{
		"successful":  true,
		"redirectUri": "/auth/login",
	})
}

func (h *Handler) handleAdminSignUp(w http.ResponseWriter, r *http.Request) {
	count, err := h.st.CountUsers()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not read users")
		return
	}
	if count > 0 {
		writeError(w, http.StatusBadRequest, "The server has already been initialized")
		return
	}
	var body struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		Name     string `json:"name"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if strings.TrimSpace(body.Email) == "" || body.Password == "" {
		writeError(w, http.StatusBadRequest, "Email and password are required")
		return
	}
	user, err := h.st.CreateUser(body.Email, body.Name, body.Password, true, "")
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, userAdminToDTO(user, 0))
}

func (h *Handler) handleValidateToken(w http.ResponseWriter, r *http.Request) {
	if auth, err := h.authenticate(r); err != nil || auth == nil {
		writeError(w, http.StatusUnauthorized, "Invalid token")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"authStatus": true})
}

func (h *Handler) handleAuthStatus(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	pinSet := false
	if hash, err := h.st.GetUserPinHash(auth.User.ID); err == nil && hash != "" {
		pinSet = true
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"pinCode":    pinSet,
		"password":   auth.User.PasswordHash != "",
		"isElevated": auth.IsElevated(),
	})
}

// pinCodeRegex mirrors Immich's PinCodeSchema: exactly 6 digits.
var pinCodeRegex = regexp.MustCompile(`^\d{6}$`)

// verifyPinOrPassword checks the supplied PIN against the stored hash, or the
// account password when no PIN is set / a password is supplied instead.
func (h *Handler) verifyPinOrPassword(user *store.User, pinCode, password string) bool {
	if pinCode != "" {
		hash, err := h.st.GetUserPinHash(user.ID)
		if err != nil || hash == "" {
			return false
		}
		return bcrypt.CompareHashAndPassword([]byte(hash), []byte(pinCode)) == nil
	}
	if password != "" {
		return bcrypt.CompareHashAndPassword([]byte(user.PasswordHash), []byte(password)) == nil
	}
	return false
}

func hashPin(pin string) (string, error) {
	h, err := bcrypt.GenerateFromPassword([]byte(pin), 10)
	return string(h), err
}

// handlePinSetup implements POST /api/auth/pin-code (Immich PinCodeSetupDto).
func (h *Handler) handlePinSetup(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	if auth.Session == nil {
		writeError(w, http.StatusForbidden, "PIN codes require a session")
		return
	}
	var body struct {
		PinCode string `json:"pinCode"`
	}
	if err := readJSON(r, &body); err != nil || !pinCodeRegex.MatchString(body.PinCode) {
		writeError(w, http.StatusBadRequest, "pinCode must be exactly 6 digits")
		return
	}
	if hash, _ := h.st.GetUserPinHash(auth.User.ID); hash != "" {
		writeError(w, http.StatusBadRequest, "PIN code already set")
		return
	}
	hash, err := hashPin(body.PinCode)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not hash PIN")
		return
	}
	if err := h.st.SetUserPinHash(auth.User.ID, string(hash)); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not set PIN")
		return
	}
	// Elevation is decided through the PIN, so a caller cached before this
	// change must not answer for it.
	h.authCache.clear()
	w.WriteHeader(http.StatusNoContent)
}

// handlePinChange implements PUT /api/auth/pin-code (PinCodeChangeDto).
func (h *Handler) handlePinChange(w http.ResponseWriter, r *http.Request) {
	if h.throttleAuth(w, r) {
		return
	}
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	var body struct {
		PinCode    string `json:"pinCode"`
		Password   string `json:"password"`
		NewPinCode string `json:"newPinCode"`
	}
	if err := readJSON(r, &body); err != nil || !pinCodeRegex.MatchString(body.NewPinCode) {
		writeError(w, http.StatusBadRequest, "newPinCode must be exactly 6 digits")
		return
	}
	if !h.verifyPinOrPassword(auth.User, body.PinCode, body.Password) {
		writeError(w, http.StatusUnauthorized, "Invalid PIN or password")
		return
	}
	hash, err := hashPin(body.NewPinCode)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not hash PIN")
		return
	}
	if err := h.st.SetUserPinHash(auth.User.ID, string(hash)); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not set PIN")
		return
	}
	// Elevation is decided through the PIN, so a caller cached before this
	// change must not answer for it.
	h.authCache.clear()
	w.WriteHeader(http.StatusNoContent)
}

// handlePinReset implements DELETE /api/auth/pin-code (PinCodeResetDto): the
// account password (or current PIN) is required; pinCode optionally sets a
// new PIN, otherwise the PIN is cleared.
func (h *Handler) handlePinReset(w http.ResponseWriter, r *http.Request) {
	if h.throttleAuth(w, r) {
		return
	}
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	var body struct {
		PinCode  string `json:"pinCode"`
		Password string `json:"password"`
	}
	_ = readJSON(r, &body)
	// Resetting the PIN always requires the account password (the optional
	// pinCode field is the NEW pin, not a verifier).
	if body.Password == "" || bcrypt.CompareHashAndPassword([]byte(auth.User.PasswordHash), []byte(body.Password)) != nil {
		writeError(w, http.StatusUnauthorized, "Incorrect password")
		return
	}
	newHash := ""
	if body.PinCode != "" {
		if !pinCodeRegex.MatchString(body.PinCode) {
			writeError(w, http.StatusBadRequest, "pinCode must be exactly 6 digits")
			return
		}
		h, err := hashPin(body.PinCode)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Could not hash PIN")
			return
		}
		newHash = string(h)
	}
	if err := h.st.SetUserPinHash(auth.User.ID, newHash); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not reset PIN")
		return
	}
	h.authCache.clear()
	w.WriteHeader(http.StatusNoContent)
}

// handleSessionUnlock implements POST /api/auth/session/unlock
// (SessionUnlockDto): a correct PIN (or the account password) elevates the
// session so it can access locked assets.
func (h *Handler) handleSessionUnlock(w http.ResponseWriter, r *http.Request) {
	if h.throttleAuth(w, r) {
		return
	}
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	if auth.Session == nil {
		writeError(w, http.StatusForbidden, "Session unlock requires a session")
		return
	}
	var body struct {
		PinCode  string `json:"pinCode"`
		Password string `json:"password"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	hash, err := h.st.GetUserPinHash(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not load PIN state")
		return
	}
	if hash == "" && body.Password == "" {
		writeError(w, http.StatusBadRequest, "No PIN set; use the account password")
		return
	}
	if !h.verifyPinOrPassword(auth.User, body.PinCode, body.Password) {
		writeError(w, http.StatusUnauthorized, "Invalid PIN or password")
		return
	}
	if err := h.st.SetSessionElevated(auth.Session.ID, true); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not unlock session")
		return
	}
	// The cached caller still says the session is locked; the very next
	// thumbnail of a locked asset would be refused without this.
	h.authCache.clear()
	w.WriteHeader(http.StatusNoContent)
}

// handleSessionLock implements POST /api/auth/session/lock: revoke elevated
// access to locked assets for the current session.
func (h *Handler) handleSessionLock(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	if auth.Session != nil {
		if err := h.st.SetSessionElevated(auth.Session.ID, false); err != nil {
			writeError(w, http.StatusInternalServerError, "Could not lock session")
			return
		}
	}
	// Locking must take effect at once, including for a cached caller that was
	// elevated a moment ago.
	h.authCache.clear()
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleChangePassword(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	var body struct {
		Password           string `json:"password"`
		NewPassword        string `json:"newPassword"`
		InvalidateSessions bool   `json:"invalidateSessions"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if body.Password == "" || body.NewPassword == "" {
		writeError(w, http.StatusBadRequest, "Password must not be empty")
		return
	}
	if len(body.NewPassword) < 8 {
		writeError(w, http.StatusBadRequest, "New password must be at least 8 characters")
		return
	}
	if _, err := h.st.AuthenticateUser(auth.User.Email, body.Password); err != nil {
		writeError(w, http.StatusUnauthorized, "Incorrect password")
		return
	}
	if err := h.st.UpdateUserPassword(auth.User.ID, body.NewPassword); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not update password")
		return
	}
	// Cached callers hold the previous password hash and every session this
	// call is about to drop, so the cache goes before the response.
	h.authCache.clear()

	user, err := h.st.GetUserByID(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not load user")
		return
	}
	if body.InvalidateSessions {
		keep := ""
		if auth.Session != nil {
			keep = auth.Session.ID
		}
		if sessions, err := h.st.ListSessions(user.ID); err == nil {
			for _, s := range sessions {
				if s.ID != keep {
					_ = h.st.DeleteSession(s.ID)
				}
			}
		}
	}
	writeJSON(w, http.StatusOK, userAdminToDTO(user, h.userUsageBytes(user.ID)))
}

// ---- Sessions ----

func (h *Handler) handleListSessions(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	sessions, err := h.st.ListSessions(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not list sessions")
		return
	}
	current := ""
	if auth.Session != nil {
		current = auth.Session.ID
	}
	out := make([]map[string]any, 0, len(sessions))
	for i := range sessions {
		out = append(out, sessionToDTO(&sessions[i], current))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleDeleteAllSessions(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	keep := ""
	if auth.Session != nil {
		keep = auth.Session.ID
	}
	sessions, err := h.st.ListSessions(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not list sessions")
		return
	}
	for _, s := range sessions {
		if s.ID != keep {
			_ = h.st.DeleteSession(s.ID)
		}
	}
	h.authCache.clear()
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	id := r.PathValue("id")
	sessions, err := h.st.ListSessions(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not list sessions")
		return
	}
	for _, s := range sessions {
		if s.ID == id {
			if err := h.st.DeleteSession(id); err != nil {
				writeError(w, http.StatusNotFound, "Session not found")
				return
			}
			// A deleted session must stop authenticating on its next request,
			// not when its cache entry expires.
			h.authCache.clear()
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	writeError(w, http.StatusNotFound, "Session not found")
}

// w5UserSession returns one of the caller's own sessions, or (nil, nil) when the
// id is not theirs. A user keeps a handful of sessions, so the list is the
// lookup; anything else would need a new query for the same answer.
func (h *Handler) w5UserSession(userID, id string) (*store.Session, error) {
	sessions, err := h.st.ListSessions(userID)
	if err != nil {
		return nil, err
	}
	for i := range sessions {
		if sessions[i].ID == id {
			return &sessions[i], nil
		}
	}
	return nil, nil
}

type w5SessionCreateRequest struct {
	// Duration is part of the casting DTO. Stainich sessions do not expire, so it
	// is accepted and ignored rather than stored and misreported as an expiry.
	Duration   *int   `json:"duration"`
	DeviceType string `json:"deviceType"`
	DeviceOS   string `json:"deviceOS"`
}

type w5SessionUpdateRequest struct {
	IsPendingSyncReset *bool `json:"isPendingSyncReset"`
}

// handleCreateSession answers POST /api/sessions: a child session, used by the
// app to hand a television its own credential. Immich refuses this for API-key
// callers and so do we, because the answer is a bearer token.
func (h *Handler) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	if auth.Session == nil {
		writeError(w, http.StatusBadRequest, "This endpoint can only be used with a session token")
		return
	}
	var req w5SessionCreateRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	token, session, err := h.st.CreateSession(auth.User.ID, req.DeviceType, req.DeviceOS, "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not create session")
		return
	}
	dto := sessionToDTO(session, auth.Session.ID)
	dto["token"] = token
	writeJSON(w, http.StatusCreated, dto)
}

// handleUpdateSession answers PUT /api/sessions/{id}. The only field the spec
// allows is isPendingSyncReset, which is stored as sent: true marks the session
// so its next sync is a full re-send, false clears the mark.
func (h *Handler) handleUpdateSession(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req w5SessionUpdateRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.IsPendingSyncReset == nil {
		writeError(w, http.StatusBadRequest, "No fields to update")
		return
	}
	session, err := h.w5UserSession(auth.User.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not list sessions")
		return
	}
	if session == nil {
		writeError(w, http.StatusNotFound, "Session not found")
		return
	}
	if err := h.st.SetSessionPendingSyncReset(session.ID, *req.IsPendingSyncReset); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not update session")
		return
	}
	session.IsPendingSync = *req.IsPendingSyncReset
	current := ""
	if auth.Session != nil {
		current = auth.Session.ID
	}
	writeJSON(w, http.StatusOK, sessionToDTO(session, current))
}

// handleLockSession answers POST /api/sessions/{id}/lock. Immich clears the PIN
// expiry on that session; Stainich has no expiry column, and the equivalent act
// is dropping the elevation that /auth/session/unlock granted.
func (h *Handler) handleLockSession(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	session, err := h.w5UserSession(auth.User.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not list sessions")
		return
	}
	if session == nil {
		writeError(w, http.StatusNotFound, "Session not found")
		return
	}
	if err := h.st.SetSessionElevated(session.ID, false); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not lock session")
		return
	}
	h.authCache.clear()
	w.WriteHeader(http.StatusNoContent)
}

func sessionToDTO(s *store.Session, currentID string) map[string]any {
	return map[string]any{
		"id":                 s.ID,
		"current":            s.ID == currentID,
		"deviceType":         s.DeviceType,
		"deviceOS":           s.DeviceOS,
		"appVersion":         s.AppVersion,
		"isPendingSyncReset": s.IsPendingSync,
		"createdAt":          isoTime(s.CreatedAt),
		"updatedAt":          isoTime(s.UpdatedAt),
	}
}

// ---- API keys ----

func (h *Handler) handleListAPIKeys(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	keys, err := h.st.ListAPIKeys(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not list API keys")
		return
	}
	out := make([]map[string]any, 0, len(keys))
	for i := range keys {
		out = append(out, apiKeyToDTO(&keys[i]))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleCreateAPIKey(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	var body struct {
		Name        string   `json:"name"`
		Permissions []string `json:"permissions"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if strings.TrimSpace(body.Name) == "" {
		writeError(w, http.StatusBadRequest, "Name is required")
		return
	}
	secret, key, err := h.st.CreateAPIKey(auth.User.ID, body.Name, body.Permissions)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	dto := apiKeyToDTO(key)
	dto["secret"] = secret
	writeJSON(w, http.StatusCreated, dto)
}

func (h *Handler) handleDeleteAPIKey(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	if err := h.st.DeleteAPIKey(auth.User.ID, r.PathValue("id")); err != nil {
		writeError(w, http.StatusNotFound, "API key not found")
		return
	}
	// A deleted key must stop authenticating at once.
	h.authCache.clear()
	w.WriteHeader(http.StatusNoContent)
}

func apiKeyToDTO(k *store.APIKey) map[string]any {
	return map[string]any{
		"id":        k.ID,
		"name":      k.Name,
		"createdAt": isoTime(k.CreatedAt),
		"updatedAt": isoTime(k.UpdatedAt),
	}
}

// ---- cookies ----

func (h *Handler) setAuthCookies(w http.ResponseWriter, r *http.Request, token, authType string) {
	secure := h.isHTTPS(r)
	http.SetCookie(w, &http.Cookie{
		Name:     cookieAccessToken,
		Value:    token,
		Path:     "/",
		MaxAge:   30 * 24 * 60 * 60,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     cookieAuthenticated,
		Value:    "true",
		Path:     "/",
		MaxAge:   30 * 24 * 60 * 60,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     cookieAuthType,
		Value:    authType,
		Path:     "/",
		MaxAge:   30 * 24 * 60 * 60,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
	})
}

func (h *Handler) clearAuthCookies(w http.ResponseWriter, r *http.Request) {
	secure := h.isHTTPS(r)
	for _, name := range []string{cookieAccessToken, cookieAuthenticated, cookieAuthType} {
		http.SetCookie(w, &http.Cookie{
			Name:     name,
			Value:    "",
			Path:     "/",
			MaxAge:   -1,
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
			Secure:   secure,
		})
	}
}

func pickNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}
