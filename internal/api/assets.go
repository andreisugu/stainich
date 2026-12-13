package api

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/store"
	"github.com/andreisugu/stainich/internal/vthumb"
)

// ---------------------------------------------------------------------------
// Upload
// ---------------------------------------------------------------------------

type w5UploadFields struct {
	DeviceAssetID    string
	DeviceID         string
	FileCreatedAt    string
	FileModifiedAt   string
	IsFavorite       string
	Visibility       string
	Duration         string
	Filename         string
	LivePhotoVideoID string
}

func (f *w5UploadFields) set(name, value string) {
	switch name {
	case "deviceAssetId":
		f.DeviceAssetID = value
	case "deviceId":
		f.DeviceID = value
	case "fileCreatedAt":
		f.FileCreatedAt = value
	case "fileModifiedAt":
		f.FileModifiedAt = value
	case "isFavorite":
		f.IsFavorite = value
	case "visibility":
		f.Visibility = value
	case "duration":
		f.Duration = value
	case "filename":
		f.Filename = value
	case "livePhotoVideoId":
		f.LivePhotoVideoID = value
	}
}

// headBuffer keeps the first max bytes of a stream for header probing without
// buffering the whole upload in RAM.
type w5HeadBuffer struct {
	buf []byte
	max int
}

func (b *w5HeadBuffer) Write(p []byte) (int, error) {
	if len(b.buf) < b.max {
		remain := b.max - len(b.buf)
		if remain > len(p) {
			remain = len(p)
		}
		b.buf = append(b.buf, p[:remain]...)
	}
	return len(p), nil
}

func (h *Handler) handleUploadAsset(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	if h.st == nil || h.dav == nil || h.thumbs == nil {
		writeError(w, http.StatusServiceUnavailable, "storage is not configured")
		return
	}
	// Reject a read-only destination before buffering the upload.
	if h.refuseReadOnlyWrite(w, h.uploadPrefix()) {
		return
	}

	// The phone sends the SHA-1 of the file it is about to upload in a header,
	// so a re-backup of a file the server already holds is answered before a
	// single byte reaches the spool file: no body read, no temp file, no
	// WebDAV write. Immich deduplicates the same way, which is why the client
	// keeps sending the header on every attempt instead of trusting its own
	// record of what the server has.
	headerChecksum := w5NormalizeSHA1(r.Header.Get("x-immich-checksum"))
	if headerChecksum != "" {
		if existing, err := h.st.GetAssetByChecksum(auth.User.ID, headerChecksum); err == nil && existing != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"id":     existing.ID,
				"status": "duplicate",
			})
			return
		}
	}

	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "expected multipart/form-data")
		return
	}

	var (
		tmp          *os.File
		size         int64
		checksumB64  string
		head         []byte
		partFilename string
		fields       w5UploadFields
		// sidecar is the optional XMP packet the backup sends beside the
		// original. It is text and capped, so it stays in memory.
		sidecar []byte
	)
	cleanup := func() {
		if tmp == nil {
			return
		}
		name := tmp.Name()
		_ = tmp.Close()
		_ = os.Remove(name)
	}
	defer cleanup()

	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid multipart body")
			return
		}
		name := part.FormName()
		if name == "assetData" {
			if tmp != nil {
				_ = part.Close()
				writeError(w, http.StatusBadRequest, "multiple assetData parts")
				return
			}
			tmp, size, checksumB64, _, head, err = h.w5SpoolUpload(part)
			partFilename = part.FileName()
			_ = part.Close()
			if err != nil {
				writeError(w, http.StatusInternalServerError, "could not store upload")
				return
			}
			continue
		}
		if name == "sidecarData" {
			if sidecar != nil {
				_ = part.Close()
				writeError(w, http.StatusBadRequest, "multiple sidecarData parts")
				return
			}
			// Read one byte past the cap so an oversized packet is refused
			// without being buffered in full.
			data, readErr := io.ReadAll(io.LimitReader(part, media.MaxSidecarBytes+1))
			_ = part.Close()
			switch {
			case readErr != nil:
				log.Printf("upload: sidecarData unreadable, ignored: %v", readErr)
			case len(data) > media.MaxSidecarBytes:
				log.Printf("upload: sidecarData is %d bytes, over the %d byte limit, ignored",
					len(data), media.MaxSidecarBytes)
			default:
				sidecar = data
			}
			continue
		}
		value, err := io.ReadAll(io.LimitReader(part, 1<<20))
		_ = part.Close()
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid multipart field")
			return
		}
		fields.set(name, strings.TrimSpace(string(value)))
	}
	if tmp == nil || size == 0 {
		writeError(w, http.StatusBadRequest, "assetData is required")
		return
	}

	// The header checksum was already answered above; this one comes out of the
	// body Stainich has just spooled, which is the checksum of what actually
	// arrived.
	if checksumB64 != "" {
		if existing, err := h.st.GetAssetByChecksum(auth.User.ID, checksumB64); err == nil && existing != nil {
			writeJSON(w, http.StatusOK, map[string]any{
				"id":     existing.ID,
				"status": "duplicate",
			})
			return
		}
	}

	filename := strings.TrimSpace(fields.Filename)
	if filename == "" {
		filename = partFilename
	}
	filename = path.Base(strings.ReplaceAll(filename, "\\", "/"))
	if filename == "" || filename == "." || filename == "/" {
		filename = "upload.bin"
	}

	// A sidecar is metadata, and the photo matters more: a packet that is not
	// XMP is logged and skipped so a broken caption cannot block an upload the
	// phone would retry forever.
	var sidecarFields media.Sidecar
	if len(sidecar) > 0 {
		parsed, parseErr := media.ParseSidecarXMP(sidecar)
		if parseErr != nil {
			log.Printf("upload: sidecarData for %q is not an XMP packet, ignored", filename)
		} else {
			sidecarFields = parsed
		}
	}

	// The library scanner stored stale/non-content checksums. If an incoming
	// file has the same name and size as a scanner asset, verify the candidate's
	// bytes; when they match, reuse that asset, repair its checksum, and answer
	// duplicate instead of storing a second copy.
	if size > 0 {
		if candidates, findErr := h.st.FindScannerCandidates(auth.User.ID, filename, size); findErr == nil {
			for _, candidate := range candidates {
				if candidate != nil && h.w5DAVChecksum(r.Context(), candidate.OriginalPath) == checksumB64 {
					_ = h.st.UpdateAssetChecksum(candidate.ID, checksumB64)
					writeJSON(w, http.StatusOK, map[string]any{
						"id":     candidate.ID,
						"status": "duplicate",
					})
					return
				}
			}
		}
	}

	fileCreatedAt := w5ParseTime(fields.FileCreatedAt)
	if fileCreatedAt.IsZero() {
		fileCreatedAt = time.Now().UTC()
	}
	fileModifiedAt := w5ParseTime(fields.FileModifiedAt)
	if fileModifiedAt.IsZero() {
		fileModifiedAt = fileCreatedAt
	}

	meta := media.ProbeHeader(filename, head)
	if meta.AssetType == "" {
		assetType, mimeType, _ := media.ClassifyExt(filename)
		meta.AssetType, meta.MimeType = assetType, mimeType
	}
	if meta.AssetType == "" {
		meta.AssetType = "OTHER"
	}
	if meta.MimeType == "" {
		meta.MimeType = "application/octet-stream"
	}

	var durationMs *int64
	if fields.Duration != "" {
		if n, err := strconv.ParseInt(fields.Duration, 10, 64); err == nil && n >= 0 {
			durationMs = &n
		}
	}
	if durationMs == nil {
		durationMs = meta.DurationMs
	}

	visibility := strings.TrimSpace(fields.Visibility)
	switch visibility {
	case "timeline", "archive", "hidden", "locked":
	default:
		visibility = "timeline"
	}

	// The upload does not decode the image. ProbeHeader already answered width,
	// height, orientation and the EXIF fields from the 64 KiB header in under a
	// millisecond, and a full decode here would have to queue behind the single
	// process-wide decode slot that the grid and the OCR workers share: a phone
	// backing up four photos at once while a worker churned thumbnails under a
	// CPU quota never reached its turn and the request timed out at 60 s. The
	// first GET /api/assets/{id}/thumbnail renders, caches, and records the
	// thumbhash, dimensions and perceptual hash instead.
	assetID := store.NewUUIDv4()
	width, height := meta.Width, meta.Height

	dest := h.w5UploadPath(auth.User, filename, fileCreatedAt)
	if h.refuseReadOnlyWrite(w, dest) {
		return
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		writeError(w, http.StatusInternalServerError, "could not rewind upload")
		return
	}
	if err := h.dav.PutStream(r.Context(), dest, tmp, size, meta.MimeType); err != nil {
		writeError(w, http.StatusBadGateway, "could not store original on the WebDAV host")
		return
	}

	now := time.Now().UTC()
	asset := &store.Asset{
		ID:               assetID,
		OwnerID:          auth.User.ID,
		DeviceAssetID:    fields.DeviceAssetID,
		DeviceID:         fields.DeviceID,
		Type:             meta.AssetType,
		OriginalPath:     dest,
		OriginalFileName: filename,
		OriginalMimeType: meta.MimeType,
		Checksum:         checksumB64,
		FileCreatedAt:    fileCreatedAt,
		FileModifiedAt:   fileModifiedAt,
		LocalDateTime:    fileCreatedAt,
		DurationMs:       durationMs,
		SizeBytes:        size,
		IsFavorite:       w5ParseBool(fields.IsFavorite),
		Visibility:       visibility,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if width > 0 {
		asset.Width = w5IntPtr(width)
	}
	if height > 0 {
		asset.Height = w5IntPtr(height)
	}
	// A live photo's motion clip is uploaded separately and the phone names it on
	// the still. Dropping the field left the pairing unrecorded, so the two halves
	// came back as two unrelated assets.
	if liveID := strings.TrimSpace(fields.LivePhotoVideoID); liveID != "" {
		asset.LivePhotoVideoID = &liveID
	}

	exif := &store.AssetExif{
		AssetID:          assetID,
		Orientation:      meta.Orientation,
		DateTimeOriginal: &fileCreatedAt,
		Make:             meta.Make,
		Model:            meta.Model,
		LensModel:        meta.LensModel,
		FNumber:          meta.FNumber,
		FocalLength:      meta.FocalLength,
		ISO:              meta.ISO,
		ExposureTime:     meta.ExposureTime,
		Latitude:         meta.Latitude,
		Longitude:        meta.Longitude,
	}
	if meta.DateTimeOriginal != nil && !meta.DateTimeOriginal.IsZero() {
		exif.DateTimeOriginal = meta.DateTimeOriginal
	}
	if width > 0 {
		exif.ExifImageWidth = w5IntPtr(width)
	}
	if height > 0 {
		exif.ExifImageHeight = w5IntPtr(height)
	}
	// A sidecar is the curator's last word, so it wins over whatever the file
	// embeds, and only for the fields it actually carries.
	if sidecarFields.Description != "" {
		exif.Description = sidecarFields.Description
	}
	if sidecarFields.Rating != nil {
		exif.Rating = sidecarFields.Rating
	}
	if sidecarFields.Latitude != nil {
		exif.Latitude = sidecarFields.Latitude
	}
	if sidecarFields.Longitude != nil {
		exif.Longitude = sidecarFields.Longitude
	}
	// The place name is derived from the coordinates the upload carries, after
	// the sidecar overrides, so a curator who corrected the position gets the
	// name of the corrected position. A server without a geodata file leaves
	// all three empty and the map shows bare pins, which is honest.
	if h.geo != nil && exif.City == "" && exif.Latitude != nil && exif.Longitude != nil {
		if place, ok := h.geo.ReverseGeocode(*exif.Latitude, *exif.Longitude); ok {
			exif.City, exif.State, exif.Country = place.City, place.State, place.Country
		}
	}
	exif.FileSizeInByte = &size
	asset.Exif = exif

	if err := h.st.UpsertAsset(asset); err != nil {
		if existing, findErr := h.st.GetAssetByChecksum(auth.User.ID, checksumB64); findErr == nil && existing != nil {
			_ = h.dav.DeleteFile(r.Context(), dest)
			writeJSON(w, http.StatusOK, map[string]any{
				"id":     existing.ID,
				"status": "duplicate",
			})
			return
		}
		_ = h.dav.DeleteFile(r.Context(), dest)
		writeError(w, http.StatusInternalServerError, "could not save asset")
		return
	}
	// Machine learning runs off-server, one small row per job. Face detection,
	// OCR and the CLIP embedding are all queued here: a new photo must reach
	// the same state as an imported one without waiting for a backfill, which is
	// how Immich behaves and the only way "smart search" covers new files.
	// One transaction queues all three types. The per-type calls this replaces
	// paid a commit each, and a phone backing up a first batch paid three fsyncs
	// per photo before the response.
	if asset.Type == "IMAGE" {
		if err := h.st.EnqueueJobs(asset.ID, []string{"face", "ocr", "clip"}); err != nil {
			log.Printf("upload: could not queue analysis for %s: %v", asset.ID, err)
		}
	}

	// Every other session of this owner learns the asset exists here. With no
	// session polling the hub answers before it encodes anything, so this costs
	// one mutex acquire on a quiet server.
	h.live.Publish(asset.OwnerID, "on_upload_success", assetToDTO(asset, auth))

	writeJSON(w, http.StatusCreated, map[string]any{
		"id":     asset.ID,
		"status": "created",
	})
	h.usageCache.invalidate(auth.User.ID)
}

