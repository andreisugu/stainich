// Package importer streams Immich PostgreSQL dumps (pg_dump plain SQL) into
// Stainich. It never loads a table into memory: every COPY block is parsed row
// by row and skipped tables are drained in fixed-size chunks.
package importer

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/store"
)

// ImportStore is the subset of *store.Store required by the importer.
type ImportStore interface {
	UpsertImportedUser(u *store.User) error
	UpsertAsset(a *store.Asset) error
	UpsertAssetExif(ex *store.AssetExif) error
	UpdateEncodedVideoPath(assetID, encPath string) error
	UpsertImportedAlbum(a *store.Album) error
	UpsertImportedAlbumUser(au *store.AlbumUser) error
	UpsertImportedAlbumAsset(aa *store.AlbumAsset) error
	UpsertPerson(p *store.Person) error
	UpsertAssetFace(f *store.AssetFace) error
}

// Options tunes a dump import.
type Options struct {
	// PathPrefixes maps original Immich path prefixes to WebDAV prefixes.
	// The longest matching prefix wins. Entries here replace the built-in map
	// of Immich's own data layout; see DefaultPathPrefixes.
	PathPrefixes map[string]string
	// DryRun parses and counts without writing anything to the store.
	DryRun bool
	// Database selects the section to import from a pg_dumpall cluster dump.
	// Empty selects "immich", falling back to "public". It is rejected for a
	// single-database pg_dump, which has no sections.
	Database string
}

// DefaultExternalPrefix is the WebDAV root that external-library paths map to
// when no configured path_prefix covers them.
const DefaultExternalPrefix = "external"

// DefaultPathPrefixes maps Immich's own path layout onto the WebDAV trees a
// deployment uses. upload is the managed upload library (upload_prefix) and
// encoded the pre-encoded video tree (encoded_video_prefix); an empty value
// falls back to the neutral default. The CLI overlays path_prefixes from
// config.yml on the returned map.
func DefaultPathPrefixes(upload, encoded string) map[string]string {
	upload = strings.Trim(strings.TrimSpace(upload), "/")
	encoded = strings.Trim(strings.TrimSpace(encoded), "/")
	if upload == "" {
		upload = config.DefaultUploadPrefix
	}
	if encoded == "" {
		encoded = config.DefaultEncodedPrefix
	}
	return map[string]string{
		"/data/library":        upload,
		"upload/library":       upload,
		"/usr/src/app/library": upload,
		"/data/encoded-video":  encoded,
		"upload/encoded-video": encoded,
	}
}

// Summary reports what an import processed.
type Summary struct {
	Users         int
	Assets        int
	Exifs         int
	Albums        int
	AlbumUsers    int
	AlbumAssets   int
	People        int
	Faces         int
	EncodedMapped int
	SkippedTables int
	Errors        int
	// Database is the cluster-dump section that was imported; empty for a
	// single-database pg_dump stream.
	Database string
}

const (
	readBufferBytes = 64 * 1024
	maxLineBytes    = 1 << 20
)

var errLineTooLong = errors.New("importer: COPY row exceeds 1 MiB")

// RemapPath translates an original Immich path to a WebDAV relative path.
// Custom prefixes are applied first (longest first), then the built-in map of
// Immich's own data layout.
func RemapPath(orig string, opts Options) string {
	p := strings.TrimSpace(strings.ReplaceAll(orig, "\\", "/"))
	if p == "" {
		return ""
	}
	original := p
	changed := false

	if len(opts.PathPrefixes) > 0 {
		keys := make([]string, 0, len(opts.PathPrefixes))
		for k := range opts.PathPrefixes {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool {
			if len(keys[i]) != len(keys[j]) {
				return len(keys[i]) > len(keys[j])
			}
			return keys[i] < keys[j]
		})
		for _, k := range keys {
			if next, ok := replacePathPrefix(p, k, opts.PathPrefixes[k]); ok {
				p = next
				changed = true
				break
			}
		}
	}

	if !changed {
		switch {
		case hasPathPrefix(p, "/usr/src/app/library"):
			p, changed = mustReplacePrefix(p, "/usr/src/app/library", config.DefaultUploadPrefix), true
		case hasPathPrefix(p, "/data/library"):
			p, changed = mustReplacePrefix(p, "/data/library", config.DefaultUploadPrefix), true
		case hasPathPrefix(p, "upload/library"):
			p, changed = mustReplacePrefix(p, "upload/library", config.DefaultUploadPrefix), true
		case hasPathPrefix(p, "/data/encoded-video"):
			p, changed = mustReplacePrefix(p, "/data/encoded-video", config.DefaultEncodedPrefix), true
		case hasPathPrefix(p, "upload/encoded-video"):
			p, changed = mustReplacePrefix(p, "upload/encoded-video", config.DefaultEncodedPrefix), true
		case hasPathPrefix(p, "/usr/src/app/external"):
			p, changed = mustReplacePrefix(p, "/usr/src/app/external", DefaultExternalPrefix), true
		default:
			if suffix, ok := gallerySuffix(p); ok {
				p, changed = joinRel(DefaultExternalPrefix, suffix), true
			}
		}
	}

	if !changed {
		return original
	}
	return cleanRel(p)
}

