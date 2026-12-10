package api

import (
	"crypto/md5"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"chaonius/piclite/internal/store"
)

// ---- Timeline ----

func (h *Handler) handleTimelineBuckets(w http.ResponseWriter, r *http.Request) {
	auth := h.requireAuth(w, r)
	if auth == nil {
		return
	}
	q := r.URL.Query()
	albumID := strings.TrimSpace(q.Get("albumId"))
	if auth.IsSharedLink() && auth.SharedLink.AlbumID != nil {
		albumID = *auth.SharedLink.AlbumID
	}
	visibility := strings.TrimSpace(q.Get("visibility"))
	if visibility == "" {
		visibility = "timeline"
	}
	if visibility == "locked" && !auth.IsElevated() {
		writeError(w, http.StatusForbidden, "Session is locked")
		return
	}
	isFav := boolQueryParam(r, "isFavorite")
	isTrashed := boolQueryParam(r, "isTrashed")
	if isTrashed == nil {
		notTrashed := false
		isTrashed = &notTrashed
	}

	buckets, err := h.st.GetTimeBuckets(auth.User.ID, albumID, isFav, isTrashed, visibility, q.Get("order"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not load time buckets")
		return
	}
	out := make([]map[string]any, 0, len(buckets))
	for _, b := range buckets {
		out = append(out, map[string]any{"timeBucket": b.TimeBucket, "count": b.Count})
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleTimelineBucket(w http.ResponseWriter, r *http.Request) {
	auth := h.requireAuth(w, r)
	if auth == nil {
		return
	}
	q := r.URL.Query()
	timeBucket := strings.TrimSpace(q.Get("timeBucket"))
	if timeBucket == "" {
		writeError(w, http.StatusBadRequest, "timeBucket is required")
		return
	}
	albumID := strings.TrimSpace(q.Get("albumId"))
	if auth.IsSharedLink() && auth.SharedLink.AlbumID != nil {
		albumID = *auth.SharedLink.AlbumID
	}
	visibility := strings.TrimSpace(q.Get("visibility"))
	if visibility == "" {
		visibility = "timeline"
	}
	if visibility == "locked" && !auth.IsElevated() {
		writeError(w, http.StatusForbidden, "Session is locked")
		return
	}
	isFav := boolQueryParam(r, "isFavorite")
	isTrashed := boolQueryParam(r, "isTrashed")
	if isTrashed == nil {
		notTrashed := false
		isTrashed = &notTrashed
	}

	assets, err := h.st.GetTimeBucketAssets(auth.User.ID, timeBucket, albumID, isFav, isTrashed, visibility, q.Get("order"))
	if err != nil {
		writeJSON(w, http.StatusOK, emptyBucketDTO())
		return
	}

	ids := make([]string, 0, len(assets))
	cities := make([]any, 0, len(assets))
	countries := make([]any, 0, len(assets))
	durations := make([]string, 0, len(assets))
	fileCreatedAt := make([]string, 0, len(assets))
	isFavorite := make([]bool, 0, len(assets))
	isImage := make([]bool, 0, len(assets))
	isTrashedList := make([]bool, 0, len(assets))
	livePhotoVideoID := make([]any, 0, len(assets))
	localOffsetHours := make([]float64, 0, len(assets))
	ownerID := make([]string, 0, len(assets))
	projectionType := make([]any, 0, len(assets))
	ratio := make([]float64, 0, len(assets))
	stacks := make([]any, 0, len(assets))
	thumbhash := make([]any, 0, len(assets))
	visibilityList := make([]string, 0, len(assets))

	for i := range assets {
		a := &assets[i]
		ids = append(ids, a.ID)
		durations = append(durations, bucketDuration(a.DurationMs))
		fileCreatedAt = append(fileCreatedAt, isoTime(a.FileCreatedAt))
		isFavorite = append(isFavorite, a.IsFavorite)
		isImage = append(isImage, a.Type == "IMAGE")
		isTrashedList = append(isTrashedList, a.DeletedAt != nil)
		livePhotoVideoID = append(livePhotoVideoID, a.LivePhotoVideoID)
		localOffsetHours = append(localOffsetHours, 0)
		ownerID = append(ownerID, a.OwnerID)
		r := 1.0
		if a.Width != nil && a.Height != nil && *a.Height > 0 {
			r = float64(*a.Width) / float64(*a.Height)
		}
		ratio = append(ratio, r)
		stacks = append(stacks, nil)
		thumbhash = append(thumbhash, strOrNil(a.Thumbhash))
		vis := a.Visibility
		if vis == "" {
			vis = "timeline"
		}
		visibilityList = append(visibilityList, vis)

		var city, country, projection any
		if a.Exif != nil {
			city = strOrNil(a.Exif.City)
			country = strOrNil(a.Exif.Country)
			projection = strOrNil(a.Exif.ProjectionType)
		}
		cities = append(cities, city)
		countries = append(countries, country)
		projectionType = append(projectionType, projection)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"id":               ids,
		"city":             cities,
		"country":          countries,
		"duration":         durations,
		"fileCreatedAt":    fileCreatedAt,
		"isFavorite":       isFavorite,
		"isImage":          isImage,
		"isTrashed":        isTrashedList,
		"livePhotoVideoId": livePhotoVideoID,
		"localOffsetHours": localOffsetHours,
		"ownerId":          ownerID,
		"projectionType":   projectionType,
		"ratio":            ratio,
		"stack":            stacks,
		"thumbhash":        thumbhash,
		"visibility":       visibilityList,
	})
}

func emptyBucketDTO() map[string]any {
	return map[string]any{
		"id":               []string{},
		"city":             []any{},
		"country":          []any{},
		"duration":         []string{},
		"fileCreatedAt":    []string{},
		"isFavorite":       []bool{},
		"isImage":          []bool{},
		"isTrashed":        []bool{},
		"livePhotoVideoId": []any{},
		"localOffsetHours": []float64{},
		"ownerId":          []string{},
		"projectionType":   []any{},
		"ratio":            []float64{},
		"stack":            []any{},
		"thumbhash":        []any{},
		"visibility":       []string{},
	}
}

func bucketDuration(ms *int64) string {
	var value int64
	if ms != nil && *ms > 0 {
		value = *ms
	}
	hours := value / 3_600_000
	minutes := (value % 3_600_000) / 60_000
	seconds := (value % 60_000) / 1000
	frac := (value % 1000) * 100
	return fmt.Sprintf("%d:%02d:%02d.%05d", hours, minutes, seconds, frac)
}

// ---- Collections (frugal stubs) ----

func (h *Handler) handlePartners(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireUser(w, r); auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, []any{})
}

func (h *Handler) handleStacks(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireUser(w, r); auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, []any{})
}