func (h *Handler) w5DAVChecksum(ctx context.Context, relPath string) string {
	if h.dav == nil || relPath == "" {
		return ""
	}
	stream, _, _, err := h.dav.OpenStream(ctx, relPath)
	if err != nil {
		return ""
	}
	defer stream.Close()
	hasher := sha1.New()
	if _, err := io.Copy(hasher, stream); err != nil {
		return ""
	}
	return base64.StdEncoding.EncodeToString(hasher.Sum(nil))
}

func (h *Handler) w5SpoolUpload(r io.Reader) (*os.File, int64, string, string, []byte, error) {
	dir := os.TempDir()
	if h.cfg != nil && h.cfg.DataDir != "" {
		dir = filepath.Join(h.cfg.DataDir, "tmp")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, 0, "", "", nil, err
		}
	}
	f, err := os.CreateTemp(dir, "upload-*.part")
	if err != nil {
		return nil, 0, "", "", nil, err
	}
	hasher := sha1.New()
	head := &w5HeadBuffer{max: 65536}
	n, err := io.Copy(io.MultiWriter(f, hasher, head), r)
	if err != nil {
		name := f.Name()
		_ = f.Close()
		_ = os.Remove(name)
		return nil, 0, "", "", nil, err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		name := f.Name()
		_ = f.Close()
		_ = os.Remove(name)
		return nil, 0, "", "", nil, err
	}
	sum := hasher.Sum(nil)
	return f, n, base64.StdEncoding.EncodeToString(sum), hex.EncodeToString(sum), head.buf, nil
}

// uploadPrefix is the WebDAV tree phone uploads land in.
func (h *Handler) uploadPrefix() string {
	if h.cfg != nil && strings.TrimSpace(h.cfg.UploadPrefix) != "" {
		return strings.Trim(h.cfg.UploadPrefix, "/")
	}
	return config.DefaultUploadPrefix
}

