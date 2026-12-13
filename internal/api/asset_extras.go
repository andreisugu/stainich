package api

import (
	"net/http"
	"strings"

	"github.com/andreisugu/stainich/internal/store"
)

// Two small asset routes: the OCR text the search index already holds, and the
// manual job enqueue the app's "refresh" menu calls.

// handleAssetOcr answers GET /api/assets/{id}/ocr. The response is a list, one
// entry per detected line, matching what the app draws.
func (h *Handler) handleAssetOcr(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := w5AssetID(r)
	asset, err := h.st.GetAsset(id)
	if err != nil || asset.OwnerID != auth.User.ID {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	lines, text, err := h.st.AssetOCR(id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read ocr")
		return
	}
	if len(lines) == 0 {
		if strings.TrimSpace(text) == "" {
			writeJSON(w, http.StatusOK, []any{})
			return
		}
		writeJSON(w, http.StatusOK, []any{map[string]any{
			"id": store.NewUUIDv4(), "assetId": id, "text": text,
		}})
		return
	}
	out := make([]map[string]any, 0, len(lines))
	for _, line := range lines {
		out = append(out, map[string]any{
			"id":        store.NewUUIDv4(),
			"assetId":   id,
			"text":      line.Text,
			"x1":        line.X1,
			"y1":        line.Y1,
			"x2":        line.X2,
			"y2":        line.Y2,
			"boxScore":  line.Conf,
			"textScore": line.Conf,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleAssetJobs answers POST /api/assets/jobs. Only the face job exists in this
// server's queue, so the other names are refused rather than answered with a
// success that queues nothing.
func (h *Handler) handleAssetJobs(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		AssetIDs []string `json:"assetIds"`
		Name     string   `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(req.AssetIDs) == 0 {
		writeError(w, http.StatusBadRequest, "assetIds are required")
		return
	}
	jobType := ""
	switch strings.TrimSpace(req.Name) {
	case "refresh-faces":
		jobType = "face"
	default:
		writeError(w, http.StatusBadRequest,
			"job name not supported: this server queues refresh-faces only")
		return
	}
	queued := 0
	for _, assetID := range req.AssetIDs {
		assetID = strings.TrimSpace(assetID)
		if assetID == "" {
			continue
		}
		asset, err := h.st.GetAsset(assetID)
		if err != nil || asset.OwnerID != auth.User.ID {
			continue
		}
		if err := h.st.EnqueueJob(jobType, assetID); err != nil {
			continue
		}
		queued++
	}
	if queued == 0 {
		writeError(w, http.StatusBadRequest, "no assets to queue")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
