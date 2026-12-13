package api

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/andreisugu/stainich/internal/passkey"
	"github.com/andreisugu/stainich/internal/store"
)

// passkeyDTO is PasskeyResponseDto: what the app renders in the security list.
// credentialId is the base64url handle, which is also the id a browser sends back
// on an assertion, so the client never has to re-derive it.
type passkeyDTO struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	UserID       string `json:"userId"`
	CredentialID string `json:"credentialId"`
	CreatedAt    string `json:"createdAt"`
	UpdatedAt    string `json:"updatedAt"`
}

func toPasskeyDTO(p *store.Passkey) passkeyDTO {
	return passkeyDTO{
		ID:           p.ID,
		Name:         p.Name,
		UserID:       p.UserID,
		CredentialID: p.CredentialID,
		CreatedAt:    isoTime(p.CreatedAt),
		UpdatedAt:    isoTime(p.UpdatedAt),
	}
}

// passkeyDefaultName is what a credential is called when the client sends no
// name, which the browser's own passkey UI does not prompt for.
const passkeyDefaultName = "Passkey"

// ---- Relying-party configuration ----

// passkeyConfig derives the relying party for one request. The RP ID is the host
// the browser sees, taken from public_url when it is configured and from the Host
// header otherwise, because a passkey is bound to that hostname for good. The
// allowed origins are this request's own origin, the configured public_url origin
// and the configured allowlist; never a wildcard, since an origin is exactly what
// WebAuthn uses to decide whether a page may use a credential.
func (h *Handler) passkeyConfig(r *http.Request) (passkey.RPConfig, bool) {
	if r == nil {
		return passkey.RPConfig{}, false
	}
	publicURL := ""
	if h.cfg != nil {
		publicURL = h.cfg.PublicURL
	}
	rpID := passkey.RPIDFromURL(publicURL, r.Host)
	if rpID == "" {
		return passkey.RPConfig{}, false
	}

	origins := make([]string, 0, len(h.allowedOrigins)+2)
	seen := make(map[string]bool, len(h.allowedOrigins)+2)
	add := func(raw string) {
		if origin, ok := passkeyOrigin(raw); ok && !seen[origin] {
			seen[origin] = true
			origins = append(origins, origin)
		}
	}
	scheme := "http"
	if h.isHTTPS(r) {
		scheme = "https"
	}
	if host := strings.TrimSpace(r.Host); host != "" {
		add(scheme + "://" + host)
	}
	add(publicURL)
	for origin := range h.allowedOrigins {
		add(origin)
	}
	if len(origins) == 0 {
		return passkey.RPConfig{}, false
	}
	return passkey.RPConfig{
		RPID:           rpID,
		RPName:         "Stainich",
		AllowedOrigins: origins,
	}, true
}

// passkeyOrigin normalises a scheme://host[:port] candidate and rejects anything
// that is not one: a bare host, a path or a wildcard would silently widen what
// the browser allows instead of narrowing it.
func passkeyOrigin(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.Contains(trimmed, "*") {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", false
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Host), true
}

// ---- Helpers ----

func passkeyB64URL(raw []byte) string {
	return base64.RawURLEncoding.EncodeToString(raw)
}

// passkeyChallengeFromClientData reads the challenge a browser signed. The value
// is the base64url string the server issued, and it is the key the challenge
// store is asked to consume, so a response cannot name a challenge this process
// never minted.
func passkeyChallengeFromClientData(raw string) (string, bool) {
	decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	var data struct {
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(decoded, &data); err != nil {
		return "", false
	}
	challenge := strings.TrimSpace(data.Challenge)
	return challenge, challenge != ""
}

// writePasskeyVerificationError maps a verifier failure to a status. A malformed
// or unsupported response is the client's mistake; everything else means the
// credential did not prove what it claimed, which is a 401 and deliberately says
// nothing about which check failed.
func writePasskeyVerificationError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, passkey.ErrMalformed),
		errors.Is(err, passkey.ErrClientDataType),
		errors.Is(err, passkey.ErrConfig),
		errors.Is(err, passkey.ErrPublicKey),
		errors.Is(err, passkey.ErrUnsupportedAlgorithm):
		writeError(w, http.StatusBadRequest, "The passkey response is not valid")
	default:
		writeError(w, http.StatusUnauthorized, "The passkey could not be verified")
	}
}