func (h *Handler) w5UploadPath(u *store.User, filename string, at time.Time) string {
	prefix := h.uploadPrefix()
	label := ""
	if u != nil {
		label = u.StorageLabel
		if strings.TrimSpace(label) == "" {
			label = u.ID
		}
	}
	if label == "" {
		label = "unknown"
	}
	dir := path.Join(prefix, w5CleanSegment(label), at.Format("2006"), at.Format("2006-01-02"))
	base := w5CleanFilename(filename)
	dest := path.Join(dir, base)
	if _, err := h.st.GetAssetByPath(dest); err != nil {
		return dest
	}
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	for i := 2; i < 32; i++ {
		candidate := path.Join(dir, fmt.Sprintf("%s-%d%s", stem, i, ext))
		if _, err := h.st.GetAssetByPath(candidate); err != nil {
			return candidate
		}
	}
	return path.Join(dir, fmt.Sprintf("%s-%d%s", stem, time.Now().UnixNano(), ext))
}

func w5CleanSegment(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "._")
	if out == "" {
		return "default"
	}
	return out
}

func w5CleanFilename(name string) string {
	name = path.Base(strings.ReplaceAll(strings.TrimSpace(name), "\\", "/"))
	ext := path.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	var b strings.Builder
	for _, r := range stem {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.', r == ' ':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	stem = strings.TrimSpace(b.String())
	if stem == "" {
		stem = "upload"
	}
	if len(stem) > 160 {
		stem = stem[:160]
	}
	ext = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.':
			return r
		default:
			return -1
		}
	}, ext)
	if ext == "" || ext == "." {
		ext = ".bin"
	}
	return stem + ext
}

// ---------------------------------------------------------------------------
// Deduplication
// ---------------------------------------------------------------------------

func (h *Handler) handleBulkUploadCheck(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		Assets []struct {
			ID       string `json:"id"`
			Checksum string `json:"checksum"`
		} `json:"assets"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	checksums := make([]string, len(req.Assets))
	for i, item := range req.Assets {
		checksums[i] = w5NormalizeSHA1(item.Checksum)
	}
	found, err := h.st.BulkCheckChecksums(auth.User.ID, checksums)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not check checksums")
		return
	}
	results := make([]map[string]any, 0, len(req.Assets))
	for i, item := range req.Assets {
		result := map[string]any{"id": item.ID, "action": "accept"}
		if checksums[i] != "" {
			if assetID, ok := found[checksums[i]]; ok {
				result["action"] = "reject"
				result["assetId"] = assetID
				result["reason"] = "duplicate"
			}
		}
		results = append(results, result)
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

func (h *Handler) handleAssetsExist(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		DeviceID       string   `json:"deviceId"`
		DeviceAssetIDs []string `json:"deviceAssetIds"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	existing, err := h.w5DeviceAssetIDs(auth.User.ID, req.DeviceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list device assets")
		return
	}
	known := make(map[string]bool, len(existing))
	for _, id := range existing {
		known[id] = true
	}
	ids := make([]string, 0, len(req.DeviceAssetIDs))
	for _, id := range req.DeviceAssetIDs {
		if known[id] {
			ids = append(ids, id)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"existingIds": ids})
}

func (h *Handler) handleGetDeviceAssets(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	deviceID := r.PathValue("deviceId")
	if deviceID == "" {
		deviceID = w5LastPathSegment(r)
	}
	ids, err := h.w5DeviceAssetIDs(auth.User.ID, deviceID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list device assets")
		return
	}
	writeJSON(w, http.StatusOK, ids)
}

// w5DeviceAssetIDs returns the ids the phone knows for a device: its own
// deviceAssetId where it recorded one, else the internal id. The store answers
// that in one query; reading each asset afterwards cost a row query per uploaded
// asset on a route the app calls on every sync.
func (h *Handler) w5DeviceAssetIDs(ownerID, deviceID string) ([]string, error) {
	return h.st.GetDeviceAssetExternalIDs(ownerID, deviceID)
}

// ---------------------------------------------------------------------------
// Read / update / delete
// ---------------------------------------------------------------------------

func (h *Handler) handleGetAsset(w http.ResponseWriter, r *http.Request) {
	auth := h.requireAuth(w, r)
	if auth == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	asset, err := h.st.GetAsset(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if !h.w5CanReadAsset(auth, asset) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	writeJSON(w, http.StatusOK, assetToDTO(asset, auth))
}

type w5UpdateAssetRequest struct {
	IsFavorite       *bool    `json:"isFavorite"`
	Visibility       *string  `json:"visibility"`
	IsArchived       *bool    `json:"isArchived"`
	Description      *string  `json:"description"`
	Latitude         *float64 `json:"latitude"`
	Longitude        *float64 `json:"longitude"`
	Rating           *int     `json:"rating"`
	DateTimeOriginal *string  `json:"dateTimeOriginal"`
}

func (h *Handler) handleUpdateAsset(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	var req w5UpdateAssetRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	asset, err := h.w5ApplyAssetUpdate(r.Context(), auth.User.ID, id, &req)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "asset not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not update asset")
		}
		return
	}
	h.live.Publish(auth.User.ID, "on_asset_update", assetToDTO(asset, auth))
	writeJSON(w, http.StatusOK, assetToDTO(asset, auth))
}

