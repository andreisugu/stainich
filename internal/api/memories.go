package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

// Memories the app creates and manages. The read list also synthesises
// on-this-day groups from assets, so both sources answer in one shape and a
// newly created memory shows up in the list it was created from.

type w5MemoryCreateRequest struct {
	Type     string          `json:"type"`
	Data     json.RawMessage `json:"data"`
	MemoryAt string          `json:"memoryAt"`
	AssetIDs []string        `json:"assetIds"`
	IsSaved  *bool           `json:"isSaved"`
	SeenAt   string          `json:"seenAt"`
	ShowAt   string          `json:"showAt"`
	HideAt   string          `json:"hideAt"`
}

type w5MemoryUpdateRequest struct {
	IsSaved  *bool  `json:"isSaved"`
	MemoryAt string `json:"memoryAt"`
	SeenAt   string `json:"seenAt"`
}

type w5MemoryAssetsRequest struct {
	AssetIDs []string `json:"assetIds"`
}

func (h *Handler) w5MemoryDTO(m *store.Memory, auth *AuthContext) map[string]any {
	// One batched read for every asset of the memory. The per-id loop cost two
	// statements per asset — the row and its exif — and a birthday memory of a
	// whole party holds dozens, so the list endpoint issued hundreds of queries
	// to render one page of memories.
	assets := make([]map[string]any, 0, len(m.AssetIDs))
	if len(m.AssetIDs) > 0 {
		if loaded, err := h.st.AssetsByIDs(m.OwnerID, m.AssetIDs); err == nil {
			byID := make(map[string]*store.Asset, len(loaded))
			for i := range loaded {
				byID[loaded[i].ID] = &loaded[i]
			}
			// The memory keeps the order it was created with, and an asset that
			// was deleted or never belonged to the owner is simply absent.
			for _, assetID := range m.AssetIDs {
				if asset, ok := byID[assetID]; ok {
					assets = append(assets, assetToDTO(asset, auth))
				}
			}
		}
	}
	return map[string]any{
		"id":        m.ID,
		"ownerId":   m.OwnerID,
		"type":      m.Type,
		"data":      m.Data,
		"memoryAt":  isoTime(m.MemoryAt),
		"seenAt":    isoTimePtr(m.SeenAt),
		"showAt":    isoTimePtr(m.ShowAt),
		"hideAt":    isoTimePtr(m.HideAt),
		"isSaved":   m.IsSaved,
		"createdAt": isoTime(m.CreatedAt),
		"updatedAt": isoTime(m.UpdatedAt),
		"assets":    assets,
	}
}

func (h *Handler) handleCreateMemory(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req w5MemoryCreateRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	kind := strings.ToUpper(strings.TrimSpace(req.Type))
	if kind != "ON_THIS_DAY" && kind != "BIRTHDAY" {
		writeError(w, http.StatusBadRequest, "invalid memory type")
		return
	}
	if len(req.Data) == 0 {
		writeError(w, http.StatusBadRequest, "data is required")
		return
	}
	var data map[string]any
	if err := json.Unmarshal(req.Data, &data); err != nil || data == nil {
		writeError(w, http.StatusBadRequest, "data must be a JSON object")
		return
	}
	if kind == "BIRTHDAY" {
		for _, field := range []string{"personId", "personName"} {
			if _, ok := data[field]; !ok {
				writeError(w, http.StatusBadRequest, "data."+field+" is required for BIRTHDAY memories")
				return
			}
		}
	}
	memory := &store.Memory{
		OwnerID:  auth.User.ID,
		Type:     kind,
		Data:     req.Data,
		AssetIDs: req.AssetIDs,
	}
	if req.MemoryAt != "" {
		parsed := w5ParseTime(req.MemoryAt)
		if parsed.IsZero() {
			writeError(w, http.StatusBadRequest, "invalid memoryAt")
			return
		}
		memory.MemoryAt = parsed
	}
	if req.IsSaved != nil {
		memory.IsSaved = *req.IsSaved
	}
	if req.SeenAt != "" {
		parsed := w5ParseTime(req.SeenAt)
		if parsed.IsZero() {
			writeError(w, http.StatusBadRequest, "invalid seenAt")
			return
		}
		memory.SeenAt = &parsed
	}
	if req.ShowAt != "" {
		parsed := w5ParseTime(req.ShowAt)
		if parsed.IsZero() {
			writeError(w, http.StatusBadRequest, "invalid showAt")
			return
		}
		memory.ShowAt = &parsed
	}
	if req.HideAt != "" {
		parsed := w5ParseTime(req.HideAt)
		if parsed.IsZero() {
			writeError(w, http.StatusBadRequest, "invalid hideAt")
			return
		}
		memory.HideAt = &parsed
	}
	if err := h.st.CreateMemory(memory); err != nil {
		writeError(w, http.StatusInternalServerError, "could not create memory")
		return
	}
	stored, err := h.st.GetMemory(auth.User.ID, memory.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read back memory")
		return
	}
	writeJSON(w, http.StatusCreated, h.w5MemoryDTO(stored, auth))
}

func (h *Handler) handleGetMemory(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	memory, err := h.st.GetMemory(auth.User.ID, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "memory not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not read memory")
		}
		return
	}
	writeJSON(w, http.StatusOK, h.w5MemoryDTO(memory, auth))
}

func (h *Handler) handleUpdateMemory(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req w5MemoryUpdateRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.IsSaved == nil && req.MemoryAt == "" && req.SeenAt == "" {
		writeError(w, http.StatusBadRequest, "no fields to update")
		return
	}
	var memoryAt, seenAt *time.Time
	if req.MemoryAt != "" {
		parsed := w5ParseTime(req.MemoryAt)
		if parsed.IsZero() {
			writeError(w, http.StatusBadRequest, "invalid memoryAt")
			return
		}
		memoryAt = &parsed
	}
	if req.SeenAt != "" {
		parsed := w5ParseTime(req.SeenAt)
		if parsed.IsZero() {
			writeError(w, http.StatusBadRequest, "invalid seenAt")
			return
		}
		seenAt = &parsed
	}
	memory, err := h.st.UpdateMemory(auth.User.ID, r.PathValue("id"), req.IsSaved, memoryAt, seenAt)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "memory not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not update memory")
		}
		return
	}
	writeJSON(w, http.StatusOK, h.w5MemoryDTO(memory, auth))
}

func (h *Handler) handleDeleteMemory(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	if err := h.st.DeleteMemory(auth.User.ID, r.PathValue("id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "memory not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not delete memory")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleMemoryStatistics(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	total, err := h.st.CountMemories(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not count memories")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"total": total})
}

func (h *Handler) handleAddMemoryAssets(w http.ResponseWriter, r *http.Request) {
	h.w5MemoryAssetEdit(w, r, true)
}

func (h *Handler) handleRemoveMemoryAssets(w http.ResponseWriter, r *http.Request) {
	h.w5MemoryAssetEdit(w, r, false)
}

func (h *Handler) w5MemoryAssetEdit(w http.ResponseWriter, r *http.Request, add bool) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req w5MemoryAssetsRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	id := r.PathValue("id")
	var (
		memory *store.Memory
		err    error
	)
	if add {
		memory, err = h.st.AddMemoryAssets(auth.User.ID, id, req.AssetIDs)
	} else {
		memory, err = h.st.RemoveMemoryAssets(auth.User.ID, id, req.AssetIDs)
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "memory not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not update memory assets")
		}
		return
	}
	writeJSON(w, http.StatusOK, h.w5MemoryDTO(memory, auth))
}
