package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
	"unicode"
)

// MapMarker is a lightweight GPS point for the Immich map view.
type MapMarker struct {
	AssetID string  `json:"id"`
	Lat     float64 `json:"lat"`
	Lon     float64 `json:"lon"`
	City    string  `json:"city"`
	State   string  `json:"state"`
	Country string  `json:"country"`
}

// PathMeta describes an asset already known to disk so the scanner can skip
// unchanged files.
type PathMeta struct {
	ID               string
	SizeBytes        int64
	FileModifiedAt   time.Time
	EncodedVideoPath string
}

var assetColumns = []string{
	"id", "owner_id", "device_asset_id", "device_id", "type",
	"original_path", "encoded_video_path", "original_file_name",
	"original_mime_type", "checksum", "thumbhash", "file_created_at",
	"file_modified_at", "local_date_time", "duration_ms", "width", "height",
	"size_bytes", "is_favorite", "is_external", "is_offline", "is_edited",
	"visibility", "live_photo_video_id", "stack_id", "library_id",
	"deleted_at", "created_at", "updated_at", "update_id", "folder_path",
}

var assetSelectColumns = withPrefix("a.", assetColumns)

var assetUpsertSQL = buildUpsertSQL("assets", assetColumns, "id", "created_at")

func buildUpsertSQL(table string, cols []string, skipUpdate ...string) string {
	skip := make(map[string]bool, len(skipUpdate))
	for _, c := range skipUpdate {
		skip[c] = true
	}
	updates := make([]string, 0, len(cols))
	for _, c := range cols {
		if skip[c] {
			continue
		}
		updates = append(updates, c+" = excluded."+c)
	}
	return `INSERT INTO ` + table + ` (` + strings.Join(cols, ", ") + `) VALUES (` +
		placeholders(len(cols)) + `) ON CONFLICT(` + cols[0] + `) DO UPDATE SET ` +
		strings.Join(updates, ", ")
}

func scanAsset(sc rowScanner) (*Asset, error) {
	var (
		a            Asset
		encodedVideo sql.NullString
		livePhoto    sql.NullString
		stackID      sql.NullString
		libraryID    sql.NullString
		deletedAt    sql.NullString
		durationMs   sql.NullInt64
		width        sql.NullInt64
		height       sql.NullInt64
		isFavorite   int
		isExternal   int
		isOffline    int
		isEdited     int
		created      string
		modified     string
		local        string
		createdAt    string
		updatedAt    string
	)
	if err := sc.Scan(
		&a.ID, &a.OwnerID, &a.DeviceAssetID, &a.DeviceID, &a.Type,
		&a.OriginalPath, &encodedVideo, &a.OriginalFileName,
		&a.OriginalMimeType, &a.Checksum, &a.Thumbhash, &created,
		&modified, &local, &durationMs, &width, &height,
		&a.SizeBytes, &isFavorite, &isExternal, &isOffline, &isEdited,
		&a.Visibility, &livePhoto, &stackID, &libraryID,
		&deletedAt, &createdAt, &updatedAt, &a.UpdateID, &a.FolderPath,
	); err != nil {
		return nil, err
	}
	a.EncodedVideoPath = encodedVideo.String
	a.IsFavorite = i2b(isFavorite)
	a.IsExternal = i2b(isExternal)
	a.IsOffline = i2b(isOffline)
	a.IsEdited = i2b(isEdited)
	if durationMs.Valid {
		v := durationMs.Int64
		a.DurationMs = &v
	}
	if width.Valid {
		v := int(width.Int64)
		a.Width = &v
	}
	if height.Valid {
		v := int(height.Int64)
		a.Height = &v
	}
	a.LivePhotoVideoID = strPtr(livePhoto)
	a.StackID = strPtr(stackID)
	a.LibraryID = strPtr(libraryID)
	var err error
	if a.FileCreatedAt, err = parseTime(created); err != nil {
		return nil, err
	}
	if a.FileModifiedAt, err = parseTime(modified); err != nil {
		return nil, err
	}
	if a.LocalDateTime, err = parseTime(local); err != nil {
		return nil, err
	}
	if a.DeletedAt, err = nullTime(deletedAt); err != nil {
		return nil, err
	}
	if a.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, err
	}
	if a.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	return &a, nil
}

func assetArgs(a *Asset) []any {
	return []any{
		a.ID, a.OwnerID, a.DeviceAssetID, a.DeviceID, a.Type,
		a.OriginalPath, a.EncodedVideoPath, a.OriginalFileName,
		a.OriginalMimeType, a.Checksum, a.Thumbhash, ts(a.FileCreatedAt),
		ts(a.FileModifiedAt), ts(a.LocalDateTime), nullInt64Ptr(a.DurationMs),
		nullIntPtr(a.Width), nullIntPtr(a.Height), a.SizeBytes,
		b2i(a.IsFavorite), b2i(a.IsExternal), b2i(a.IsOffline),
		b2i(a.IsEdited), a.Visibility, nullStr(a.LivePhotoVideoID),
		nullStr(a.StackID), nullStr(a.LibraryID), tsPtr(a.DeletedAt),
		ts(a.CreatedAt), ts(a.UpdatedAt), a.UpdateID,
		assetFolderPath(a.OriginalPath),
	}
}

var exifColumns = []string{
	"asset_id", "description", "exif_image_width", "exif_image_height",
	"file_size_in_byte", "orientation", "date_time_original", "modify_date",
	"time_zone", "latitude", "longitude", "projection_type", "city", "state",
	"country", "make", "model", "lens_model", "f_number", "focal_length",
	"iso", "exposure_time", "profile_description", "rating", "fps",
	"updated_at", "update_id",
}

var exifSelectColumns = withPrefix("e.", exifColumns)

var exifUpsertSQL = buildUpsertSQL("asset_exif", exifColumns, "asset_id")

func scanExif(sc rowScanner) (*AssetExif, error) {
	var (
		ex        AssetExif
		imgW      sql.NullInt64
		imgH      sql.NullInt64
		fileSize  sql.NullInt64
		dto       sql.NullString
		modify    sql.NullString
		lat       sql.NullFloat64
		lon       sql.NullFloat64
		fNumber   sql.NullFloat64
		focal     sql.NullFloat64
		iso       sql.NullInt64
		rating    sql.NullInt64
		fps       sql.NullFloat64
		updatedAt string
	)
	if err := sc.Scan(
		&ex.AssetID, &ex.Description, &imgW, &imgH, &fileSize,
		&ex.Orientation, &dto, &modify, &ex.TimeZone, &lat, &lon,
		&ex.ProjectionType, &ex.City, &ex.State, &ex.Country, &ex.Make,
		&ex.Model, &ex.LensModel, &fNumber, &focal, &iso, &ex.ExposureTime,
		&ex.ProfileDescription, &rating, &fps, &updatedAt, &ex.UpdateID,
	); err != nil {
		return nil, err
	}
	if imgW.Valid {
		v := int(imgW.Int64)
		ex.ExifImageWidth = &v
	}
	if imgH.Valid {
		v := int(imgH.Int64)
		ex.ExifImageHeight = &v
	}
	if fileSize.Valid {
		v := fileSize.Int64
		ex.FileSizeInByte = &v
	}
	if lat.Valid {
		v := lat.Float64
		ex.Latitude = &v
	}
	if lon.Valid {
		v := lon.Float64
		ex.Longitude = &v
	}
	if fNumber.Valid {
		v := fNumber.Float64
		ex.FNumber = &v
	}
	if focal.Valid {
		v := focal.Float64
		ex.FocalLength = &v
	}
	if iso.Valid {
		v := int(iso.Int64)
		ex.ISO = &v
	}
	if rating.Valid {
		v := int(rating.Int64)
		ex.Rating = &v
	}
	if fps.Valid {
		v := fps.Float64
		ex.FPS = &v
	}
	var err error
	if ex.DateTimeOriginal, err = nullTime(dto); err != nil {
		return nil, err
	}
	if ex.ModifyDate, err = nullTime(modify); err != nil {
		return nil, err
	}
	if ex.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	return &ex, nil
}

func exifArgs(ex *AssetExif) []any {
	return []any{
		ex.AssetID, ex.Description, nullIntPtr(ex.ExifImageWidth),
		nullIntPtr(ex.ExifImageHeight), nullInt64Ptr(ex.FileSizeInByte),
		ex.Orientation, tsPtr(ex.DateTimeOriginal), tsPtr(ex.ModifyDate),
		ex.TimeZone, nullFloatPtr(ex.Latitude), nullFloatPtr(ex.Longitude),
		ex.ProjectionType, ex.City, ex.State, ex.Country, ex.Make, ex.Model,
		ex.LensModel, nullFloatPtr(ex.FNumber), nullFloatPtr(ex.FocalLength),
		nullIntPtr(ex.ISO), ex.ExposureTime, ex.ProfileDescription,
		nullIntPtr(ex.Rating), nullFloatPtr(ex.FPS), ts(ex.UpdatedAt), ex.UpdateID,
	}
}