// ---- List / get / rename / delete ----

func (h *Handler) handleListPasskeys(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	keys, err := h.st.ListPasskeys(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not read passkeys")
		return
	}
	out := make([]passkeyDTO, 0, len(keys))
	for i := range keys {
		out = append(out, toPasskeyDTO(&keys[i]))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleGetPasskey(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	p, err := h.st.GetPasskey(auth.User.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "Passkey not found")
		return
	}
	writeJSON(w, http.StatusOK, toPasskeyDTO(p))
}

func (h *Handler) handleUpdatePasskey(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "A passkey name is required")
		return
	}
	p, err := h.st.UpdatePasskeyName(auth.User.ID, r.PathValue("id"), name)
	if err != nil {
		writeError(w, http.StatusNotFound, "Passkey not found")
		return
	}
	writeJSON(w, http.StatusOK, toPasskeyDTO(p))
}

func (h *Handler) handleDeletePasskey(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	if err := h.st.DeletePasskey(auth.User.ID, r.PathValue("id")); err != nil {
		writeError(w, http.StatusNotFound, "Passkey not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- Registration ----

// handlePasskeyRegistrationStart issues a create() challenge and the option
// object a browser feeds straight into navigator.credentials.create.
func (h *Handler) handlePasskeyRegistrationStart(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	cfg, ok := h.passkeyConfig(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "This server has no host name to bind a passkey to")
		return
	}
	existing, err := h.st.ListPasskeys(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not read passkeys")
		return
	}
	challenge, err := h.passkeyChallenges.Issue(auth.User.ID, passkey.ChallengeKindRegistration)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not start the ceremony")
		return
	}

	// excludeCredentials keeps the same authenticator from registering twice,
	// which the browser reports as InvalidStateError before any bytes are signed.
	exclude := make([]map[string]any, 0, len(existing))
	for _, p := range existing {
		entry := map[string]any{"type": "public-key", "id": p.CredentialID}
		if len(p.Transports) > 0 {
			entry["transports"] = p.Transports
		}
		exclude = append(exclude, entry)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"challenge": challenge,
		"rp": map[string]any{
			"id":   cfg.RPID,
			"name": cfg.RPName,
		},
		"user": map[string]any{
			// The user handle is an opaque byte string the authenticator stores:
			// the account id, base64url encoded, and nothing that identifies the
			// account to anyone else.
			"id":          passkeyB64URL([]byte(auth.User.ID)),
			"name":        auth.User.Email,
			"displayName": auth.User.Name,
		},
		"pubKeyCredParams": []map[string]any{
			{"type": "public-key", "alg": passkey.AlgES256},
			{"type": "public-key", "alg": passkey.AlgRS256},
			{"type": "public-key", "alg": passkey.AlgEdDSA},
		},
		"excludeCredentials": exclude,
		"authenticatorSelection": map[string]any{
			"residentKey":      "preferred",
			"userVerification": "preferred",
		},
		"attestation": "none",
		"timeout":     120000,
	})
}

