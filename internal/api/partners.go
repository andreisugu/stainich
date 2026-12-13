package api

import (
	"errors"
	"net/http"

	"github.com/andreisugu/stainich/internal/store"
)

func partnerToDTO(p *store.Partner) map[string]any {
	var changed any
	if p.ProfileChangedAt != nil {
		changed = p.ProfileChangedAt.UTC()
	}
	return map[string]any{
		"id":               p.UserID,
		"email":            p.Email,
		"name":             p.Name,
		"avatarColor":      p.AvatarColor,
		"profileImagePath": p.ProfileImagePath,
		"profileChangedAt": changed,
		"inTimeline":       p.InTimeline,
	}
}

// handleListPartners answers GET /partners.
func (h *Handler) handleListPartners(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	partners, err := h.st.ListPartners(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list partners")
		return
	}
	out := make([]map[string]any, 0, len(partners))
	for i := range partners {
		out = append(out, partnerToDTO(&partners[i]))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleAddPartner answers POST /partners and POST /partners/{id}.
func (h *Handler) handleAddPartner(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	partnerID := r.PathValue("id")
	if partnerID == "" {
		var body struct {
			SharedWithID string `json:"sharedWithId"`
		}
		if err := readJSON(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		partnerID = body.SharedWithID
	}
	partner, err := h.st.AddPartner(auth.User.ID, partnerID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusBadRequest, "shared user not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not share with that user")
		return
	}
	writeJSON(w, http.StatusCreated, partnerToDTO(partner))
}

// handleUpdatePartner answers PUT /partners/{id}: toggle inTimeline.
func (h *Handler) handleUpdatePartner(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var body struct {
		InTimeline *bool `json:"inTimeline"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	partnerID := r.PathValue("id")
	if body.InTimeline != nil {
		err := h.st.SetPartnerTimeline(auth.User.ID, partnerID, *body.InTimeline)
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "partner not found")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not update partner")
			return
		}
	} else {
		// Nothing to change: answer with the current state so the app can render.
		h.handleGetPartner(w, r)
		return
	}
	partners, err := h.st.ListPartners(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list partners")
		return
	}
	for i := range partners {
		if partners[i].UserID == partnerID {
			writeJSON(w, http.StatusOK, partnerToDTO(&partners[i]))
			return
		}
	}
	writeError(w, http.StatusNotFound, "partner not found")
}

// handleGetPartner answers PUT /partners/{id} without a body, returning the state.
func (h *Handler) handleGetPartner(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	partnerID := r.PathValue("id")
	partners, err := h.st.ListPartners(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list partners")
		return
	}
	for i := range partners {
		if partners[i].UserID == partnerID {
			writeJSON(w, http.StatusOK, partnerToDTO(&partners[i]))
			return
		}
	}
	writeError(w, http.StatusNotFound, "partner not found")
}

// handleRemovePartner answers DELETE /partners/{id}.
func (h *Handler) handleRemovePartner(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	err := h.st.RemovePartner(auth.User.ID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "partner not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not remove partner")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