// UpsertAsset inserts or updates an asset, its optional EXIF record, and its
// full-text search row. Re-upserting an unchanged asset is idempotent.
//
// All three writes share one transaction. They used to be three separate ones
// (asset, EXIF, FTS), so every save committed — and fsynced — three times inside
// the single writer lock, on the path an upload takes.
func (s *Store) UpsertAsset(a *Asset) error {
	if a == nil {
		return errors.New("store: nil asset")
	}
	if a.OwnerID == "" {
		return errors.New("store: asset requires an owner")
	}
	now := time.Now().UTC()
	if a.ID == "" {
		a.ID = NewUUIDv4()
	}
	if a.Type == "" {
		a.Type = "IMAGE"
	}
	if a.Visibility == "" {
		a.Visibility = "timeline"
	}
	if a.CreatedAt.IsZero() {
		a.CreatedAt = now
	}
	if a.UpdatedAt.IsZero() {
		a.UpdatedAt = now
	}
	if a.UpdateID == "" {
		a.UpdateID = NewUpdateID()
	}
	if a.FileCreatedAt.IsZero() {
		a.FileCreatedAt = a.CreatedAt
	}
	if a.FileModifiedAt.IsZero() {
		a.FileModifiedAt = a.FileCreatedAt
	}
	if a.LocalDateTime.IsZero() {
		a.LocalDateTime = a.FileCreatedAt
	}
	if a.OriginalFileName == "" && a.OriginalPath != "" {
		if i := strings.LastIndexByte(a.OriginalPath, '/'); i >= 0 {
			a.OriginalFileName = a.OriginalPath[i+1:]
		} else {
			a.OriginalFileName = a.OriginalPath
		}
	}
	if a.Exif != nil {
		ex := *a.Exif
		ex.AssetID = a.ID
		if ex.UpdateID == "" {
			ex.UpdateID = NewUpdateID()
		}
		if ex.UpdatedAt.IsZero() {
			ex.UpdatedAt = now
		}
		a.Exif = &ex
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: upsert asset %q: %w", a.ID, err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(assetUpsertSQL, assetArgs(a)...); err != nil {
		return fmt.Errorf("store: upsert asset %q: %w", a.ID, err)
	}
	if a.Exif != nil {
		if _, err := tx.Exec(exifUpsertSQL, exifArgs(a.Exif)...); err != nil {
			return fmt.Errorf("store: upsert asset exif %q: %w", a.ID, err)
		}
	}
	// The importer rebuilds the whole index once at the end, so it skips the
	// per-asset reindex inside the same transaction rather than after it.
	if !s.bulkImport {
		if err := reindexAssetTx(tx, a.ID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: upsert asset %q: %w", a.ID, err)
	}
	return nil
}

// UpsertAssetExif inserts or updates only the EXIF row and refreshes FTS.
func (s *Store) UpsertAssetExif(ex *AssetExif) error {
	if ex == nil || ex.AssetID == "" {
		return errors.New("store: exif requires an asset id")
	}
	if ex.UpdatedAt.IsZero() {
		ex.UpdatedAt = time.Now().UTC()
	}
	if ex.UpdateID == "" {
		ex.UpdateID = NewUpdateID()
	}
	if _, err := s.db.Exec(exifUpsertSQL, exifArgs(ex)...); err != nil {
		return fmt.Errorf("store: upsert exif %q: %w", ex.AssetID, err)
	}
	if s.bulkImport {
		return nil
	}
	if ex.ExifImageWidth != nil || ex.ExifImageHeight != nil || ex.FileSizeInByte != nil {
		_, _ = s.db.Exec(`UPDATE assets SET
			width = COALESCE(width, ?),
			height = COALESCE(height, ?),
			size_bytes = CASE WHEN size_bytes <= 0 AND ? IS NOT NULL THEN ? ELSE size_bytes END
			WHERE id = ?`,
			nullIntPtr(ex.ExifImageWidth), nullIntPtr(ex.ExifImageHeight),
			nullInt64Ptr(ex.FileSizeInByte), nullInt64Ptr(ex.FileSizeInByte), ex.AssetID)
	}
	return s.reindexAsset(ex.AssetID)
}

func (s *Store) getExif(assetID string) (*AssetExif, error) {
	row := s.reader().QueryRow(`SELECT `+exifSelectColumns+` FROM asset_exif e WHERE e.asset_id = ?`, assetID)
	ex, err := scanExif(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get exif %q: %w", assetID, err)
	}
	return ex, nil
}

// LockedAssetIDs reports which of the given assets sit behind the locked
// visibility gate, so callers deciding whether a cover may be shown do not
// load whole asset rows (and their exif) just to read one column.
func (s *Store) LockedAssetIDs(ids []string) (map[string]bool, error) {
	out := make(map[string]bool, len(ids))
	unique := uniqueStrings(ids)
	for start := 0; start < len(unique); start += batchChunk {
		end := start + batchChunk
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		rows, err := s.reader().Query(`SELECT a.id FROM assets a
			WHERE a.visibility = 'locked' AND a.id IN (`+placeholders(len(chunk))+`)`,
			stringArgs(chunk)...)
		if err != nil {
			return nil, fmt.Errorf("store: locked assets batch: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, fmt.Errorf("store: locked assets batch: %w", err)
			}
			out[id] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: locked assets batch: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("store: locked assets batch: %w", err)
		}
	}
	return out, nil
}

func (s *Store) exifByIDs(ids []string) (map[string]*AssetExif, error) {
	out := make(map[string]*AssetExif, len(ids))
	for start := 0; start < len(ids); start += 200 {
		end := start + 200
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		q := `SELECT ` + exifSelectColumns + ` FROM asset_exif e WHERE e.asset_id IN (` +
			placeholders(len(chunk)) + `)`
		rows, err := s.reader().Query(q, stringArgs(chunk)...)
		if err != nil {
			return nil, fmt.Errorf("store: list exif: %w", err)
		}
		for rows.Next() {
			ex, err := scanExif(rows)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("store: scan exif: %w", err)
			}
			out[ex.AssetID] = ex
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list exif: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("store: list exif: %w", err)
		}
	}
	return out, nil
}

func (s *Store) attachExif(assets []Asset) error {
	if len(assets) == 0 {
		return nil
	}
	ids := make([]string, len(assets))
	for i := range assets {
		ids[i] = assets[i].ID
	}
	byID, err := s.exifByIDs(ids)
	if err != nil {
		return err
	}
	for i := range assets {
		if ex, ok := byID[assets[i].ID]; ok {
			assets[i].Exif = ex
		}
	}
	return nil
}

func ftsText(a *Asset, ex *AssetExif) string {
	parts := []string{a.OriginalFileName, a.OriginalMimeType, a.Type}
	if ex != nil {
		parts = append(parts, ex.Description, ex.City, ex.State, ex.Country,
			ex.Make, ex.Model, ex.LensModel, ex.ProfileDescription)
	}
	var b strings.Builder
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		b.WriteString(p)
		b.WriteByte(' ')
	}
	return b.String()
}