// handlePasskeyRegistrationFinish verifies a create() response and stores the
// credential. Both the Immich shape (flat) and the standard WebAuthn JSON shape
// (nested under "response") are accepted, because the app and the browser send
// different ones.
func (h *Handler) handlePasskeyRegistrationFinish(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	var body struct {
		Name              string   `json:"name"`
		ID                string   `json:"id"`
		RawID             string   `json:"rawId"`
		ClientDataJSON    string   `json:"clientDataJSON"`
		AttestationObject string   `json:"attestationObject"`
		Transports        []string `json:"transports"`
		Response          *struct {
			ClientDataJSON    string   `json:"clientDataJSON"`
			AttestationObject string   `json:"attestationObject"`
			Transports        []string `json:"transports"`
		} `json:"response"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	clientDataJSON := strings.TrimSpace(body.ClientDataJSON)
	attestationObject := strings.TrimSpace(body.AttestationObject)
	transports := body.Transports
	if body.Response != nil {
		if clientDataJSON == "" {
			clientDataJSON = strings.TrimSpace(body.Response.ClientDataJSON)
		}
		if attestationObject == "" {
			attestationObject = strings.TrimSpace(body.Response.AttestationObject)
		}
		if len(transports) == 0 {
			transports = body.Response.Transports
		}
	}
	credentialID := strings.TrimSpace(body.ID)
	if credentialID == "" {
		credentialID = strings.TrimSpace(body.RawID)
	}
	if clientDataJSON == "" || attestationObject == "" {
		writeError(w, http.StatusBadRequest, "The passkey response is not valid")
		return
	}

	challenge, ok := passkeyChallengeFromClientData(clientDataJSON)
	if !ok {
		writeError(w, http.StatusBadRequest, "The passkey response is not valid")
		return
	}
	// Consume before verifying: the challenge is good for one attempt whatever
	// the outcome, so a failed ceremony cannot be replayed into a second one.
	record, ok := h.passkeyChallenges.Consume(challenge, passkey.ChallengeKindRegistration)
	if !ok || record.UserID != auth.User.ID {
		writeError(w, http.StatusUnauthorized, "The passkey could not be verified")
		return
	}
	cfg, ok := h.passkeyConfig(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "This server has no host name to bind a passkey to")
		return
	}
	cred, err := passkey.VerifyRegistration(cfg, challenge, passkey.RegistrationResponse{
		ID:                credentialID,
		ClientDataJSON:    clientDataJSON,
		AttestationObject: attestationObject,
		Transports:        transports,
	})
	if err != nil {
		writePasskeyVerificationError(w, err)
		return
	}

	name := strings.TrimSpace(body.Name)
	if name == "" {
		name = passkeyDefaultName
	}
	p := &store.Passkey{
		UserID:         auth.User.ID,
		Name:           name,
		CredentialID:   passkeyB64URL(cred.ID),
		PublicKey:      cred.PublicKeyCOSE,
		SignCount:      cred.SignCount,
		Transports:     cred.Transports,
		BackupEligible: cred.BackupEligible,
		BackupState:    cred.BackupState,
	}
	// One credential id may exist once: a second row for the same handle would
	// make an assertion ambiguous, so the duplicate is answered as a client error
	// rather than as a storage failure.
	if _, err := h.st.GetPasskeyByCredentialID(p.CredentialID); err == nil {
		writeError(w, http.StatusBadRequest, "This passkey is already registered")
		return
	}
	if err := h.st.CreatePasskey(p); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not store the passkey")
		return
	}
	writeJSON(w, http.StatusCreated, toPasskeyDTO(p))
}

// ---- Authentication ----

// handlePasskeyAuthenticationStart issues a get() challenge. It is unauthenticated
// and therefore rate limited exactly like password login: one attempt per request
// against the same per-IP bucket. An optional email narrows allowCredentials; a
// miss answers the empty list an unknown email would, so the response cannot be
// used to test whether an account exists.
func (h *Handler) handlePasskeyAuthenticationStart(w http.ResponseWriter, r *http.Request) {
	if h.throttleAuth(w, r) {
		return
	}
	cfg, ok := h.passkeyConfig(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "This server has no host name to bind a passkey to")
		return
	}
	var body struct {
		Email string `json:"email"`
	}
	// An empty body is legal here: a discoverable-credential prompt needs no
	// account name at all.
	_ = readJSON(r, &body)

	allow := make([]map[string]any, 0, 4)
	if email := strings.ToLower(strings.TrimSpace(body.Email)); email != "" {
		if user, err := h.st.GetUserByEmail(email); err == nil && user != nil && user.DeletedAt == nil {
			if keys, err := h.st.ListPasskeys(user.ID); err == nil {
				for _, p := range keys {
					entry := map[string]any{"type": "public-key", "id": p.CredentialID}
					if len(p.Transports) > 0 {
						entry["transports"] = p.Transports
					}
					allow = append(allow, entry)
				}
			}
		}
	}

	challenge, err := h.passkeyChallenges.Issue("", passkey.ChallengeKindAuthentication)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not start the ceremony")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"challenge":        challenge,
		"rpId":             cfg.RPID,
		"allowCredentials": allow,
		"userVerification": "preferred",
		"timeout":          120000,
	})
}

// handlePasskeyAuthenticationFinish verifies a get() assertion and, on success,
// opens the same session a password login would. It is rate limited for the same
// reason the start handler is: this is the endpoint an attacker would hammer.
func (h *Handler) handlePasskeyAuthenticationFinish(w http.ResponseWriter, r *http.Request) {
	if h.throttleAuth(w, r) {
		return
	}
	var body struct {
		ID                string `json:"id"`
		RawID             string `json:"rawId"`
		ClientDataJSON    string `json:"clientDataJSON"`
		AuthenticatorData string `json:"authenticatorData"`
		Signature         string `json:"signature"`
		UserHandle        string `json:"userHandle"`
		Response          *struct {
			ClientDataJSON    string `json:"clientDataJSON"`
			AuthenticatorData string `json:"authenticatorData"`
			Signature         string `json:"signature"`
			UserHandle        string `json:"userHandle"`
		} `json:"response"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	clientDataJSON := strings.TrimSpace(body.ClientDataJSON)
	authenticatorData := strings.TrimSpace(body.AuthenticatorData)
	signature := strings.TrimSpace(body.Signature)
	userHandle := strings.TrimSpace(body.UserHandle)
	if body.Response != nil {
		if clientDataJSON == "" {
			clientDataJSON = strings.TrimSpace(body.Response.ClientDataJSON)
		}
		if authenticatorData == "" {
			authenticatorData = strings.TrimSpace(body.Response.AuthenticatorData)
		}
		if signature == "" {
			signature = strings.TrimSpace(body.Response.Signature)
		}
		if userHandle == "" {
			userHandle = strings.TrimSpace(body.Response.UserHandle)
		}
	}
	credentialID := strings.TrimSpace(body.ID)
	if credentialID == "" {
		credentialID = strings.TrimSpace(body.RawID)
	}
	if credentialID == "" || clientDataJSON == "" || authenticatorData == "" || signature == "" {
		writeError(w, http.StatusBadRequest, "The passkey response is not valid")
		return
	}

	challenge, ok := passkeyChallengeFromClientData(clientDataJSON)
	if !ok {
		writeError(w, http.StatusBadRequest, "The passkey response is not valid")
		return
	}
	if _, ok := h.passkeyChallenges.Consume(challenge, passkey.ChallengeKindAuthentication); !ok {
		writeError(w, http.StatusUnauthorized, "The passkey could not be verified")
		return
	}

	stored, err := h.st.GetPasskeyByCredentialID(credentialID)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "The passkey could not be verified")
		return
	}
	user, err := h.st.GetUserByID(stored.UserID)
	if err != nil || user == nil || user.DeletedAt != nil {
		writeError(w, http.StatusUnauthorized, "The passkey could not be verified")
		return
	}
	cfg, ok := h.passkeyConfig(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "This server has no host name to bind a passkey to")
		return
	}
	signCount, err := passkey.VerifyAssertion(cfg, challenge, passkey.Credential{
		ID:            mustB64URLDecode(stored.CredentialID),
		PublicKeyCOSE: stored.PublicKey,
		SignCount:     stored.SignCount,
	}, passkey.AssertionResponse{
		ID:                credentialID,
		ClientDataJSON:    clientDataJSON,
		AuthenticatorData: authenticatorData,
		Signature:         signature,
		UserHandle:        userHandle,
	})
	if err != nil {
		writePasskeyVerificationError(w, err)
		return
	}
	if signCount != stored.SignCount {
		if err := h.st.UpdatePasskeySignCount(stored.ID, signCount); err != nil {
			writeError(w, http.StatusInternalServerError, "Could not record the sign count")
			return
		}
	}

	deviceType := pickNonEmpty(r.Header.Get(headerDeviceType), defaultDeviceType)
	deviceOS := pickNonEmpty(r.Header.Get(headerDeviceOS), defaultDeviceOS)
	appVersion := pickNonEmpty(r.Header.Get(headerAppVersion), defaultAppVersion)
	token, _, err := h.st.CreateSession(user.ID, deviceType, deviceOS, appVersion)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not create session")
		return
	}
	h.setAuthCookies(w, r, token, "password")

	writeJSON(w, http.StatusOK, loginResponseBody(user, token))
}

// mustB64URLDecode decodes a stored credential id. The value was written by this
// server from raw bytes, so a failure means the row is corrupt; an empty result
// makes the verifier reject the assertion rather than match anything.
func mustB64URLDecode(value string) []byte {
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		return nil
	}
	return raw
}
