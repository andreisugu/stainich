package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/andreisugu/stainich/internal/store"
)

// handleGetMyAPIKey answers GET /api-keys/me: the key that authenticated this
// request. A session token has no key, which is a 400 rather than an empty object.
func (h *Handler) handleGetMyAPIKey(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	if auth.APIKey == nil {
		writeError(w, http.StatusBadRequest, "this request is not authenticated with an API key")
		return
	}
	writeJSON(w, http.StatusOK, apiKeyToDTO(auth.APIKey))
}

// handleGetAPIKey answers GET /api-keys/{id}.
func (h *Handler) handleGetAPIKey(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	key, err := h.st.GetAPIKey(auth.User.ID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "API key not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read API key")
		return
	}
	writeJSON(w, http.StatusOK, apiKeyToDTO(key))
}

// handleUpdateAPIKey answers PUT /api-keys/{id}: rename only.
func (h *Handler) handleUpdateAPIKey(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	name := strings.TrimSpace(body.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	key, err := h.st.RenameAPIKey(auth.User.ID, r.PathValue("id"), name)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "API key not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not update API key")
		return
	}
	// The cached caller carries the key as it was before the rename.
	h.authCache.clear()
	writeJSON(w, http.StatusOK, apiKeyToDTO(key))
}

// handleRotateAPIKey answers POST /api-keys/{id}/rotate: a fresh secret for the
// same key, so a leaked one can be replaced without reconfiguring the caller.
func (h *Handler) handleRotateAPIKey(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	secret, key, err := h.st.RotateAPIKey(auth.User.ID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "API key not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not rotate API key")
		return
	}
	// The old secret must stop authenticating as soon as the new one exists.
	h.authCache.clear()
	dto := apiKeyToDTO(key)
	dto["secret"] = secret
	writeJSON(w, http.StatusOK, dto)
}