func hasPathPrefix(p, from string) bool {
	_, ok := replacePathPrefix(p, from, "")
	return ok
}

func mustReplacePrefix(p, from, to string) string {
	next, _ := replacePathPrefix(p, from, to)
	return next
}

func replacePathPrefix(p, from, to string) (string, bool) {
	f := strings.TrimSuffix(strings.TrimSpace(strings.ReplaceAll(from, "\\", "/")), "/")
	if f == "" {
		return p, false
	}
	if p == f {
		return cleanRel(to), true
	}
	if strings.HasPrefix(p, f+"/") {
		return joinRel(to, p[len(f)+1:]), true
	}
	return p, false
}

func gallerySuffix(p string) (string, bool) {
	lower := strings.ToLower(p)
	const needle = "/gallery/"
	if i := strings.Index(lower, needle); i >= 0 {
		return p[i+len(needle):], true
	}
	if strings.HasPrefix(lower, "gallery/") {
		return p[len("gallery/"):], true
	}
	return "", false
}

func joinRel(base, rest string) string {
	return cleanRel(strings.TrimSuffix(base, "/") + "/" + strings.TrimPrefix(rest, "/"))
}

func cleanRel(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	p = strings.TrimPrefix(p, "./")
	return strings.Trim(p, "/")
}

// BulkImportHook is optionally implemented by *store.Store to disable foreign
// keys during alphabetical pg_dump streaming and rebuild FTS/backfill after.
type BulkImportHook interface {
	SetForeignKeys(enabled bool) error
	FinalizeImport() error
}

// ImportImmichDump consumes a pg_dump plain SQL stream. When isGzip is set the
// reader is wrapped in a gzip decoder.
func ImportImmichDump(ctx context.Context, r io.Reader, isGzip bool, st ImportStore, opts Options) (Summary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	var src io.Reader = r
	if isGzip {
		gz, err := gzip.NewReader(r)
		if err != nil {
			return Summary{}, fmt.Errorf("open gzip stream: %w", err)
		}
		defer gz.Close()
		src = gz
	}

	var hook BulkImportHook
	if !opts.DryRun {
		if h, ok := st.(BulkImportHook); ok {
			hook = h
			if err := hook.SetForeignKeys(false); err != nil {
				return Summary{}, fmt.Errorf("prepare bulk import: %w", err)
			}
		}
	}

	d := &dumpImporter{ctx: ctx, st: st, opts: opts, sections: newClusterSections(opts.Database)}
	err := d.run(bufio.NewReaderSize(src, readBufferBytes))
	if ferr := d.sections.finish(); ferr != nil && err == nil {
		err = ferr
	}
	d.sum.Database = d.sections.database()
	if hook != nil {
		if ferr := hook.FinalizeImport(); ferr != nil && err == nil {
			err = fmt.Errorf("finalize bulk import: %w", ferr)
		}
	}
	return d.sum, err
}

// ImportImmichDumpFile opens path and imports it, detecting gzip by extension
// or magic bytes.
func ImportImmichDumpFile(ctx context.Context, filename string, st ImportStore, opts Options) (Summary, error) {
	f, err := os.Open(filename)
	if err != nil {
		return Summary{}, fmt.Errorf("open dump %s: %w", filename, err)
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, readBufferBytes)
	isGzip := strings.HasSuffix(strings.ToLower(filename), ".gz")
	if !isGzip {
		if magic, perr := br.Peek(2); perr == nil && len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
			isGzip = true
		}
	}
	return ImportImmichDump(ctx, br, isGzip, st, opts)
}

