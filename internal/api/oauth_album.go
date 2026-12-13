package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/andreisugu/stainich/internal/store"
)

// The OAuth surface and the album collaborator role. This server has no OAuth
// provider and no oauth_id column, so the endpoints that would exchange a token
// answer honestly instead of pretending, while the two that only need to say
// "nothing is linked" succeed.

func (h *Handler) handleOAuthNotEnabled(w http.ResponseWriter, r *http.Request) {
	writeError(w, http.StatusBadRequest, "OAuth is not enabled")
}

// handleOAuthMobileRedirect answers GET with the deep link the app registers; the
// POST form already existed and answers 204.
func (h *Handler) handleOAuthMobileRedirectGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Location", "app.immich:///oauth-callback")
	w.WriteHeader(http.StatusFound)
}

func (h *Handler) handleOAuthUnlink(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	// Nothing is ever linked here, so unlinking is a no-op that reports success.
	w.WriteHeader(http.StatusNoContent)
}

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
