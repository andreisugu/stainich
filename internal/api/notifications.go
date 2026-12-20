package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/andreisugu/stainich/internal/store"
)

// handleAppriseTags reports the server-side Apprise tag configuration. The
// current server has no Apprise relay configured, so the v4 client receives an
// explicit disabled response rather than a missing route or a null tag list.
func (h *Handler) handleAppriseTags(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireUser(w, r); auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "tags": []any{}})
}

func notificationToDTO(n *store.Notification) map[string]any {
	var data any = map[string]any{}
	if n.Data != "" {
		if err := json.Unmarshal([]byte(n.Data), &data); err != nil {
			data = map[string]any{}
		}
	}
	var readAt any
	if n.ReadAt != nil {
		readAt = n.ReadAt.UTC()
	}
	return map[string]any{
		"id":          n.ID,
		"level":       n.Level,
		"type":        n.Type,
		"title":       n.Title,
		"description": n.Description,
		"data":        data,
		"readAt":      readAt,
		"createdAt":   n.CreatedAt.UTC(),
	}
}

// handleListNotifications answers GET /notifications.
func (h *Handler) handleListNotifications(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	notes, err := h.st.ListNotifications(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list notifications")
		return
	}
	out := make([]map[string]any, 0, len(notes))
	for i := range notes {
		out = append(out, notificationToDTO(&notes[i]))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleGetNotification answers GET /notifications/{id}.
func (h *Handler) handleGetNotification(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	note, err := h.st.GetNotification(auth.User.ID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "notification not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read notification")
		return
	}
	writeJSON(w, http.StatusOK, notificationToDTO(note))
}

// handleUpdateNotifications answers PUT /notifications and PUT /notifications/{id}:
// mark them read. An empty id list means "all".
func (h *Handler) handleUpdateNotifications(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	ids := []string{}
	if pathID := r.PathValue("id"); pathID != "" {
		ids = append(ids, pathID)
	} else {
		var body struct {
			IDs []string `json:"ids"`
		}
		if err := readJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		ids = body.IDs
	}
	if _, err := h.st.MarkNotificationsRead(auth.User.ID, ids); err != nil {
		writeError(w, http.StatusInternalServerError, "could not mark notifications read")
		return
	}
	notes, err := h.st.ListNotifications(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list notifications")
		return
	}
	out := make([]map[string]any, 0, len(notes))
	for i := range notes {
		out = append(out, notificationToDTO(&notes[i]))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleDeleteNotifications answers DELETE /notifications and /notifications/{id}.
func (h *Handler) handleDeleteNotifications(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	ids := []string{}
	if pathID := r.PathValue("id"); pathID != "" {
		ids = append(ids, pathID)
	} else if r.ContentLength > 0 {
		var body struct {
			IDs []string `json:"ids"`
		}
		if err := readJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		ids = body.IDs
	}
	removed, err := h.st.DeleteNotifications(auth.User.ID, ids)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not delete notifications")
		return
	}
	if r.PathValue("id") != "" && removed == 0 {
		writeError(w, http.StatusNotFound, "notification not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