func (h *Handler) handleUpdateAssets(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		IDs              []string `json:"ids"`
		IsFavorite       *bool    `json:"isFavorite"`
		Visibility       *string  `json:"visibility"`
		IsArchived       *bool    `json:"isArchived"`
		Description      *string  `json:"description"`
		Latitude         *float64 `json:"latitude"`
		Longitude        *float64 `json:"longitude"`
		Rating           *int     `json:"rating"`
		DateTimeOriginal *string  `json:"dateTimeOriginal"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	update := w5UpdateAssetRequest{
		IsFavorite:       req.IsFavorite,
		Visibility:       req.Visibility,
		IsArchived:       req.IsArchived,
		Description:      req.Description,
		Latitude:         req.Latitude,
		Longitude:        req.Longitude,
		Rating:           req.Rating,
		DateTimeOriginal: req.DateTimeOriginal,
	}
	out := make([]map[string]any, 0, len(req.IDs))
	for _, id := range req.IDs {
		// A cancelled client must not keep the writer busy through a thousand
		// edits whose response nobody will read.
		if r.Context().Err() != nil {
			return
		}
		asset, err := h.w5ApplyAssetUpdate(r.Context(), auth.User.ID, id, &update)
		if err != nil {
			continue
		}
		out = append(out, assetToDTO(asset, auth))
	}
	h.live.Publish(auth.User.ID, "on_asset_update", out)
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) w5ApplyAssetUpdate(ctx context.Context, ownerID, id string, req *w5UpdateAssetRequest) (*store.Asset, error) {
	visibility := req.Visibility
	if visibility != nil {
		switch *visibility {
		case "timeline", "archive", "hidden", "locked":
		default:
			return nil, fmt.Errorf("invalid visibility")
		}
	}
	if req.IsArchived != nil {
		v := "timeline"
		if *req.IsArchived {
			v = "archive"
		}
		visibility = &v
	}
	var dateTimeOriginal *time.Time
	if req.DateTimeOriginal != nil {
		if parsed := w5ParseTime(*req.DateTimeOriginal); !parsed.IsZero() {
			dateTimeOriginal = &parsed
		}
	}
	// The row before the edit is read only for the sidecar comparison, so with
	// the flag off an edit costs exactly the queries it always did.
	var before *store.Asset
	if h.sidecarWriteBack() {
		before, _ = h.st.GetAsset(id)
	}
	asset, err := h.st.UpdateAssetFields(ownerID, id, req.IsFavorite, visibility, req.Description,
		req.Latitude, req.Longitude, req.Rating, dateTimeOriginal)
	if err != nil {
		return nil, err
	}
	h.w5WriteSidecarPacket(ctx, before, asset)
	return asset, nil
}

func (h *Handler) handleDeleteAssets(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		IDs   []string `json:"ids"`
		Force bool     `json:"force"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	assets := make([]*store.Asset, 0, len(req.IDs))
	for _, id := range req.IDs {
		// The same rule as the edit loop: a client that hung up stops the reads.
		if r.Context().Err() != nil {
			return
		}
		asset, err := h.st.GetAsset(id)
		if err == nil && asset.OwnerID == auth.User.ID {
			assets = append(assets, asset)
		}
	}
	if req.Force {
		if h.refuseReadOnlyDelete(w, assets) {
			return
		}
		if err := h.w5HardDelete(r.Context(), auth.User.ID, req.IDs, assets); err != nil {
			writeError(w, http.StatusInternalServerError, "could not delete assets")
			return
		}
	} else if err := h.st.TrashAssets(auth.User.ID, req.IDs); err != nil {
		writeError(w, http.StatusInternalServerError, "could not trash assets")
		return
	} else {
		h.live.Publish(auth.User.ID, "on_asset_trash", req.IDs)
	}
	h.usageCache.invalidate(auth.User.ID)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) w5HardDelete(ctx context.Context, ownerID string, ids []string, assets []*store.Asset) error {
	if _, err := h.st.HardDeleteAssets(ownerID, ids); err != nil {
		return err
	}
	// Both permanent-delete paths land here — DELETE /assets with force, and
	// emptying the trash — so the event is published once, after the rows are
	// gone, for exactly the ids that were deleted.
	for _, id := range ids {
		h.live.Publish(ownerID, "on_asset_delete", id)
	}
	for _, asset := range assets {
		if asset == nil || asset.IsExternal {
			continue
		}
		if h.dav != nil && asset.OriginalPath != "" {
			_ = h.dav.DeleteFile(ctx, asset.OriginalPath)
			h.w5DeleteSidecarPacket(ctx, asset)
		}
		if h.thumbs != nil {
			_ = os.Remove(h.thumbs.PathFor(asset.ID, "thumbnail"))
			_ = os.Remove(h.thumbs.PathFor(asset.ID, "preview"))
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Trash
// ---------------------------------------------------------------------------

// w5TrashBatch is how many trashed assets one empty or restore walks at a time.
// A batch is refs — an id, a path and the external flag — rather than a full
// asset with its EXIF, so the working set stays flat whatever the trash holds.
const w5TrashBatch = 500

func (h *Handler) handleTrashEmpty(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	for previous := ""; ; {
		if r.Context().Err() != nil {
			return
		}
		refs, err := h.st.ListTrashedAssetRefs(auth.User.ID, w5TrashBatch)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not list trash")
			return
		}
		if len(refs) == 0 {
			break
		}
		// Deleting the batch is what makes the next read progress. If the same
		// batch comes back the rows are not going away, and stopping is better
		// than spinning on them.
		if refs[0].ID == previous {
			writeError(w, http.StatusInternalServerError, "could not empty trash")
			return
		}
		previous = refs[0].ID
		assets := w5AssetsFromRefs(refs)
		if h.refuseReadOnlyDelete(w, assets) {
			return
		}
		ids := make([]string, 0, len(refs))
		for _, ref := range refs {
			ids = append(ids, ref.ID)
		}
		if err := h.w5HardDelete(r.Context(), auth.User.ID, ids, assets); err != nil {
			writeError(w, http.StatusInternalServerError, "could not empty trash")
			return
		}
	}
	h.usageCache.invalidate(auth.User.ID)
	w.WriteHeader(http.StatusNoContent)
}

// w5AssetsFromRefs turns trash refs into the minimal assets the hard-delete path
// reads: its id, its path and whether the file is this server's to remove.
func w5AssetsFromRefs(refs []store.AssetRef) []*store.Asset {
	out := make([]*store.Asset, 0, len(refs))
	for _, ref := range refs {
		out = append(out, &store.Asset{ID: ref.ID, OriginalPath: ref.OriginalPath, IsExternal: ref.IsExternal})
	}
	return out
}

func (h *Handler) handleTrashRestore(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	restored := make([]string, 0, w5TrashBatch)
	for previous := ""; ; {
		if r.Context().Err() != nil {
			return
		}
		refs, err := h.st.ListTrashedAssetRefs(auth.User.ID, w5TrashBatch)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not list trash")
			return
		}
		if len(refs) == 0 {
			break
		}
		if refs[0].ID == previous {
			writeError(w, http.StatusInternalServerError, "could not restore assets")
			return
		}
		previous = refs[0].ID
		ids := make([]string, 0, len(refs))
		for _, ref := range refs {
			ids = append(ids, ref.ID)
		}
		if err := h.st.RestoreAssets(auth.User.ID, ids); err != nil {
			writeError(w, http.StatusInternalServerError, "could not restore assets")
			return
		}
		restored = append(restored, ids...)
	}
	h.live.Publish(auth.User.ID, "on_asset_restore", restored)
	h.usageCache.invalidate(auth.User.ID)
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleTrashRestoreAssets(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := h.st.RestoreAssets(auth.User.ID, req.IDs); err != nil {
		writeError(w, http.StatusInternalServerError, "could not restore assets")
		return
	}
	h.live.Publish(auth.User.ID, "on_asset_restore", req.IDs)
	h.usageCache.invalidate(auth.User.ID)
	results := make([]map[string]any, 0, len(req.IDs))
	for _, id := range req.IDs {
		results = append(results, map[string]any{"id": id, "success": true})
	}
	writeJSON(w, http.StatusOK, results)
}

func (h *Handler) handleAssetStatistics(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	stats, err := h.st.GetStats(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not compute statistics")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"images": stats.Photos,
		"videos": stats.Videos,
		"total":  stats.Photos + stats.Videos,
	})
}

// ---------------------------------------------------------------------------
// Thumbnails
// ---------------------------------------------------------------------------

// w5ThumbLockStripes is a fixed array of locks indexed by a hash of the
// asset/variant key. It used to be a map[string]*sync.Mutex that kept one entry
// per (asset, size) pair for the process lifetime, so a library of 50k assets
// leaked 100k mutexes and their map buckets; 256 stripes are 2 KB of memory,
// hold no pointers for the collector and cannot grow.
var w5ThumbLockStripes [256]sync.Mutex

// w5FNV1a32 hashes a key with FNV-1a. It is inlined instead of using hash/fnv
// so the lock path neither allocates a hasher nor escapes anything to the heap.
func w5FNV1a32(key string) uint32 {
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	sum := uint32(offset32)
	for i := 0; i < len(key); i++ {
		sum ^= uint32(key[i])
		sum *= prime32
	}
	return sum
}

// w5LockThumb serialises generation for one asset/variant. Two keys that hash
// to the same stripe also serialise, which costs nothing here: the decode slot
// already bounds generation to one image at a time.
func w5LockThumb(key string) func() {
	mu := &w5ThumbLockStripes[w5FNV1a32(key)%uint32(len(w5ThumbLockStripes))]
	mu.Lock()
	return mu.Unlock
}

// w5DecodeSlots bounds full-image decodes to one at a time. Two concurrent
// 12MP decodes already exceed the service's 128MiB cgroup, and a cold grid
// fires ten at once; queueing is what keeps the process alive and the cache
// filling instead of swapping.
var w5DecodeSlots = make(chan struct{}, 1)

// w5WorkerDecodeSlots bounds the decodes a worker asks this process to do: the
// preview handed to an ML job and the ThumbHash rendered from a rendition the
// worker uploaded. The lane is separate on purpose. A worker draining a face
// queue would otherwise own the one interactive slot, and a user's grid would sit
// behind inference it never asked for — the same starvation the upload path was
// fixed for.
var w5WorkerDecodeSlots = make(chan struct{}, 1)

// w5AcquireSlot waits for one decode lane or the client going away.
func w5AcquireSlot(ctx context.Context, slots chan struct{}) (func(), bool) {
	select {
	case slots <- struct{}{}:
		return func() { <-slots }, true
	case <-ctx.Done():
		return nil, false
	}
}

// w5AcquireDecode waits for the interactive decode slot.
func w5AcquireDecode(ctx context.Context) (func(), bool) {
	return w5AcquireSlot(ctx, w5DecodeSlots)
}

// w5AcquireWorkerDecode waits for the worker decode slot.
func w5AcquireWorkerDecode(ctx context.Context) (func(), bool) {
	return w5AcquireSlot(ctx, w5WorkerDecodeSlots)
}

func (h *Handler) handleAssetThumbnail(w http.ResponseWriter, r *http.Request) {
	auth := h.requireAuth(w, r)
	if auth == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	// Thumbnail access checks the asset row only: a cache hit then serves from
	// disk without ever touching asset_exif.
	asset, err := h.st.GetAssetForThumb(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if !h.w5CanReadAsset(auth, asset) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	rawSize := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("size")))
	switch rawSize {
	case "original":
		// The client asked for the file itself, so hand it the file itself:
		// no decode, no resize, no re-encode. It is also the fastest answer
		// this endpoint has, because nothing but the bytes crosses the wire.
		h.w5ServeStream(w, r, asset.OriginalPath, asset.OriginalMimeType)
		return
	case "fullsize", "full":
		// A full-size viewer wants the original pixels, which the original
		// already is. A container a browser cannot decode (RAW, HEIC/HEIF,
		// AVIF, JXL) or a video cannot be one, so those keep the JPEG preview.
		if asset.Type == "IMAGE" && isWebFriendlyOriginal(asset.OriginalMimeType, asset.OriginalPath) {
			h.w5ServeStream(w, r, asset.OriginalPath, asset.OriginalMimeType)
			return
		}
	}
	h.w5ServeThumbnail(w, r, asset, w5NormalizeThumbSize(rawSize))
}

