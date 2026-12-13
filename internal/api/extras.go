package api

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

// The last cheap tier: the "what is eating my storage" search, the album map,
// the download estimate, the calendar heatmap, and the queue controls.

// w5LargeAssetBytes is the size above which the app calls an asset large.
const w5LargeAssetBytes = 100 << 20

// w5ArchiveMaxAssets bounds one archive request. The zip streams with a single
// 64 KiB buffer, so the cost of an asset is one serial storage read, not memory:
// the cap is there to refuse a request that would pin the box for an hour.
const w5ArchiveMaxAssets = 1000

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

// handleDownloadArchive streams the originals of the requested assets as a zip:
// the second half of the flow POST /download/info sizes. It filters ids exactly
// as the estimate does, so the ids the client was told to ask for are the ids it
// gets back.
func (h *Handler) handleDownloadArchive(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		ArchiveName string   `json:"archiveName"`
		AssetIDs    []string `json:"assetIds"`
		Edited      bool     `json:"edited"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(req.AssetIDs) == 0 {
		writeError(w, http.StatusBadRequest, "assetIds is required")
		return
	}
	if len(req.AssetIDs) > w5ArchiveMaxAssets {
		writeError(w, http.StatusBadRequest, fmt.Sprintf(
			"at most %d assets per archive, got %d", w5ArchiveMaxAssets, len(req.AssetIDs)))
		return
	}
	if h.dav == nil {
		writeError(w, http.StatusNotFound, "storage is not configured")
		return
	}

	// Resolve before the first byte goes out: a bad id has to fail as a JSON
	// error, not as half a zip. Unknown, foreign and trashed ids are dropped the
	// way AssetSizes drops them; locked-folder assets stay behind the session.
	//
	// One batched read, not one GetAsset per id: a two-hundred asset download used
	// to issue two statements per id. AssetsByIDs already filters owner and
	// deleted_at, keeps the requested order, and loads the exif rows in one more.
	uniqueIDs := make([]string, 0, len(req.AssetIDs))
	seen := make(map[string]struct{}, len(req.AssetIDs))
	for _, id := range req.AssetIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		uniqueIDs = append(uniqueIDs, id)
	}
	rows, err := h.st.AssetsByIDs(auth.User.ID, uniqueIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not resolve assets")
		return
	}
	assets := make([]*store.Asset, 0, len(rows))
	for i := range rows {
		if rows[i].OriginalPath == "" || !h.w5CanReadAsset(auth, &rows[i]) {
			continue
		}
		assets = append(assets, &rows[i])
	}
	if len(assets) == 0 {
		writeError(w, http.StatusNotFound, "no downloadable assets")
		return
	}

	// `edited` asks for edited pixels where they exist. This server keeps edits
	// as parameters and re-encodes nothing, so the original is the honest answer
	// and the same one Immich gives an asset with no edited version.

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition",
		fmt.Sprintf("attachment; filename=%q", w5ArchiveFileName(req.ArchiveName)))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	zw := zip.NewWriter(w)
	// One buffer and one entry in flight: the archive never holds a whole asset.
	buf := make([]byte, 64<<10)
	used := make(map[string]bool, len(assets))
	for _, asset := range assets {
		stream, _, _, err := h.dav.OpenStream(r.Context(), asset.OriginalPath)
		if err != nil {
			// Nothing was written for this entry, so dropping it leaves a valid
			// zip; the scanner owns the missing file.
			log.Printf("download archive: skipped %s: %v", asset.ID, err)
			continue
		}
		header := &zip.FileHeader{
			Name:   w5ArchiveEntryName(asset, used),
			Method: zip.Store, // the payload is already compressed
		}
		if !asset.FileCreatedAt.IsZero() {
			header.Modified = asset.FileCreatedAt
		}
		entry, err := zw.CreateHeader(header)
		if err != nil {
			_ = stream.Close()
			log.Printf("download archive: stopped at %s: %v", asset.ID, err)
			return
		}
		_, copyErr := io.CopyBuffer(entry, stream, buf)
		closeErr := stream.Close()
		if copyErr != nil || closeErr != nil {
			// Bytes for this entry are already on the wire, so the archive is
			// short: stop instead of writing a header over a partial entry.
			log.Printf("download archive: stopped mid-entry %s: copy=%v close=%v",
				asset.ID, copyErr, closeErr)
			return
		}
	}
	if err := zw.Close(); err != nil {
		log.Printf("download archive: close: %v", err)
	}
}

// w5ArchiveFileName turns the client's archiveName into a download name that
// cannot escape the attachment directory.
func w5ArchiveFileName(name string) string {
	name = strings.TrimSpace(name)
	name = strings.TrimSuffix(name, ".zip")
	name = strings.TrimSpace(path.Base(strings.ReplaceAll(name, `\`, "/")))
	if name == "" || name == "." || name == ".." || name == "/" {
		return "immich-download-" + time.Now().UTC().Format("20060102T150405Z") + ".zip"
	}
	return name + ".zip"
}

// w5ArchiveEntryName gives each entry the asset's original name, falling back to
// its id, and disambiguates repeats instead of overwriting them.
func w5ArchiveEntryName(asset *store.Asset, used map[string]bool) string {
	name := path.Base(strings.ReplaceAll(asset.OriginalFileName, `\`, "/"))
	if name == "" || name == "." || name == ".." || name == "/" {
		name = asset.ID
	}
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	candidate := name
	for i := 1; used[candidate]; i++ {
		candidate = stem + "-" + strconv.Itoa(i) + ext
	}
	used[candidate] = true
	return candidate
}

// w5JobCountsDTO is the jobCounts/statistics object. Immich's job surfaces are
// read by the mobile client by key, so the six keys and their names are fixed.
func w5JobCountsDTO(stats store.QueueStats) map[string]any {
	return map[string]any{
		"active":    stats.Active,
		"completed": stats.Completed,
		"failed":    stats.Failed,
		"delayed":   stats.Delayed,
		"waiting":   stats.Waiting,
		"paused":    stats.Paused,
	}
}

// w5PausedTypes turns the paused-queue names into a lookup, so a response that
// lists every queue pays one meta query rather than one per queue.
func w5PausedTypes(names []string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, name := range names {
		out[name] = true
	}
	return out
}

func (h *Handler) w5QueueDTO(name, jobType string) map[string]any {
	stats, err := h.st.QueueStatistics(jobType)
	if err != nil {
		stats = store.QueueStats{}
	}
	return w5QueueDTOFrom(name, stats, h.st.IsQueuePaused(jobType))
}

// w5QueueDTOFrom renders one queue from counts the caller already has.
func w5QueueDTOFrom(name string, stats store.QueueStats, paused bool) map[string]any {
	if paused {
		stats.Paused = stats.Waiting
	}
	return map[string]any{
		"name":       name,
		"isPaused":   paused,
		"statistics": w5JobCountsDTO(stats),
	}
}

func (h *Handler) handleListQueues(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	// One scan of jobs and one meta query answer all three queues; the loop this
	// replaced issued a count and two pause lookups per queue and measured 69 s
	// against the live library.
	counts, err := h.st.QueueCounts()
	if err != nil {
		counts = nil
	}
	paused := w5PausedTypes(h.st.QueuePausedNames())
	out := make([]map[string]any, 0, len(w5QueueTypes))
	for _, name := range []string{"faceDetection", "ocr", "smartSearch"} {
		jobType := w5QueueTypes[name]
		out = append(out, w5QueueDTOFrom(name, counts[jobType], paused[jobType]))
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