// reindexAsset folds one asset's searchable text into assets_fts inside the
// caller's transaction.
//
// Reading the asset, its EXIF and its OCR text through tx rather than through
// the read pool is what makes a single-commit write possible: an upsert or a
// completed OCR job has already changed those rows in this transaction, and the
// read pool would answer with the pre-commit state (or block on the writer).
// The index is keyed by the asset's own rowid (see backfillFTSRowids); looking
// the row up by asset_id instead would scan every FTS row, because that column
// is UNINDEXED.
func reindexAssetTx(tx *sql.Tx, assetID string) error {
	var rowid int64
	var a Asset
	var ex AssetExif
	err := tx.QueryRow(`SELECT a.rowid, a.original_file_name, a.original_mime_type, a.type,
			COALESCE(e.description, ''), COALESCE(e.city, ''), COALESCE(e.state, ''),
			COALESCE(e.country, ''), COALESCE(e.make, ''), COALESCE(e.model, ''),
			COALESCE(e.lens_model, ''), COALESCE(e.profile_description, '')
		FROM assets a LEFT JOIN asset_exif e ON e.asset_id = a.id
		WHERE a.id = ?`, assetID).
		Scan(&rowid, &a.OriginalFileName, &a.OriginalMimeType, &a.Type,
			&ex.Description, &ex.City, &ex.State, &ex.Country, &ex.Make, &ex.Model,
			&ex.LensModel, &ex.ProfileDescription)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: reindex asset: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM assets_fts WHERE rowid = ?`, rowid); err != nil {
		return fmt.Errorf("store: reindex asset: %w", err)
	}
	text := ftsText(&a, &ex)
	var ocrText sql.NullString
	if err := tx.QueryRow(`SELECT text FROM asset_ocr WHERE asset_id = ?`, assetID).Scan(&ocrText); err == nil {
		if ocr := strings.TrimSpace(ocrText.String); ocr != "" {
			text += " " + ocr
		}
	}
	if _, err := tx.Exec(`INSERT INTO assets_fts(rowid, asset_id, text) VALUES(?, ?, ?)`,
		rowid, assetID, text); err != nil {
		return fmt.Errorf("store: reindex asset: %w", err)
	}
	return nil
}

func (s *Store) reindexAsset(assetID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: reindex asset: %w", err)
	}
	defer tx.Rollback()
	if err := reindexAssetTx(tx, assetID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: reindex asset: %w", err)
	}
	return nil
}

// GetAsset loads one asset together with its EXIF row.
func (s *Store) GetAsset(id string) (*Asset, error) {
	row := s.reader().QueryRow(`SELECT `+assetSelectColumns+` FROM assets a WHERE a.id = ?`, id)
	a, err := scanAsset(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get asset %q: %w", id, err)
	}
	ex, err := s.getExif(id)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	a.Exif = ex
	return a, nil
}

// GetAssetForThumb loads one asset row and nothing else. The thumbnail path
// serves from cache on a hit and only needs orientation on a miss, so it must not
// pay for the second query GetAsset issues for the exif row: a warm thumbnail
// grid reads one row per image.
func (s *Store) GetAssetForThumb(id string) (*Asset, error) {
	row := s.reader().QueryRow(`SELECT `+assetSelectColumns+` FROM assets a WHERE a.id = ?`, id)
	a, err := scanAsset(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get asset for thumb %q: %w", id, err)
	}
	return a, nil
}

// GetAssetByPath loads an asset by its WebDAV-relative original path.
func (s *Store) GetAssetByPath(origPath string) (*Asset, error) {
	if origPath == "" {
		return nil, ErrNotFound
	}
	row := s.reader().QueryRow(`SELECT `+assetSelectColumns+` FROM assets a WHERE a.original_path = ?`, origPath)
	a, err := scanAsset(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get asset by path: %w", err)
	}
	ex, err := s.getExif(a.ID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	a.Exif = ex
	return a, nil
}

// getAssetByChecksumSQL answers GetAssetByChecksum. INDEXED BY is not decoration:
// with the library's statistics the planner prefers idx_assets_owner_del_date_vis
// here and reads every asset the owner has to find one checksum, which is the
// same 221k-row walk that made FindScannerCandidates take 1,426 ms. The checksum
// columns are equalities, so the index that carries them answers in one seek.
var getAssetByChecksumSQL = `SELECT ` + assetSelectColumns + ` FROM assets a INDEXED BY idx_assets_checksum
		WHERE a.owner_id = ? AND a.checksum = ? AND a.deleted_at IS NULL
		ORDER BY a.created_at ASC LIMIT 1`

// GetAssetByChecksum finds an owner's non-trashed asset by base64 SHA-1.
func (s *Store) GetAssetByChecksum(ownerID, checksum string) (*Asset, error) {
	if checksum == "" {
		return nil, ErrNotFound
	}
	row := s.reader().QueryRow(getAssetByChecksumSQL, ownerID, checksum)
	a, err := scanAsset(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get asset by checksum: %w", err)
	}
	ex, err := s.getExif(a.ID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, err
	}
	a.Exif = ex
	return a, nil
}

// findScannerCandidatesSQL answers FindScannerCandidates. It names its index
// because the planner gets this one wrong on a real library: ANALYZE records
// 220,976 rows sharing the empty device id in sqlite_stat1, so idx_assets_device
// looks like it selects most of the table and is rejected. The plan then drives the
// owner's dated timeline index, checks name and size per row and sorts the
// matches in a temp b-tree, which measured 1,426 ms inside the upload request.
// The scanner device ids cover about 177 rows, so forcing the index turns the
// same question into a point lookup.
var findScannerCandidatesSQL = `SELECT ` + assetSelectColumns + ` FROM assets a INDEXED BY idx_assets_device
	WHERE a.owner_id = ? AND a.device_id IN ('stainich-scanner', 'piclite-scanner')
	  AND a.original_file_name = ? AND a.size_bytes = ? AND a.deleted_at IS NULL
	ORDER BY a.created_at ASC`

// FindScannerCandidates returns scanner-imported assets with the same original
// file name and size. The scanner stored non-content checksums, so the upload
// path hashes these files to decide whether an incoming upload is a duplicate.
// Rows the scanner wrote before the rename carry the old piclite-scanner device
// id, so both ids are matched: deduplication must not forget assets it already
// recorded.
func (s *Store) FindScannerCandidates(ownerID, originalFileName string, size int64) ([]*Asset, error) {
	if originalFileName == "" || size <= 0 {
		return nil, nil
	}
	rows, err := s.reader().Query(findScannerCandidatesSQL, ownerID, originalFileName, size)
	if err != nil {
		return nil, fmt.Errorf("store: find scanner candidates: %w", err)
	}
	defer rows.Close()
	out := make([]*Asset, 0, 4)
	for rows.Next() {
		candidate, err := scanAsset(rows)
		if err != nil {
			return nil, fmt.Errorf("store: find scanner candidates: %w", err)
		}
		out = append(out, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: find scanner candidates: %w", err)
	}
	return out, nil
}

// UpdateAssetChecksum repairs a stored checksum and bumps update_id so sync
// clients receive the corrected row.
func (s *Store) UpdateAssetChecksum(id, checksum string) error {
	if strings.TrimSpace(checksum) == "" {
		return nil
	}
	now := time.Now().UTC()
	res, err := s.db.Exec(`UPDATE assets SET checksum = ?, updated_at = ?, update_id = ? WHERE id = ?`,
		checksum, ts(now), NewUpdateID(), id)
	if err != nil {
		return fmt.Errorf("store: update asset checksum: %w", err)
	}
	return s.requireAffected(res, "asset", id)
}

// GetDeviceAssetIDs returns the ids a device already uploaded.
func (s *Store) GetDeviceAssetIDs(ownerID, deviceID string) ([]string, error) {
	rows, err := s.reader().Query(`SELECT a.id FROM assets a
		WHERE a.owner_id = ? AND a.device_id = ? AND a.deleted_at IS NULL`, ownerID, deviceID)
	if err != nil {
		return nil, fmt.Errorf("store: device asset ids: %w", err)
	}
	ids := make([]string, 0, 64)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: device asset ids: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: device asset ids: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: device asset ids: %w", err)
	}
	return ids, nil
}

// GetDeviceAssetExternalIDs returns the identifiers an upload-duplication check
// compares against: the device's own asset id when it recorded one, else the
// server id. Clients ask for the whole set on every sync, so it is one query
// rather than one row read per uploaded asset.
func (s *Store) GetDeviceAssetExternalIDs(ownerID, deviceID string) ([]string, error) {
	rows, err := s.reader().Query(`SELECT COALESCE(NULLIF(a.device_asset_id, ''), a.id) FROM assets a
		WHERE a.owner_id = ? AND a.device_id = ? AND a.deleted_at IS NULL`, ownerID, deviceID)
	if err != nil {
		return nil, fmt.Errorf("store: device external ids: %w", err)
	}
	ids := make([]string, 0, 64)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: device external ids: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: device external ids: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: device external ids: %w", err)
	}
	return ids, nil
}

// BulkCheckChecksums maps already-stored checksums to asset ids for upload
// deduplication.
func (s *Store) BulkCheckChecksums(ownerID string, checksums []string) (map[string]string, error) {
	out := make(map[string]string, len(checksums))
	if len(checksums) == 0 {
		return out, nil
	}
	for start := 0; start < len(checksums); start += 200 {
		end := start + 200
		if end > len(checksums) {
			end = len(checksums)
		}
		chunk := checksums[start:end]
		q := `SELECT a.checksum, a.id FROM assets a
			WHERE a.owner_id = ? AND a.deleted_at IS NULL AND a.checksum IN (` +
			placeholders(len(chunk)) + `)`
		args := append([]any{ownerID}, stringArgs(chunk)...)
		rows, err := s.reader().Query(q, args...)
		if err != nil {
			return nil, fmt.Errorf("store: bulk checksums: %w", err)
		}
		for rows.Next() {
			var checksum, id string
			if err := rows.Scan(&checksum, &id); err != nil {
				rows.Close()
				return nil, fmt.Errorf("store: bulk checksums: %w", err)
			}
			if _, seen := out[checksum]; !seen {
				out[checksum] = id
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: bulk checksums: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("store: bulk checksums: %w", err)
		}
	}
	return out, nil
}

// assetWhere translates an AssetFilter into a WHERE clause and arguments.
func assetWhere(f AssetFilter) (string, []any) {
	where, args := assetWhereParts(f)
	if len(where) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(where, " AND "), args
}

// assetFilter is the timeline filter without the bucket-only fields, which is
// what the shared WHERE builder takes.
func (f TimeBucketFilter) assetFilter() AssetFilter {
	return AssetFilter{
		OwnerID:    f.OwnerID,
		AlbumID:    f.AlbumID,
		IsFavorite: f.IsFavorite,
		IsTrashed:  f.IsTrashed,
		Visibility: f.Visibility,
	}
}

// where is assetWhere plus the hasCoordinates test. The test lives here rather
// than in assetWhereParts because the timeline buckets are the only callers that
// ask for it, and a plain search page must keep the WHERE it already had.
func (f TimeBucketFilter) where() (string, []any) {
	where, args := assetWhere(f.assetFilter())
	clause := hasCoordinatesClause(f.HasCoordinates)
	if clause == "" {
		return where, args
	}
	if where == "" {
		return " WHERE " + clause, args
	}
	return where + " AND " + clause, args
}

// hasCoordinatesClause is the EXISTS test that splits the geotagged slice of the
// library out of the timeline, or "" when the filter does not ask for the split.
//
// It is a correlated EXISTS rather than a join because idx_asset_exif_geo —
// asset_id first, the coordinate columns in its key — answers one probe per
// candidate row, and the probe composes with both timeline queries as they are.
// The rows query already LEFT JOINs asset_exif for city and country, and a second
// join would have to be another outer one to keep the assets that have no EXIF
// row at all; those assets legitimately have no position, so they belong on the
// NOT EXISTS side, not on the dropped side.
func hasCoordinatesClause(has *bool) string {
	if has == nil {
		return ""
	}
	if *has {
		return `EXISTS (SELECT 1 FROM asset_exif e WHERE e.asset_id = a.id
			AND e.latitude IS NOT NULL AND e.longitude IS NOT NULL)`
	}
	return `NOT EXISTS (SELECT 1 FROM asset_exif e WHERE e.asset_id = a.id
		AND e.latitude IS NOT NULL AND e.longitude IS NOT NULL)`
}

// assetWhereParts is assetWhere without the WHERE prefix or the join, so a query
// that drives from another table (the person searches, which start at
// asset_faces) can splice the same conditions onto its own FROM clause.
func assetWhereParts(f AssetFilter) ([]string, []any) {
	where := make([]string, 0, 12)
	args := make([]any, 0, 12)
	if f.OwnerID != "" {
		where = append(where, "a.owner_id = ?")
		args = append(args, f.OwnerID)
	}
	if f.AlbumID != "" {
		where = append(where, `EXISTS (SELECT 1 FROM album_assets aa
			WHERE aa.asset_id = a.id AND aa.album_id = ?)`)
		args = append(args, f.AlbumID)
	}
	if f.PersonID != "" {
		where = append(where, `EXISTS (SELECT 1 FROM asset_faces af
			WHERE af.asset_id = a.id AND af.person_id = ? AND af.deleted_at IS NULL)`)
		args = append(args, f.PersonID)
	}
	if f.SharedLinkID != "" {
		where = append(where, `EXISTS (SELECT 1 FROM shared_link_assets sla
			WHERE sla.asset_id = a.id AND sla.shared_link_id = ?)`)
		args = append(args, f.SharedLinkID)
	}
	if len(f.PersonIDs) > 0 {
		where = append(where, `EXISTS (SELECT 1 FROM asset_faces af
			WHERE af.asset_id = a.id AND af.deleted_at IS NULL
			  AND af.person_id IN (`+placeholders(len(f.PersonIDs))+`))`)
		for _, id := range f.PersonIDs {
			args = append(args, id)
		}
	}
	if f.Type != "" {
		where = append(where, "a.type = ?")
		args = append(args, f.Type)
	}
	if f.Visibility != "" {
		where = append(where, "a.visibility = ?")
		args = append(args, f.Visibility)
	}
	if f.IsFavorite != nil {
		where = append(where, "a.is_favorite = ?")
		args = append(args, b2i(*f.IsFavorite))
	}
	if f.IsTrashed != nil {
		if *f.IsTrashed {
			where = append(where, "a.deleted_at IS NOT NULL")
		} else {
			where = append(where, "a.deleted_at IS NULL")
		}
	}
	for _, flt := range []struct {
		col string
		val string
	}{
		{"city", f.City},
		{"country", f.Country},
		{"make", f.Make},
		{"model", f.Model},
	} {
		if flt.val == "" {
			continue
		}
		// A set membership test, not a per-row probe: with EXISTS, a LIMIT 1
		// ordering by date walks assets newest-first and opens an exif page per
		// row, which measured 7.4 s for a rare city. Materialising the matching
		// ids once from asset_exif's column indexes answers the same question in
		// 7 ms.
		where = append(where, `a.id IN (SELECT e.asset_id FROM asset_exif e
			WHERE e.`+flt.col+` = ?)`)
		args = append(args, flt.val)
	}
	if f.TakenAfter != nil {
		where = append(where, "a.file_created_at >= ?")
		args = append(args, ts(*f.TakenAfter))
	}
	if f.TakenBefore != nil {
		where = append(where, "a.file_created_at <= ?")
		args = append(args, ts(*f.TakenBefore))
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		if match := ftsMatchQuery(q); match != "" {
			where = append(where, `a.id IN (SELECT asset_id FROM assets_fts
				WHERE assets_fts MATCH ?)`)
			args = append(args, match)
		} else {
			// Nothing in the query survived the tokenizer — it is punctuation or
			// emoji only — so there is no prefix to match and the honest answer
			// is "no rows". Falling back to `original_file_name LIKE '%…%'`
			// turned that into an unindexed scan of every asset the owner has
			// (221k rows on the live library) for a match only a punctuation
			// sequence in a filename could produce, and it never agrees with
			// what the FTS index says a name contains.
			where = append(where, "1 = 0")
		}
	}
	// Locked assets stay hidden from every "normal" browse query unless the
	// caller explicitly asks for visibility=locked (the mobile locked folder).
	if f.Visibility == "" {
		where = append(where, "a.visibility <> ?")
		args = append(args, "locked")
	}
	return where, args
}

// personAssetFrom drives a person's asset search from their faces. Counting or
// scanning assets with a correlated face EXISTS is a pass over the whole
// library, and scanning assets until ten match takes tens of seconds when the
// person's photos are old; their face rows are a much smaller set.
const personAssetFrom = ` FROM asset_faces af JOIN assets a ON a.id = af.asset_id`

// personAssetWhere builds the WHERE clause of a person-driven search. The face
// join supplies owner and person, and every other AssetFilter clause comes from
// assetWhereParts, so a person page obeys the same filters as any other page:
// without them, favourites, type, dates, text, city, country, trash and
// visibility were silently ignored and a person search returned their whole
// library slice.
func personAssetWhere(f AssetFilter) (string, []any) {
	// The face join already pins the owner and the person; leaving them in the
	// filter would add a duplicate clause and duplicate arguments.
	rest := f
	rest.OwnerID = ""
	rest.PersonID = ""
	rest.PersonIDs = nil
	where, args := assetWhereParts(rest)
	where = append(where, "af.deleted_at IS NULL")
	if f.IsTrashed == nil {
		// A person page has always excluded the trash; the other queries leave
		// that to IsTrashed, and the app always sets it.
		where = append(where, "a.deleted_at IS NULL")
	}
	return " WHERE af.owner_id = ? AND af.person_id = ? AND " + strings.Join(where, " AND "),
		append([]any{f.OwnerID, f.PersonID}, args...)
}

// ftsMatchQuery turns free text into a safe FTS5 AND-of-prefixes expression.
// Only letters and digits survive, so no FTS5 operator can leak through.
func ftsMatchQuery(q string) string {
	tokens := strings.FieldsFunc(q, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	parts := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if tok == "" {
			continue
		}
		parts = append(parts, `"`+tok+`"*`)
	}
	return strings.Join(parts, " AND ")
}

// RandomAsset draws one asset at random from the filtered set. It backs Immich's
// POST /search/random, the app's shuffle action, so it must honour the same
// filters as a normal search while returning exactly one row.
//
// ORDER BY RANDOM() sorted the whole library — 221k rows and their file dates —
// to keep one: a measured half second of wasted CPU per shuffle. A count plus a
// random offset into the same ordering in the index answers it in two short
// index walks instead.
func (s *Store) RandomAsset(f AssetFilter) (*Asset, error) {
	if f.IsTrashed == nil {
		notTrashed := false
		f.IsTrashed = &notTrashed
	}
	total, err := s.CountAssets(f)
	if err != nil {
		return nil, err
	}
	if total <= 0 {
		return nil, ErrNotFound
	}
	asset, err := s.randomAssetAt(f, rand.IntN(total))
	if errors.Is(err, sql.ErrNoRows) {
		// The count and the fetch are two statements, so a concurrent delete can
		// shrink the set under the offset. One retry from the top of the range
		// is enough for a shuffle; a second miss means the set is empty.
		asset, err = s.randomAssetAt(f, 0)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: random asset: %w", err)
	}
	batch := []Asset{*asset}
	if err := s.attachExif(batch); err != nil {
		return nil, err
	}
	return &batch[0], nil
}

// randomAssetAt fetches the single asset at offset in the filter's own order, so
// the row is the same one ORDER BY ... LIMIT 1 OFFSET would return and SQLite can
// stop at the last key it needs instead of sorting.
func (s *Store) randomAssetAt(f AssetFilter, offset int) (*Asset, error) {
	q, args := randomAssetQuery(f, offset)
	return scanAsset(s.reader().QueryRow(q, args...))
}

// randomAssetQuery builds the offset fetch; the plan test explains it directly.
func randomAssetQuery(f AssetFilter, offset int) (string, []any) {
	if f.PersonID != "" {
		personWhere, personArgs := personAssetWhere(f)
		q := `SELECT DISTINCT ` + assetSelectColumns + personAssetFrom + personWhere +
			` ORDER BY a.file_created_at DESC, a.id DESC LIMIT 1 OFFSET ?`
		return q, append(append([]any{}, personArgs...), offset)
	}
	whereSQL, args := assetWhere(f)
	q := `SELECT ` + assetSelectColumns + ` FROM assets a` + whereSQL +
		` ORDER BY a.file_created_at DESC, a.id DESC LIMIT 1 OFFSET ?`
	return q, append(append([]any{}, args...), offset)
}

// CountAssets returns how many assets match f, without materialising a page.
//
// One statement, no EXIF round trip: a caller that only needs the total (search
// statistics, a pagination footer) must not pay for the rows. A person search is
// counted from their faces with every other filter applied — it used to count a
// hardcoded pair of clauses and ignore the rest, and one of those clauses had an
// unterminated string literal, so every person count failed with a syntax error.
//
// A filter that is only owner, visibility, trash state and type is answered from
// asset_usage_counts, where the same question is a primary-key sum over a handful
// of rows instead of a scan of every asset index entry.
func (s *Store) CountAssets(f AssetFilter) (int, error) {
	if usageCountable(f) {
		whereSQL, args := usageWhere(f)
		var total int
		if err := s.reader().QueryRow(`SELECT COALESCE(SUM(count), 0) FROM asset_usage_counts`+whereSQL, args...).Scan(&total); err != nil {
			return 0, fmt.Errorf("store: count usage rows: %w", err)
		}
		return total, nil
	}
	var total int
	if f.PersonID != "" {
		personWhere, personArgs := personAssetWhere(f)
		if err := s.reader().QueryRow(`SELECT COUNT(DISTINCT af.asset_id)`+personAssetFrom+personWhere,
			personArgs...).Scan(&total); err != nil {
			return 0, fmt.Errorf("store: count person assets: %w", err)
		}
		return total, nil
	}
	whereSQL, args := assetWhere(f)
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM assets a`+whereSQL, args...).Scan(&total); err != nil {
		return 0, fmt.Errorf("store: count assets: %w", err)
	}
	return total, nil
}