// isWebFriendlyOriginal reports whether the original bytes can be handed to a
// browser as they are. RAW containers need a decoder the browser does not have,
// and HEIC/HEIF and JXL are still missing outside Safari, so serving them raw
// would show a broken image where a fast JPEG preview works.
func isWebFriendlyOriginal(mimeType, originalPath string) bool {
	switch strings.ToLower(strings.TrimSpace(mimeType)) {
	case "image/jpeg", "image/jpg", "image/png", "image/webp", "image/gif", "image/bmp":
		// The mime type comes from the scanner, so the extension still vetoes
		// the raw path: a RAW named .jpg is still a RAW.
		return !media.IsRAWExtension(path.Ext(originalPath))
	}
	return false
}

// versionedCacheControl answers the policy for a derived image the client may
// keep: a URL that carries a version parameter (?updatedAt=, ?c=, ?v=, ?t=) names
// exactly one set of bytes and never answers with another, so it may be kept for
// a year. The same URL without a version is what a client shows after the file
// behind it changed, so it gets a short window and revalidation instead of a
// stale avatar that a year of caching would hide.
func versionedCacheControl(r *http.Request, unversioned string) string {
	query := r.URL.Query()
	for _, name := range []string{"updatedAt", "c", "v", "t"} {
		if strings.TrimSpace(query.Get(name)) != "" {
			return "private, max-age=31536000, immutable"
		}
	}
	return unversioned
}

func w5NormalizeThumbSize(size string) string {
	switch strings.ToLower(strings.TrimSpace(size)) {
	case "preview", "fullsize", "full":
		return "preview"
	default:
		return "thumbnail"
	}
}

// videoFailureCache remembers the video thumbnails that can never be rendered:
// the demuxer does not read the container, or this build has no decoder for the
// codec. Without it, scrolling a grid past an HEVC clip downloaded the file from
// the router again for every tile and failed to decode it every time. A
// transient failure — the router was busy, the stream broke, the spool failed —
// is deliberately not stored, so a recovered host still renders its frames.
type videoFailureCache struct {
	mu      sync.Mutex
	entries map[string]time.Time // asset id -> expiry
}

const (
	// Live logs showed the same HEVC clips failing to decode every hour: the
	// failure is a property of the file and the build, not of the attempt, so
	// the entry has to outlive a day of browsing. The cap is sized for a library
	// with thousands of clips rather than a handful, because an evicted entry
	// costs a WebDAV download and a doomed decode.
	videoFailureCacheMaxEntries = 4096
	videoFailureCacheTTL        = 24 * time.Hour
)

// get reports whether assetID failed permanently and recently.
func (c *videoFailureCache) get(assetID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	expiry, ok := c.entries[assetID]
	if !ok {
		return false
	}
	if time.Now().After(expiry) {
		delete(c.entries, assetID)
		return false
	}
	return true
}

// put records one permanent failure, dropping expired entries first and the
// entry closest to expiry after that, so the map never exceeds its cap however
// many videos an import brings in.
func (c *videoFailureCache) put(assetID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[string]time.Time, 64)
	}
	now := time.Now()
	if len(c.entries) >= videoFailureCacheMaxEntries {
		for key, expiry := range c.entries {
			if now.After(expiry) {
				delete(c.entries, key)
			}
		}
		for len(c.entries) >= videoFailureCacheMaxEntries {
			oldest, oldestExpiry := "", time.Time{}
			for key, expiry := range c.entries {
				if oldest == "" || expiry.Before(oldestExpiry) {
					oldest, oldestExpiry = key, expiry
				}
			}
			delete(c.entries, oldest)
		}
	}
	c.entries[assetID] = now.Add(videoFailureCacheTTL)
}

// delete forgets one asset's failure. It is what makes a rendered thumbnail
// visible: the worker that rendered it says so here, and the next request finds
// the file instead of the remembered "never renders" answer.
func (c *videoFailureCache) delete(assetID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, assetID)
}

// w5PermanentVideoFailure reports whether a decode error is a property of the
// file rather than of this attempt at it. The decoder names both cases it can
// never recover from, so the message is the contract.
func w5PermanentVideoFailure(err error) bool {
	if err == nil {
		return false
	}
	message := err.Error()
	return strings.Contains(message, "unsupported codec") ||
		strings.Contains(message, "is not read by the demuxer")
}

// enqueueMediaThumb hands one asset to an offloaded worker, which has the video
// and image decoders this process does not: the job carries the media type and
// the file name so the worker picks its decoder without another request.
//
// It is best effort and bounded: a failure is logged and the caller carries on
// with the placeholder it was going to serve anyway, and the queue keeps one row
// per (type, asset), so a grid that scrolls past the same HEVC clip asks for it
// once rather than once per tile.
func (h *Handler) enqueueMediaThumb(asset *store.Asset) {
	if h.st == nil || asset == nil || asset.ID == "" {
		return
	}
	payload, err := json.Marshal(map[string]string{
		"type":             asset.Type,
		"originalFileName": asset.OriginalFileName,
	})
	if err != nil {
		return
	}
	if err := h.st.EnqueueJobWithPayload("media-thumb", asset.ID, string(payload)); err != nil {
		log.Printf("thumbnail: could not queue media-thumb for %s: %v", asset.ID, err)
	}
}