type dumpImporter struct {
	ctx  context.Context
	st   ImportStore
	opts Options
	sum  Summary

	// sections selects the Immich database of a pg_dumpall cluster dump and
	// passes single-database dumps through untouched.
	sections *clusterSections

	defaultUserID string
}

func (d *dumpImporter) write(fn func() error) error {
	if d.opts.DryRun {
		return nil
	}
	return fn()
}

func (d *dumpImporter) run(br *bufio.Reader) error {
	for {
		if err := d.ctx.Err(); err != nil {
			return err
		}
		line, err := readCappedLine(br)
		if err == errLineTooLong {
			continue
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := d.sections.observe(line); err != nil {
			return err
		}
		if !bytes.HasPrefix(line, []byte("COPY ")) {
			continue
		}

		tableToken, cols, ok := parseCopyHeader(string(line))
		if !ok {
			continue
		}
		if !d.sections.accepts() {
			if err := discardCopyData(d.ctx, br); err != nil {
				return err
			}
			continue
		}
		table := normalizeTable(tableToken)
		if !handledTable(table) || len(cols) == 0 {
			d.sum.SkippedTables++
			if err := discardCopyData(d.ctx, br); err != nil {
				return err
			}
			continue
		}
		if err := d.importCopyBlock(br, table, cols); err != nil {
			return err
		}
	}
}

func (d *dumpImporter) importCopyBlock(br *bufio.Reader, table string, cols []string) error {
	idx := make(map[string]int, len(cols))
	for i, c := range cols {
		idx[strings.ToLower(unquoteIdent(c))] = i
	}

	for {
		if err := d.ctx.Err(); err != nil {
			return err
		}
		line, err := readCappedLine(br)
		if err == errLineTooLong {
			d.sum.Errors++
			continue
		}
		if err == io.EOF {
			return io.ErrUnexpectedEOF
		}
		if err != nil {
			return err
		}
		if isCopyTerminator(line) {
			return nil
		}
		if len(line) == 0 {
			continue
		}
		fields := strings.Split(string(line), "\t")
		if len(fields) != len(cols) {
			d.sum.Errors++
			continue
		}
		row := &copyRow{idx: idx, vals: fields}
		if err := d.importRow(table, row); err != nil {
			if ctxErr := d.ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			d.sum.Errors++
		}
	}
}

func (d *dumpImporter) importRow(table string, r *copyRow) error {
	switch table {
	case "user":
		return d.importUser(r)
	case "asset":
		return d.importAsset(r)
	case "asset_exif":
		return d.importAssetExif(r)
	case "asset_file":
		return d.importAssetFile(r)
	case "album":
		return d.importAlbum(r)
	case "album_user":
		return d.importAlbumUser(r)
	case "album_asset":
		return d.importAlbumAsset(r)
	case "person":
		return d.importPerson(r)
	case "asset_face":
		return d.importAssetFace(r)
	}
	return nil
}

func (d *dumpImporter) importUser(r *copyRow) error {
	now := time.Now().UTC()
	user := &store.User{
		ID:                   r.str("id"),
		Email:                r.str("email"),
		Name:                 r.str("name"),
		PasswordHash:         r.str("password"),
		IsAdmin:              r.bool("isAdmin"),
		StorageLabel:         r.str("storageLabel"),
		AvatarColor:          r.str("avatarColor"),
		ProfileImagePath:     r.str("profileImagePath"),
		ProfileChangedAt:     r.timeOr("profileChangedAt", time.Time{}),
		QuotaSizeInBytes:     r.int64Ptr("quotaSizeInBytes"),
		ShouldChangePassword: r.bool("shouldChangePassword"),
		DeletedAt:            r.timePtr("deletedAt"),
		CreatedAt:            r.timeOr("createdAt", now),
		UpdatedAt:            r.timeOr("updatedAt", now),
		UpdateID:             r.strOr("updateId", store.NewUpdateID()),
	}
	if user.ID == "" {
		return errors.New("user: missing id")
	}
	if _, hasProfile := r.raw("profileChangedAt"); !hasProfile || user.ProfileChangedAt.IsZero() {
		user.ProfileChangedAt = user.UpdatedAt
	}
	if user.IsAdmin && d.defaultUserID == "" {
		d.defaultUserID = user.ID
	}
	if err := d.write(func() error { return d.st.UpsertImportedUser(user) }); err != nil {
		return err
	}
	d.sum.Users++
	return nil
}

func (d *dumpImporter) importAsset(r *copyRow) error {
	id := r.str("id")
	if id == "" {
		return errors.New("asset: missing id")
	}
	originalPath := r.str("originalPath")
	if originalPath == "" {
		return fmt.Errorf("asset %s: missing originalPath", id)
	}

	created := r.timeOr("fileCreatedAt", r.timeOr("createdAt", time.Now().UTC()))
	modified := r.timeOr("fileModifiedAt", created)
	local := r.timeOr("localDateTime", created)
	updated := r.timeOr("updatedAt", modified)

	visibility := strings.ToLower(r.str("visibility"))
	if visibility == "" {
		if r.bool("isArchived") {
			visibility = "archive"
		} else {
			visibility = "timeline"
		}
	}

	isExternal := r.bool("isExternal")
	if !isExternal && containsGallerySegment(originalPath) {
		isExternal = true
	}

	var deletedAt *time.Time
	if t := r.timePtr("deletedAt"); t != nil {
		deletedAt = t
	} else if r.bool("isTrashed") {
		now := time.Now().UTC()
		deletedAt = &now
	}

	assetType := strings.ToUpper(r.strOr("type", "IMAGE"))
	durMs := parseDurationMs(r.rawOr("duration"))
	if durMs != nil && *durMs == 0 && assetType == "IMAGE" {
		durMs = nil
	}

	asset := &store.Asset{
		ID:               id,
		OwnerID:          r.str("ownerId"),
		DeviceAssetID:    r.str("deviceAssetId"),
		DeviceID:         r.str("deviceId"),
		Type:             assetType,
		OriginalPath:     RemapPath(originalPath, d.opts),
		OriginalFileName: r.strOr("originalFileName", path.Base(originalPath)),
		OriginalMimeType: r.str("originalMimeType"),
		Checksum:         byteaBase64(r.rawOr("checksum")),
		Thumbhash:        byteaBase64(r.rawOr("thumbhash")),
		FileCreatedAt:    created,
		FileModifiedAt:   modified,
		LocalDateTime:    local,
		DurationMs:       durMs,
		IsFavorite:       r.bool("isFavorite"),
		IsExternal:       isExternal,
		IsOffline:        r.bool("isOffline"),
		IsEdited:         r.bool("isEdited"),
		Visibility:       visibility,
		LivePhotoVideoID: r.strPtr("livePhotoVideoId"),
		StackID:          r.strPtr("stackId"),
		LibraryID:        r.strPtr("libraryId"),
		DeletedAt:        deletedAt,
		CreatedAt:        r.timeOr("createdAt", created),
		UpdatedAt:        updated,
		UpdateID:         r.strOr("updateId", store.NewUpdateID()),
	}
	if asset.OriginalMimeType == "" {
		asset.OriginalMimeType = mimeForPath(originalPath)
	}
	if size := r.int64Ptr("fileSizeInByte"); size != nil {
		asset.SizeBytes = *size
	}
	if asset.OwnerID == "" {
		asset.OwnerID = d.defaultUserID
	}

	if err := d.write(func() error { return d.st.UpsertAsset(asset) }); err != nil {
		return err
	}
	d.sum.Assets++
	return nil
}

func (d *dumpImporter) importAssetExif(r *copyRow) error {
	assetID := r.str("assetId")
	if assetID == "" {
		return errors.New("asset_exif: missing assetId")
	}
	now := time.Now().UTC()
	exif := &store.AssetExif{
		AssetID:            assetID,
		Description:        r.str("description"),
		ExifImageWidth:     r.intPtr("exifImageWidth"),
		ExifImageHeight:    r.intPtr("exifImageHeight"),
		FileSizeInByte:     r.int64Ptr("fileSizeInByte"),
		Orientation:        r.str("orientation"),
		DateTimeOriginal:   r.timePtr("dateTimeOriginal"),
		ModifyDate:         r.timePtr("modifyDate"),
		TimeZone:           r.str("timeZone"),
		Latitude:           r.floatPtr("latitude"),
		Longitude:          r.floatPtr("longitude"),
		ProjectionType:     r.str("projectionType"),
		City:               r.str("city"),
		State:              r.str("state"),
		Country:            r.str("country"),
		Make:               r.str("make"),
		Model:              r.str("model"),
		LensModel:          r.str("lensModel"),
		FNumber:            r.floatPtr("fNumber"),
		FocalLength:        r.floatPtr("focalLength"),
		ISO:                r.intPtr("iso"),
		ExposureTime:       r.str("exposureTime"),
		ProfileDescription: r.str("profileDescription"),
		Rating:             r.intPtr("rating"),
		FPS:                r.floatPtr("fps"),
		UpdatedAt:          r.timeOr("updatedAt", now),
		UpdateID:           r.strOr("updateId", store.NewUpdateID()),
	}
	if err := d.write(func() error { return d.st.UpsertAssetExif(exif) }); err != nil {
		return err
	}
	d.sum.Exifs++
	return nil
}

func (d *dumpImporter) importAssetFile(r *copyRow) error {
	fileType := strings.ToLower(r.str("type"))
	if fileType != "encoded-video" && fileType != "encoded_video" {
		return nil
	}
	assetID := r.str("assetId")
	filePath := r.str("path")
	if assetID == "" || filePath == "" {
		return errors.New("asset_file: missing assetId or path")
	}
	remapped := RemapPath(filePath, d.opts)
	if err := d.write(func() error { return d.st.UpdateEncodedVideoPath(assetID, remapped) }); err != nil {
		return err
	}
	d.sum.EncodedMapped++
	return nil
}

func (d *dumpImporter) importAlbum(r *copyRow) error {
	id := r.str("id")
	if id == "" {
		return errors.New("album: missing id")
	}
	now := time.Now().UTC()
	order := strings.ToLower(r.str("order"))
	if order != "asc" && order != "desc" {
		order = "desc"
	}
	album := &store.Album{
		ID:                id,
		OwnerID:           r.str("ownerId"),
		Name:              r.str("albumName"),
		Description:       r.str("description"),
		ThumbnailAssetID:  r.strPtr("albumThumbnailAssetId"),
		IsActivityEnabled: r.boolOr("isActivityEnabled", true),
		Order:             order,
		DeletedAt:         r.timePtr("deletedAt"),
		CreatedAt:         r.timeOr("createdAt", now),
		UpdatedAt:         r.timeOr("updatedAt", now),
		UpdateID:          r.strOr("updateId", store.NewUpdateID()),
	}
	if album.OwnerID == "" {
		album.OwnerID = d.defaultUserID
	}
	if err := d.write(func() error { return d.st.UpsertImportedAlbum(album) }); err != nil {
		return err
	}
	d.sum.Albums++
	return nil
}

func (d *dumpImporter) importAlbumUser(r *copyRow) error {
	albumID := r.str("albumId")
	userID := r.str("userId")
	if albumID == "" || userID == "" {
		return errors.New("album_user: missing albumId or userId")
	}
	now := time.Now().UTC()
	role := strings.ToLower(r.str("role"))
	if role == "" {
		role = "editor"
	}
	au := &store.AlbumUser{
		AlbumID:   albumID,
		UserID:    userID,
		Role:      role,
		CreatedAt: r.timeOr("createdAt", now),
		UpdatedAt: r.timeOr("updatedAt", now),
		UpdateID:  r.strOr("updateId", store.NewUpdateID()),
	}
	if err := d.write(func() error { return d.st.UpsertImportedAlbumUser(au) }); err != nil {
		return err
	}
	d.sum.AlbumUsers++
	return nil
}

func (d *dumpImporter) importAlbumAsset(r *copyRow) error {
	albumID := r.str("albumId")
	assetID := r.str("assetId")
	if albumID == "" || assetID == "" {
		return errors.New("album_asset: missing albumId or assetId")
	}
	now := time.Now().UTC()
	aa := &store.AlbumAsset{
		AlbumID:   albumID,
		AssetID:   assetID,
		CreatedAt: r.timeOr("createdAt", now),
		UpdatedAt: r.timeOr("updatedAt", now),
		UpdateID:  r.strOr("updateId", store.NewUpdateID()),
	}
	if err := d.write(func() error { return d.st.UpsertImportedAlbumAsset(aa) }); err != nil {
		return err
	}
	d.sum.AlbumAssets++
	return nil
}

func (d *dumpImporter) importPerson(r *copyRow) error {
	id := r.str("id")
	if id == "" {
		id = r.str("personGroupId")
	}
	if id == "" {
		return errors.New("person: missing id")
	}
	now := time.Now().UTC()
	person := &store.Person{
		ID:          id,
		OwnerID:     r.str("ownerId"),
		Name:        r.str("name"),
		BirthDate:   r.timePtr("birthDate"),
		IsHidden:    r.bool("isHidden"),
		IsFavorite:  r.bool("isFavorite"),
		Color:       r.str("color"),
		FaceAssetID: r.strPtr("faceAssetId"),
		CreatedAt:   r.timeOr("createdAt", now),
		UpdatedAt:   r.timeOr("updatedAt", now),
		UpdateID:    r.strOr("updateId", store.NewUpdateID()),
	}
	if person.OwnerID == "" {
		person.OwnerID = d.defaultUserID
	}
	if err := d.write(func() error { return d.st.UpsertPerson(person) }); err != nil {
		return err
	}
	d.sum.People++
	return nil
}

func (d *dumpImporter) importAssetFace(r *copyRow) error {
	assetID := r.str("assetId")
	if assetID == "" {
		return errors.New("asset_face: missing assetId")
	}
	id := r.str("id")
	if id == "" {
		id = store.NewUUIDv4()
	}
	sourceType := r.str("sourceType")
	if sourceType == "" {
		sourceType = "machine-learning"
	}
	ownerID := r.str("ownerId")
	if ownerID == "" {
		ownerID = d.defaultUserID
	}
	personID := r.strPtr("personId")
	if personID == nil {
		personID = r.strPtr("personGroupId")
	}
	face := &store.AssetFace{
		ID:            id,
		AssetID:       assetID,
		PersonID:      personID,
		OwnerID:       ownerID,
		ImageWidth:    r.intVal("imageWidth"),
		ImageHeight:   r.intVal("imageHeight"),
		BoundingBoxX1: r.intVal("boundingBoxX1"),
		BoundingBoxY1: r.intVal("boundingBoxY1"),
		BoundingBoxX2: r.intVal("boundingBoxX2"),
		BoundingBoxY2: r.intVal("boundingBoxY2"),
		SourceType:    sourceType,
		IsVisible:     r.boolOr("isVisible", true),
		DeletedAt:     r.timePtr("deletedAt"),
		UpdatedAt:     r.timeOr("updatedAt", time.Now().UTC()),
		UpdateID:      r.strOr("updateId", store.NewUpdateID()),
	}
	if err := d.write(func() error { return d.st.UpsertAssetFace(face) }); err != nil {
		return err
	}
	d.sum.Faces++
	return nil
}

// copyRow exposes COPY text fields by lower-cased column name.
type copyRow struct {
	idx  map[string]int
	vals []string
}

func (r *copyRow) raw(name string) (string, bool) {
	i, ok := r.idx[strings.ToLower(name)]
	if !ok || i >= len(r.vals) {
		return "", false
	}
	return r.vals[i], true
}

func (r *copyRow) rawOr(name string) string {
	v, _ := r.raw(name)
	return v
}

func (r *copyRow) isNull(name string) bool {
	v, ok := r.raw(name)
	return !ok || v == `\N`
}

func (r *copyRow) str(name string) string {
	v, ok := r.raw(name)
	if !ok || v == `\N` {
		return ""
	}
	return unescapeCopy(v)
}

func (r *copyRow) strOr(name, def string) string {
	if r.isNull(name) {
		return def
	}
	if v := r.str(name); v != "" {
		return v
	}
	return def
}

func (r *copyRow) strPtr(name string) *string {
	if r.isNull(name) {
		return nil
	}
	v := r.str(name)
	if v == "" {
		return nil
	}
	return &v
}

func (r *copyRow) bool(name string) bool {
	return parseBool(r.str(name))
}

func (r *copyRow) boolOr(name string, def bool) bool {
	if r.isNull(name) {
		return def
	}
	return parseBool(r.str(name))
}

func (r *copyRow) intPtr(name string) *int {
	if r.isNull(name) {
		return nil
	}
	v, err := strconv.Atoi(strings.TrimSpace(r.str(name)))
	if err != nil {
		f, ferr := strconv.ParseFloat(strings.TrimSpace(r.str(name)), 64)
		if ferr != nil {
			return nil
		}
		v = int(math.Round(f))
	}
	return &v
}

func (r *copyRow) int64Ptr(name string) *int64 {
	if r.isNull(name) {
		return nil
	}
	v, err := strconv.ParseInt(strings.TrimSpace(r.str(name)), 10, 64)
	if err != nil {
		f, ferr := strconv.ParseFloat(strings.TrimSpace(r.str(name)), 64)
		if ferr != nil {
			return nil
		}
		v = int64(math.Round(f))
	}
	return &v
}

func (r *copyRow) intVal(name string) int {
	if v := r.intPtr(name); v != nil {
		return *v
	}
	return 0
}

func (r *copyRow) floatPtr(name string) *float64 {
	if r.isNull(name) {
		return nil
	}
	s := strings.TrimSpace(r.str(name))
	s = strings.TrimPrefix(s, "f/")
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil
	}
	return &v
}

