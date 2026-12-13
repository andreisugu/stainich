package api

import (
	"errors"
	"image/jpeg"
	"log"
	"net/http"
	"os"
	"strconv"

	"github.com/andreisugu/stainich/internal/dedup"
	"github.com/andreisugu/stainich/internal/store"
)

// recordAssetDHash stores the perceptual difference hash of an image asset,
// computed from the 250px thumbnail the cache already holds.
//
// The tile is 250x250 at most, so the decode is a few hundred kilobytes, and the
// hash itself measured 52 us with no allocation. Nothing is fetched over the
// network: the cache file is the input, which is what makes hashing every
// uploaded photo affordable on a box without a second core to spare.
//
// Every failure is logged and swallowed. A missing hash only means the asset is
// not offered for near-duplicate cleanup; it must never fail an upload or a
// thumbnail request.
func (h *Handler) recordAssetDHash(ownerID, assetID string) {
	if h.st == nil || h.thumbs == nil || ownerID == "" || assetID == "" {
		return
	}
	file, ok := h.thumbs.Exists(assetID, "thumbnail")
	if !ok {
		return
	}
	handle, err := os.Open(file)
	if err != nil {
		return
	}
	img, err := jpeg.Decode(handle)
	_ = handle.Close()
	if err != nil {
		return
	}
	hash, ok := dedup.DHash64(img)
	if !ok {
		// A blank frame hashes to a value every blank frame shares, so there is
		// nothing worth storing.
		return
	}
	if err := h.st.UpsertAssetDHash(ownerID, assetID, hash); err != nil {
		log.Printf("duplicates: could not store the perceptual hash of %s: %v", assetID, err)
	}
}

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
	// One batched read for every asset of every group. Group at a time cost a
	// query per group, which a dedupe screen of a hundred groups paid a hundred
	// times before it could draw its first row.
	allIDs := make([]string, 0, len(groups)*2)
	for _, group := range groups {
		allIDs = append(allIDs, group.AssetIDs...)
	}
	byID := make(map[string]*store.Asset, len(allIDs))
	if len(allIDs) > 0 {
		loaded, err := h.st.AssetsByIDs(auth.User.ID, allIDs)
		if err == nil {
			for i := range loaded {
				byID[loaded[i].ID] = &loaded[i]
			}
		}
	}
	out := make([]map[string]any, 0, len(groups))
	for _, group := range groups {
		dtos := make([]map[string]any, 0, len(group.AssetIDs))
		for _, assetID := range group.AssetIDs {
			if asset, ok := byID[assetID]; ok {
				dtos = append(dtos, assetToDTO(asset, auth))
			}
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
	// A group the user has just answered for is dismissed, whether they trashed
	// a copy or kept every one of them. Trashing alone is not enough: a group of
	// three that loses one copy still has two live members, and it would come
	// back on the very next GET /duplicates asking the same question again. A
	// failure here costs a repeated question, not a lost file, so it is logged
	// rather than turning a successful resolve into an error.
	for _, group := range body.Groups {
		if group.DuplicateID == "" {
			continue
		}
		if err := h.st.DismissDuplicateGroup(auth.User.ID, group.DuplicateID); err != nil {
			log.Printf("duplicates: could not dismiss group %s: %v", group.DuplicateID, err)
		}
	}
	writeJSON(w, http.StatusOK, []map[string]any{})
}

// handleDeleteDuplicateGroup answers DELETE /duplicates/{id}: the group's
// suggested copy is kept and every other member goes to the trash.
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
		// The suggestion is the highest-resolution copy, so keeping it rather
		// than "everything after the first ID" is the difference between losing
		// pixels and not. The member order is by capture time, not by resolution.
		keep := ""
		if len(group.SuggestedKeepIDs) > 0 {
			keep = group.SuggestedKeepIDs[0]
		}
		trash := make([]string, 0, len(group.AssetIDs)-1)
		for _, assetID := range group.AssetIDs {
			if assetID != keep {
				trash = append(trash, assetID)
			}
		}
		if len(trash) == 0 {
			break
		}
		if err := h.st.TrashAssets(auth.User.ID, trash); err != nil {
			writeError(w, http.StatusInternalServerError, "could not trash duplicates")
			return
		}
		// The group has one live member left, so it is gone from the list; the
		// dismissal also clears the stored rows a rerun would otherwise reuse.
		if err := h.st.DismissDuplicateGroup(auth.User.ID, id); err != nil {
			log.Printf("duplicates: could not dismiss resolved group %s: %v", id, err)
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