// videoFrameThumbnail renders a thumbnail from the first frame of a video. It
// reports false whenever that is not possible — this build has no decoder, the
// original is unreachable, the file is too large to spool, or the decode fails —
// and the caller draws the placeholder card instead. One video frame costs about
// 12 MB and 25 ms, so it runs under the same decode slot as images.
func (h *Handler) videoFrameThumbnail(ctx context.Context, asset *store.Asset, size string, slots chan struct{}) (string, bool) {
	// Failures are logged with their reason: a video that keeps showing the card
	// is otherwise indistinguishable from one nobody asked about.
	fail := func(format string, args ...any) (string, bool) {
		log.Printf("thumbnail: no video frame for %s: "+format, append([]any{asset.ID}, args...)...)
		return "", false
	}
	// A permanent failure is answered before the cache lookup below the decode
	// slot and before any WebDAV request, which is the whole point of the cache.
	if h.videoFailures.get(asset.ID) {
		return "", false
	}
	// failPermanent also remembers the outcome, so a grid full of HEVC clips
	// costs one router read each rather than one per tile, and it is the one
	// place that hands the clip to a worker: this build cannot decode it now,
	// and no retry here ever will.
	failPermanent := func(format string, args ...any) (string, bool) {
		h.videoFailures.put(asset.ID)
		h.enqueueMediaThumb(asset)
		return fail(format, args...)
	}
	if h.dav == nil || asset.OriginalPath == "" {
		return "", false
	}

	// Containers the demuxers read: ISO base media (mp4, quicktime, 3gp, m4v —
	// the same family under different mime labels), Matroska and FLV. An AVI or
	// an MTS would cost a download and then fail, and it would fail on every
	// request, so it is refused and remembered here, before the decode slot and
	// before any byte is fetched.
	switch strings.ToLower(strings.TrimSpace(asset.OriginalMimeType)) {
	case "video/mp4", "video/quicktime", "video/3gpp", "video/x-m4v", "video/m4v",
		"video/x-matroska", "video/matroska", "video/x-flv":
	default:
		return failPermanent("container %q is not read by the demuxer", asset.OriginalMimeType)
	}

	if !vthumb.Enabled() {
		// This build has no video decoder at all, so every frame would be the
		// placeholder. Remembering it as a permanent failure is honest: the
		// property belongs to the build, not to the attempt, and it keeps the
		// queue from being asked once per tile.
		h.videoFailures.put(asset.ID)
		h.enqueueMediaThumb(asset)
		return "", false
	}
	// The decode slot is taken per decode, never around the router read or the
	// spool: the slot bounds CPU decode, and holding it across a network fetch
	// made every queued tile wait for the router instead of for a decode.
	decodeFrame := func(src io.ReaderAt, size int64) (image.Image, bool, error) {
		release, ok := w5AcquireSlot(ctx, slots)
		if !ok {
			return nil, false, ctx.Err()
		}
		defer release()
		img, err := vthumb.Frame(src, size)
		return img, true, err
	}

	// Matroska has no sample index: the demuxer walks the clusters, so it needs
	// the whole file and byte ranges buy nothing. Refuse the large ones instead
	// of downloading a 111 MB trailer only for the client to give up.
	matroska := strings.Contains(strings.ToLower(asset.OriginalMimeType), "matroska")
	const maxMatroskaBytes = 24 << 20

	// Preferred path for the indexed containers: read the header and the first
	// sample only, so a 200 MB video costs a few hundred kilobytes.
	if ranged, err := h.dav.OpenRange(ctx, asset.OriginalPath); err == nil {
		if matroska && ranged.Size() > maxMatroskaBytes {
			ranged.Close()
			return fail("matroska needs a full scan and the file is %d bytes, over the %d cap", ranged.Size(), maxMatroskaBytes)
		}
		defer ranged.Close()
		if matroska {
			// Fall through to the spool below: ranges cannot index Matroska.
			goto spool
		}
		img, ok, decodeErr := decodeFrame(ranged, ranged.Size())
		if !ok {
			return "", false
		}
		if decodeErr != nil {
			// Same bytes as the spool would give: retrying cannot help, and an
			// unsupported codec is worth remembering.
			if w5PermanentVideoFailure(decodeErr) {
				return failPermanent("%v", decodeErr)
			}
			return fail("%v", decodeErr)
		}
		file, cacheErr := h.thumbs.GenerateFromVideoFrame(img, asset.ID, size, "")
		if cacheErr != nil {
			return fail("cache frame: %v", cacheErr)
		}
		log.Printf("thumbnail: decoded a video frame for %s (read %d bytes of %d)", asset.ID, ranged.BytesFetched(), ranged.Size())
		return file, true
	}

spool:
	// Fallback for servers without byte ranges, and the only route for Matroska:
	// spool the whole file.
	stream, contentLength, _, err := h.dav.OpenStream(ctx, asset.OriginalPath)
	if err != nil {
		return fail("open original: %v", err)
	}
	defer stream.Close()
	const maxVideoBytes = 512 << 20
	if contentLength > maxVideoBytes {
		return fail("file is %d bytes, over the %d cap", contentLength, maxVideoBytes)
	}
	spool, err := os.CreateTemp("", "stainich-vthumb-*")
	if err != nil {
		return fail("temp file: %v", err)
	}
	spooled := spool.Name()
	defer os.Remove(spooled)
	written, copyErr := io.Copy(spool, io.LimitReader(stream, maxVideoBytes))
	closeErr := spool.Close()
	if copyErr != nil || closeErr != nil || written == 0 {
		return fail("spool %d bytes: copy=%v close=%v", written, copyErr, closeErr)
	}
	file, err := os.Open(spooled)
	if err != nil {
		return fail("open spool: %v", err)
	}
	defer file.Close()
	img, ok, err := decodeFrame(file, written)
	if !ok {
		return "", false
	}
	if err != nil {
		if w5PermanentVideoFailure(err) {
			return failPermanent("%v", err)
		}
		return fail("%v", err)
	}
	cached, err := h.thumbs.GenerateFromVideoFrame(img, asset.ID, size, "")
	if err != nil {
		return fail("cache frame: %v", err)
	}
	log.Printf("thumbnail: decoded a video frame for %s (spooled %d bytes)", asset.ID, written)
	return cached, true
}

// w5ServeThumbnail answers a user tile, so it renders on the interactive lane.
func (h *Handler) w5ServeThumbnail(w http.ResponseWriter, r *http.Request, asset *store.Asset, size string) {
	h.w5ServeThumbnailSlot(w, r, asset, size, w5DecodeSlots)
}

// w5ServeThumbnailSlot answers one tile on the given decode lane. The lane only
// matters on a cache miss: a cached file is served with no decode at all, which
// is why a worker polling its queue cannot slow a grid down once the tiles are
// rendered.
func (h *Handler) w5ServeThumbnailSlot(w http.ResponseWriter, r *http.Request, asset *store.Asset, size string, slots chan struct{}) {
	if h.thumbs == nil {
		writeError(w, http.StatusNotFound, "thumbnail not available")
		return
	}
	// A rendered thumbnail is derived from bytes that do not change, so it is
	// cached for a year. The one exception is the drawn video card, which is a
	// fallback rather than a result and is marked no-store where it is served.
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	if file, ok := h.thumbs.Exists(asset.ID, size); ok {
		http.ServeFile(w, r, file)
		return
	}

	unlock := w5LockThumb(asset.ID + ":" + size)
	defer unlock()
	if file, ok := h.thumbs.Exists(asset.ID, size); ok {
		http.ServeFile(w, r, file)
		return
	}

	if asset.Type == "VIDEO" {
		if file, ok := h.videoFrameThumbnail(r.Context(), asset, size, slots); ok {
			http.ServeFile(w, r, file)
			return
		}
		// A live card is a fallback, not a result: do not let a client store it.
		w.Header().Set("Cache-Control", "no-store")
		body, err := media.RenderVideoPlaceholder(size)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not render thumbnail")
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
		return
	}

	file, err := h.w5RenderImageThumbSlot(r.Context(), asset, size, slots)
	switch {
	case errors.Is(err, errThumbWholeFile):
		// The phone can decode the original itself; spending 100MP of pixel
		// memory here would only swap the box to death.
		h.w5ServeStream(w, r, asset.OriginalPath, asset.OriginalMimeType)
		return
	case errors.Is(err, errThumbNoOriginal):
		writeError(w, http.StatusNotFound, "original not available")
		return
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		// The client left while waiting for the decode slot, so there is nobody
		// to answer.
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "could not render thumbnail")
		return
	}
	http.ServeFile(w, r, file)
}

