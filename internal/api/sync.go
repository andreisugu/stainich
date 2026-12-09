package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"chaonius/piclite/internal/store"
)

// syncPageSize is the page size used for every paginated sync stream query so
// SQLite never materialises the whole library at once.
const syncPageSize = 500

// syncTypesOrder mirrors Immich's SYNC_TYPES_ORDER so multi-type requests are
// streamed in the order the official mobile client expects.
var syncTypesOrder = []string{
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

type syncStream struct {
	enc    *json.Encoder
	fl     http.Flusher
	unsent int
}

func newSyncStream(w http.ResponseWriter) *syncStream {
	flusher, _ := w.(http.Flusher)
	return &syncStream{enc: json.NewEncoder(w), fl: flusher}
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
	if s.fl != nil {
		s.fl.Flush()
	}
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
	var body struct {
		Acks []string `json:"acks"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	for _, ack := range body.Acks {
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
	if err := h.st.SetSyncAcks(auth.Session.ID, body.Acks); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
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

	if sess.IsPendingSync && !body.Reset {
		// Force the client to drop its cache; it acks SyncResetV1 and re-requests.
		if out.emit("SyncResetV1", "reset", struct{}{}) != nil {
			return
		}
		_ = out.emit("SyncCompleteV1", store.NewUpdateID(), struct{}{})
		out.flush()
		return
	}

	wanted := make(map[string]bool, len(body.Types))
	for _, t := range body.Types {
		wanted[t] = true
	}

	for _, reqType := range syncTypesOrder {
		if !wanted[reqType] {
			continue
		}
		if err := h.streamSyncType(out, auth.User.ID, reqType, ackByType); err != nil {
			// Client disconnected or the store failed; stop quietly.
			return
		}
	}

	_ = out.emit("SyncCompleteV1", store.NewUpdateID(), struct{}{})
	out.flush()
}

func (h *Handler) streamSyncType(out *syncStream, ownerID, reqType string, acks map[string]string) error {
	switch reqType {
	case "AuthUsersV1":
		return h.streamAuthUsers(out, ownerID, false, acks)
	case "AuthUsersV2":
		return h.streamAuthUsers(out, ownerID, true, acks)
	case "UsersV1":
		return h.streamUsers(out, acks)
	case "AssetsV2":
		return h.streamAssets(out, ownerID, acks)
	case "AssetExifsV1":
		return h.streamAssetExifs(out, ownerID, acks)
	case "AlbumsV1":
		return h.streamAlbums(out, ownerID, false, acks)
	case "AlbumsV2":
		return h.streamAlbums(out, ownerID, true, acks)
	case "AlbumUsersV1":
		return h.streamAlbumUsers(out, ownerID, acks)
	case "AlbumToAssetsV1":
		return h.streamAlbumToAssets(out, ownerID, acks)
	case "PeopleV1":
		return h.streamPeople(out, ownerID, acks)
	case "AssetFacesV2":
		return h.streamAssetFaces(out, ownerID, "AssetFaceV2", acks)
	case "AssetFacesV3":
		return h.streamAssetFaces(out, ownerID, "AssetFaceV3", acks)
	default:
		// Deprecated or not-yet-modelled entity types (AssetsV1, memories,
		// partners, stacks, metadata, OCR, edits) stream cleanly with no items.
		return nil
	}
}

func (h *Handler) streamAuthUsers(out *syncStream, userID string, v2 bool, acks map[string]string) error {
	entityType := "AuthUserV1"
	if v2 {
		entityType = "AuthUserV2"
	}
	users, err := h.st.ListUserAfter(userID, checkpointUpdateID(acks, entityType))
	if err != nil {
		return err
	}
	for i := range users {
		u := &users[i]
		_, _, photoBytes, videoBytes, usageErr := h.st.GetUserUsage(u.ID)
		if usageErr != nil {
			photoBytes, videoBytes = 0, 0
		}
		oauth := any("")
		if v2 {
			oauth = nil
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

func (h *Handler) streamUsers(out *syncStream, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter("", "UserDeleteV1", checkpointUpdateID(acks, "UserDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		rec := &deletes[i]
		if err := out.emit("UserDeleteV1", rec.UpdateID, map[string]any{"userId": rec.EntityID}); err != nil {
			return err
		}
	}
	users, err := h.st.ListUsersAfter(checkpointUpdateID(acks, "UserV1"))
	if err != nil {
		return err
	}
	for i := range users {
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

func (h *Handler) streamAssets(out *syncStream, ownerID string, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter(ownerID, "AssetDeleteV1", checkpointUpdateID(acks, "AssetDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		rec := &deletes[i]
		if err := out.emit("AssetDeleteV1", rec.UpdateID, map[string]any{"assetId": rec.EntityID}); err != nil {
			return err
		}
	}

	after := checkpointUpdateID(acks, "AssetV2")
	for {
		page, err := h.st.ListAssetsAfter(ownerID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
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

func (h *Handler) streamAssetExifs(out *syncStream, ownerID string, acks map[string]string) error {
	after := checkpointUpdateID(acks, "AssetExifV1")
	for {
		page, err := h.st.ListAssetExifsAfter(ownerID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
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

func (h *Handler) streamAlbums(out *syncStream, userID string, v2 bool, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter(userID, "AlbumDeleteV1", checkpointUpdateID(acks, "AlbumDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		rec := &deletes[i]
		if err := out.emit("AlbumDeleteV1", rec.UpdateID, map[string]any{"albumId": rec.EntityID}); err != nil {
			return err
		}
	}

	entityType := "AlbumV1"
	if v2 {
		entityType = "AlbumV2"
	}
	albums, err := h.st.ListAlbumsAfter(userID, checkpointUpdateID(acks, entityType))
	if err != nil {
		return err
	}
	for i := range albums {
		al := &albums[i]
		data := map[string]any{
			"id":                al.ID,
			"name":              al.Name,
			"description":       al.Description,
			"createdAt":         isoTime(al.CreatedAt),
			"updatedAt":         isoTime(al.UpdatedAt),
			"thumbnailAssetId":  al.ThumbnailAssetID,
			"isActivityEnabled": al.IsActivityEnabled,
			"order":             syncAlbumOrder(al.Order),
		}
		if !v2 {
			data["ownerId"] = al.OwnerID
		}
		if err := out.emit(entityType, al.UpdateID, data); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) streamAlbumUsers(out *syncStream, userID string, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter(userID, "AlbumUserDeleteV1", checkpointUpdateID(acks, "AlbumUserDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		rec := &deletes[i]
		data := map[string]any{"albumId": rec.ParentID, "userId": rec.EntityID}
		if err := out.emit("AlbumUserDeleteV1", rec.UpdateID, data); err != nil {
			return err
		}
	}

	members, err := h.st.ListAlbumUsersAfter(userID, checkpointUpdateID(acks, "AlbumUserV1"))
	if err != nil {
		return err
	}
	for i := range members {
		au := &members[i]
		data := map[string]any{
			"albumId": au.AlbumID,
			"userId":  au.UserID,
			"role":    au.Role,
		}
		if err := out.emit("AlbumUserV1", au.UpdateID, data); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) streamAlbumToAssets(out *syncStream, userID string, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter(userID, "AlbumToAssetDeleteV1", checkpointUpdateID(acks, "AlbumToAssetDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		rec := &deletes[i]
		data := map[string]any{"albumId": rec.ParentID, "assetId": rec.EntityID}
		if err := out.emit("AlbumToAssetDeleteV1", rec.UpdateID, data); err != nil {
			return err
		}
	}

	after := checkpointUpdateID(acks, "AlbumToAssetV1")
	for {
		page, err := h.st.ListAlbumAssetsAfter(userID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			aa := &page[i]
			data := map[string]any{"albumId": aa.AlbumID, "assetId": aa.AssetID}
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

func (h *Handler) streamPeople(out *syncStream, ownerID string, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter(ownerID, "PersonDeleteV1", checkpointUpdateID(acks, "PersonDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		rec := &deletes[i]
		if err := out.emit("PersonDeleteV1", rec.UpdateID, map[string]any{"personId": rec.EntityID}); err != nil {
			return err
		}
	}

	people, err := h.st.ListPeopleAfter(ownerID, checkpointUpdateID(acks, "PersonV1"))
	if err != nil {
		return err
	}
	for i := range people {
		p := &people[i]
		data := map[string]any{
			"id":          p.ID,
			"createdAt":   isoTime(p.CreatedAt),
			"updatedAt":   isoTime(p.UpdatedAt),
			"ownerId":     p.OwnerID,
			"name":        p.Name,
			"birthDate":   isoTimePtr(p.BirthDate),
			"isHidden":    p.IsHidden,
			"isFavorite":  p.IsFavorite,
			"color":       strOrNil(p.Color),
			"faceAssetId": p.FaceAssetID,
		}
		if err := out.emit("PersonV1", p.UpdateID, data); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) streamAssetFaces(out *syncStream, ownerID, entityType string, acks map[string]string) error {
	deletes, err := h.st.ListSyncDeletesAfter(ownerID, "AssetFaceDeleteV1", checkpointUpdateID(acks, "AssetFaceDeleteV1"))
	if err != nil {
		return err
	}
	for i := range deletes {
		rec := &deletes[i]
		if err := out.emit("AssetFaceDeleteV1", rec.UpdateID, map[string]any{"assetFaceId": rec.EntityID}); err != nil {
			return err
		}
	}

	after := checkpointUpdateID(acks, entityType)
	for {
		page, err := h.st.ListAssetFacesAfter(ownerID, after, syncPageSize)
		if err != nil {
			return err
		}
		for i := range page {
			f := &page[i]
			data := map[string]any{
				"id":            f.ID,
				"assetId":       f.AssetID,
				"personId":      f.PersonID,
				"imageWidth":    f.ImageWidth,
				"imageHeight":   f.ImageHeight,
				"boundingBoxX1": f.BoundingBoxX1,
				"boundingBoxY1": f.BoundingBoxY1,
				"boundingBoxX2": f.BoundingBoxX2,
				"boundingBoxY2": f.BoundingBoxY2,
				"sourceType":    f.SourceType,
				"deletedAt":     isoTimePtr(f.DeletedAt),
				"isVisible":     f.IsVisible,
			}
			if err := out.emit(entityType, f.UpdateID, data); err != nil {
				return err
			}
		}
		if len(page) < syncPageSize {
			return nil
		}
		after = page[len(page)-1].UpdateID
	}
}

// ---- DTO builders ----

func syncAssetV2Data(a *store.Asset) map[string]any {
	visibility := a.Visibility
	if visibility == "" {
		visibility = "timeline"
	}
	var duration *int64
	if a.DurationMs != nil {
		duration = a.DurationMs
	}
	return map[string]any{
		"id":               a.ID,
		"ownerId":          a.OwnerID,
		"originalFileName": a.OriginalFileName,
		"thumbhash":        strOrNil(a.Thumbhash),
		"checksum":         a.Checksum,
		"fileCreatedAt":    isoTime(a.FileCreatedAt),
		"fileModifiedAt":   isoTime(a.FileModifiedAt),
		"createdAt":        isoTime(a.CreatedAt),
		"localDateTime":    isoTime(a.LocalDateTime),
		"duration":         duration,
		"type":             a.Type,
		"deletedAt":        isoTimePtr(a.DeletedAt),
		"isFavorite":       a.IsFavorite,
		"visibility":       visibility,
		"livePhotoVideoId": a.LivePhotoVideoID,
		"stackId":          a.StackID,
		"libraryId":        a.LibraryID,
		"width":            a.Width,
		"height":           a.Height,
		"isEdited":         a.IsEdited,
	}
}

func syncAssetExifV1Data(ex *store.AssetExif) map[string]any {
	return map[string]any{
		"assetId":            ex.AssetID,
		"description":        strOrNil(ex.Description),
		"exifImageWidth":     ex.ExifImageWidth,
		"exifImageHeight":    ex.ExifImageHeight,
		"fileSizeInByte":     ex.FileSizeInByte,
		"orientation":        strOrNil(ex.Orientation),
		"dateTimeOriginal":   isoTimePtr(ex.DateTimeOriginal),
		"modifyDate":         isoTimePtr(ex.ModifyDate),
		"timeZone":           strOrNil(ex.TimeZone),
		"latitude":           ex.Latitude,
		"longitude":          ex.Longitude,
		"projectionType":     strOrNil(ex.ProjectionType),
		"city":               strOrNil(ex.City),
		"state":              strOrNil(ex.State),
		"country":            strOrNil(ex.Country),
		"make":               strOrNil(ex.Make),
		"model":              strOrNil(ex.Model),
		"lensModel":          strOrNil(ex.LensModel),
		"fNumber":            ex.FNumber,
		"focalLength":        ex.FocalLength,
		"iso":                ex.ISO,
		"exposureTime":       strOrNil(ex.ExposureTime),
		"profileDescription": strOrNil(ex.ProfileDescription),
		"rating":             ex.Rating,
		"fps":                ex.FPS,
	}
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