// usageCountable reports whether asset_usage_counts can answer this filter.
//
// The table is keyed by owner, visibility, trash state and type, so it answers
// exactly the filters that are combinations of those four and nothing else. Any
// other clause — album or person membership, favourites, EXIF place and camera,
// a date range, free text — is not in it, and returning a count that ignored it
// would be worse than a slow one.
func usageCountable(f AssetFilter) bool {
	return f.AlbumID == "" &&
		f.PersonID == "" &&
		len(f.PersonIDs) == 0 &&
		f.IsFavorite == nil &&
		f.City == "" &&
		f.Country == "" &&
		f.Make == "" &&
		f.Model == "" &&
		f.TakenAfter == nil &&
		f.TakenBefore == nil &&
		strings.TrimSpace(f.Query) == ""
}

// usageWhere mirrors assetWhereParts clause for clause onto asset_usage_counts,
// which is why the fast path cannot drift from the full count. The one column
// that is not a straight copy is the trash state: the table stores the derivation
// (0 for a live asset, 1 for a trashed one) instead of deleted_at.
func usageWhere(f AssetFilter) (string, []any) {
	where := make([]string, 0, 4)
	args := make([]any, 0, 4)
	if f.OwnerID != "" {
		where = append(where, "owner_id = ?")
		args = append(args, f.OwnerID)
	}
	if f.Type != "" {
		where = append(where, "type = ?")
		args = append(args, f.Type)
	}
	if f.Visibility != "" {
		where = append(where, "visibility = ?")
		args = append(args, f.Visibility)
	}
	if f.IsTrashed != nil {
		trashed := 0
		if *f.IsTrashed {
			trashed = 1
		}
		where = append(where, "trashed = ?")
		args = append(args, trashed)
	}
	// Locked assets stay hidden from every "normal" browse query unless the
	// caller explicitly asks for visibility=locked. Same clause as assetWhereParts.
	if f.Visibility == "" {
		where = append(where, "visibility <> ?")
		args = append(args, "locked")
	}
	if len(where) == 0 {
		return "", nil
	}
	return " WHERE " + strings.Join(where, " AND "), args
}

