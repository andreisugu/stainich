package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/andreisugu/stainich/internal/store"
)

// People curation: moving faces between people, deleting several people at once,
// and the sharing rows that let another user see one of them.

type w5PersonUserDTO struct {
	PersonID     string         `json:"personId"`
	SharedByID   string         `json:"sharedById"`
	SharedWithID string         `json:"sharedWithId"`
	Role         string         `json:"role"`
	SharedBy     map[string]any `json:"sharedBy"`
	SharedWith   map[string]any `json:"sharedWith"`
}

func (h *Handler) w5PersonUserDTO(row store.PersonUser, ownerID string) w5PersonUserDTO {
	shape := func(id string) map[string]any {
		user, err := h.st.GetUserByID(id)
		if err != nil {
			return map[string]any{"id": id}
		}
		return map[string]any{"id": user.ID, "name": user.Name, "email": user.Email}
	}
	return w5PersonUserDTO{
		PersonID:     row.PersonID,
		SharedByID:   ownerID,
		SharedWithID: row.UserID,
		Role:         row.Role,
		SharedBy:     shape(ownerID),
		SharedWith:   shape(row.UserID),
	}
}

func (h *Handler) handleReassignFaces(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		Data []struct {
			AssetID  string `json:"assetId"`
			PersonID string `json:"personId"`
		} `json:"data"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	items := make([]store.FaceReassign, 0, len(req.Data))
	for _, item := range req.Data {
		items = append(items, store.FaceReassign{AssetID: item.AssetID, PersonID: item.PersonID})
	}
	touched, err := h.st.ReassignFaces(auth.User.ID, r.PathValue("id"), items)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "person not found")
		} else {
			writeError(w, http.StatusBadRequest, "could not reassign faces")
		}
		return
	}
	out := make([]map[string]any, 0, len(touched))
	for _, id := range touched {
		person, err := h.st.GetPerson(auth.User.ID, id)
		if err != nil {
			continue
		}
		out = append(out, personToDTO(person))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleDeletePeople(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(req.IDs) == 0 {
		writeError(w, http.StatusBadRequest, "ids are required")
		return
	}
	if _, err := h.st.DeletePeople(auth.User.ID, req.IDs); err != nil {
		writeError(w, http.StatusInternalServerError, "could not delete people")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleListPersonUsers(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	rows, err := h.st.ListPersonUsers(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list person sharing")
		return
	}
	out := make([]w5PersonUserDTO, 0, len(rows))
	for _, row := range rows {
		out = append(out, h.w5PersonUserDTO(row, auth.User.ID))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleUpsertPersonUsers(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		PersonIDs     []string `json:"personIds"`
		SharedWithIDs []string `json:"sharedWithIds"`
		Role          string   `json:"role"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	role := strings.TrimSpace(req.Role)
	if role == "" {
		role = "viewer"
	}
	if _, err := h.st.UpsertPersonUsers(auth.User.ID, req.PersonIDs, req.SharedWithIDs, role); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "person not found")
		} else {
			writeError(w, http.StatusBadRequest, "could not share person")
		}
		return
	}
	h.handleListPersonUsers(w, r)
}

func (h *Handler) handleDeletePersonUsers(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		PersonIDs     []string `json:"personIds"`
		SharedWithIDs []string `json:"sharedWithIds"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if _, err := h.st.DeletePersonUsers(auth.User.ID, req.PersonIDs, req.SharedWithIDs); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "person not found")
		} else {
			writeError(w, http.StatusBadRequest, "could not revoke person sharing")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
