package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/andreisugu/stainich/internal/store"
)

// syncPageSize is the page size used for every paginated sync stream query so
// SQLite never materialises the whole library at once.
const syncPageSize = 500

// syncTypesOrder mirrors Immich's SYNC_TYPES_ORDER so multi-type requests are
// streamed in the order the official mobile client expects.
var syncTypesOrder = []string{
	"PendingResetV1",
	"AuthUsersV1",
	"AuthUsersV2",
	"UsersV1",
	"PartnersV1",
	"AssetsV1",
	"AssetsV2",
	"StacksV1",
	"PartnerAssetsV1",
	"PartnerAssetsV2",
	"PartnerStacksV1",
	"AlbumAssetsV1",
	"AlbumAssetsV2",
	"AlbumsV1",
	"AlbumsV2",
	"AlbumsV3",
	"AlbumUsersV1",
	"AlbumToAssetsV1",
	"AssetExifsV1",
	"AlbumAssetExifsV1",
	"AssetOcrV1",
	"PartnerAssetExifsV1",
	"MemoriesV1",
	"MemoriesV2",
	"MemoryToAssetsV1",
	"MemoryToAssetsV2",
	"PeopleV1",
	"AssetFacesV1",
	"AssetFacesV2",
	"AssetFacesV3",
	"UserMetadataV1",
	"AssetMetadataV1",
	"AssetEditsV1",
}

// syncEnvelope is one NDJSON line of the Sync Stream v2 response.
type syncEnvelope struct {
	Type string `json:"type"`
	Data any    `json:"data"`
	Ack  string `json:"ack"`
}

// syncFlushEvery is the number of streamed entities between network flushes.
// Flushing every line costs one write syscall per asset and turns a 221k-row
// sync into minutes of syscall and packet overhead.
const syncFlushEvery = 64

// syncBufferSize is the pooled buffer each stream batches its NDJSON lines into.
// json.Encoder emits a line with one or more Write calls, and every one of them
// reaches the ResponseWriter — and through it the gzip writer, the socket and
// the TCP segment — on its own. 32 KiB holds roughly a hundred asset lines,
// more than one flush cadence, so a flush leaves with a full buffer.
const syncBufferSize = 32 << 10

var syncBufferPool = sync.Pool{
	New: func() any { return bufio.NewWriterSize(io.Discard, syncBufferSize) },
}

type syncStream struct {
	enc    *json.Encoder
	bw     *bufio.Writer
	fl     http.Flusher
	unsent int
}

func newSyncStream(w http.ResponseWriter) *syncStream {
	bw := syncBufferPool.Get().(*bufio.Writer)
	bw.Reset(w)
	flusher, _ := w.(http.Flusher)
	return &syncStream{enc: json.NewEncoder(bw), bw: bw, fl: flusher}
}

func (s *syncStream) emit(entityType, updateID string, data any) error {
	if err := s.enc.Encode(syncEnvelope{
		Type: entityType,
		Data: data,
		Ack:  entityType + "|" + updateID,
	}); err != nil {
		return err
	}
	s.unsent++
	if s.unsent >= syncFlushEvery {
		s.flush()
	}
	return nil
}

// flush hands buffered lines to the network. emit calls it on a cadence and
// the handler calls it once more before the stream ends.
func (s *syncStream) flush() {
	s.unsent = 0
	if s.bw != nil {
		// The encoder's bytes are still in the buffer until they are pushed to
		// the ResponseWriter; flushing the transport without this writes nothing.
		_ = s.bw.Flush()
	}
	if s.fl != nil {
		s.fl.Flush()
	}
}

// close flushes what is left and returns the buffer to the pool, so a stream of
// any length reuses one allocation instead of one per response.
func (s *syncStream) close() {
	bw := s.bw
	if bw == nil {
		return
	}
	s.flush()
	bw.Reset(io.Discard)
	syncBufferPool.Put(bw)
	s.bw = nil
}

// ---- Sync ack endpoints ----