// QueryAssets runs a filtered, paginated asset search. It returns the page and
// the unpaginated total.
func (s *Store) QueryAssets(f AssetFilter) ([]Asset, int, error) {
	whereSQL, args := assetWhere(f)
	var total int
	if !f.SkipCount {
		// The caller only wants the page; counting first costs more than the
		// page itself when the filter has to materialise an id set.
		var err error
		if total, err = s.CountAssets(f); err != nil {
			return nil, 0, err
		}
	}
	dir := orderDirection(f.Order)
	limit := -1
	offset := 0
	if f.Size > 0 {
		limit = f.Size
		if f.Page > 1 {
			offset = (f.Page - 1) * f.Size
		}
	}
	var q string
	var qargs []any
	if f.PersonID != "" {
		// DISTINCT, not a plain select: an asset whose face was detected twice
		// (or a person labelled on two faces of one photo) has several matching
		// face rows and used to come back once per face.
		personWhere, personArgs := personAssetWhere(f)
		q = `SELECT DISTINCT ` + assetSelectColumns + personAssetFrom + personWhere +
			` ORDER BY a.file_created_at ` + dir + `, a.id ` + dir + ` LIMIT ? OFFSET ?`
		qargs = append(append([]any{}, personArgs...), limit, offset)
	} else {
		q = `SELECT ` + assetSelectColumns + ` FROM assets a` + whereSQL +
			` ORDER BY a.file_created_at ` + dir + `, a.id ` + dir + ` LIMIT ? OFFSET ?`
		qargs = append(append([]any{}, args...), limit, offset)
	}
	rows, err := s.reader().Query(q, qargs...)
	if err != nil {
		return nil, 0, fmt.Errorf("store: query assets: %w", err)
	}
	assets := make([]Asset, 0, 32)
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			rows.Close()
			return nil, 0, fmt.Errorf("store: query assets: %w", err)
		}
		assets = append(assets, *a)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, fmt.Errorf("store: query assets: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, 0, fmt.Errorf("store: query assets: %w", err)
	}
	if err := s.attachExif(assets); err != nil {
		return nil, 0, err
	}
	return assets, total, nil
}

// RepresentativeCityAsset returns one live asset from a place, the thumbnail the
// explore screen puts beside each city name.
//
// Asking QueryAssets for it (City filter, size 1, newest first) answered the same
// question the expensive way: the city filter is a set membership test over
// asset_exif, so SQLite materialised every asset id in the city — tens of
// thousands for a big one — joined assets, sorted them by date and threw all but
// one row away. Twelve cities did that twelve times and measured 4.6-6.4 s.
//
// Driven from asset_exif instead, idx_asset_exif_city seeks straight to the city
// and the primary key probes the one asset row, so LIMIT 1 stops at the first
// live copy. Country narrows the same seek when a name spans two countries.
func (s *Store) RepresentativeCityAsset(ownerID, city, country string) (*Asset, error) {
	city = strings.TrimSpace(city)
	if city == "" {
		return nil, nil
	}
	q, args := representativeCityAssetQuery(ownerID, city, strings.TrimSpace(country))
	a, err := scanAsset(s.reader().QueryRow(q, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: representative city asset: %w", err)
	}
	batch := []Asset{*a}
	if err := s.attachExif(batch); err != nil {
		return nil, err
	}
	return &batch[0], nil
}

// representativeCityAssetQuery builds the one-row place query, so the plan test
// can explain the exact statement the explore screen runs. The CROSS JOIN pins
// asset_exif as the outer loop the way GetMapMarkers pins its geo index: with a
// plain JOIN and no statistics, SQLite is free to decide that scanning assets and
// probing exif per row is the cheaper order, which is the shape that cost seconds.
//
// INDEXED BY keeps the walk inside the city even when a country is supplied.
// Left to itself SQLite prefers idx_asset_exif_country for that variant, which is
// the broader of the two: a (city, country) pair the library does not hold would
// walk every row of the country looking for it, where the city index answers in
// as many seeks as the city has countries.
func representativeCityAssetQuery(ownerID, city, country string) (string, []any) {
	where := []string{
		"e.city = ?",
		"a.owner_id = ?",
		"a.deleted_at IS NULL",
		"a.visibility <> 'locked'",
	}
	args := []any{city, ownerID}
	if country != "" {
		where = append(where, "e.country = ?")
		args = append(args, country)
	}
	return `SELECT ` + assetSelectColumns + ` FROM asset_exif e INDEXED BY idx_asset_exif_city` +
		` CROSS JOIN assets a ON a.id = e.asset_id` +
		` WHERE ` + strings.Join(where, " AND ") + ` LIMIT 1`, args
}

// UpdateAssetFields applies a partial asset edit. Only non-nil pointers are
// written; any successful edit bumps update_id for sync.
func (s *Store) UpdateAssetFields(ownerID, id string, isFav *bool, visibility *string, desc *string, lat, lon *float64, rating *int, dtOrig *time.Time) (*Asset, error) {
	var owner, oldVisibility string
	err := s.reader().QueryRow(`SELECT owner_id, visibility FROM assets WHERE id = ?`, id).Scan(&owner, &oldVisibility)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: update asset: %w", err)
	}
	if owner != ownerID {
		return nil, ErrNotFound
	}

	sets := make([]string, 0, 4)
	args := make([]any, 0, 6)
	if isFav != nil {
		sets = append(sets, "is_favorite = ?")
		args = append(args, b2i(*isFav))
	}
	if visibility != nil {
		sets = append(sets, "visibility = ?")
		args = append(args, *visibility)
	}
	exifTouched := desc != nil || lat != nil || lon != nil || rating != nil || dtOrig != nil
	if len(sets) > 0 {
		sets = append(sets, "updated_at = ?", "update_id = ?")
		args = append(args, ts(time.Now().UTC()), NewUpdateID(), ownerID, id)
		res, err := s.db.Exec(`UPDATE assets SET `+strings.Join(sets, ", ")+
			` WHERE owner_id = ? AND id = ?`, args...)
		if err != nil {
			return nil, fmt.Errorf("store: update asset: %w", err)
		}
		if err := s.requireAffected(res, "asset", id); err != nil {
			return nil, err
		}
	}
	if exifTouched {
		if err := s.updateExifFields(id, desc, lat, lon, rating, dtOrig); err != nil {
			return nil, err
		}
	}
	if len(sets) == 0 && !exifTouched {
		return s.GetAsset(id)
	}
	// FTS text covers description and EXIF text fields only. Visibility,
	// favorite, GPS, rating and date edits have nothing to add to the index, so
	// they skip the reindex entirely rather than rewrite an unchanged row.
	if desc != nil {
		if err := s.reindexAsset(id); err != nil {
			return nil, err
		}
	}
	if visibility != nil && *visibility != oldVisibility && (*visibility == "locked" || oldVisibility == "locked") {
		if err := s.syncAlbumMembershipForLock(ownerID, id, *visibility == "locked"); err != nil {
			return nil, err
		}
	}
	return s.GetAsset(id)
}

func (s *Store) updateExifFields(assetID string, desc *string, lat, lon *float64, rating *int, dtOrig *time.Time) error {
	if _, err := s.db.Exec(`INSERT INTO asset_exif(asset_id, updated_at, update_id)
		VALUES(?, ?, ?) ON CONFLICT(asset_id) DO NOTHING`,
		assetID, ts(time.Now().UTC()), NewUpdateID()); err != nil {
		return fmt.Errorf("store: ensure exif: %w", err)
	}
	sets := make([]string, 0, 6)
	args := make([]any, 0, 8)
	if desc != nil {
		sets = append(sets, "description = ?")
		args = append(args, *desc)
	}
	if lat != nil {
		sets = append(sets, "latitude = ?")
		args = append(args, *lat)
	}
	if lon != nil {
		sets = append(sets, "longitude = ?")
		args = append(args, *lon)
	}
	if rating != nil {
		sets = append(sets, "rating = ?")
		args = append(args, int64(*rating))
	}
	if dtOrig != nil {
		sets = append(sets, "date_time_original = ?")
		args = append(args, tsPtr(dtOrig))
	}
	sets = append(sets, "updated_at = ?", "update_id = ?")
	args = append(args, ts(time.Now().UTC()), NewUpdateID(), assetID)
	if _, err := s.db.Exec(`UPDATE asset_exif SET `+strings.Join(sets, ", ")+
		` WHERE asset_id = ?`, args...); err != nil {
		return fmt.Errorf("store: update exif %q: %w", assetID, err)
	}
	return nil
}

