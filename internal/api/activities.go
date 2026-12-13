package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/andreisugu/stainich/internal/store"
)

// activityToDTO renders one comment or like with the user who wrote it, which is
// what the album activity feed shows.
func (h *Handler) activityToDTO(a *store.Activity) map[string]any {
	user := map[string]any{}
	if u, err := h.st.GetUserByID(a.UserID); err == nil && u != nil {
		user = map[string]any{
			"id":               u.ID,
			"email":            u.Email,
			"name":             u.Name,
			"avatarColor":      u.AvatarColor,
			"profileImagePath": u.ProfileImagePath,
		}
	}
	var albumID, assetID any
	if a.AlbumID != nil {
		albumID = *a.AlbumID
	}
	if a.AssetID != nil {
		assetID = *a.AssetID
	}
	return map[string]any{
		"id":        a.ID,
		"albumId":   albumID,
		"assetId":   assetID,
		"type":      a.Type,
		"comment":   a.Comment,
		"user":      user,
		"createdAt": a.CreatedAt.UTC(),
		"updatedAt": a.UpdatedAt.UTC(),
	}
}

// handleListActivities answers GET /activities for an album or a single asset.
func (h *Handler) handleListActivities(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	query := r.URL.Query()
	limit, _ := strconv.Atoi(query.Get("size"))
	items, err := h.st.ListActivities(query.Get("albumId"), query.Get("assetId"), query.Get("type"), limit)
	if err != nil {
		writeError(w, http.StatusBadRequest, "albumId or assetId is required")
		return
	}
	out := make([]map[string]any, 0, len(items))
	for i := range items {
		out = append(out, h.activityToDTO(&items[i]))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCreateActivity answers POST /activities: a comment or a like.
func (h *Handler) handleCreateActivity(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var body struct {
		AlbumID string `json:"albumId"`
		AssetID string `json:"assetId"`
		Type    string `json:"type"`
		Comment string `json:"comment"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if body.Type == "" {
		body.Type = "comment"
	}
	activity, err := h.st.AddActivity(auth.User.ID, body.AlbumID, body.AssetID, body.Type, body.Comment)
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not record that activity")
		return
	}
	writeJSON(w, http.StatusCreated, h.activityToDTO(activity))
}

// handleDeleteActivity answers DELETE /activities/{id}.
func (h *Handler) handleDeleteActivity(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	err := h.st.DeleteActivity(auth.User.ID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "activity not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not delete activity")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleActivityStatistics answers GET /activities/statistics.
func (h *Handler) handleActivityStatistics(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	albumID := r.URL.Query().Get("albumId")
	if albumID == "" {
		writeError(w, http.StatusBadRequest, "albumId is required")
		return
	}
	comments, likes, err := h.st.ActivityStatistics(albumID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read activity statistics")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"comments": comments, "likes": likes})
}