var (
	// errThumbNoOriginal means the original cannot be reached at all: no WebDAV
	// host is configured, or the asset does not name a path.
	errThumbNoOriginal = errors.New("api: original not available")
	// errThumbWholeFile means the image is too large to tile within the
	// service's memory budget, so the caller should hand the client the original
	// and let the phone decode it.
	errThumbWholeFile = errors.New("api: image too large for a thumbnail")
)

// w5ThumbSpoolMax bounds the local copy of a network original before it is
// decoded. A tile is rendered from the camera's embedded preview or from an
// image inside a 24MP pixel budget, so a file past this cap is not tiled anyway
// and the caller answers with the original, which is exactly what
// errThumbWholeFile already means.
const w5ThumbSpoolMax = 64 << 20

// w5ThumbSource hands back a local file for the bytes of one original, so the
// decode never reads the network.
//
// Local storage already is a local file, so it is opened in place and nothing is
// copied. A network backend is spooled to a temporary file and its stream is
// closed here, which is the point: the decode slot bounds CPU, and a WebDAV fetch
// held inside it made every queued tile wait for the router.
//
// A RAW original is the one source that does not come through here: its previews
// are named by absolute offset, so reading the header window and the one preview
// costs about 1.5 MiB of a 16 MiB container, and spooling the whole file to keep
// the decode slot clear of the network would multiply the bytes fetched by ten.
// That trade is pinned by TestRAWThumbnailReadsOnlyThePreviewRange.
func (h *Handler) w5ThumbSource(ctx context.Context, asset *store.Asset) (*os.File, int64, func(), error) {
	stream, length, _, err := h.dav.OpenStream(ctx, asset.OriginalPath)
	if err != nil {
		return nil, 0, nil, errThumbNoOriginal
	}
	if file, ok := stream.(*os.File); ok {
		return file, length, func() { _ = file.Close() }, nil
	}
	defer stream.Close()
	spool, err := os.CreateTemp("", "stainich-thumb-*")
	if err != nil {
		_ = stream.Close()
		return nil, 0, nil, err
	}
	name := spool.Name()
	cleanup := func() { _ = spool.Close(); _ = os.Remove(name) }
	written, copyErr := io.Copy(spool, io.LimitReader(stream, w5ThumbSpoolMax+1))
	if copyErr != nil {
		cleanup()
		return nil, 0, nil, errThumbNoOriginal
	}
	if written > w5ThumbSpoolMax {
		cleanup()
		return nil, 0, nil, errThumbWholeFile
	}
	if written == 0 {
		cleanup()
		return nil, 0, nil, errThumbNoOriginal
	}
	// The copy left the file at its end; the decode reads from the start.
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		cleanup()
		return nil, 0, nil, err
	}
	return spool, written, cleanup, nil
}

// w5RenderImageThumb is the cache-miss path for one image tile: a single decode
// under the shared decode slot, and the cache file, the dimensions, the
// thumbhash and the perceptual hash all come out of that one pass.
//
// It is shared by the thumbnail endpoint and by the People tab, whose avatar is
// cut from this tile: an upload no longer decodes the original, so a photo
// nobody has opened has no tile yet and the crop needs one. The caller holds the
// stripe lock for the size and owns the response, because the two callers answer
// the "too large to tile" case differently.
func (h *Handler) w5RenderImageThumb(ctx context.Context, asset *store.Asset, size string) (string, error) {
	return h.w5RenderImageThumbSlot(ctx, asset, size, w5DecodeSlots)
}

// w5RenderImageThumbSlot renders one tile on the given decode lane: the
// interactive lane for a user's tile, the worker lane for a preview an ML job
// asked for.
func (h *Handler) w5RenderImageThumbSlot(ctx context.Context, asset *store.Asset, size string, slots chan struct{}) (string, error) {
	if h.dav == nil || asset.OriginalPath == "" {
		return "", errThumbNoOriginal
	}
	orientation := ""
	if asset.Exif != nil {
		orientation = asset.Exif.Orientation
	} else if full, err := h.st.GetAsset(asset.ID); err == nil && full.Exif != nil {
		// The thumbnail path loads the asset row alone, so a cache hit pays no
		// exif query. Orientation still matters on a miss, where it is the
		// difference between a correctly rotated tile and a sideways one.
		orientation = full.Exif.Orientation
	}
	var (
		file      string
		thumbhash string
		width     int
		height    int
		err       error
	)
	if media.IsRAWExtension(path.Ext(asset.OriginalPath)) ||
		media.IsRAWExtension(path.Ext(asset.OriginalFileName)) {
		// A RAW container names its JPEG previews by absolute offset, so the
		// header window and the chosen preview are the only bytes that have to be
		// read. Going through OpenRange is what keeps a 50 MB .nef from crossing
		// the wire for a 320px tile.
		rr, rangeErr := h.dav.OpenRange(ctx, asset.OriginalPath)
		if rangeErr != nil {
			return "", errThumbNoOriginal
		}
		release, ok := w5AcquireSlot(ctx, slots)
		if !ok {
			_ = rr.Close()
			return "", ctx.Err()
		}
		file, thumbhash, width, height, err = h.thumbs.GenerateFromReaderAt(
			rr, rr.Size(), asset.ID, size, orientation)
		release()
		_ = rr.Close()
	} else {
		// The source is opened, and on a network backend copied, before the slot
		// is taken, so the decode critical section holds CPU work and nothing
		// else.
		src, _, cleanup, srcErr := h.w5ThumbSource(ctx, asset)
		if srcErr != nil {
			return "", srcErr
		}
		defer cleanup()
		release, ok := w5AcquireSlot(ctx, slots)
		if !ok {
			return "", ctx.Err()
		}
		file, thumbhash, width, height, err = h.thumbs.GenerateFromReader(
			src, asset.ID, size, orientation)
		release()
	}
	// The slot is released before the row writes below: UpdateThumbhashAndDims
	// and the dHash pass are fsyncs and a second decode of a cached file, and a
	// tile queued behind them was waiting for the disk, not for CPU.
	if errors.Is(err, media.ErrImageTooLarge) {
		return "", errThumbWholeFile
	}
	if err != nil {
		// A container no registered decoder reads (HEIC, HEIF, AVIF, JXL) is
		// exactly the work an offloaded worker can do, so the asset is queued
		// once and the caller still gets its error. A different decode failure
		// is this build failing at something it can do, and a worker would not
		// help.
		if errors.Is(err, image.ErrFormat) {
			h.enqueueMediaThumb(asset)
		}
		return "", err
	}
	if thumbhash != "" && width > 0 && height > 0 &&
		(asset.Thumbhash == "" || asset.Width == nil || asset.Height == nil) {
		_ = h.st.UpdateThumbhashAndDims(asset.ID, thumbhash, width, height)
	}
	// The 250px tile has just been rendered and cached, which is the cheapest
	// moment to hash it: the pixels are on disk and no original is read.
	if size == "thumbnail" && asset.Type == "IMAGE" {
		h.recordAssetDHash(asset.OwnerID, asset.ID)
	}
	return file, nil
}

// ---------------------------------------------------------------------------
// Originals / video playback
// ---------------------------------------------------------------------------

