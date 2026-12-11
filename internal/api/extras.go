package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/andreisugu/piclite/internal/store"
)

// The last cheap tier: the "what is eating my storage" search, the album map,
// the download estimate, the calendar heatmap, and the queue controls.

// w5LargeAssetBytes is the size above which the app calls an asset large.
const w5LargeAssetBytes = 100 << 20

// w5QueueTypes maps Immich's queue names onto this server's job types.
var w5QueueTypes = map[string]string{
	"faceDetection": "face",
	"ocr":           "ocr",
	"smartSearch":   "clip",
}

func w5QueueName(jobType string) string {
	for name, kind := range w5QueueTypes {
		if kind == jobType {
			return name
		}
	}
	return jobType
}

func (h *Handler) handleLargeAssets(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	assets, err := h.st.ListLargeAssets(auth.User.ID, w5LargeAssetBytes, 500)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list large assets")
		return
	}
	out := make([]map[string]any, 0, len(assets))
	for i := range assets {
		out = append(out, assetToDTO(&assets[i], auth))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleAlbumMapMarkers(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	markers, err := h.st.ListAlbumMapMarkers(auth.User.ID, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "album not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not read map markers")
		}
		return
	}
	writeJSON(w, http.StatusOK, markers)
}

func (h *Handler) handleCalendarHeatmap(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	to := time.Now().UTC()
	from := to.AddDate(-1, 0, 0)
	counts, err := h.st.CalendarHeatmap(auth.User.ID, from, to)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not build heatmap")
		return
	}
	// Every day in the window is reported, including the empty ones, because the
	// app draws a fixed grid and would otherwise stretch over the gaps.
	series := make([]map[string]any, 0, 366)
	for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
		key := day.Format("2006-01-02")
		series = append(series, map[string]any{"date": key, "count": counts[key]})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"from":   from.Format("2006-01-02"),
		"to":     to.Format("2006-01-02"),
		"series": series,
	})
}

func (h *Handler) handleDownloadInfo(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		AlbumID  string   `json:"albumId"`
		AssetIDs []string `json:"assetIds"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	ids := req.AssetIDs
	if strings.TrimSpace(req.AlbumID) != "" {
		album, assets, _, err := h.st.GetAlbum(req.AlbumID, true)
		if err != nil || album.OwnerID != auth.User.ID {
			writeError(w, http.StatusNotFound, "album not found")
			return
		}
		ids = make([]string, 0, len(assets))
		for i := range assets {
			ids = append(ids, assets[i].ID)
		}
	}
	sizes, err := h.st.AssetSizes(auth.User.ID, ids)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not size the download")
		return
	}
	total := int64(0)
	kept := make([]string, 0, len(ids))
	for _, id := range ids {
		if size, ok := sizes[id]; ok {
			total += size
			kept = append(kept, id)
		}
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"archives":  []map[string]any{{"assetIds": kept, "size": total}},
		"totalSize": total,
	})
}

func (h *Handler) w5QueueDTO(name, jobType string) map[string]any {
	stats, err := h.st.QueueStatistics(jobType)
	if err != nil {
		stats = store.QueueStats{}
	}
	return map[string]any{
		"name":     name,
		"isPaused": h.st.IsQueuePaused(jobType),
		"statistics": map[string]any{
			"active":    stats.Active,
			"completed": stats.Completed,
			"failed":    stats.Failed,
			"delayed":   stats.Delayed,
			"waiting":   stats.Waiting,
			"paused":    stats.Paused,
		},
	}
}

func (h *Handler) handleListQueues(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	out := make([]map[string]any, 0, len(w5QueueTypes))
	for _, name := range []string{"faceDetection", "ocr", "smartSearch"} {
		out = append(out, h.w5QueueDTO(name, w5QueueTypes[name]))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleGetQueue(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	name := r.PathValue("name")
	jobType, ok := w5QueueTypes[name]
	if !ok {
		writeError(w, http.StatusNotFound, "queue not found")
		return
	}
	writeJSON(w, http.StatusOK, h.w5QueueDTO(name, jobType))
}

func (h *Handler) handleUpdateQueue(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	name := r.PathValue("name")
	jobType, ok := w5QueueTypes[name]
	if !ok {
		writeError(w, http.StatusNotFound, "queue not found")
		return
	}
	var req struct {
		IsPaused *bool `json:"isPaused"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.IsPaused == nil {
		writeError(w, http.StatusBadRequest, "isPaused is required")
		return
	}
	if err := h.st.SetQueuePaused(jobType, *req.IsPaused); err != nil {
		writeError(w, http.StatusInternalServerError, "could not update queue")
		return
	}
	writeJSON(w, http.StatusOK, h.w5QueueDTO(name, jobType))
}

func (h *Handler) handleEmptyQueue(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	name := r.PathValue("name")
	jobType, ok := w5QueueTypes[name]
	if !ok {
		writeError(w, http.StatusNotFound, "queue not found")
		return
	}
	var req struct {
		Failed bool `json:"failed"`
	}
	_ = readJSON(r, &req)
	if _, err := h.st.DeleteJobsForType(jobType, req.Failed); err != nil {
		writeError(w, http.StatusInternalServerError, "could not empty queue")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleQueueJobs(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	name := r.PathValue("name")
	jobType, ok := w5QueueTypes[name]
	if !ok {
		writeError(w, http.StatusNotFound, "queue not found")
		return
	}
	jobs, err := h.st.ListJobsForType(jobType, 200)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list queue jobs")
		return
	}
	out := make([]map[string]any, 0, len(jobs))
	for i := range jobs {
		job := &jobs[i]
		var data any = map[string]any{}
		if strings.TrimSpace(job.Payload) != "" {
			data = job.Payload
		}
		stamp := w5ParseTime(job.CreatedAt)
		entry := map[string]any{
			"id":        job.ID,
			"name":      w5QueueName(job.Type),
			"data":      data,
			"timestamp": stamp.UnixMilli(),
		}
		out = append(out, entry)
	}
	writeJSON(w, http.StatusOK, out)
}