// AssetRef is one asset's identity without its row: the id and the path the
// original was stored at. Bulk operations that only need to name assets and
// their files use it instead of a full Asset, whose EXIF is a second row and a
// second query per asset.
type AssetRef struct {
	ID           string
	OriginalPath string
	// IsExternal keeps the hard-delete path honest: an external library's file
	// is not this server's to remove, and the caller decides that from the ref
	// alone rather than loading the row back.
	IsExternal bool
}

// ListTrashedAssetRefs returns up to limit of the owner's trashed assets as
// refs, oldest deletion first.
//
// Emptying or restoring a trash that holds tens of thousands of assets read the
// whole set through QueryAssets, which loads a full Asset per row and then
// attaches EXIF for all of them: hundreds of megabytes of structs to learn a
// handful of paths. Bounded batches keep the caller's working set flat, and the
// limit is the batch size rather than a truncation point.
func (s *Store) ListTrashedAssetRefs(ownerID string, limit int) ([]AssetRef, error) {
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	rows, err := s.reader().Query(`SELECT id, original_path, is_external FROM assets
		WHERE owner_id = ? AND deleted_at IS NOT NULL
		ORDER BY deleted_at ASC, id ASC LIMIT ?`, ownerID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list trashed asset refs: %w", err)
	}
	defer rows.Close()
	out := make([]AssetRef, 0, limit)
	for rows.Next() {
		var ref AssetRef
		if err := rows.Scan(&ref.ID, &ref.OriginalPath, &ref.IsExternal); err != nil {
			return nil, fmt.Errorf("store: scan trashed asset ref: %w", err)
		}
		out = append(out, ref)
	}
	return out, rows.Err()
}

// TrashAssets soft-deletes assets so clients can restore them.
func (s *Store) TrashAssets(ownerID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	now := time.Now().UTC()
	for _, chunk := range chunkStrings(ids, 400) {
		q := `UPDATE assets SET deleted_at = ?, updated_at = ?, update_id = ?
			WHERE owner_id = ? AND deleted_at IS NULL AND id IN (` +
			placeholders(len(chunk)) + `)`
		args := append([]any{ts(now), ts(now), NewUpdateID(), ownerID}, stringArgs(chunk)...)
		if _, err := s.db.Exec(q, args...); err != nil {
			return fmt.Errorf("store: trash assets: %w", err)
		}
	}
	return nil
}

// RestoreAssets clears the soft-delete marker.
func (s *Store) RestoreAssets(ownerID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	now := time.Now().UTC()
	for _, chunk := range chunkStrings(ids, 400) {
		q := `UPDATE assets SET deleted_at = NULL, updated_at = ?, update_id = ?
			WHERE owner_id = ? AND deleted_at IS NOT NULL AND id IN (` +
			placeholders(len(chunk)) + `)`
		args := append([]any{ts(now), NewUpdateID(), ownerID}, stringArgs(chunk)...)
		if _, err := s.db.Exec(q, args...); err != nil {
			return fmt.Errorf("store: restore assets: %w", err)
		}
	}
	return nil
}

// HardDeleteAssets permanently removes assets, their derived rows, and writes
// AssetDeleteV1 tombstones. It returns the deleted original paths.
func (s *Store) HardDeleteAssets(ownerID string, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	type row struct{ id, path string }
	found := make([]row, 0, len(ids))
	for _, chunk := range chunkStrings(ids, 200) {
		q := `SELECT id, original_path FROM assets WHERE owner_id = ? AND id IN (` +
			placeholders(len(chunk)) + `)`
		args := append([]any{ownerID}, stringArgs(chunk)...)
		rows, err := s.reader().Query(q, args...)
		if err != nil {
			return nil, fmt.Errorf("store: hard delete assets: %w", err)
		}
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.path); err != nil {
				rows.Close()
				return nil, fmt.Errorf("store: hard delete assets: %w", err)
			}
			found = append(found, r)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: hard delete assets: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("store: hard delete assets: %w", err)
		}
	}
	if len(found) == 0 {
		return nil, nil
	}

	now := time.Now().UTC()
	deleted := make([]string, 0, len(found))
	for _, chunk := range chunkRows(found, 100) {
		idsChunk := make([]string, len(chunk))
		paths := make([]string, len(chunk))
		for i, r := range chunk {
			idsChunk[i] = r.id
			paths[i] = r.path
		}
		tx, err := s.db.Begin()
		if err != nil {
			return nil, fmt.Errorf("store: hard delete assets: %w", err)
		}
		in := placeholders(len(idsChunk))
		args := stringArgs(idsChunk)
		// Every table keyed by asset_id, and the two that hang off a face, is
		// cleaned before the asset row goes. Not even the foreign keys cover all
		// of them: face_landmarks, face_embeddings, asset_ocr, asset_embeddings,
		// clip_index, clip_graph, jobs, memory_assets and activities reference an
		// asset by column only, so a hard delete used to leave them behind as rows
		// nothing could ever reach again.
		for _, stmt := range []string{
			`DELETE FROM face_landmarks WHERE face_id IN
				(SELECT id FROM asset_faces WHERE asset_id IN (` + in + `))`,
			`DELETE FROM face_embeddings WHERE face_id IN
				(SELECT id FROM asset_faces WHERE asset_id IN (` + in + `))`,
			`DELETE FROM asset_ocr WHERE asset_id IN (` + in + `)`,
			`DELETE FROM asset_embeddings WHERE asset_id IN (` + in + `)`,
			// The perceptual dedupe tables reference an asset by column, and
			// asset_hashes is keyed by asset_id rather than owned by a face, so
			// neither cascades: both are cleaned here or they outlive the row.
			`DELETE FROM asset_hashes WHERE asset_id IN (` + in + `)`,
			`DELETE FROM asset_duplicates WHERE asset_id IN (` + in + `)`,
			`DELETE FROM clip_index WHERE asset_id IN (` + in + `)`,
			`DELETE FROM clip_graph WHERE asset_id IN (` + in + `)`,
			`DELETE FROM jobs WHERE asset_id IN (` + in + `)`,
			`DELETE FROM tag_asset WHERE asset_id IN (` + in + `)`,
			`DELETE FROM memory_assets WHERE asset_id IN (` + in + `)`,
			`DELETE FROM asset_edits WHERE asset_id IN (` + in + `)`,
			`DELETE FROM asset_metadata WHERE asset_id IN (` + in + `)`,
			`DELETE FROM activities WHERE asset_id IN (` + in + `)`,
			`DELETE FROM album_assets WHERE asset_id IN (` + in + `)`,
			`DELETE FROM shared_link_assets WHERE asset_id IN (` + in + `)`,
			`DELETE FROM asset_faces WHERE asset_id IN (` + in + `)`,
			`DELETE FROM asset_exif WHERE asset_id IN (` + in + `)`,
			// By rowid, and before the assets rows go: the index is keyed by the
			// asset's rowid, and an asset_id match on an UNINDEXED column would
			// scan the whole content table for each chunk.
			`DELETE FROM assets_fts WHERE rowid IN
				(SELECT rowid FROM assets WHERE id IN (` + in + `))`,
			`DELETE FROM assets WHERE id IN (` + in + `)`,
		} {
			if _, err := tx.Exec(stmt, args...); err != nil {
				tx.Rollback()
				return nil, fmt.Errorf("store: hard delete assets: %w", err)
			}
		}
		for _, id := range idsChunk {
			if _, err := tx.Exec(`INSERT INTO sync_deletes
				(entity_type, entity_id, parent_id, owner_id, deleted_at, update_id)
				VALUES('AssetDeleteV1', ?, '', ?, ?, ?)
				ON CONFLICT(entity_type, entity_id, parent_id) DO UPDATE SET
					deleted_at = excluded.deleted_at, update_id = excluded.update_id`,
				id, ownerID, ts(now), NewUpdateID()); err != nil {
				tx.Rollback()
				return nil, fmt.Errorf("store: asset tombstone: %w", err)
			}
		}
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("store: hard delete assets: %w", err)
		}
		deleted = append(deleted, paths...)
	}
	return deleted, nil
}

// timeBucketsQuery builds the monthly grouping used by GetTimeBuckets.
//
// file_created_at is a fixed-width UTC string, so its first seven bytes are the
// month. Grouping on that slice lets idx_assets_timeline_month, an expression
// index on the same text, serve the whole query in index order: no strftime()
// per row, no table lookups, and no temporary b-tree for the group. Formatting
// the Immich bucket string is left to the caller.
func timeBucketsQuery(f AssetFilter, order string) (string, []any) {
	return timeBucketsQueryWhere(f, order, "")
}

// timeBucketsQueryWhere is timeBucketsQuery with one more AND condition spliced
// onto its WHERE, which is how the hasCoordinates split reaches the same
// statement. An empty extra leaves the query byte-identical to the unfiltered
// form.
func timeBucketsQueryWhere(f AssetFilter, order, extra string) (string, []any) {
	filter, args := assetWhere(f)
	if filter == "" {
		filter = " WHERE 1 = 1"
	}
	if extra != "" {
		filter += " AND " + extra
	}
	q := `SELECT substr(a.file_created_at, 1, 7) AS month, COUNT(*)
		FROM assets a` + filter + ` GROUP BY month ORDER BY month ` + orderDirection(order)
	return q, args
}

// GetTimeBuckets groups an owner's assets into monthly timeline buckets.
func (s *Store) GetTimeBuckets(ownerID, albumID string, isFav, isTrashed *bool, visibility, order string) ([]TimeBucket, error) {
	return s.GetTimeBucketsWithFilter(TimeBucketFilter{
		OwnerID:    ownerID,
		AlbumID:    albumID,
		IsFavorite: isFav,
		IsTrashed:  isTrashed,
		Visibility: visibility,
		Order:      order,
	})
}