func (h *Handler) handleSyncAckGet(w http.ResponseWriter, r *http.Request) {
	auth := h.requireAuth(w, r)
	if auth == nil {
		return
	}
	if auth.Session == nil {
		writeError(w, http.StatusForbidden, "Sync endpoints cannot be used with API keys")
		return
	}
	checkpoints, err := h.st.GetSyncCheckpoints(auth.Session.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not load sync state")
		return
	}
	out := make([]map[string]any, 0, len(checkpoints))
	for _, cp := range checkpoints {
		out = append(out, map[string]any{"type": cp.Type, "ack": cp.Ack})
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleSyncAckSet(w http.ResponseWriter, r *http.Request) {
	auth := h.requireAuth(w, r)
	if auth == nil {
		return
	}
	if auth.Session == nil {
		writeError(w, http.StatusForbidden, "Sync endpoints cannot be used with API keys")
		return
	}
	// The phone echoes every ack it received, which for a 221k-asset library is
	// ~11 MiB of JSON — far past readJSON's 2 MiB cap, so the whole POST used to
	// fail with 400 and the session never stored a checkpoint. Stream the array
	// instead and keep only the latest ack per entity type, which is all the
	// checkpoints need.
	acks, err := decodeSyncAckList(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	for _, ack := range acks {
		if strings.HasPrefix(ack, "SyncResetV1|") {
			if err := h.st.DeleteSyncAcks(auth.Session.ID, nil); err != nil {
				writeError(w, http.StatusInternalServerError, "Could not reset sync state")
				return
			}
			if err := h.st.SetSessionPendingSyncReset(auth.Session.ID, false); err != nil {
				writeError(w, http.StatusInternalServerError, "Could not reset sync state")
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	if err := h.st.SetSyncAckMap(auth.Session.ID, acks); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// decodeSyncAckList streams a {"acks": [...]} body of any size and returns the
// latest ack per entity type, as "Type|updateId". Malformed entries are skipped
// so one bad ack cannot reject the whole batch.
func decodeSyncAckList(body io.Reader) (map[string]string, error) {
	dec := json.NewDecoder(body)
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("expected JSON object")
	}
	acks := make(map[string]string)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := keyTok.(string)
		if key != "acks" {
			var skip any
			if err := dec.Decode(&skip); err != nil {
				return nil, err
			}
			continue
		}
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if d, ok := tok.(json.Delim); !ok || d != '[' {
			return nil, errors.New("acks must be an array")
		}
		for dec.More() {
			var ack string
			if err := dec.Decode(&ack); err != nil {
				return nil, err
			}
			ack = strings.TrimSpace(ack)
			if ack == "" {
				continue
			}
			i := strings.IndexByte(ack, '|')
			if i <= 0 || i == len(ack)-1 {
				continue
			}
			acks[ack[:i]] = ack
		}
		if _, err := dec.Token(); err != nil { // closing ']'
			return nil, err
		}
	}
	return acks, nil
}

func (h *Handler) handleSyncAckDelete(w http.ResponseWriter, r *http.Request) {
	auth := h.requireAuth(w, r)
	if auth == nil {
		return
	}
	if auth.Session == nil {
		writeError(w, http.StatusForbidden, "Sync endpoints cannot be used with API keys")
		return
	}
	var body struct {
		Types []string `json:"types"`
	}
	_ = readJSON(r, &body)
	if err := h.st.DeleteSyncAcks(auth.Session.ID, body.Types); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not delete sync state")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleSyncFullSync(w http.ResponseWriter, r *http.Request) {
	auth := h.requireAuth(w, r)
	if auth == nil {
		return
	}
	if auth.Session == nil {
		writeError(w, http.StatusForbidden, "Sync endpoints cannot be used with API keys")
		return
	}
	if err := h.st.DeleteSyncAcks(auth.Session.ID, nil); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not reset sync state")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- Sync stream ----

// handleSyncStream streams the requested entity types as NDJSON.
//
// The request context is threaded into every stream helper and checked in every
// loop. Walking a large library takes long enough that a client disconnect or a
// shutdown signal lands in the middle of it: without the check the handler kept
// encoding page after page to a socket nobody was reading, so SIGTERM could not
// finish the stream before the shutdown deadline and the process was killed.
func (h *Handler) handleSyncStream(w http.ResponseWriter, r *http.Request) {
	auth := h.requireAuth(w, r)
	if auth == nil {
		return
	}
	if auth.Session == nil {
		writeError(w, http.StatusForbidden, "Sync endpoints cannot be used with API keys")
		return
	}
	sess := auth.Session
	ctx := r.Context()

	var body struct {
		Types []string `json:"types"`
		Reset bool     `json:"reset"`
	}
	_ = readJSON(r, &body)

	if body.Reset {
		if err := h.st.DeleteSyncAcks(sess.ID, nil); err != nil {
			writeError(w, http.StatusInternalServerError, "Could not reset sync state")
			return
		}
		if err := h.st.SetSessionPendingSyncReset(sess.ID, false); err != nil {
			writeError(w, http.StatusInternalServerError, "Could not reset sync state")
			return
		}
		sess.IsPendingSync = false
	}

	checkpoints, err := h.st.GetSyncCheckpoints(sess.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not load sync state")
		return
	}
	ackByType := make(map[string]string, len(checkpoints))
	for _, cp := range checkpoints {
		ackByType[cp.Type] = cp.Ack
	}

	w.Header().Set("Content-Type", "application/jsonlines+json")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	out := newSyncStream(w)
	// Every return path, cancellation included, flushes what is buffered and
	// hands the buffer back to the pool.
	defer out.close()
	// Commit the response line before the first query runs. The app shows a
	// spinner until the headers arrive, and the first page of a cold 221k-asset
	// library can take a second: flushing now moves that wait onto the first
	// entity line instead of onto the connection. Flushing before any bytes is
	// safe under the gzip writer — it emits the gzip header and an empty sync
	// block, which decodes to the empty prefix the stream then extends.
	out.flush()

	wanted := make(map[string]bool, len(body.Types))
	for _, t := range body.Types {
		wanted[t] = true
	}
	pendingReset := sess.IsPendingSync && !body.Reset
	if pendingReset && !wanted["PendingResetV1"] {
		// Legacy clients do not know PendingResetV1. Preserve their original
		// full-reset handshake unless they explicitly requested the v4 event.
		if out.emit("SyncResetV1", "reset", struct{}{}) != nil {
			return
		}
		_ = out.emit("SyncCompleteV1", store.NewUpdateID(), struct{}{})
		out.flush()
		return
	}

	for _, reqType := range syncTypesOrder {
		if !wanted[reqType] {
			continue
		}
		// Between types as well as inside them: a request for twelve types must
		// stop after the first one when the client is gone.
		if err := ctx.Err(); err != nil {
			return
		}
		if err := h.streamSyncTypePending(ctx, out, auth.User.ID, reqType, ackByType, pendingReset); err != nil {
			// Client disconnected, shutdown, or the store failed; stop quietly.
			return
		}
		// A type that ended on a partial batch must not sit in the buffer while
		// the next type runs its own query. This is at most one flush per type,
		// so the cadence inside a type is untouched.
		if out.unsent > 0 {
			out.flush()
		}
	}

	// Reaching here means the walk finished, so the client gets the completion
	// line it acks. A cancelled stream deliberately does not.
	_ = out.emit("SyncCompleteV1", store.NewUpdateID(), struct{}{})
	out.flush()
}

func (h *Handler) streamSyncType(ctx context.Context, out *syncStream, ownerID, reqType string, acks map[string]string) error {
	return h.streamSyncTypePending(ctx, out, ownerID, reqType, acks, false)
}

func (h *Handler) streamSyncTypePending(ctx context.Context, out *syncStream, ownerID, reqType string, acks map[string]string, pendingReset bool) error {
	switch reqType {
	case "PendingResetV1":
		if !pendingReset {
			return nil
		}
		return out.emit("SyncPendingResetV1", store.NewUpdateID(), struct{}{})
	case "AuthUsersV1":
		return h.streamAuthUsers(ctx, out, ownerID, false, acks)
	case "AuthUsersV2":
		return h.streamAuthUsers(ctx, out, ownerID, true, acks)
	case "UsersV1":
		return h.streamUsers(ctx, out, acks)
	case "AssetsV2":
		return h.streamAssets(ctx, out, ownerID, acks)
	case "AssetExifsV1":
		return h.streamAssetExifs(ctx, out, ownerID, acks)
	case "AlbumsV1":
		return h.streamAlbums(ctx, out, ownerID, false, acks)
	case "AlbumsV2":
		return h.streamAlbums(ctx, out, ownerID, true, acks)
	case "AlbumsV3":
		return h.streamAlbumsV3(ctx, out, ownerID, acks)
	case "AlbumUsersV1":
		return h.streamAlbumUsers(ctx, out, ownerID, acks)
	case "AlbumToAssetsV1":
		return h.streamAlbumToAssets(ctx, out, ownerID, acks)
	case "PeopleV1":
		return h.streamPeople(ctx, out, ownerID, acks)
	case "AssetFacesV2":
		return h.streamAssetFaces(ctx, out, ownerID, "AssetFaceV2", acks)
	case "AssetFacesV3":
		return h.streamAssetFaces(ctx, out, ownerID, "AssetFaceV3", acks)
	case "AssetMetadataV1":
		return h.streamAssetMetadata(ctx, out, ownerID, acks)
	case "PartnersV1":
		return h.streamPartners(ctx, out, ownerID, acks)
	case "PartnerAssetsV2":
		return h.streamPartnerAssets(ctx, out, ownerID, acks)
	case "PartnerAssetExifsV1":
		return h.streamPartnerAssetExifs(ctx, out, ownerID, acks)
	case "StacksV1":
		return h.streamStacks(ctx, out, ownerID, false, acks)
	case "PartnerStacksV1":
		return h.streamStacks(ctx, out, ownerID, true, acks)
	case "AssetOcrV1":
		return h.streamAssetOcr(ctx, out, ownerID, acks)
	case "AssetEditsV1":
		return h.streamAssetEdits(ctx, out, ownerID, acks)
	case "MemoriesV1":
		return h.streamMemories(ctx, out, ownerID, false, acks)
	case "MemoriesV2":
		return h.streamMemories(ctx, out, ownerID, true, acks)
	case "MemoryToAssetsV1":
		return h.streamMemoryAssets(ctx, out, ownerID, false, acks)
	case "MemoryToAssetsV2":
		return h.streamMemoryAssets(ctx, out, ownerID, true, acks)
	case "AlbumAssetsV2":
		return h.streamAlbumAssetsV2(ctx, out, ownerID, acks)
	case "AlbumAssetExifsV1":
		return h.streamAlbumAssetExifs(ctx, out, ownerID, acks)
	default:
		// AssetsV1 and PartnerAssetsV1 are deprecated in Immich v3.4.2 itself,
		// in favour of their V2 types, so they stream cleanly with no items.
		return nil
	}
}

func (h *Handler) streamAuthUsers(ctx context.Context, out *syncStream, userID string, v2 bool, acks map[string]string) error {
	entityType := "AuthUserV1"
	if v2 {
		entityType = "AuthUserV2"
	}
	users, err := h.st.ListUserAfter(userID, checkpointUpdateID(acks, entityType))
	if err != nil {
		return err
	}
	for i := range users {
		if err := ctx.Err(); err != nil {
			return err
		}
		u := &users[i]
		_, _, photoBytes, videoBytes, usageErr := h.st.GetUserUsage(u.ID)
		if usageErr != nil {
			photoBytes, videoBytes = 0, 0
		}
		// AuthUserV1 carries oauthId as a string, AuthUserV2 as nullable, so an
		// unlinked account is "" in one and null in the other.
		oauth := any(u.OAuthID)
		if v2 {
			oauth = nil
			if u.OAuthID != "" {
				oauth = u.OAuthID
			}
		}
		data := map[string]any{
			"id":                u.ID,
			"name":              u.Name,
			"email":             u.Email,
			"avatarColor":       avatarColorOrDefault(u.AvatarColor),
			"deletedAt":         isoTimePtr(u.DeletedAt),
			"hasProfileImage":   u.HasProfileImage,
			"profileChangedAt":  isoTime(u.ProfileChangedAt),
			"isAdmin":           u.IsAdmin,
			"pinCode":           nil,
			"oauthId":           oauth,
			"storageLabel":      strOrNil(u.StorageLabel),
			"quotaSizeInBytes":  u.QuotaSizeInBytes,
			"quotaUsageInBytes": photoBytes + videoBytes,
		}
		if err := out.emit(entityType, u.UpdateID, data); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) streamUsers(ctx context.Context, out *syncStream, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter("", "UserDeleteV1", checkpointUpdateID(acks, "UserDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec := &deletes[i]
		if err := out.emit("UserDeleteV1", rec.UpdateID, userDeleteV1DTO{UserID: rec.EntityID}); err != nil {
			return err
		}
	}
	users, err := h.st.ListUsersAfter(checkpointUpdateID(acks, "UserV1"))
	if err != nil {
		return err
	}
	for i := range users {
		if err := ctx.Err(); err != nil {
			return err
		}
		u := &users[i]
		data := map[string]any{
			"id":               u.ID,
			"name":             u.Name,
			"email":            u.Email,
			"avatarColor":      avatarColorOrDefault(u.AvatarColor),
			"deletedAt":        isoTimePtr(u.DeletedAt),
			"hasProfileImage":  u.HasProfileImage,
			"profileChangedAt": isoTime(u.ProfileChangedAt),
		}
		if err := out.emit("UserV1", u.UpdateID, data); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) streamAssets(ctx context.Context, out *syncStream, ownerID string, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter(ownerID, "AssetDeleteV1", checkpointUpdateID(acks, "AssetDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec := &deletes[i]
		if err := out.emit("AssetDeleteV1", rec.UpdateID, assetDeleteV1DTO{AssetID: rec.EntityID}); err != nil {
			return err
		}
	}

	after := checkpointUpdateID(acks, "AssetV2")
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := h.st.ListAssetsAfter(ownerID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			a := &page[i]
			if err := out.emit("AssetV2", a.UpdateID, syncAssetV2Data(a)); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

func (h *Handler) streamAssetExifs(ctx context.Context, out *syncStream, ownerID string, acks map[string]string) error {
	after := checkpointUpdateID(acks, "AssetExifV1")
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := h.st.ListAssetExifsAfter(ownerID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			ex := &page[i]
			if err := out.emit("AssetExifV1", ex.UpdateID, syncAssetExifV1Data(ex)); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

func (h *Handler) streamAlbums(ctx context.Context, out *syncStream, userID string, v2 bool, acks map[string]string) error {
	version := 1
	if v2 {
		version = 2
	}
	return h.streamAlbumsVersion(ctx, out, userID, version, acks)
}

func (h *Handler) streamAlbumsV3(ctx context.Context, out *syncStream, userID string, acks map[string]string) error {
	return h.streamAlbumsVersion(ctx, out, userID, 3, acks)
}

func (h *Handler) streamAlbumsVersion(ctx context.Context, out *syncStream, userID string, version int, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter(userID, "AlbumDeleteV1", checkpointUpdateID(acks, "AlbumDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec := &deletes[i]
		if err := out.emit("AlbumDeleteV1", rec.UpdateID, albumDeleteV1DTO{AlbumID: rec.EntityID}); err != nil {
			return err
		}
	}

	entityType := "AlbumV1"
	if version == 2 {
		entityType = "AlbumV2"
	} else if version == 3 {
		entityType = "AlbumV3"
	}
	albums, err := h.st.ListAlbumsAfter(userID, checkpointUpdateID(acks, entityType))
	if err != nil {
		return err
	}
	for i := range albums {
		if err := ctx.Err(); err != nil {
			return err
		}
		al := &albums[i]
		var data any
		switch version {
		case 2:
			data = syncAlbumV2Data(al)
		case 3:
			data = syncAlbumV3Data(al)
		default:
			data = syncAlbumV1Data(al)
		}
		if err := out.emit(entityType, al.UpdateID, data); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) streamAlbumUsers(ctx context.Context, out *syncStream, userID string, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter(userID, "AlbumUserDeleteV1", checkpointUpdateID(acks, "AlbumUserDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec := &deletes[i]
		data := albumUserDeleteV1DTO{AlbumID: rec.ParentID, UserID: rec.EntityID}
		if err := out.emit("AlbumUserDeleteV1", rec.UpdateID, data); err != nil {
			return err
		}
	}

	members, err := h.st.ListAlbumUsersAfter(userID, checkpointUpdateID(acks, "AlbumUserV1"))
	if err != nil {
		return err
	}
	for i := range members {
		if err := ctx.Err(); err != nil {
			return err
		}
		au := &members[i]
		data := albumUserV1DTO{
			AlbumID: au.AlbumID,
			UserID:  au.UserID,
			Role:    au.Role,
		}
		if err := out.emit("AlbumUserV1", au.UpdateID, data); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) streamAlbumToAssets(ctx context.Context, out *syncStream, userID string, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter(userID, "AlbumToAssetDeleteV1", checkpointUpdateID(acks, "AlbumToAssetDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec := &deletes[i]
		data := albumToAssetDeleteV1DTO{AlbumID: rec.ParentID, AssetID: rec.EntityID}
		if err := out.emit("AlbumToAssetDeleteV1", rec.UpdateID, data); err != nil {
			return err
		}
	}

	after := checkpointUpdateID(acks, "AlbumToAssetV1")
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := h.st.ListAlbumAssetsAfter(userID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			aa := &page[i]
			data := albumToAssetV1DTO{AlbumID: aa.AlbumID, AssetID: aa.AssetID}
			if err := out.emit("AlbumToAssetV1", aa.UpdateID, data); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

func (h *Handler) streamPeople(ctx context.Context, out *syncStream, ownerID string, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter(ownerID, "PersonDeleteV1", checkpointUpdateID(acks, "PersonDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec := &deletes[i]
		if err := out.emit("PersonDeleteV1", rec.UpdateID, personDeleteV1DTO{PersonID: rec.EntityID}); err != nil {
			return err
		}
	}

	after := checkpointUpdateID(acks, "PersonV1")
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := h.st.ListPeopleAfterLimit(ownerID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			p := &page[i]
			if err := out.emit("PersonV1", p.UpdateID, syncPersonV1Data(p)); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

func (h *Handler) streamAssetFaces(ctx context.Context, out *syncStream, ownerID, entityType string, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter(ownerID, "AssetFaceDeleteV1", checkpointUpdateID(acks, "AssetFaceDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec := &deletes[i]
		if err := out.emit("AssetFaceDeleteV1", rec.UpdateID, assetFaceDeleteV1DTO{AssetFaceID: rec.EntityID}); err != nil {
			return err
		}
	}

	after := checkpointUpdateID(acks, entityType)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := h.st.ListAssetFacesAfter(ownerID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			f := &page[i]
			if err := out.emit(entityType, f.UpdateID, syncAssetFaceData(f)); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

// streamAssetMetadata sends the key-value pairs the app attaches to assets,
// followed by the tombstones for pairs that were removed.
func (h *Handler) streamAssetMetadata(ctx context.Context, out *syncStream, ownerID string, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter(ownerID, "AssetMetadataDeleteV1",
		checkpointUpdateID(acks, "AssetMetadataDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec := &deletes[i]
		if err := out.emit("AssetMetadataDeleteV1", rec.UpdateID, assetMetadataDeleteV1DTO{
			AssetID: rec.EntityID,
			Key:     rec.ParentID,
		}); err != nil {
			return err
		}
	}
	after := checkpointUpdateID(acks, "AssetMetadataV1")
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := h.st.ListAssetMetadataAfter(ownerID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			item := &page[i]
			if err := out.emit("AssetMetadataV1", item.UpdateID, assetMetadataV1DTO{
				AssetID: item.AssetID,
				Key:     item.Key,
				Value:   item.Value,
			}); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

// streamMemories sends stored memories. Deletes ride on the V1 type only, so a
// client asking for V1 and V2 does not receive each tombstone twice.
func (h *Handler) streamMemories(ctx context.Context, out *syncStream, ownerID string, v2 bool, acks map[string]string) error {
	// The emitted type and the checkpoint key are the same string — Immich's
	// SyncEntityType.MemoryV1 is "MemoryV1", not the request type "MemoriesV1"
	// that asks for it. Emitting the request name left the client acking a
	// checkpoint this stream never read, so every resume replayed the lot.
	entityType := "MemoryV1"
	if v2 {
		entityType = "MemoryV2"
	}
	streamType := entityType
	if !v2 {
		deletes, err := h.st.ListSyncDeletesAfter(ownerID, "MemoryDeleteV1",
			checkpointUpdateID(acks, "MemoryDeleteV1"))
		if err != nil {
			return err
		}
		for i := range deletes {
			if err := ctx.Err(); err != nil {
				return err
			}
			rec := &deletes[i]
			if err := out.emit("MemoryDeleteV1", rec.UpdateID, memoryDeleteV1DTO{MemoryID: rec.EntityID}); err != nil {
				return err
			}
		}
	}
	after := checkpointUpdateID(acks, entityType)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := h.st.ListMemoriesAfter(ownerID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			memory := &page[i]
			if err := out.emit(streamType, memory.UpdateID, syncMemoryV1Data(memory)); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

// streamMemoryAssets sends the memory-to-asset links. Both versions share one
// shape because the app reads the same two ids from either, but each is its own
// entity type — MemoryToAssetV1 and MemoryToAssetV2 — and therefore its own
// checkpoint, exactly as Immich's SyncEntityType names them.
func (h *Handler) streamMemoryAssets(ctx context.Context, out *syncStream, ownerID string, v2 bool, acks map[string]string) error {
	entityType := "MemoryToAssetV1"
	if v2 {
		entityType = "MemoryToAssetV2"
	}
	after := checkpointUpdateID(acks, entityType)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := h.st.ListMemoryAssetsAfter(ownerID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			link := &page[i]
			if err := out.emit(entityType, link.UpdateID, memoryToAssetV1DTO{
				MemoryID: link.MemoryID,
				AssetID:  link.AssetID,
			}); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

// streamAlbumAssetsV2 sends the assets of every album the caller can see.
//
// Immich splits this stream into AlbumAssetCreateV2, AlbumAssetUpdateV2 and
// AlbumAssetBackfillV2. All three carry a full SyncAssetV2, so this emits the
// create type for every link and the client acks one checkpoint for the lot: the
// alternative is three cursors over one table for a payload that does not differ.
func (h *Handler) streamAlbumAssetsV2(ctx context.Context, out *syncStream, ownerID string, acks map[string]string) error {
	entityType := "AlbumAssetCreateV2"
	after := checkpointUpdateID(acks, entityType)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := h.st.ListAlbumAssetsV2After(ownerID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			link := &page[i]
			if link.Asset == nil {
				continue
			}
			if err := out.emit(entityType, link.UpdateID, syncAssetV2Data(link.Asset)); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

// streamAlbumAssetExifs sends the EXIF of every asset in an album the caller can
// see. It is the AlbumAssetExifCreateV1 stream: the payload is SyncAssetExifV1,
// the same shape AssetExifsV1 already sends.
func (h *Handler) streamAlbumAssetExifs(ctx context.Context, out *syncStream, ownerID string, acks map[string]string) error {
	entityType := "AlbumAssetExifCreateV1"
	after := checkpointUpdateID(acks, entityType)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := h.st.ListAlbumAssetExifsAfter(ownerID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			link := &page[i]
			if link.Exif == nil {
				continue
			}
			if err := out.emit(entityType, link.UpdateID, syncAssetExifV1Data(link.Exif)); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

// streamPartners sends the partnerships this user is part of. Immich publishes
// the same row to the sharer and to the recipient, so both sides see the pairing
// appear and, on removal, disappear.
func (h *Handler) streamPartners(ctx context.Context, out *syncStream, userID string, acks map[string]string) error {
	deletes, err := h.st.ListPartnerTombstonesAfter(userID, checkpointUpdateID(acks, "PartnerDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec := &deletes[i]
		if err := out.emit("PartnerDeleteV1", rec.UpdateID, partnerDeleteV1DTO{
			SharedByID:   rec.ParentID,
			SharedWithID: rec.EntityID,
		}); err != nil {
			return err
		}
	}

	after := checkpointUpdateID(acks, "PartnerV1")
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := h.st.ListPartnersAfter(userID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			edge := &page[i]
			if err := out.emit("PartnerV1", edge.UpdateID, partnerV1DTO{
				SharedByID:   edge.SharedByID,
				SharedWithID: edge.SharedWithID,
				InTimeline:   edge.InTimeline,
			}); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

// streamPartnerAssets sends the assets partners shared with this user, minus
// anything behind their locked folder: the store filter is what keeps a locked
// asset out of the recipient's stream.
func (h *Handler) streamPartnerAssets(ctx context.Context, out *syncStream, userID string, acks map[string]string) error {
	deletes, err := h.st.ListPartnerSyncDeletesAfter(userID, "AssetDeleteV1",
		checkpointUpdateID(acks, "PartnerAssetDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec := &deletes[i]
		if err := out.emit("PartnerAssetDeleteV1", rec.UpdateID,
			assetDeleteV1DTO{AssetID: rec.EntityID}); err != nil {
			return err
		}
	}

	after := checkpointUpdateID(acks, "PartnerAssetV2")
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := h.st.ListPartnerAssetsAfter(userID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			a := &page[i]
			if err := out.emit("PartnerAssetV2", a.UpdateID, syncAssetV2Data(a)); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

// streamPartnerAssetExifs sends the EXIF rows of those assets. There is no
// tombstone type for a partner EXIF: it goes away with its asset.
func (h *Handler) streamPartnerAssetExifs(ctx context.Context, out *syncStream, userID string, acks map[string]string) error {
	after := checkpointUpdateID(acks, "PartnerAssetExifV1")
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := h.st.ListPartnerAssetExifsAfter(userID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			ex := &page[i]
			if err := out.emit("PartnerAssetExifV1", ex.UpdateID, syncAssetExifV1Data(ex)); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

// streamStacks sends stacks, either the user's own or the ones owned by their
// partners, with the tombstones of the ones that were dissolved.
func (h *Handler) streamStacks(ctx context.Context, out *syncStream, userID string, partner bool, acks map[string]string) error {
	upsertType, deleteType := "StackV1", "StackDeleteV1"
	if partner {
		upsertType, deleteType = "PartnerStackV1", "PartnerStackDeleteV1"
	}

	var (
		deletes []store.SyncDeleteRecord
		err     error
	)
	if partner {
		deletes, err = h.st.ListPartnerSyncDeletesAfter(userID, "StackDeleteV1",
			checkpointUpdateID(acks, deleteType))
	} else {
		deletes, err = h.st.ListSyncDeletesAfter(userID, deleteType, checkpointUpdateID(acks, deleteType))
	}
	if err != nil {
		return err
	}
	for i := range deletes {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec := &deletes[i]
		if err := out.emit(deleteType, rec.UpdateID, stackDeleteV1DTO{StackID: rec.EntityID}); err != nil {
			return err
		}
	}

	after := checkpointUpdateID(acks, upsertType)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		var (
			page []store.SyncStack
			err  error
		)
		if partner {
			page, err = h.st.ListPartnerStacksAfter(userID, after, syncPageSize)
		} else {
			page, err = h.st.ListStacksAfter(userID, after, syncPageSize)
		}
		if err != nil {
			return err
		}
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			st := &page[i]
			if err := out.emit(upsertType, st.UpdateID, stackV1DTO{
				ID:             st.ID,
				CreatedAt:      isoTime(st.CreatedAt),
				UpdatedAt:      isoTime(st.UpdatedAt),
				PrimaryAssetID: st.PrimaryAssetID,
				OwnerID:        st.OwnerID,
			}); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

// streamAssetOcr sends recognized text boxes, oldest change first, and the
// tombstones of the boxes a newer OCR pass dropped.
func (h *Handler) streamAssetOcr(ctx context.Context, out *syncStream, ownerID string, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter(ownerID, "AssetOcrDeleteV1",
		checkpointUpdateID(acks, "AssetOcrDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec := &deletes[i]
		if err := out.emit("AssetOcrDeleteV1", rec.UpdateID, assetOcrDeleteV1DTO{
			ID:        rec.EntityID,
			AssetID:   rec.ParentID,
			DeletedAt: isoTime(rec.DeletedAt),
		}); err != nil {
			return err
		}
	}

	after := checkpointUpdateID(acks, "AssetOcrV1")
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := h.st.ListAssetOcrAfter(ownerID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			entry := &page[i]
			if err := out.emit("AssetOcrV1", entry.UpdateID, assetOcrV1DTO{
				ID:        entry.ID,
				AssetID:   entry.AssetID,
				X1:        entry.X1,
				Y1:        entry.Y1,
				X2:        entry.X2,
				Y2:        entry.Y2,
				X3:        entry.X3,
				Y3:        entry.Y3,
				X4:        entry.X4,
				Y4:        entry.Y4,
				BoxScore:  entry.BoxScore,
				TextScore: entry.TextScore,
				Text:      entry.Text,
				IsVisible: entry.IsVisible,
			}); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

// streamAssetEdits sends the non-destructive edit actions, one line per action,
// and the tombstones of the actions that were removed.
func (h *Handler) streamAssetEdits(ctx context.Context, out *syncStream, ownerID string, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter(ownerID, "AssetEditDeleteV1",
		checkpointUpdateID(acks, "AssetEditDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		if err := ctx.Err(); err != nil {
			return err
		}
		rec := &deletes[i]
		if err := out.emit("AssetEditDeleteV1", rec.UpdateID,
			assetEditDeleteV1DTO{EditID: rec.EntityID}); err != nil {
			return err
		}
	}

	after := checkpointUpdateID(acks, "AssetEditV1")
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := h.st.ListAssetEditsAfter(ownerID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			if err := ctx.Err(); err != nil {
				return err
			}
			edit := &page[i]
			if err := out.emit("AssetEditV1", edit.UpdateID, assetEditV1DTO{
				ID:         edit.ID,
				AssetID:    edit.AssetID,
				Action:     edit.Action,
				Parameters: edit.Parameters,
				Sequence:   edit.Sequence,
			}); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

// ---- Sync line DTOs ----
//
// The entity shapes below are structs, not map[string]any literals, for the
// same reason as assetV2DTO: one line is rendered per entity, and a map costs an
// allocation per key plus the encoder's reflection over interface values, on a
// stream that runs to hundreds of thousands of lines. Nullable fields are
// pointers WITHOUT omitempty so they stay present as an explicit null, which is
// what the Immich conformance test asserts.

// personV1DTO is one PersonV1 sync line.
type personV1DTO struct {
	ID          string  `json:"id"`
	CreatedAt   string  `json:"createdAt"`
	UpdatedAt   string  `json:"updatedAt"`
	OwnerID     string  `json:"ownerId"`
	Name        string  `json:"name"`
	BirthDate   *string `json:"birthDate"`
	IsHidden    bool    `json:"isHidden"`
	IsFavorite  bool    `json:"isFavorite"`
	Color       *string `json:"color"`
	FaceAssetID *string `json:"faceAssetId"`
}

func syncPersonV1Data(p *store.Person) personV1DTO {
	return personV1DTO{
		ID:          p.ID,
		CreatedAt:   isoTime(p.CreatedAt),
		UpdatedAt:   isoTime(p.UpdatedAt),
		OwnerID:     p.OwnerID,
		Name:        p.Name,
		BirthDate:   isoTimePtr(p.BirthDate),
		IsHidden:    p.IsHidden,
		IsFavorite:  p.IsFavorite,
		Color:       strOrNil(p.Color),
		FaceAssetID: p.FaceAssetID,
	}
}

// albumV1DTO is one AlbumV1 sync line: the V2 shape plus ownerId.
type albumV1DTO struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Description       string  `json:"description"`
	CreatedAt         string  `json:"createdAt"`
	UpdatedAt         string  `json:"updatedAt"`
	ThumbnailAssetID  *string `json:"thumbnailAssetId"`
	IsActivityEnabled bool    `json:"isActivityEnabled"`
	Order             string  `json:"order"`
	OwnerID           string  `json:"ownerId"`
}

// albumV2DTO is one AlbumV2 sync line.
type albumV2DTO struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Description       string  `json:"description"`
	CreatedAt         string  `json:"createdAt"`
	UpdatedAt         string  `json:"updatedAt"`
	ThumbnailAssetID  *string `json:"thumbnailAssetId"`
	IsActivityEnabled bool    `json:"isActivityEnabled"`
	Order             string  `json:"order"`
}

// albumV3DTO is AlbumV2 plus the v4 pinning flag. Keep it a separate wire type:
// adding isPinned to AlbumV2 would change the legacy sync contract.
type albumV3DTO struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	Description       string  `json:"description"`
	CreatedAt         string  `json:"createdAt"`
	UpdatedAt         string  `json:"updatedAt"`
	ThumbnailAssetID  *string `json:"thumbnailAssetId"`
	IsActivityEnabled bool    `json:"isActivityEnabled"`
	Order             string  `json:"order"`
	IsPinned          bool    `json:"isPinned"`
}

func syncAlbumV1Data(al *store.Album) albumV1DTO {
	return albumV1DTO{
		ID:                al.ID,
		Name:              al.Name,
		Description:       al.Description,
		CreatedAt:         isoTime(al.CreatedAt),
		UpdatedAt:         isoTime(al.UpdatedAt),
		ThumbnailAssetID:  al.ThumbnailAssetID,
		IsActivityEnabled: al.IsActivityEnabled,
		Order:             syncAlbumOrder(al.Order),
		OwnerID:           al.OwnerID,
	}
}

func syncAlbumV2Data(al *store.Album) albumV2DTO {
	return albumV2DTO{
		ID:                al.ID,
		Name:              al.Name,
		Description:       al.Description,
		CreatedAt:         isoTime(al.CreatedAt),
		UpdatedAt:         isoTime(al.UpdatedAt),
		ThumbnailAssetID:  al.ThumbnailAssetID,
		IsActivityEnabled: al.IsActivityEnabled,
		Order:             syncAlbumOrder(al.Order),
	}
}

func syncAlbumV3Data(al *store.Album) albumV3DTO {
	v2 := syncAlbumV2Data(al)
	return albumV3DTO{
		ID:                v2.ID,
		Name:              v2.Name,
		Description:       v2.Description,
		CreatedAt:         v2.CreatedAt,
		UpdatedAt:         v2.UpdatedAt,
		ThumbnailAssetID:  v2.ThumbnailAssetID,
		IsActivityEnabled: v2.IsActivityEnabled,
		Order:             v2.Order,
		IsPinned:          al.IsPinned,
	}
}

// albumUserV1DTO is one album membership line.
type albumUserV1DTO struct {
	AlbumID string `json:"albumId"`
	UserID  string `json:"userId"`
	Role    string `json:"role"`
}

// albumToAssetV1DTO is one album-to-asset link line.
type albumToAssetV1DTO struct {
	AlbumID string `json:"albumId"`
	AssetID string `json:"assetId"`
}

// assetMetadataV1DTO is one key-value pair attached to an asset. Value stays a
// raw message because the app stores arbitrary JSON there.
type assetMetadataV1DTO struct {
	AssetID string          `json:"assetId"`
	Key     string          `json:"key"`
	Value   json.RawMessage `json:"value"`
}

// memoryV1DTO is one memory line; MemoriesV2 shares the shape.
type memoryV1DTO struct {
	ID string `json:"id"`
	// DeletedAt is always null here: a deleted memory arrives as a
	// MemoryDeleteV1 tombstone, and the field exists because the schema has it.
	DeletedAt *string         `json:"deletedAt"`
	OwnerID   string          `json:"ownerId"`
	Type      string          `json:"type"`
	Data      json.RawMessage `json:"data"`
	MemoryAt  string          `json:"memoryAt"`
	SeenAt    *string         `json:"seenAt"`
	ShowAt    *string         `json:"showAt"`
	HideAt    *string         `json:"hideAt"`
	IsSaved   bool            `json:"isSaved"`
	CreatedAt string          `json:"createdAt"`
	UpdatedAt string          `json:"updatedAt"`
}

func syncMemoryV1Data(m *store.Memory) memoryV1DTO {
	return memoryV1DTO{
		ID:        m.ID,
		OwnerID:   m.OwnerID,
		Type:      m.Type,
		Data:      m.Data,
		MemoryAt:  isoTime(m.MemoryAt),
		SeenAt:    isoTimePtr(m.SeenAt),
		ShowAt:    isoTimePtr(m.ShowAt),
		HideAt:    isoTimePtr(m.HideAt),
		IsSaved:   m.IsSaved,
		CreatedAt: isoTime(m.CreatedAt),
		UpdatedAt: isoTime(m.UpdatedAt),
	}
}

// memoryToAssetV1DTO is one memory-to-asset link line.
type memoryToAssetV1DTO struct {
	MemoryID string `json:"memoryId"`
	AssetID  string `json:"assetId"`
}

// The tombstones. Each names only the ids the client needs to drop from its
// cache, so they are the cheapest lines on the wire and the most numerous after
// a bulk delete.

type userDeleteV1DTO struct {
	UserID string `json:"userId"`
}

type assetDeleteV1DTO struct {
	AssetID string `json:"assetId"`
}

type albumDeleteV1DTO struct {
	AlbumID string `json:"albumId"`
}

type albumUserDeleteV1DTO struct {
	AlbumID string `json:"albumId"`
	UserID  string `json:"userId"`
}

type albumToAssetDeleteV1DTO struct {
	AlbumID string `json:"albumId"`
	AssetID string `json:"assetId"`
}

type personDeleteV1DTO struct {
	PersonID string `json:"personId"`
}

type assetFaceDeleteV1DTO struct {
	AssetFaceID string `json:"assetFaceId"`
}

type assetMetadataDeleteV1DTO struct {
	AssetID string `json:"assetId"`
	Key     string `json:"key"`
}

type memoryDeleteV1DTO struct {
	MemoryID string `json:"memoryId"`
}

// partnerV1DTO is one partnership line. Immich publishes the pair, not a single
// user id: the client learns who shares with whom and whether the partner's
// photos belong in the timeline.
type partnerV1DTO struct {
	SharedByID   string `json:"sharedById"`
	SharedWithID string `json:"sharedWithId"`
	InTimeline   bool   `json:"inTimeline"`
}

type partnerDeleteV1DTO struct {
	SharedByID   string `json:"sharedById"`
	SharedWithID string `json:"sharedWithId"`
}

// stackV1DTO is one stack line; PartnerStackV1 shares the shape.
type stackV1DTO struct {
	ID             string `json:"id"`
	CreatedAt      string `json:"createdAt"`
	UpdatedAt      string `json:"updatedAt"`
	PrimaryAssetID string `json:"primaryAssetId"`
	OwnerID        string `json:"ownerId"`
}

type stackDeleteV1DTO struct {
	StackID string `json:"stackId"`
}

// assetOcrV1DTO is one recognized text box. Immich names eight coordinates, one
// per corner of the quadrilateral; a stored line has a rectangle, so the four
// corners are its four sides.
type assetOcrV1DTO struct {
	ID        string  `json:"id"`
	AssetID   string  `json:"assetId"`
	X1        float64 `json:"x1"`
	Y1        float64 `json:"y1"`
	X2        float64 `json:"x2"`
	Y2        float64 `json:"y2"`
	X3        float64 `json:"x3"`
	Y3        float64 `json:"y3"`
	X4        float64 `json:"x4"`
	Y4        float64 `json:"y4"`
	BoxScore  float64 `json:"boxScore"`
	TextScore float64 `json:"textScore"`
	Text      string  `json:"text"`
	IsVisible bool    `json:"isVisible"`
}

// assetOcrDeleteV1DTO is the OCR tombstone. It carries the deleted entry's id,
// the asset it belonged to and when it went, which is everything the app needs
// to drop the box.
type assetOcrDeleteV1DTO struct {
	ID        string `json:"id"`
	AssetID   string `json:"assetId"`
	DeletedAt string `json:"deletedAt"`
}

// assetEditV1DTO is one non-destructive edit action. parameters stays a raw
// message because the app renders whatever the action defines.
type assetEditV1DTO struct {
	ID         string          `json:"id"`
	AssetID    string          `json:"assetId"`
	Action     string          `json:"action"`
	Parameters json.RawMessage `json:"parameters"`
	Sequence   int             `json:"sequence"`
}

type assetEditDeleteV1DTO struct {
	EditID string `json:"editId"`
}

func syncAlbumOrder(order string) string {
	if order == "asc" {
		return "asc"
	}
	return "desc"
}

// checkpointUpdateID extracts the updateId from a stored "<Type>|<updateId>"
// ack, returning "" when the type has no usable checkpoint.
func checkpointUpdateID(acks map[string]string, entityType string) string {
	ack := strings.TrimSpace(acks[entityType])
	if ack == "" {
		return ""
	}
	i := strings.IndexByte(ack, '|')
	if i < 0 || i+1 >= len(ack) {
		return ""
	}
	rest := ack[i+1:]
	if j := strings.IndexByte(rest, '|'); j >= 0 {
		rest = rest[:j]
	}
	switch rest {
	case "", "complete", "reset":
		return ""
	}
	return rest
}

// ---- DTO builders ----

// assetV2DTO is the wire shape of one AssetV2 sync line. It is a struct, not a
// map[string]any, because the sync stream renders one line per entity (221k+
// assets on the live library) and map encoding costs far more CPU and allocs
// per line. Nullable fields are pointers WITHOUT omitempty so they stay present
// as explicit null, as the Immich v3.4.2 mobile conformance test requires.
type assetV2DTO struct {
	ID               string  `json:"id"`
	OwnerID          string  `json:"ownerId"`
	OriginalFileName string  `json:"originalFileName"`
	Thumbhash        *string `json:"thumbhash"`
	Checksum         string  `json:"checksum"`
	FileCreatedAt    string  `json:"fileCreatedAt"`
	FileModifiedAt   string  `json:"fileModifiedAt"`
	CreatedAt        string  `json:"createdAt"`
	LocalDateTime    string  `json:"localDateTime"`
	Duration         *int64  `json:"duration"`
	Type             string  `json:"type"`
	DeletedAt        *string `json:"deletedAt"`
	IsFavorite       bool    `json:"isFavorite"`
	Visibility       string  `json:"visibility"`
	LivePhotoVideoID *string `json:"livePhotoVideoId"`
	StackID          *string `json:"stackId"`
	LibraryID        *string `json:"libraryId"`
	Width            *int    `json:"width"`
	Height           *int    `json:"height"`
	IsEdited         bool    `json:"isEdited"`
}

func syncAssetV2Data(a *store.Asset) assetV2DTO {
	visibility := a.Visibility
	if visibility == "" {
		visibility = "timeline"
	}
	return assetV2DTO{
		ID:               a.ID,
		OwnerID:          a.OwnerID,
		OriginalFileName: a.OriginalFileName,
		Thumbhash:        strOrNil(a.Thumbhash),
		Checksum:         a.Checksum,
		FileCreatedAt:    isoTime(a.FileCreatedAt),
		FileModifiedAt:   isoTime(a.FileModifiedAt),
		CreatedAt:        isoTime(a.CreatedAt),
		LocalDateTime:    isoTime(a.LocalDateTime),
		Duration:         a.DurationMs,
		Type:             a.Type,
		DeletedAt:        isoTimePtr(a.DeletedAt),
		IsFavorite:       a.IsFavorite,
		Visibility:       visibility,
		LivePhotoVideoID: a.LivePhotoVideoID,
		StackID:          a.StackID,
		LibraryID:        a.LibraryID,
		Width:            a.Width,
		Height:           a.Height,
		IsEdited:         a.IsEdited,
	}
}

// assetExifV1DTO mirrors the AssetExifV1 sync line; same struct rationale and
// null-preservation rule as assetV2DTO.
type assetExifV1DTO struct {
	AssetID            string   `json:"assetId"`
	Description        *string  `json:"description"`
	ExifImageWidth     *int     `json:"exifImageWidth"`
	ExifImageHeight    *int     `json:"exifImageHeight"`
	FileSizeInByte     *int64   `json:"fileSizeInByte"`
	Orientation        *string  `json:"orientation"`
	DateTimeOriginal   *string  `json:"dateTimeOriginal"`
	ModifyDate         *string  `json:"modifyDate"`
	TimeZone           *string  `json:"timeZone"`
	Latitude           *float64 `json:"latitude"`
	Longitude          *float64 `json:"longitude"`
	ProjectionType     *string  `json:"projectionType"`
	City               *string  `json:"city"`
	State              *string  `json:"state"`
	Country            *string  `json:"country"`
	Make               *string  `json:"make"`
	Model              *string  `json:"model"`
	LensModel          *string  `json:"lensModel"`
	FNumber            *float64 `json:"fNumber"`
	FocalLength        *float64 `json:"focalLength"`
	ISO                *int     `json:"iso"`
	ExposureTime       *string  `json:"exposureTime"`
	ProfileDescription *string  `json:"profileDescription"`
	Rating             *int     `json:"rating"`
	FPS                *float64 `json:"fps"`
}

func syncAssetExifV1Data(ex *store.AssetExif) assetExifV1DTO {
	return assetExifV1DTO{
		AssetID:            ex.AssetID,
		Description:        strOrNil(ex.Description),
		ExifImageWidth:     ex.ExifImageWidth,
		ExifImageHeight:    ex.ExifImageHeight,
		FileSizeInByte:     ex.FileSizeInByte,
		Orientation:        strOrNil(ex.Orientation),
		DateTimeOriginal:   isoTimePtr(ex.DateTimeOriginal),
		ModifyDate:         isoTimePtr(ex.ModifyDate),
		TimeZone:           strOrNil(ex.TimeZone),
		Latitude:           ex.Latitude,
		Longitude:          ex.Longitude,
		ProjectionType:     strOrNil(ex.ProjectionType),
		City:               strOrNil(ex.City),
		State:              strOrNil(ex.State),
		Country:            strOrNil(ex.Country),
		Make:               strOrNil(ex.Make),
		Model:              strOrNil(ex.Model),
		LensModel:          strOrNil(ex.LensModel),
		FNumber:            ex.FNumber,
		FocalLength:        ex.FocalLength,
		ISO:                ex.ISO,
		ExposureTime:       strOrNil(ex.ExposureTime),
		ProfileDescription: strOrNil(ex.ProfileDescription),
		Rating:             ex.Rating,
		FPS:                ex.FPS,
	}
}

// assetFaceDTO is the AssetFaceV2/V3 sync line, struct-encoded for the same
// reason as assetV2DTO (109k faces on the live library).
type assetFaceDTO struct {
	ID            string  `json:"id"`
	AssetID       string  `json:"assetId"`
	PersonID      *string `json:"personId"`
	ImageWidth    int     `json:"imageWidth"`
	ImageHeight   int     `json:"imageHeight"`
	BoundingBoxX1 int     `json:"boundingBoxX1"`
	BoundingBoxY1 int     `json:"boundingBoxY1"`
	BoundingBoxX2 int     `json:"boundingBoxX2"`
	BoundingBoxY2 int     `json:"boundingBoxY2"`
	SourceType    string  `json:"sourceType"`
	DeletedAt     *string `json:"deletedAt"`
	IsVisible     bool    `json:"isVisible"`
}

func syncAssetFaceData(f *store.AssetFace) assetFaceDTO {
	return assetFaceDTO{
		ID:            f.ID,
		AssetID:       f.AssetID,
		PersonID:      f.PersonID,
		ImageWidth:    f.ImageWidth,
		ImageHeight:   f.ImageHeight,
		BoundingBoxX1: f.BoundingBoxX1,
		BoundingBoxY1: f.BoundingBoxY1,
		BoundingBoxX2: f.BoundingBoxX2,
		BoundingBoxY2: f.BoundingBoxY2,
		SourceType:    f.SourceType,
		DeletedAt:     isoTimePtr(f.DeletedAt),
		IsVisible:     f.IsVisible,
	}
}
