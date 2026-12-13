package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/andreisugu/stainich/internal/store"
)

// Faces the app draws and edits, and the non-destructive edit list per asset.

func (h *Handler) w5FaceDTO(face *store.AssetFace, auth *AuthContext) map[string]any {
	var person any
	if face.PersonID != nil && *face.PersonID != "" {
		if p, err := h.st.GetPerson(auth.User.ID, *face.PersonID); err == nil {
			person = personToDTO(p)
		}
	}
	return map[string]any{
		"id":            face.ID,
		"imageWidth":    face.ImageWidth,
		"imageHeight":   face.ImageHeight,
		"boundingBoxX1": face.BoundingBoxX1,
		"boundingBoxY1": face.BoundingBoxY1,
		"boundingBoxX2": face.BoundingBoxX2,
		"boundingBoxY2": face.BoundingBoxY2,
		"sourceType":    face.SourceType,
		"person":        person,
	}
}

func (h *Handler) handleListFaces(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	assetID := r.URL.Query().Get("assetId")
	if assetID == "" {
		writeError(w, http.StatusBadRequest, "assetId is required")
		return
	}
	faces, err := h.st.ListAssetFaces(auth.User.ID, assetID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "asset not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not list faces")
		}
		return
	}
	out := make([]map[string]any, 0, len(faces))
	for i := range faces {
		out = append(out, h.w5FaceDTO(&faces[i], auth))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleCreateFace(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		AssetID     string  `json:"assetId"`
		PersonID    *string `json:"personId"`
		X           int     `json:"x"`
		Y           int     `json:"y"`
		Width       int     `json:"width"`
		Height      int     `json:"height"`
		ImageWidth  int     `json:"imageWidth"`
		ImageHeight int     `json:"imageHeight"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.AssetID == "" || req.Width <= 0 || req.Height <= 0 || req.ImageWidth <= 0 || req.ImageHeight <= 0 {
		writeError(w, http.StatusBadRequest, "assetId, a positive box and the image size are required")
		return
	}
	face := &store.AssetFace{
		AssetID:       req.AssetID,
		PersonID:      req.PersonID,
		OwnerID:       auth.User.ID,
		ImageWidth:    req.ImageWidth,
		ImageHeight:   req.ImageHeight,
		BoundingBoxX1: req.X,
		BoundingBoxY1: req.Y,
		BoundingBoxX2: req.X + req.Width,
		BoundingBoxY2: req.Y + req.Height,
		SourceType:    "manual",
		IsVisible:     true,
	}
	if err := h.st.CreateAssetFace(face); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusBadRequest, "asset or person not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not create face")
		}
		return
	}
	writeJSON(w, http.StatusCreated, h.w5FaceDTO(face, auth))
}

func (h *Handler) handleDeleteFace(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	if err := h.st.DeleteAssetFace(auth.User.ID, r.PathValue("id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "face not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not delete face")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleReassignFace answers PUT /api/faces/{id}: the path names the face, the
// body names the person it should belong to.
func (h *Handler) handleReassignFace(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.TrimSpace(req.ID) == "" {
		writeError(w, http.StatusBadRequest, "id is required")
		return
	}
	face, err := h.st.SetFacePerson(auth.User.ID, r.PathValue("id"), req.ID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "face or person not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not reassign face")
		}
		return
	}
	person, err := h.st.GetPerson(auth.User.ID, *face.PersonID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read person")
		return
	}
	writeJSON(w, http.StatusOK, personToDTO(person))
}

// ---- asset edits ----

func (h *Handler) w5EditsDTO(assetID string, edits json.RawMessage) map[string]any {
	if len(edits) == 0 {
		edits = json.RawMessage("[]")
	}
	return map[string]any{"assetId": assetID, "edits": edits}
}

func (h *Handler) handleGetAssetEdits(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := w5AssetID(r)
	edits, err := h.st.GetAssetEdits(auth.User.ID, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "asset not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not read asset edits")
		}
		return
	}
	writeJSON(w, http.StatusOK, h.w5EditsDTO(id, edits))
}

func (h *Handler) handleSetAssetEdits(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := w5AssetID(r)
	var req struct {
		Edits json.RawMessage `json:"edits"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	var list []map[string]any
	if err := json.Unmarshal(req.Edits, &list); err != nil || list == nil {
		writeError(w, http.StatusBadRequest, "edits must be a JSON array")
		return
	}
	if err := h.st.SetAssetEdits(auth.User.ID, id, req.Edits); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "asset not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not save asset edits")
		}
		return
	}
	writeJSON(w, http.StatusOK, h.w5EditsDTO(id, req.Edits))
}

func (h *Handler) handleDeleteAssetEdits(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	if err := h.st.DeleteAssetEdits(auth.User.ID, w5AssetID(r)); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "asset not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not delete asset edits")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