func (r *copyRow) timePtr(name string) *time.Time {
	if r.isNull(name) {
		return nil
	}
	t := parsePGTime(r.str(name))
	if t.IsZero() {
		return nil
	}
	return &t
}

func (r *copyRow) timeOr(name string, def time.Time) time.Time {
	if t := r.timePtr(name); t != nil {
		return *t
	}
	return def
}

func parseBool(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "t", "true", "1", "yes", "on":
		return true
	}
	return false
}

var pgTimeLayouts = []string{
	"2006-01-02 15:04:05.999999999-07",
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04:05-07",
	"2006-01-02 15:04:05-07:00",
	"2006-01-02 15:04:05",
	"2006-01-02T15:04:05.999999999Z07:00",
	"2006-01-02",
}

func parsePGTime(s string) time.Time {
	s = strings.TrimSpace(s)
	if s == "" || s == `\N` {
		return time.Time{}
	}
	for _, layout := range pgTimeLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// parseDurationMs converts an Immich duration (PostgreSQL interval such as
// "0:00:12.345", an integer millisecond count, or a decimal second count) to
// milliseconds.
func parseDurationMs(raw string) *int64 {
	if raw == "" || raw == `\N` {
		return nil
	}
	s := strings.TrimSpace(unescapeCopy(raw))
	if s == "" {
		return nil
	}
	negative := false
	if strings.HasPrefix(s, "-") {
		negative = true
		s = strings.TrimSpace(s[1:])
	}

	var ms float64
	fields := strings.Fields(s)
	if len(fields) == 3 && strings.HasPrefix(strings.ToLower(fields[1]), "day") {
		if days, err := strconv.ParseFloat(fields[0], 64); err == nil {
			ms += days * 24 * 60 * 60 * 1000
		}
		s = fields[2]
	}

	if strings.Contains(s, ":") {
		parts := strings.Split(s, ":")
		multipliers := []float64{3600, 60, 1}
		if len(parts) > 3 {
			parts = parts[len(parts)-3:]
		}
		offset := len(multipliers) - len(parts)
		for i, part := range parts {
			v, err := strconv.ParseFloat(part, 64)
			if err != nil {
				return nil
			}
			ms += v * multipliers[offset+i] * 1000
		}
	} else if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		ms = float64(n)
	} else if f, err := strconv.ParseFloat(s, 64); err == nil {
		ms = f * 1000
	} else {
		return nil
	}

	if negative {
		ms = -ms
	}
	value := int64(math.Round(ms))
	return &value
}

