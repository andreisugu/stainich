package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/andreisugu/stainich/internal/store"
)

// handleDuplicates answers GET /duplicates: groups of assets that share a
// checksum, which is what the dedupe screen lists.
func (h *Handler) handleDuplicates(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("size"))
	groups, err := h.st.DuplicateGroups(auth.User.ID, limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not collect duplicates")
		return
	}
	out := make([]map[string]any, 0, len(groups))
	for _, group := range groups {
		assets, err := h.st.AssetsByIDs(auth.User.ID, group.AssetIDs)
		if err != nil {
			assets = nil
		}
		dtos := make([]map[string]any, 0, len(assets))
		for i := range assets {
			dtos = append(dtos, assetToDTO(&assets[i], auth))
		}
		suggested := make([]string, 0, len(group.SuggestedKeepIDs))
		suggested = append(suggested, group.SuggestedKeepIDs...)
		out = append(out, map[string]any{
			"duplicateId":           group.DuplicateID,
			"assets":                dtos,
			"suggestedKeepAssetIds": suggested,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleDeleteDuplicates answers DELETE /duplicates: move the named assets to the
// trash. Trash, not delete, so a wrong pick is recoverable.
func (h *Handler) handleDeleteDuplicates(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(body.IDs) == 0 {
		writeError(w, http.StatusBadRequest, "ids are required")
		return
	}
	if err := h.st.TrashAssets(auth.User.ID, body.IDs); err != nil {
		writeError(w, http.StatusInternalServerError, "could not trash duplicates")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleResolveDuplicates answers POST /duplicates/resolve: per group, keep the
// suggested asset and trash the rest.
func (h *Handler) handleResolveDuplicates(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var body struct {
		Groups []struct {
			DuplicateID   string   `json:"duplicateId"`
			KeepAssetIDs  []string `json:"keepAssetIds"`
			TrashAssetIDs []string `json:"trashAssetIds"`
		} `json:"groups"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	trashed := make([]string, 0, len(body.Groups))
	for _, group := range body.Groups {
		trashed = append(trashed, group.TrashAssetIDs...)
	}
	if len(trashed) > 0 {
		if err := h.st.TrashAssets(auth.User.ID, trashed); err != nil {
			writeError(w, http.StatusInternalServerError, "could not resolve duplicates")
			return
		}
	}
	writeJSON(w, http.StatusOK, []map[string]any{})
}

// handleDeleteDuplicateGroup answers DELETE /duplicates/{id}: the id is the
// checksum, so every copy beyond the oldest goes to the trash.
func (h *Handler) handleDeleteDuplicateGroup(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	groups, err := h.st.DuplicateGroups(auth.User.ID, 200)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not collect duplicates")
		return
	}
	id := r.PathValue("id")
	for _, group := range groups {
		if group.DuplicateID != id {
			continue
		}
		if len(group.AssetIDs) < 2 {
			break
		}
		if err := h.st.TrashAssets(auth.User.ID, group.AssetIDs[1:]); err != nil {
			writeError(w, http.StatusInternalServerError, "could not trash duplicates")
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	writeError(w, http.StatusNotFound, "duplicate group not found")
}

// handleFolderAssets answers GET /view/folder: the assets directly inside a
// folder, which the app's folder browser lists.
func (h *Handler) handleFolderAssets(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	dir := r.URL.Query().Get("path")
	if dir == "" {
		dir = r.URL.Query().Get("folder")
	}
	size, _ := strconv.Atoi(r.URL.Query().Get("size"))
	assets, err := h.st.AssetsInFolder(auth.User.ID, dir, size)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "folder not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not list that folder")
		return
	}
	out := make([]map[string]any, 0, len(assets))
	for i := range assets {
		out = append(out, assetToDTO(&assets[i], auth))
	}
	writeJSON(w, http.StatusOK, out)
}
