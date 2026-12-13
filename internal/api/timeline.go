package api

import (
	"crypto/md5"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/andreisugu/stainich/internal/store"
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

	rows, err := h.st.GetTimeBucketRows(auth.User.ID, timeBucket, albumID, isFav, isTrashed, visibility, q.Get("order"))
	if err != nil {
		writeJSON(w, http.StatusOK, emptyBucketDTO())
		return
	}
	writeJSON(w, http.StatusOK, bucketDTO(rows))
}

// timelineBucketDTO is the column-oriented page the app decodes: sixteen parallel
// arrays, one entry per asset. A struct, not a map plus sixteen []any, because the
// page is a month of the library at once and every element of a []any costs an
// interface header and a boxing allocation that the encoder then has to reflect
// over.
//
// The element types are pointers, not values, and carry no omitempty: the app
// indexes these arrays by asset, so an absent place name has to arrive as an
// explicit null rather than as a missing or empty string.
type timelineBucketDTO struct {
	ID               []string               `json:"id"`
	City             []*string              `json:"city"`
	Country          []*string              `json:"country"`
	Duration         []string               `json:"duration"`
	FileCreatedAt    []string               `json:"fileCreatedAt"`
	IsFavorite       []bool                 `json:"isFavorite"`
	IsImage          []bool                 `json:"isImage"`
	IsTrashed        []bool                 `json:"isTrashed"`
	LivePhotoVideoID []*string              `json:"livePhotoVideoId"`
	LocalOffsetHours []float64              `json:"localOffsetHours"`
	OwnerID          []string               `json:"ownerId"`
	ProjectionType   []*string              `json:"projectionType"`
	Ratio            []float64              `json:"ratio"`
	Stack            []*timelineBucketStack `json:"stack"`
	Thumbhash        []*string              `json:"thumbhash"`
	Visibility       []string               `json:"visibility"`
}

// timelineBucketStack is the stack column of a bucket page. Stainich does not
// group the timeline into stacks, so every entry is a nil pointer: the column is
// part of the wire contract, and what the app needs from it is one null per asset.
type timelineBucketStack struct{}

func bucketDTO(rows []store.TimeBucketRow) timelineBucketDTO {
	out := timelineBucketDTO{
		ID:               make([]string, 0, len(rows)),
		City:             make([]*string, 0, len(rows)),
		Country:          make([]*string, 0, len(rows)),
		Duration:         make([]string, 0, len(rows)),
		FileCreatedAt:    make([]string, 0, len(rows)),
		IsFavorite:       make([]bool, 0, len(rows)),
		IsImage:          make([]bool, 0, len(rows)),
		IsTrashed:        make([]bool, 0, len(rows)),
		LivePhotoVideoID: make([]*string, 0, len(rows)),
		LocalOffsetHours: make([]float64, 0, len(rows)),
		OwnerID:          make([]string, 0, len(rows)),
		ProjectionType:   make([]*string, 0, len(rows)),
		Ratio:            make([]float64, 0, len(rows)),
		Stack:            make([]*timelineBucketStack, 0, len(rows)),
		Thumbhash:        make([]*string, 0, len(rows)),
		Visibility:       make([]string, 0, len(rows)),
	}
	for i := range rows {
		r := &rows[i]
		out.ID = append(out.ID, r.ID)
		out.City = append(out.City, strOrNil(r.City))
		out.Country = append(out.Country, strOrNil(r.Country))
		out.Duration = append(out.Duration, bucketDuration(r.DurationMs))
		out.FileCreatedAt = append(out.FileCreatedAt, isoTime(r.FileCreatedAt))
		out.IsFavorite = append(out.IsFavorite, r.IsFavorite)
		out.IsImage = append(out.IsImage, r.Type == "IMAGE")
		out.IsTrashed = append(out.IsTrashed, r.IsTrashed)
		out.LivePhotoVideoID = append(out.LivePhotoVideoID, r.LivePhotoVideoID)
		out.LocalOffsetHours = append(out.LocalOffsetHours, 0)
		out.OwnerID = append(out.OwnerID, r.OwnerID)
		out.ProjectionType = append(out.ProjectionType, strOrNil(r.ProjectionType))
		ratio := 1.0
		if r.Width != nil && r.Height != nil && *r.Height > 0 {
			ratio = float64(*r.Width) / float64(*r.Height)
		}
		out.Ratio = append(out.Ratio, ratio)
		out.Stack = append(out.Stack, nil)
		out.Thumbhash = append(out.Thumbhash, strOrNil(r.Thumbhash))
		vis := r.Visibility
		if vis == "" {
			vis = "timeline"
		}
		out.Visibility = append(out.Visibility, vis)
	}
	return out
}

func emptyBucketDTO() timelineBucketDTO {
	return bucketDTO(nil)
}

// w5ZeroDuration is what a photo reports for a duration it does not have. The
// mobile model requires the field, and formatting the same five characters for
// every still on a timeline page is pure CPU against a fixed answer.
const w5ZeroDuration = "0:00:00.00000"

func bucketDuration(ms *int64) string {
	if ms == nil || *ms <= 0 {
		return w5ZeroDuration
	}
	value := *ms
	hours := value / 3_600_000
	minutes := (value % 3_600_000) / 60_000
	seconds := (value % 60_000) / 1000
	frac := (value % 1000) * 100
	return fmt.Sprintf("%d:%02d:%02d.%05d", hours, minutes, seconds, frac)
}

// ---- Collections (frugal stubs) ----

// handleFolderUniquePaths answers GET /view/folder/unique-paths: every folder the
// user can browse, sorted. It reads the folder aggregate, so the answer is a
// primary-key range over a few thousand summaries rather than a directory scan
// of the library.
func (h *Handler) handleFolderUniquePaths(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	paths, err := h.st.UniqueFolderPaths(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list folders")
		return
	}
	if paths == nil {
		paths = []string{}
	}
	writeJSON(w, http.StatusOK, paths)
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
			"createdAt":      isoTime(stainichStartedAt),
			"updatedAt":      isoTime(stainichStartedAt),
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
	_, _ = w.Write([]byte(`0{"sid":"stainich","upgrades":[],"pingInterval":25000,"pingTimeout":20000,"maxPayload":1000000}`))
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
