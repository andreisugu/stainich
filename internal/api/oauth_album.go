package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/andreisugu/stainich/internal/store"
)

// The album collaborator role. The OAuth flow itself lives in oauth.go.

func (h *Handler) handleOAuthBackchannelLogout(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleAlbumUserRole(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := r.PathValue("id")
	userID := r.PathValue("userId")
	var req struct {
		Role string `json:"role"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	role := strings.ToLower(strings.TrimSpace(req.Role))
	switch role {
	case "editor", "viewer", "owner":
	default:
		writeError(w, http.StatusBadRequest, "role must be owner, editor or viewer")
		return
	}
	if err := h.st.UpdateAlbumUserRole(auth.User.ID, id, userID, role); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "album or user not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not update album user")
		}
		return
	}
	dto, _, _, err := h.w5AlbumByID(id, true, auth)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read album")
		return
	}
	writeJSON(w, http.StatusOK, dto)
}
