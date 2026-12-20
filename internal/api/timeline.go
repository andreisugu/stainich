package api

import (
	"crypto/md5"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/andreisugu/stainich/internal/live"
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

	buckets, err := h.st.GetTimeBucketsWithFilter(store.TimeBucketFilter{
		OwnerID: auth.User.ID, AlbumID: albumID, IsFavorite: isFav, IsTrashed: isTrashed,
		Visibility: visibility, Order: q.Get("order"), HasCoordinates: boolQueryParam(r, "hasCoordinates"),
	})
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

	rows, err := h.st.GetTimeBucketRowsWithFilter(store.TimeBucketFilter{
		OwnerID: auth.User.ID, TimeBucket: timeBucket, AlbumID: albumID, IsFavorite: isFav, IsTrashed: isTrashed,
		Visibility: visibility, Order: q.Get("order"), HasCoordinates: boolQueryParam(r, "hasCoordinates"),
	})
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

// ---- Socket.IO long-polling ----
//
// The mobile app and the Web UI both keep a Socket.IO client open to know when
// an upload, a delete or a metadata edit happened elsewhere. Engine.IO v4 over
// HTTP long-polling is the whole protocol this server speaks: the handshake
// opens a session in the hub, GET polls it, POST acknowledges or closes it, and
// an event reaches the client as one `42["name",payload]` packet.
//
// No websocket upgrade is offered (`upgrades: []`), which costs nothing: a
// polling transport is what both clients fall back to, and a websocket would
// need a hijacked connection and a per-frame budget the hub does not have.

// socketIOOpenPacket is the Engine.IO v4 open packet. The intervals match what
// the client is told: it pings every 25s and gives up after 20s of silence, so a
// poll that has nothing to say answers with a ping well inside that window.
func socketIOOpenPacket(sid string) string {
	return `0{"sid":"` + sid + `","upgrades":[],"pingInterval":25000,"pingTimeout":20000,"maxPayload":1000000}`
}

// socketIOPollWait bounds one GET. It is shorter than a typical reverse proxy's
// idle timeout, so a proxy does not cut the poll and hand the client a 502.
const socketIOPollWait = 20 * time.Second

// socketIOMaxBody caps the POST body. The largest packet a client sends is a
// connect acknowledgement; nothing legitimate is close to 64 KiB.
const socketIOMaxBody = 64 << 10

func (h *Handler) handleSocketIOGet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
	w.Header().Set("Cache-Control", "no-store")
	sid := strings.TrimSpace(r.URL.Query().Get("sid"))

	if sid == "" {
		// The handshake is unauthenticated on the native clients: they open the
		// transport before they have a token. A token that is present is used,
		// so an anonymous session never receives another user's events; a
		// token that is absent still gets a valid open packet, because refusing
		// the handshake makes the client retry forever instead of falling back.
		userID := ""
		if auth, err := h.authenticate(r); err == nil && auth != nil && auth.User != nil {
			userID = auth.User.ID
		}
		newSID, ok := h.live.OpenSession(userID)
		if !ok {
			// Only reached when the hub is full (64 live sessions) or shutting
			// down. A plain 503 makes the client come back rather than treat the
			// transport as broken.
			writeError(w, http.StatusServiceUnavailable, "Too many live sessions")
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(socketIOOpenPacket(newSID)))
		return
	}

	// The poll blocks until an event arrives, the 20 second window closes, the
	// client goes away, or the hub is closed by shutdown. r.Context() covers the
	// first and the third; Close() covers the fourth.
	packets, ok := h.live.Poll(r.Context(), sid, socketIOPollWait)
	if !ok {
		writeJSON(w, http.StatusBadRequest, map[string]any{"code": 1, "message": "Session ID unknown"})
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(live.EncodePollingPayload(packets)))
}

func (h *Handler) handleSocketIOPost(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
	w.Header().Set("Cache-Control", "no-store")
	sid := strings.TrimSpace(r.URL.Query().Get("sid"))
	body, _ := io.ReadAll(io.LimitReader(r.Body, socketIOMaxBody))
	packet := strings.TrimSpace(string(body))

	if sid != "" {
		switch {
		case strings.HasPrefix(packet, "1"):
			// Engine.IO close: the client is done with this session.
			h.live.CloseSession(sid)
		case strings.Contains(packet, "40"):
			// Socket.IO namespace connect ("40", or "40/api," for the default
			// namespace). A v4 client waits for the ack before it subscribes, so
			// without one it reconnects in a loop and never sees an event.
			h.live.EnqueueRaw(sid, `40{"sid":"`+sid+`"}`)
		}
	}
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