// GetTimeBucketsWithFilter is GetTimeBuckets for a full filter, notably the
// hasCoordinates split of the map view.
func (s *Store) GetTimeBucketsWithFilter(f TimeBucketFilter) ([]TimeBucket, error) {
	// The common timeline request has no album, favourite or search filter, so
	// it can read the pre-aggregated monthly counts maintained by triggers.
	// A hasCoordinates test disqualifies that path: asset_month_counts is keyed
	// by month alone, so it has no way to count the geotagged rows of a month.
	if f.OwnerID != "" && f.AlbumID == "" && f.IsFavorite == nil && f.IsTrashed != nil &&
		f.Visibility != "" && f.HasCoordinates == nil {
		return s.monthCounts(f.OwnerID, f.Visibility, *f.IsTrashed, f.Order)
	}
	q, args := timeBucketsQueryWhere(f.assetFilter(), f.Order, hasCoordinatesClause(f.HasCoordinates))
	rows, err := s.reader().Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: time buckets: %w", err)
	}
	buckets := make([]TimeBucket, 0, 24)
	for rows.Next() {
		var month string
		var b TimeBucket
		if err := rows.Scan(&month, &b.Count); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: time buckets: %w", err)
		}
		if month == "" {
			continue
		}
		b.TimeBucket = month + "-01T00:00:00.000Z"
		buckets = append(buckets, b)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: time buckets: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: time buckets: %w", err)
	}
	return buckets, nil
}

// monthCounts reads the timeline aggregate maintained by the assets triggers.
func (s *Store) monthCounts(ownerID, visibility string, trashed bool, order string) ([]TimeBucket, error) {
	trashedFlag := 0
	if trashed {
		trashedFlag = 1
	}
	rows, err := s.reader().Query(`SELECT month, count FROM asset_month_counts
		WHERE owner_id = ? AND visibility = ? AND trashed = ?
		ORDER BY month `+orderDirection(order), ownerID, visibility, trashedFlag)
	if err != nil {
		return nil, fmt.Errorf("store: month counts: %w", err)
	}
	buckets := make([]TimeBucket, 0, 24)
	for rows.Next() {
		var (
			month string
			b     TimeBucket
		)
		if err := rows.Scan(&month, &b.Count); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: month counts: %w", err)
		}
		if month == "" || b.Count <= 0 {
			continue
		}
		b.TimeBucket = month + "-01T00:00:00.000Z"
		buckets = append(buckets, b)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: month counts: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: month counts: %w", err)
	}
	return buckets, nil
}

// GetTimeBucketAssets returns every asset of one monthly bucket.
func (s *Store) GetTimeBucketAssets(ownerID, timeBucket, albumID string, isFav, isTrashed *bool, visibility, order string) ([]Asset, error) {
	start, err := parseBucket(timeBucket)
	if err != nil {
		return nil, err
	}
	filter, args := assetWhere(AssetFilter{
		OwnerID:    ownerID,
		AlbumID:    albumID,
		IsFavorite: isFav,
		IsTrashed:  isTrashed,
		Visibility: visibility,
	})
	and := " WHERE "
	if filter != "" {
		and = " AND "
	}
	filter += and + "a.file_created_at >= ? AND a.file_created_at < ?"
	args = append(args, ts(start), ts(start.AddDate(0, 1, 0)))
	dir := orderDirection(order)
	q := `SELECT ` + assetSelectColumns + ` FROM assets a` + filter +
		` ORDER BY a.file_created_at ` + dir + `, a.id ` + dir
	rows, err := s.reader().Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: time bucket assets: %w", err)
	}
	assets := make([]Asset, 0, 64)
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: time bucket assets: %w", err)
		}
		assets = append(assets, *a)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: time bucket assets: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: time bucket assets: %w", err)
	}
	if err := s.attachExif(assets); err != nil {
		return nil, err
	}
	return assets, nil
}

// TimeBucketRow is the slim projection the timeline bucket page renders: fifteen
// columns, no EXIF struct.
type TimeBucketRow struct {
	ID               string
	OwnerID          string
	Type             string
	Thumbhash        string
	FileCreatedAt    time.Time
	DurationMs       *int64
	Width            *int
	Height           *int
	IsFavorite       bool
	Visibility       string
	LivePhotoVideoID *string
	IsTrashed        bool
	City             string
	Country          string
	ProjectionType   string
}

// GetTimeBucketRows returns one monthly bucket's assets in the shape the
// timeline page needs, in a single statement.
//
// GetTimeBucketAssets decodes thirty asset columns and then runs a second,
// chunked EXIF query to build 27-column *AssetExif structs, so a 500-asset month
// cost sixteen round trips and thousands of fields nobody read. The LEFT JOIN
// here carries only the three EXIF columns the page returns.
func (s *Store) GetTimeBucketRows(ownerID, timeBucket, albumID string, isFav, isTrashed *bool, visibility, order string) ([]TimeBucketRow, error) {
	return s.GetTimeBucketRowsWithFilter(TimeBucketFilter{
		TimeBucket: timeBucket,
		OwnerID:    ownerID,
		AlbumID:    albumID,
		IsFavorite: isFav,
		IsTrashed:  isTrashed,
		Visibility: visibility,
		Order:      order,
	})
}

// GetTimeBucketRowsWithFilter is GetTimeBucketRows for a full filter, notably
// the hasCoordinates split of the map view.
func (s *Store) GetTimeBucketRowsWithFilter(f TimeBucketFilter) ([]TimeBucketRow, error) {
	start, err := parseBucket(f.TimeBucket)
	if err != nil {
		return nil, err
	}
	filter, args := f.where()
	and := " WHERE "
	if filter != "" {
		and = " AND "
	}
	filter += and + "a.file_created_at >= ? AND a.file_created_at < ?"
	args = append(args, ts(start), ts(start.AddDate(0, 1, 0)))
	dir := orderDirection(f.Order)
	q := `SELECT a.id, a.owner_id, a.type, a.thumbhash, a.file_created_at,
			a.duration_ms, a.width, a.height, a.is_favorite, a.visibility,
			a.live_photo_video_id, a.deleted_at, e.city, e.country, e.projection_type
		FROM assets a LEFT JOIN asset_exif e ON e.asset_id = a.id` + filter +
		` ORDER BY a.file_created_at ` + dir + `, a.id ` + dir
	rows, err := s.reader().Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: time bucket rows: %w", err)
	}
	out := make([]TimeBucketRow, 0, 64)
	for rows.Next() {
		var (
			r          TimeBucketRow
			created    string
			durationMs sql.NullInt64
			width      sql.NullInt64
			height     sql.NullInt64
			isFavorite int
			livePhoto  sql.NullString
			deletedAt  sql.NullString
			city       sql.NullString
			country    sql.NullString
			projection sql.NullString
		)
		if err := rows.Scan(&r.ID, &r.OwnerID, &r.Type, &r.Thumbhash, &created,
			&durationMs, &width, &height, &isFavorite, &r.Visibility,
			&livePhoto, &deletedAt, &city, &country, &projection); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: time bucket rows: %w", err)
		}
		if r.FileCreatedAt, err = parseTime(created); err != nil {
			rows.Close()
			return nil, err
		}
		if durationMs.Valid {
			v := durationMs.Int64
			r.DurationMs = &v
		}
		if width.Valid {
			v := int(width.Int64)
			r.Width = &v
		}
		if height.Valid {
			v := int(height.Int64)
			r.Height = &v
		}
		r.IsFavorite = i2b(isFavorite)
		r.LivePhotoVideoID = strPtr(livePhoto)
		r.IsTrashed = deletedAt.Valid
		r.City = city.String
		r.Country = country.String
		r.ProjectionType = projection.String
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: time bucket rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: time bucket rows: %w", err)
	}
	return out, nil
}

func parseBucket(bucket string) (time.Time, error) {
	bucket = strings.TrimSpace(bucket)
	if bucket == "" {
		return time.Time{}, errors.New("store: empty time bucket")
	}
	if len(bucket) == 7 {
		t, err := time.Parse("2006-01", bucket)
		if err != nil {
			return time.Time{}, fmt.Errorf("store: parse time bucket %q: %w", bucket, err)
		}
		return t.UTC(), nil
	}
	return parseTime(bucket)
}

// GetMapMarkers returns assets with GPS coordinates.
//
// The pin set is the geotagged slice of the library, so the scan starts there:
// idx_asset_exif_geo covers the coordinate columns, and the CROSS JOIN pins that
// loop order the way GetDistinctCities pins it. Probing assets from
// idx_assets_id_owner_vis then needs no table page at all when no favourite
// filter is set. A favourites map is the other way round — a tiny set of ids — so
// it drives from assets.
//
// Locked assets are excluded here as they are in every other browse query; the
// map used to omit that clause and pin the locked folder's GPS positions.
func (s *Store) GetMapMarkers(ownerID string, isFav *bool) ([]MapMarker, error) {
	q, args := mapMarkersQuery(ownerID, isFav)
	rows, err := s.reader().Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: map markers: %w", err)
	}
	markers := make([]MapMarker, 0, 128)
	for rows.Next() {
		var m MapMarker
		if err := rows.Scan(&m.AssetID, &m.Lat, &m.Lon, &m.City, &m.State, &m.Country); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: map markers: %w", err)
		}
		markers = append(markers, m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: map markers: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: map markers: %w", err)
	}
	return markers, nil
}

// mapMarkersQuery builds the marker query so the plan test can explain the exact
// statement the map runs.
func mapMarkersQuery(ownerID string, isFav *bool) (string, []any) {
	from := ` FROM asset_exif e CROSS JOIN assets a ON a.id = e.asset_id`
	if isFav != nil && *isFav && ownerID != "" {
		from = ` FROM assets a JOIN asset_exif e ON e.asset_id = a.id`
	}
	where := []string{
		"a.deleted_at IS NULL",
		"a.visibility <> 'locked'",
		"e.latitude IS NOT NULL",
		"e.longitude IS NOT NULL",
	}
	args := make([]any, 0, 3)
	if ownerID != "" {
		where = append(where, "a.owner_id = ?")
		args = append(args, ownerID)
	}
	if isFav != nil {
		where = append(where, "a.is_favorite = ?")
		args = append(args, b2i(*isFav))
	}
	q := `SELECT a.id, e.latitude, e.longitude, e.city, e.state, e.country` + from +
		` WHERE ` + strings.Join(where, " AND ") + ` ORDER BY a.file_created_at DESC`
	return q, args
}