func unescapeCopy(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '\\' || i+1 >= len(s) {
			b.WriteByte(c)
			continue
		}
		i++
		switch s[i] {
		case 't':
			b.WriteByte('\t')
		case 'n':
			b.WriteByte('\n')
		case 'r':
			b.WriteByte('\r')
		case 'b':
			b.WriteByte('\b')
		case 'f':
			b.WriteByte('\f')
		case 'v':
			b.WriteByte('\v')
		case '\\':
			b.WriteByte('\\')
		default:
			b.WriteByte('\\')
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// byteaBase64 converts a PostgreSQL bytea (text "\x..." hex form) to standard
// base64. Plain base64 input is passed through unchanged.
func byteaBase64(raw string) string {
	if raw == "" || raw == `\N` {
		return ""
	}
	s := unescapeCopy(raw)
	if strings.HasPrefix(s, `\x`) {
		if decoded, err := hex.DecodeString(s[2:]); err == nil {
			return base64.StdEncoding.EncodeToString(decoded)
		}
	}
	return s
}

func mimeForPath(name string) string {
	if mt := mime.TypeByExtension(path.Ext(name)); mt != "" {
		return mt
	}
	return "application/octet-stream"
}

func containsGallerySegment(p string) bool {
	lower := strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
	return strings.Contains(lower, "/gallery/") || strings.HasPrefix(lower, "gallery/")
}

func handledTable(table string) bool {
	switch table {
	case "user", "asset", "asset_exif", "asset_file", "album", "album_user",
		"album_asset", "person", "asset_face":
		return true
	}
	return false
}

// parseCopyHeader parses "COPY public.<table> (col, "col", ...) FROM stdin;".
func parseCopyHeader(line string) (string, []string, bool) {
	s := strings.TrimSpace(line)
	if len(s) < 5 || !strings.EqualFold(s[:5], "COPY ") {
		return "", nil, false
	}
	s = strings.TrimSpace(s[5:])
	const suffix = "from stdin;"
	if len(s) < len(suffix) || !strings.EqualFold(s[len(s)-len(suffix):], suffix) {
		return "", nil, false
	}
	s = strings.TrimSpace(s[:len(s)-len(suffix)])

	open := strings.IndexByte(s, '(')
	if open < 0 {
		return s, nil, true
	}
	if !strings.HasSuffix(s, ")") {
		return "", nil, false
	}
	table := strings.TrimSpace(s[:open])
	cols := splitIdentList(s[open+1 : len(s)-1])
	return table, cols, true
}

func normalizeTable(token string) string {
	t := strings.TrimSpace(token)
	if i := strings.LastIndexByte(t, '.'); i >= 0 {
		t = t[i+1:]
	}
	return strings.ToLower(unquoteIdent(t))
}

func splitIdentList(s string) []string {
	var out []string
	var b strings.Builder
	inQuotes := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inQuotes {
			b.WriteByte(c)
			if c == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					b.WriteByte('"')
					i++
					continue
				}
				inQuotes = false
			}
			continue
		}
		switch c {
		case '"':
			inQuotes = true
			b.WriteByte(c)
		case ',':
			out = append(out, strings.TrimSpace(b.String()))
			b.Reset()
		default:
			b.WriteByte(c)
		}
	}
	if last := strings.TrimSpace(b.String()); last != "" {
		out = append(out, last)
	}
	return out
}

