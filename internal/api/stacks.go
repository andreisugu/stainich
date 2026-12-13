package api

import (
	"errors"
	"net/http"

	"github.com/andreisugu/stainich/internal/store"
)

// stackToDTO renders a stack the way the app expects: the primary id plus the
// member assets, which is what StackResponseDto requires.
func (h *Handler) stackToDTO(stack *store.Stack, auth *AuthContext) map[string]any {
	assets, err := h.st.AssetsByIDs(auth.User.ID, stack.AssetIDs)
	if err != nil {
		assets = nil
	}
	dtos := make([]map[string]any, 0, len(assets))
	for i := range assets {
		dtos = append(dtos, assetToDTO(&assets[i], auth))
	}
	return map[string]any{
		"id":             stack.ID,
		"primaryAssetId": stack.PrimaryAssetID,
		"assets":         dtos,
	}
}

// handleListStacks answers GET /stacks.
func (h *Handler) handleListStacks(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	stacks, err := h.st.ListStacks(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list stacks")
		return
	}
	out := make([]map[string]any, 0, len(stacks))
	for i := range stacks {
		out = append(out, h.stackToDTO(&stacks[i], auth))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleGetStack answers GET /stacks/{id}.
func (h *Handler) handleGetStack(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	stack, err := h.st.GetStack(auth.User.ID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "stack not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read stack")
		return
	}
	writeJSON(w, http.StatusOK, h.stackToDTO(stack, auth))
}

// handleCreateStack answers POST /stacks.
func (h *Handler) handleCreateStack(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var body struct {
		AssetIDs []string `json:"assetIds"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	stack, err := h.st.CreateStack(auth.User.ID, body.AssetIDs)
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not create stack (need two or more assets)")
		return
	}
	writeJSON(w, http.StatusCreated, h.stackToDTO(stack, auth))
}

// handleUpdateStack answers PUT /stacks/{id}: choose the primary asset.
func (h *Handler) handleUpdateStack(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var body struct {
		PrimaryAssetID string `json:"primaryAssetId"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	stack, err := h.st.SetStackPrimary(auth.User.ID, r.PathValue("id"), body.PrimaryAssetID)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "stack not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not update stack")
		return
	}
	writeJSON(w, http.StatusOK, h.stackToDTO(stack, auth))
}

// handleDeleteStack answers DELETE /stacks/{id}.
func (h *Handler) handleDeleteStack(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	err := h.st.DeleteStack(auth.User.ID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "stack not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not delete stack")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleDeleteAllStacks answers DELETE /stacks.
func (h *Handler) handleDeleteAllStacks(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	if _, err := h.st.DeleteAllStacks(auth.User.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "could not delete stacks")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleRemoveStackAsset answers DELETE /stacks/{id}/assets/{assetId}.
func (h *Handler) handleRemoveStackAsset(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	err := h.st.RemoveAssetFromStack(auth.User.ID, r.PathValue("id"), r.PathValue("assetId"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "asset is not in that stack")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not remove asset from stack")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