// GetDistinctCities returns one synthetic asset per city grouping. Its ID is
// empty, Exif carries the location and SizeBytes carries the asset count, which
// is all /api/search/cities needs without a dedicated model.
//
// The counts come from asset_city_counts: the query this replaced grouped a
// CROSS JOIN of asset_exif and the 221k-row assets table every cold start, which
// measured 9.5 s for /api/search/cities and 42 s for /api/search/explore, which
// runs it once more per place name it renders. The aggregate answers the same
// question as a primary-key prefix scan of a few dozen rows.
//
// The aggregate also keeps the locked folder out of the place browser, which the
// old join did not: locked assets contributed their cities to cities, places and
// explore, so the app revealed that they existed and roughly where they were
// taken without ever listing them.
// distinctCitiesSQL answers the place browser from asset_city_counts. Named so
// the plan test explains exactly the statement the browser runs.
const distinctCitiesSQL = `SELECT city, state, country, SUM(count)
	FROM asset_city_counts
	WHERE owner_id = ? AND trashed = 0 AND visibility <> 'locked'
	GROUP BY city, state, country
	ORDER BY SUM(count) DESC, city ASC`

// suggestionCitiesSQL is the same question for the search box: one entry per
// city name rather than per (city, state, country) triple.
const suggestionCitiesSQL = `SELECT city
	FROM asset_city_counts
	WHERE owner_id = ? AND trashed = 0 AND visibility <> 'locked' AND city <> ''
	GROUP BY city
	ORDER BY SUM(count) DESC, city ASC`

func (s *Store) GetDistinctCities(ownerID string) ([]Asset, error) {
	rows, err := s.reader().Query(distinctCitiesSQL, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: distinct cities: %w", err)
	}
	cities := make([]Asset, 0, 16)
	for rows.Next() {
		var (
			city, state, country string
			count                int64
		)
		if err := rows.Scan(&city, &state, &country, &count); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: distinct cities: %w", err)
		}
		cities = append(cities, Asset{
			OwnerID:   ownerID,
			SizeBytes: count,
			Exif:      &AssetExif{City: city, State: state, Country: country},
		})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: distinct cities: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: distinct cities: %w", err)
	}
	return cities, nil
}

// SearchSuggestions returns the distinct place and camera names a search box can
// offer for a partially typed needle.
//
// The cheap form of this question was QueryAssets with Size 0, which built a page
// of 500 Asset structs and loaded 500 AssetExif structs to read three string
// fields from each. Two small queries answer it instead: the city counts come
// from asset_city_counts, the camera names from the 500 most recent live assets.
// Locked and trashed assets contribute nothing, as in every browse query.
func (s *Store) SearchSuggestions(ownerID, needle string, limit int) ([]string, error) {
	needle = strings.ToLower(strings.TrimSpace(needle))
	seen := make(map[string]bool, 32)
	out := make([]string, 0, 32)
	add := func(values ...string) bool {
		for _, v := range values {
			v = strings.TrimSpace(v)
			if v == "" || seen[v] {
				continue
			}
			if needle != "" && !strings.Contains(strings.ToLower(v), needle) {
				continue
			}
			seen[v] = true
			out = append(out, v)
			if limit > 0 && len(out) >= limit {
				return true
			}
		}
		return false
	}

	rows, err := s.reader().Query(suggestionCitiesSQL, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: search suggestions city: %w", err)
	}
	full := false
	for rows.Next() {
		var city string
		if err := rows.Scan(&city); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: search suggestions city: %w", err)
		}
		if add(city) {
			full = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: search suggestions city: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: search suggestions city: %w", err)
	}
	if full {
		return out, nil
	}

	rows, err = s.reader().Query(`SELECT e.make, e.model, e.city
		FROM assets a JOIN asset_exif e ON e.asset_id = a.id
		WHERE a.owner_id = ? AND a.deleted_at IS NULL AND a.visibility <> 'locked'
		ORDER BY a.file_created_at DESC, a.id DESC LIMIT 500`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: search suggestions camera: %w", err)
	}
	for rows.Next() {
		var make, model, city string
		if err := rows.Scan(&make, &model, &city); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: search suggestions camera: %w", err)
		}
		if add(make, model, city) {
			break
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: search suggestions camera: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: search suggestions camera: %w", err)
	}
	return out, nil
}

// PathSizesInDir returns the stored size of every asset whose original_path is
// directly under dir, keyed by original_path. It is served by
// idx_assets_path_size, so a directory with tens of thousands of entries is one
// index-only range scan instead of a full-library map in the scanner's heap.
func (s *Store) PathSizesInDir(dir string) (map[string]int64, error) {
	prefix := strings.Trim(strings.TrimSpace(dir), "/")
	out := make(map[string]int64, 32)
	if prefix == "" {
		return out, nil
	}
	lo := prefix + "/"
	hi := nextPathPrefix(lo)
	rows, err := s.reader().Query(`SELECT original_path, size_bytes FROM assets
		WHERE original_path >= ? AND original_path < ?
		  AND instr(substr(original_path, ?), '/') = 0`, lo, hi, len(lo)+1)
	if err != nil {
		return nil, fmt.Errorf("store: path sizes in %q: %w", dir, err)
	}
	for rows.Next() {
		var (
			path string
			size int64
		)
		if err := rows.Scan(&path, &size); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: path sizes in %q: %w", dir, err)
		}
		out[path] = size
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: path sizes in %q: %w", dir, err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: path sizes in %q: %w", dir, err)
	}
	return out, nil
}

// GetPathMeta loads the scanner bookkeeping for one stored path. It returns
// ErrNotFound when the row is gone, which the scanner treats as a new file.
func (s *Store) GetPathMeta(origPath string) (PathMeta, error) {
	var (
		id, modified, encoded string
		size                  int64
	)
	err := s.reader().QueryRow(`SELECT id, size_bytes, file_modified_at, encoded_video_path
		FROM assets WHERE original_path = ?`, origPath).
		Scan(&id, &size, &modified, &encoded)
	if errors.Is(err, sql.ErrNoRows) {
		return PathMeta{}, ErrNotFound
	}
	if err != nil {
		return PathMeta{}, fmt.Errorf("store: path meta %q: %w", origPath, err)
	}
	at, err := parseTime(modified)
	if err != nil {
		return PathMeta{}, err
	}
	return PathMeta{ID: id, SizeBytes: size, FileModifiedAt: at, EncodedVideoPath: encoded}, nil
}

// nextPathPrefix returns the first string that sorts after every string with
// prefix p. Directory prefixes end in '/', so the last byte can always advance;
// the p+"\x00" fallback keeps the range non-empty for a pathological prefix of
// 0xff bytes.
func nextPathPrefix(p string) string {
	b := []byte(p)
	for i := len(b) - 1; i >= 0; i-- {
		if b[i] < 0xff {
			b[i]++
			return string(b[:i+1])
		}
	}
	return p + "\x00"
}

// UpdateEncodedVideoPath records a pre-encoded video location.
func (s *Store) UpdateEncodedVideoPath(assetID, encPath string) error {
	res, err := s.db.Exec(`UPDATE assets SET encoded_video_path = ?, updated_at = ?, update_id = ?
		WHERE id = ?`, encPath, ts(time.Now().UTC()), NewUpdateID(), assetID)
	if err != nil {
		return fmt.Errorf("store: update encoded video path: %w", err)
	}
	return s.requireAffected(res, "asset", assetID)
}

// UpdateThumbhashAndDims stores a freshly computed ThumbHash and dimensions.
func (s *Store) UpdateThumbhashAndDims(assetID, thumbhash string, w, h int) error {
	res, err := s.db.Exec(`UPDATE assets SET thumbhash = ?, width = ?, height = ?,
		updated_at = ?, update_id = ? WHERE id = ?`,
		thumbhash, w, h, ts(time.Now().UTC()), NewUpdateID(), assetID)
	if err != nil {
		return fmt.Errorf("store: update thumbhash: %w", err)
	}
	return s.requireAffected(res, "asset", assetID)
}

// UpdateThumbhash stores a ThumbHash computed from a rendition a worker
// rendered. It touches the hash alone: the asset's width and height describe the
// original, and a 250 px thumbnail must not overwrite them.
func (s *Store) UpdateThumbhash(assetID, thumbhash string) error {
	res, err := s.db.Exec(`UPDATE assets SET thumbhash = ?, updated_at = ?, update_id = ?
		WHERE id = ?`, thumbhash, ts(time.Now().UTC()), NewUpdateID(), assetID)
	if err != nil {
		return fmt.Errorf("store: update thumbhash: %w", err)
	}
	return s.requireAffected(res, "asset", assetID)
}

func chunkStrings(vals []string, size int) [][]string {
	if size <= 0 {
		size = 100
	}
	out := make([][]string, 0, len(vals)/size+1)
	for start := 0; start < len(vals); start += size {
		end := start + size
		if end > len(vals) {
			end = len(vals)
		}
		out = append(out, vals[start:end])
	}
	return out
}

func chunkRows[T any](rows []T, size int) [][]T {
	if size <= 0 {
		size = 100
	}
	out := make([][]T, 0, len(rows)/size+1)
	for start := 0; start < len(rows); start += size {
		end := start + size
		if end > len(rows) {
			end = len(rows)
		}
		out = append(out, rows[start:end])
	}
	return out
}