func (h *Handler) handleTags(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireUser(w, r); auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, []any{})
}

func (h *Handler) handleNotifications(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireUser(w, r); auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, []any{})
}

func (h *Handler) handleFolderUniquePaths(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireUser(w, r); auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, []any{})
}

func (h *Handler) handleLibraries(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	out := make([]map[string]any, 0, 4)
	if h.cfg == nil {
		writeJSON(w, http.StatusOK, out)
		return
	}
	prefixes := make([]store.LibraryPrefix, 0, len(h.cfg.Libraries))
	for _, lib := range h.cfg.Libraries {
		prefixes = append(prefixes, store.LibraryPrefix{
			ID:     stableLibraryUUID(lib.Prefix),
			Prefix: lib.Prefix,
		})
	}
	counts := map[string]int{}
	if h.st != nil {
		var err error
		counts, err = h.st.CountAssetsByLibrary(prefixes)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not count library assets")
			return
		}
	}
	for _, lib := range h.cfg.Libraries {
		id := stableLibraryUUID(lib.Prefix)
		out = append(out, map[string]any{
			"id":             id,
			"ownerId":        auth.User.ID,
			"name":           lib.Name,
			"createdAt":      isoTime(picliteStartedAt),
			"updatedAt":      isoTime(picliteStartedAt),
			"assetCount":     counts[id],
			"importPaths":    []string{lib.Prefix},
			"excludedAssets": []any{},
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- Socket.IO stub ----

func (h *Handler) handleSocketIOGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`0{"sid":"piclite","upgrades":[],"pingInterval":25000,"pingTimeout":20000,"maxPayload":1000000}`))
}

func (h *Handler) handleSocketIOPost(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

// ---- helpers ----

func boolQueryParam(r *http.Request, name string) *bool {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return nil
	}
	value, err := strconv.ParseBool(raw)
	if err != nil {
		return nil
	}
	return &value
}

func stableLibraryUUID(name string) string {
	sum := md5.Sum([]byte(name))
	return fmt.Sprintf("%x-%x-%x-%x-%x", sum[0:4], sum[4:6], sum[6:8], sum[8:10], sum[10:16])
}
