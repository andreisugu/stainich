package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/andreisugu/stainich/internal/store"
)

// Asset metadata answers the six key-value routes the app uses for the chips it
// shows in an asset's info panel. Values are JSON objects on the wire and are
// handed back as objects, not as escaped strings.

type w5MetadataItem struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

type w5MetadataBulkItem struct {
	AssetID string          `json:"assetId"`
	Key     string          `json:"key"`
	Value   json.RawMessage `json:"value"`
}

type w5MetadataDeleteItem struct {
	AssetID string `json:"assetId"`
	Key     string `json:"key"`
}

// w5ValidMetadata rejects what the schema rejects: a key is required and a value
// has to be a JSON object, not a scalar or null.
func w5ValidMetadata(key string, value json.RawMessage) error {
	if strings.TrimSpace(key) == "" {
		return errors.New("metadata key is required")
	}
	var object map[string]any
	if err := json.Unmarshal(value, &object); err != nil || object == nil {
		return errors.New("metadata value must be a JSON object")
	}
	return nil
}

func w5MetadataDTO(item *store.AssetMetadata, withAssetID bool) map[string]any {
	dto := map[string]any{
		"key":       item.Key,
		"value":     item.Value,
		"updatedAt": isoTime(item.UpdatedAt),
	}
	if withAssetID {
		dto["assetId"] = item.AssetID
	}
	return dto
}

func (h *Handler) handleGetAssetMetadata(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := w5AssetID(r)
	items, err := h.st.GetAssetMetadata(auth.User.ID, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "asset not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not read asset metadata")
		}
		return
	}
	out := make([]map[string]any, 0, len(items))
	for i := range items {
		out = append(out, w5MetadataDTO(&items[i], false))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleGetAssetMetadataByKey(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := w5AssetID(r)
	key := w5MetadataKey(r)
	item, err := h.st.GetAssetMetadataByKey(auth.User.ID, id, key)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// Immich answers a missing key with a 400 that names it, so a client
			// can tell "no metadata" from "no asset".
			writeError(w, http.StatusBadRequest, "Metadata with key \""+key+"\" not found for asset with id \""+id+"\"")
		} else {
			writeError(w, http.StatusInternalServerError, "could not read asset metadata")
		}
		return
	}
	writeJSON(w, http.StatusOK, w5MetadataDTO(item, false))
}

func (h *Handler) handleUpsertAssetMetadata(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := w5AssetID(r)
	var req struct {
		Items []w5MetadataItem `json:"items"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	seen := make(map[string]bool, len(req.Items))
	upserts := make([]store.AssetMetadataUpsert, 0, len(req.Items))
	for _, item := range req.Items {
		key := strings.TrimSpace(item.Key)
		if err := w5ValidMetadata(key, item.Value); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		if seen[key] {
			writeError(w, http.StatusBadRequest, "Duplicate items are not allowed: \""+key+"\"")
			return
		}
		seen[key] = true
		upserts = append(upserts, store.AssetMetadataUpsert{AssetID: id, Key: key, Value: item.Value})
	}
	written, err := h.st.UpsertAssetMetadata(auth.User.ID, upserts)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "asset not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not write asset metadata")
		}
		return
	}
	out := make([]map[string]any, 0, len(written))
	for i := range written {
		out = append(out, w5MetadataDTO(&written[i], false))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleUpsertBulkAssetMetadata(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		Items []w5MetadataBulkItem `json:"items"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	seen := make(map[string]bool, len(req.Items))
	upserts := make([]store.AssetMetadataUpsert, 0, len(req.Items))
	for _, item := range req.Items {
		key := strings.TrimSpace(item.Key)
		if err := w5ValidMetadata(key, item.Value); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		pair := item.AssetID + "\x00" + key
		if seen[pair] {
			writeError(w, http.StatusBadRequest,
				"Duplicate items are not allowed: \"("+item.AssetID+", "+key+")\"")
			return
		}
		seen[pair] = true
		upserts = append(upserts, store.AssetMetadataUpsert{AssetID: item.AssetID, Key: key, Value: item.Value})
	}
	written, err := h.st.UpsertBulkAssetMetadata(auth.User.ID, upserts)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "asset not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not write asset metadata")
		}
		return
	}
	out := make([]map[string]any, 0, len(written))
	for i := range written {
		out = append(out, w5MetadataDTO(&written[i], true))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleDeleteAssetMetadataByKey(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	if err := h.st.DeleteAssetMetadataByKey(auth.User.ID, w5AssetID(r), w5MetadataKey(r)); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "asset not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not delete asset metadata")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleDeleteBulkAssetMetadata(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		Items []w5MetadataDeleteItem `json:"items"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	items := make([]store.AssetMetadataDelete, 0, len(req.Items))
	for _, item := range req.Items {
		items = append(items, store.AssetMetadataDelete{
			AssetID: item.AssetID, Key: strings.TrimSpace(item.Key),
		})
	}
	if err := h.st.DeleteBulkAssetMetadata(auth.User.ID, items); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "asset not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not delete asset metadata")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// w5AssetID reads the asset id from the wildcard route used by the asset
// subresource handlers.
func w5AssetID(r *http.Request) string {
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	return id
}

// w5MetadataKey reads the key from the wildcard action, which is where it
// arrives for routes served through the asset subresource dispatcher.
func w5MetadataKey(r *http.Request) string {
	if key := r.PathValue("key"); key != "" {
		return key
	}
	return strings.TrimPrefix(r.PathValue("action"), "metadata/")
}