func (h *Handler) handleAssetOriginal(w http.ResponseWriter, r *http.Request) {
	auth := h.requireAuth(w, r)
	if auth == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	asset, err := h.st.GetAsset(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if !h.w5CanReadAsset(auth, asset) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	h.w5ServeStream(w, r, asset.OriginalPath, asset.OriginalMimeType)
}

func (h *Handler) handleAssetVideoPlayback(w http.ResponseWriter, r *http.Request) {
	auth := h.requireAuth(w, r)
	if auth == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	asset, err := h.st.GetAsset(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if !h.w5CanReadAsset(auth, asset) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	// A motion photo is one file: the still, then the MP4 the camera appended.
	// Serving the trailing section as a range of the original gives the client a
	// seekable video with no ffmpeg run, no re-encode and no second copy.
	if asset.Type == "IMAGE" && asset.EncodedVideoPath == "" && h.w5ServeMotionPhoto(w, r, asset) {
		return
	}
	relPath := asset.EncodedVideoPath
	contentType := "video/mp4"
	if relPath == "" {
		relPath = asset.OriginalPath
		contentType = asset.OriginalMimeType
	}
	h.w5ServeStream(w, r, relPath, contentType)
}

// w5ServeMotionPhoto answers the playback route for a still that carries an
// appended video, and reports whether it did. Detection reads the JPEG header
// and at most the trailing XMP window, so a still without a video costs one
// bounded probe and then falls through to the ordinary delivery path.
func (h *Handler) w5ServeMotionPhoto(w http.ResponseWriter, r *http.Request, asset *store.Asset) bool {
	if h.dav == nil || asset.OriginalPath == "" {
		return false
	}
	rr, err := h.dav.OpenRange(r.Context(), asset.OriginalPath)
	if err != nil {
		return false
	}
	defer func() { _ = rr.Close() }()
	mp, ok := media.DetectMotionPhoto(rr, rr.Size())
	if !ok {
		return false
	}
	// The section is a reader over the original, so ServeContent answers range
	// requests by seeking inside it and the still is never read.
	w.Header().Set("Content-Type", mp.MimeType)
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	http.ServeContent(w, r, path.Base(asset.OriginalPath)+".mp4", asset.FileModifiedAt,
		media.OpenMotionPhotoVideo(rr, mp))
	return true
}

// w5ServeStream delivers an original or video. Delivery follows, in order:
//
//  1. ?proxy=1 forces the zero-copy proxy; ?proxy=0 forces a signed redirect.
//  2. Otherwise default_stream_mode decides: proxy streams through Stainich,
//     redirect always answers 302, auto signs when a stream base applies for
//     this client and falls back to the proxy when it does not.
func (h *Handler) w5ServeStream(w http.ResponseWriter, r *http.Request, relPath, contentType string) {
	if h.dav == nil || relPath == "" {
		writeError(w, http.StatusNotFound, "original not available")
		return
	}
	mode := config.StreamModeAuto
	if h.cfg != nil {
		mode = h.cfg.GetDefaultStreamMode()
	}
	switch strings.TrimSpace(r.URL.Query().Get("proxy")) {
	case "1":
		mode = config.StreamModeProxy
	case "0":
		mode = config.StreamModeRedirect
	}

	if mode != config.StreamModeProxy {
		if !h.dav.CanSignStream() {
			if mode == config.StreamModeRedirect {
				writeError(w, http.StatusServiceUnavailable,
					"stream mode redirect requires stream_base_url and a stream secret; use ?proxy=1")
				return
			}
			// auto: no signing host configured, so keep serving the bytes here.
			mode = config.StreamModeProxy
		}
	}
	var signErr error
	if mode != config.StreamModeProxy {
		if base := h.streamBaseForRequest(r); base != "" {
			if signed, err := h.dav.SignStreamURLWithBase(base, relPath, time.Now()); err == nil {
				w.Header().Set("Cache-Control", "no-store")
				http.Redirect(w, r, signed, http.StatusFound)
				return
			} else {
				signErr = err
			}
		}
		if mode == config.StreamModeRedirect {
			if signErr != nil {
				writeError(w, http.StatusServiceUnavailable, signErr.Error())
			} else {
				writeError(w, http.StatusServiceUnavailable, "no stream base URL applies to this request")
			}
			return
		}
	}
	if err := h.dav.ProxyStream(w, r, relPath, contentType); err != nil {
		writeError(w, http.StatusBadGateway, "stream unavailable")
	}
}

// ---------------------------------------------------------------------------
// Read-only libraries
// ---------------------------------------------------------------------------

// refuseReadOnlyWrite answers 403 and reports true when relPath falls inside a
// library declared read_only: true.
func (h *Handler) refuseReadOnlyWrite(w http.ResponseWriter, relPath string) bool {
	if h.cfg == nil || relPath == "" {
		return false
	}
	lib, ok := h.cfg.ReadOnlyLibraryFor(relPath)
	if !ok {
		return false
	}
	writeError(w, http.StatusForbidden,
		fmt.Sprintf("library %q is read-only: refusing to write %q", lib.Name, relPath))
	return true
}

// refuseReadOnlyDelete blocks a permanent delete that would remove originals
// from a read-only library. Trashing is allowed (it only touches the
// catalogue); emptying the trash is not.
func (h *Handler) refuseReadOnlyDelete(w http.ResponseWriter, assets []*store.Asset) bool {
	for _, asset := range assets {
		if asset == nil || asset.OriginalPath == "" {
			continue
		}
		if h.refuseReadOnlyWrite(w, asset.OriginalPath) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Shared-link asset access
// ---------------------------------------------------------------------------

func (h *Handler) w5CanReadAsset(auth *AuthContext, asset *store.Asset) bool {
	if auth == nil || asset == nil {
		return false
	}
	if auth.SharedLink == nil {
		if auth.User == nil || auth.User.ID != asset.OwnerID {
			return false
		}
		// Locked-folder assets are invisible until the session is elevated.
		if asset.Visibility == "locked" && !auth.IsElevated() {
			return false
		}
		return true
	}
	if asset.Visibility == "locked" {
		return false // shared links never bypass the locked folder
	}
	link := auth.SharedLink
	if link.ExpiresAt != nil && !link.ExpiresAt.IsZero() && time.Now().After(*link.ExpiresAt) {
		return false
	}
	if asset.OwnerID != link.UserID {
		return false
	}
	// Membership comes from the primary key. Loading the link's asset list and
	// scanning it cost one row per asset the link carries, and the album branch
	// additionally read every album asset with its EXIF, just to answer whether
	// this one asset belongs.
	if link.AlbumID != nil && *link.AlbumID != "" {
		ok, err := h.st.AlbumContainsAsset(*link.AlbumID, asset.ID)
		return err == nil && ok
	}
	ok, err := h.st.SharedLinkContainsAsset(link.ID, asset.ID)
	return err == nil && ok
}

// ---------------------------------------------------------------------------
// Small shared helpers
// ---------------------------------------------------------------------------

func w5ParseTime(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.000Z",
		"2006-01-02T15:04:05Z",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed.UTC()
		}
	}
	return time.Time{}
}

func w5NormalizeSHA1(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if len(value) == 40 {
		if raw, err := hex.DecodeString(value); err == nil && len(raw) == 20 {
			return base64.StdEncoding.EncodeToString(raw)
		}
	}
	for _, encoding := range []*base64.Encoding{
		base64.StdEncoding,
		base64.RawStdEncoding,
		base64.URLEncoding,
		base64.RawURLEncoding,
	} {
		if raw, err := encoding.DecodeString(value); err == nil && len(raw) == 20 {
			return base64.StdEncoding.EncodeToString(raw)
		}
	}
	return value
}

func w5ParseBool(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func w5IntPtr(value int) *int {
	v := value
	return &v
}

func w5LastPathSegment(r *http.Request) string {
	trimmed := strings.Trim(r.URL.Path, "/")
	if trimmed == "" {
		return ""
	}
	parts := strings.Split(trimmed, "/")
	return parts[len(parts)-1]
}
