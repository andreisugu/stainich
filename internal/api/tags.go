package api

import (
	"errors"
	"net/http"
	"strings"

	"github.com/andreisugu/stainich/internal/store"
)

// tagToDTO renders a tag in the shape the app expects (TagResponseDto).
func tagToDTO(t *store.Tag) map[string]any {
	var parent any
	if t.ParentID != nil {
		parent = *t.ParentID
	}
	return map[string]any{
		"id":        t.ID,
		"name":      t.Name,
		"value":     t.Value,
		"color":     t.Color,
		"parentId":  parent,
		"createdAt": t.CreatedAt.UTC(),
		"updatedAt": t.UpdatedAt.UTC(),
	}
}

// handleListTags answers GET /tags.
func (h *Handler) handleListTags(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	tags, err := h.st.ListTags(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list tags")
		return
	}
	out := make([]map[string]any, 0, len(tags))
	for i := range tags {
		out = append(out, tagToDTO(&tags[i]))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCreateTag answers POST /tags.
func (h *Handler) handleCreateTag(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var body struct {
		Name     string  `json:"name"`
		Color    string  `json:"color"`
		ParentID *string `json:"parentId"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	tag, err := h.st.CreateTag(auth.User.ID, body.Name, body.Color, body.ParentID)
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not create tag (is the name already used?)")
		return
	}
	writeJSON(w, http.StatusCreated, tagToDTO(tag))
}

// handleGetTag answers GET /tags/{id}.
func (h *Handler) handleGetTag(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	tag, err := h.st.GetTag(auth.User.ID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "tag not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read tag")
		return
	}
	writeJSON(w, http.StatusOK, tagToDTO(tag))
}

// handleUpdateTag answers PUT /tags/{id}.
func (h *Handler) handleUpdateTag(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var body struct {
		Name  *string `json:"name"`
		Color *string `json:"color"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	tag, err := h.st.UpdateTag(auth.User.ID, r.PathValue("id"), body.Name, body.Color)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "tag not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not update tag")
		return
	}
	writeJSON(w, http.StatusOK, tagToDTO(tag))
}

// handleDeleteTag answers DELETE /tags/{id}.
func (h *Handler) handleDeleteTag(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	err := h.st.DeleteTag(auth.User.ID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "tag not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not delete tag")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleUpsertTags answers PUT /tags: the app sends plain names and expects the
// matching tags back, creating any that are missing.
func (h *Handler) handleUpsertTags(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var body struct {
		Tags []string `json:"tags"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	out := make([]map[string]any, 0, len(body.Tags))
	for _, name := range body.Tags {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		tag, err := h.st.CreateTag(auth.User.ID, name, "", nil)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			// Already exists: reuse it rather than failing the batch.
			existing, listErr := h.st.FindTagByValue(auth.User.ID, strings.ToLower(name))
			if listErr != nil {
				continue
			}
			tag = existing
		}
		out = append(out, tagToDTO(tag))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleTagAssetsBulk answers PUT /tags/assets: cross-product of tagIds and
// assetIds, reporting how many links were new.
func (h *Handler) handleTagAssetsBulk(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var body struct {
		AssetIDs []string `json:"assetIds"`
		TagIDs   []string `json:"tagIds"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	count := 0
	for _, tagID := range body.TagIDs {
		added, err := h.st.TagAssets(auth.User.ID, tagID, body.AssetIDs)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not tag assets")
			return
		}
		count += added
	}
	writeJSON(w, http.StatusOK, map[string]any{"count": count})
}

// handleTagAssets answers PUT /tags/{id}/assets.
func (h *Handler) handleTagAssets(w http.ResponseWriter, r *http.Request) {
	h.modifyTagAssets(w, r, true)
}

// handleUntagAssets answers DELETE /tags/{id}/assets.
func (h *Handler) handleUntagAssets(w http.ResponseWriter, r *http.Request) {
	h.modifyTagAssets(w, r, false)
}

func (h *Handler) modifyTagAssets(w http.ResponseWriter, r *http.Request, tagging bool) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var body struct {
		AssetIDs []string `json:"assetIds"`
		IDs      []string `json:"ids"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	assetIDs := body.AssetIDs
	if len(assetIDs) == 0 {
		assetIDs = body.IDs
	}
	tagID := r.PathValue("id")
	var (
		affected int
		err      error
	)
	if tagging {
		affected, err = h.st.TagAssets(auth.User.ID, tagID, assetIDs)
	} else {
		affected, err = h.st.UntagAssets(auth.User.ID, tagID, assetIDs)
	}
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "tag not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not change tag links")
		return
	}
	if !tagging {
		// Immich answers a bulk untag with 204; the count is only reported for
		// PUT, where the response is a BulkIdResponseDto list.
		_ = affected
		w.WriteHeader(http.StatusNoContent)
		return
	}
	out := make([]map[string]any, 0, len(assetIDs))
	for _, id := range assetIDs {
		out = append(out, map[string]any{"id": id, "success": true})
	}
	writeJSON(w, http.StatusOK, out)
}