func unquoteIdent(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return strings.ReplaceAll(s[1:len(s)-1], `""`, `"`)
	}
	return s
}

func readCappedLine(br *bufio.Reader) ([]byte, error) {
	var acc []byte
	for {
		chunk, err := br.ReadSlice('\n')
		switch err {
		case nil:
			if acc == nil {
				return trimEOL(chunk), nil
			}
			acc = append(acc, chunk...)
			return trimEOL(acc), nil
		case bufio.ErrBufferFull:
			if len(acc)+len(chunk) > maxLineBytes {
				if derr := drainPhysicalLine(br); derr != nil {
					return nil, derr
				}
				return nil, errLineTooLong
			}
			acc = append(acc, chunk...)
		case io.EOF:
			if acc == nil && len(chunk) == 0 {
				return nil, io.EOF
			}
			acc = append(acc, chunk...)
			return trimEOL(acc), nil
		default:
			return nil, err
		}
	}
}

func drainPhysicalLine(br *bufio.Reader) error {
	for {
		_, err := br.ReadSlice('\n')
		if err == nil || err == io.EOF {
			return nil
		}
		if err != bufio.ErrBufferFull {
			return err
		}
	}
}

// discardCopyData drains a skipped COPY block without retaining any data,
// including multi-hundred-KB embedding rows.
func discardCopyData(ctx context.Context, br *bufio.Reader) error {
	chunks := 0
	atLineStart := true
	for {
		chunk, err := br.ReadSlice('\n')
		if err == nil {
			if atLineStart && isCopyTerminator(chunk) {
				return nil
			}
			atLineStart = true
			chunks++
			if chunks%2048 == 0 {
				if cerr := ctx.Err(); cerr != nil {
					return cerr
				}
			}
			continue
		}
		if err == bufio.ErrBufferFull {
			atLineStart = false
			continue
		}
		if err == io.EOF {
			if atLineStart && isCopyTerminator(chunk) {
				return nil
			}
			return io.ErrUnexpectedEOF
		}
		return err
	}
}

func trimEOL(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == '\r') {
		b = b[:len(b)-1]
	}
	return b
}

func isCopyTerminator(b []byte) bool {
	b = bytes.TrimRight(b, "\r\n")
	return len(b) == 2 && b[0] == '\\' && b[1] == '.'
}
