package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

var albumColumns = []string{
	"id", "owner_id", "name", "description", "thumbnail_asset_id",
	"is_activity_enabled", "sort_order", "deleted_at", "created_at",
	"updated_at", "update_id",
	// is_pinned is the v4 album pin. It is the last column because the pin
	// arrived after the table did; see scanAlbum for the read order.
	"is_pinned",
}

// albumBaseSelectColumns is an album row without its asset count. Single-album
// reads append the correlated count in albumSelectColumns; list reads take the
// count from one grouped pass instead (see ListAlbums), because the correlated
// form costs tens of milliseconds per album once it holds thousands of links.
var albumBaseSelectColumns = withPrefix("al.", albumColumns)

// albumSelectColumns appends the album's live asset count. Locked assets are
// excluded with the same clause GetAlbumAssets carries, so assetCount and the
// asset list an album page renders can never disagree: a locked photo keeps its
// album_assets row (unlocking restores it) but is not part of the count.
var albumSelectColumns = albumBaseSelectColumns +
	`, (SELECT COUNT(*) FROM album_assets aa JOIN assets a2 ON a2.id = aa.asset_id
		WHERE aa.album_id = al.id AND a2.deleted_at IS NULL
		  AND a2.visibility <> 'locked')`

var albumUpsertSQL = buildUpsertSQL("albums", albumColumns, "id", "created_at")

var albumUserColumns = []string{
	"album_id", "user_id", "role", "created_at", "updated_at", "update_id",
}

var albumUserSelectColumns = withPrefix("au.", albumUserColumns)

var albumAssetColumns = []string{
	"album_id", "asset_id", "created_at", "updated_at", "update_id",
}

var albumAssetSelectColumns = withPrefix("aa.", albumAssetColumns)

func scanAlbum(sc rowScanner) (*Album, error) {
	var (
		al        Album
		thumb     sql.NullString
		activity  int
		pinned    int
		deletedAt sql.NullString
		createdAt string
		updatedAt string
	)
	if err := sc.Scan(&al.ID, &al.OwnerID, &al.Name, &al.Description, &thumb,
		&activity, &al.Order, &deletedAt, &createdAt, &updatedAt,
		&al.UpdateID, &pinned, &al.AssetCount); err != nil {
		return nil, err
	}
	al.IsActivityEnabled = i2b(activity)
	al.IsPinned = i2b(pinned)
	al.ThumbnailAssetID = strPtr(thumb)
	var err error
	if al.DeletedAt, err = nullTime(deletedAt); err != nil {
		return nil, err
	}
	if al.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, err
	}
	if al.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	return &al, nil
}

func albumArgs(al *Album) []any {
	return []any{
		al.ID, al.OwnerID, al.Name, al.Description, nullStr(al.ThumbnailAssetID),
		b2i(al.IsActivityEnabled), al.Order, tsPtr(al.DeletedAt),
		ts(al.CreatedAt), ts(al.UpdatedAt), al.UpdateID, b2i(al.IsPinned),
	}
}

func scanAlbumUser(sc rowScanner) (*AlbumUser, error) {
	var (
		au        AlbumUser
		createdAt string
		updatedAt string
	)
	if err := sc.Scan(&au.AlbumID, &au.UserID, &au.Role, &createdAt, &updatedAt,
		&au.UpdateID); err != nil {
		return nil, err
	}
	var err error
	if au.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, err
	}
	if au.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	return &au, nil
}

func scanAlbumAsset(sc rowScanner) (*AlbumAsset, error) {
	var (
		aa        AlbumAsset
		createdAt string
		updatedAt string
	)
	if err := sc.Scan(&aa.AlbumID, &aa.AssetID, &createdAt, &updatedAt,
		&aa.UpdateID); err != nil {
		return nil, err
	}
	var err error
	if aa.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, err
	}
	if aa.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	return &aa, nil
}

// CreateAlbum creates an album, its owner membership, and its initial assets
// in one transaction.
func (s *Store) CreateAlbum(ownerID, name, desc string, assetIDs []string) (*Album, error) {
	if ownerID == "" {
		return nil, errors.New("store: album requires an owner")
	}
	now := time.Now().UTC()
	al := &Album{
		ID:                NewUUIDv4(),
		OwnerID:           ownerID,
		Name:              name,
		Description:       desc,
		IsActivityEnabled: true,
		Order:             "desc",
		CreatedAt:         now,
		UpdatedAt:         now,
		UpdateID:          NewUpdateID(),
	}
	if len(assetIDs) > 0 {
		first := assetIDs[0]
		al.ThumbnailAssetID = &first
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: create album: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(albumUpsertSQL, albumArgs(al)...); err != nil {
		return nil, fmt.Errorf("store: create album: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO album_users (`+strings.Join(albumUserColumns, ", ")+`)
		VALUES (`+placeholders(len(albumUserColumns))+`)`,
		al.ID, ownerID, "owner", ts(now), ts(now), NewUpdateID()); err != nil {
		return nil, fmt.Errorf("store: add album owner: %w", err)
	}
	for _, assetID := range assetIDs {
		if _, err := tx.Exec(`INSERT INTO album_assets (`+strings.Join(albumAssetColumns, ", ")+`)
			VALUES (`+placeholders(len(albumAssetColumns))+`)
			ON CONFLICT(album_id, asset_id) DO NOTHING`,
			al.ID, assetID, ts(now), ts(now), NewUpdateID()); err != nil {
			return nil, fmt.Errorf("store: add album asset: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: create album: %w", err)
	}
	return s.getAlbumMeta(al.ID)
}

// UpsertImportedAlbum inserts an Immich album as-is.
func (s *Store) UpsertImportedAlbum(al *Album) error {
	if al == nil || al.ID == "" {
		return errors.New("store: imported album requires an id")
	}
	now := time.Now().UTC()
	if al.Order == "" {
		al.Order = "desc"
	}
	if al.CreatedAt.IsZero() {
		al.CreatedAt = now
	}
	if al.UpdatedAt.IsZero() {
		al.UpdatedAt = now
	}
	if al.UpdateID == "" {
		al.UpdateID = NewUpdateID()
	}
	if _, err := s.db.Exec(albumUpsertSQL, albumArgs(al)...); err != nil {
		return fmt.Errorf("store: upsert album %q: %w", al.ID, err)
	}
	return nil
}

// UpsertImportedAlbumUser inserts album membership. An imported "owner" role
// also repoints albums.owner_id so ownership survives the import.
func (s *Store) UpsertImportedAlbumUser(au *AlbumUser) error {
	if au == nil || au.AlbumID == "" || au.UserID == "" {
		return errors.New("store: album user requires album and user ids")
	}
	now := time.Now().UTC()
	if au.Role == "" {
		au.Role = "viewer"
	}
	if au.CreatedAt.IsZero() {
		au.CreatedAt = now
	}
	if au.UpdatedAt.IsZero() {
		au.UpdatedAt = now
	}
	if au.UpdateID == "" {
		au.UpdateID = NewUpdateID()
	}
	_, err := s.db.Exec(`INSERT INTO album_users (`+strings.Join(albumUserColumns, ", ")+`)
		VALUES (`+placeholders(len(albumUserColumns))+`)
		ON CONFLICT(album_id, user_id) DO UPDATE SET role = excluded.role,
			updated_at = excluded.updated_at, update_id = excluded.update_id`,
		au.AlbumID, au.UserID, au.Role, ts(au.CreatedAt), ts(au.UpdatedAt), au.UpdateID)
	if err != nil {
		return fmt.Errorf("store: upsert album user: %w", err)
	}
	if au.Role == "owner" {
		if _, err := s.db.Exec(`UPDATE albums SET owner_id = ?, updated_at = ?, update_id = ?
			WHERE id = ?`, au.UserID, ts(now), NewUpdateID(), au.AlbumID); err != nil {
			return fmt.Errorf("store: reassign album owner: %w", err)
		}
	}
	return nil
}

// UpsertImportedAlbumAsset inserts an album-to-asset link from an import.
func (s *Store) UpsertImportedAlbumAsset(aa *AlbumAsset) error {
	if aa == nil || aa.AlbumID == "" || aa.AssetID == "" {
		return errors.New("store: album asset requires album and asset ids")
	}
	now := time.Now().UTC()
	if aa.CreatedAt.IsZero() {
		aa.CreatedAt = now
	}
	if aa.UpdatedAt.IsZero() {
		aa.UpdatedAt = now
	}
	if aa.UpdateID == "" {
		aa.UpdateID = NewUpdateID()
	}
	_, err := s.db.Exec(`INSERT INTO album_assets (`+strings.Join(albumAssetColumns, ", ")+`)
		VALUES (`+placeholders(len(albumAssetColumns))+`)
		ON CONFLICT(album_id, asset_id) DO UPDATE SET updated_at = excluded.updated_at,
			update_id = excluded.update_id`,
		aa.AlbumID, aa.AssetID, ts(aa.CreatedAt), ts(aa.UpdatedAt), aa.UpdateID)
	if err != nil {
		return fmt.Errorf("store: upsert album asset: %w", err)
	}
	return nil
}

// GetAlbum loads an album with its members and, optionally, its assets.
func (s *Store) GetAlbum(id string, includeAssets bool) (*Album, []Asset, []AlbumUser, error) {
	row := s.reader().QueryRow(`SELECT `+albumSelectColumns+` FROM albums al WHERE al.id = ?`, id)
	al, err := scanAlbum(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, nil, fmt.Errorf("store: get album %q: %w", id, err)
	}

	userRows, err := s.reader().Query(`SELECT `+albumUserSelectColumns+`
		FROM album_users au WHERE au.album_id = ?
		ORDER BY au.created_at ASC`, id)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("store: album users: %w", err)
	}
	users := make([]AlbumUser, 0, 4)
	for userRows.Next() {
		au, err := scanAlbumUser(userRows)
		if err != nil {
			userRows.Close()
			return nil, nil, nil, fmt.Errorf("store: album users: %w", err)
		}
		users = append(users, *au)
	}
	if err := userRows.Err(); err != nil {
		userRows.Close()
		return nil, nil, nil, fmt.Errorf("store: album users: %w", err)
	}
	if err := userRows.Close(); err != nil {
		return nil, nil, nil, fmt.Errorf("store: album users: %w", err)
	}

	if !includeAssets {
		return al, nil, users, nil
	}
	assetRows, err := s.reader().Query(`SELECT `+assetSelectColumns+`
		FROM assets a JOIN album_assets aa ON aa.asset_id = a.id
		WHERE aa.album_id = ? AND a.deleted_at IS NULL AND a.visibility <> 'locked'
		ORDER BY aa.created_at ASC, a.id ASC`, id)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("store: album assets: %w", err)
	}
	assets := make([]Asset, 0, al.AssetCount)
	for assetRows.Next() {
		a, err := scanAsset(assetRows)
		if err != nil {
			assetRows.Close()
			return nil, nil, nil, fmt.Errorf("store: album assets: %w", err)
		}
		assets = append(assets, *a)
	}
	if err := assetRows.Err(); err != nil {
		assetRows.Close()
		return nil, nil, nil, fmt.Errorf("store: album assets: %w", err)
	}
	if err := assetRows.Close(); err != nil {
		return nil, nil, nil, fmt.Errorf("store: album assets: %w", err)
	}
	if err := s.attachExif(assets); err != nil {
		return nil, nil, nil, err
	}
	return al, assets, users, nil
}

// ListAlbums returns owned and shared albums, pinned first and then newest
// first, with live asset counts. The count comes from a single grouped join over
// album_assets: the per-album correlated subquery this replaces spent 7.9 s
// counting 9700 links across 123 albums, because every count re-probed the
// assets table per link.
//
// The grouped pass is scoped to the albums this user can see and counts only
// live, unlocked assets. Aggregating every album_assets row in the database left
// the count subquery walking links of other users' and deleted albums for a
// number it then threw away, and it counted locked photos the album's own asset
// list hides.
//
// The pinned albums lead because that is what a pin is for; is_pinned DESC then
// created_at DESC leaves the unpinned albums in exactly the order they were in
// before pinning existed, so nothing that reads this list reorders.
func (s *Store) ListAlbums(userID string) ([]Album, error) {
	rows, err := s.reader().Query(`SELECT `+albumBaseSelectColumns+`, COALESCE(live.n, 0)
		FROM albums al
		LEFT JOIN (
			SELECT aa.album_id AS album_id, COUNT(*) AS n
			FROM album_assets aa
			JOIN assets a2 ON a2.id = aa.asset_id AND a2.deleted_at IS NULL
				AND a2.visibility <> 'locked'
			JOIN albums al2 ON al2.id = aa.album_id
			WHERE al2.deleted_at IS NULL
			  AND (al2.owner_id = ? OR EXISTS (
				SELECT 1 FROM album_users au2 WHERE au2.album_id = al2.id AND au2.user_id = ?))
			GROUP BY aa.album_id
		) live ON live.album_id = al.id
		WHERE al.deleted_at IS NULL
		  AND (al.owner_id = ? OR EXISTS (
			SELECT 1 FROM album_users au WHERE au.album_id = al.id AND au.user_id = ?))
		ORDER BY al.is_pinned DESC, al.created_at DESC, al.id DESC`, userID, userID, userID, userID)
	if err != nil {
		return nil, fmt.Errorf("store: list albums: %w", err)
	}
	albums := make([]Album, 0, 8)
	for rows.Next() {
		al, err := scanAlbum(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list albums: %w", err)
		}
		albums = append(albums, *al)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list albums: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list albums: %w", err)
	}
	return albums, nil
}

// AlbumUsersByAlbum loads membership rows for many albums at once, grouped by
// album and ordered by created_at within each album, matching GetAlbum.
func (s *Store) AlbumUsersByAlbum(albumIDs []string) (map[string][]AlbumUser, error) {
	out := make(map[string][]AlbumUser, len(albumIDs))
	ids := uniqueStrings(albumIDs)
	for start := 0; start < len(ids); start += batchChunk {
		end := start + batchChunk
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		rows, err := s.reader().Query(`SELECT `+albumUserSelectColumns+`
			FROM album_users au WHERE au.album_id IN (`+placeholders(len(chunk))+`)
			ORDER BY au.created_at ASC`, stringArgs(chunk)...)
		if err != nil {
			return nil, fmt.Errorf("store: album users batch: %w", err)
		}
		for rows.Next() {
			au, err := scanAlbumUser(rows)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("store: album users batch: %w", err)
			}
			out[au.AlbumID] = append(out[au.AlbumID], *au)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: album users batch: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("store: album users batch: %w", err)
		}
	}
	return out, nil
}

// AlbumsContainingAsset reports which of albumIDs link the asset, so a listing
// filtered by assetId does not load every album's assets to find out.
func (s *Store) AlbumsContainingAsset(albumIDs []string, assetID string) (map[string]bool, error) {
	out := make(map[string]bool, 0)
	ids := uniqueStrings(albumIDs)
	for start := 0; start < len(ids); start += batchChunk {
		end := start + batchChunk
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		args := append([]any{assetID}, stringArgs(chunk)...)
		rows, err := s.reader().Query(`SELECT aa.album_id FROM album_assets aa
			WHERE aa.asset_id = ? AND aa.album_id IN (`+placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("store: albums containing asset: %w", err)
		}
		for rows.Next() {
			var albumID string
			if err := rows.Scan(&albumID); err != nil {
				rows.Close()
				return nil, fmt.Errorf("store: albums containing asset: %w", err)
			}
			out[albumID] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: albums containing asset: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("store: albums containing asset: %w", err)
		}
	}
	return out, nil
}

// AlbumContainsAsset reports whether an album links one asset.
//
// It is the point question behind "may this caller see this asset through this
// album", and it is answered by the (album_id, asset_id) primary key of
// album_assets. Callers that used to load the album's whole asset list and scan
// it paid for every link in the album, and GetAlbumAssets also attaches EXIF for
// all of them.
func (s *Store) AlbumContainsAsset(albumID, assetID string) (bool, error) {
	if albumID == "" || assetID == "" {
		return false, nil
	}
	var one int
	err := s.reader().QueryRow(`SELECT 1 FROM album_assets
		WHERE album_id = ? AND asset_id = ? LIMIT 1`, albumID, assetID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: album contains asset: %w", err)
	}
	return true, nil
}

// AlbumsWithActiveSharedLinks reports which of albumIDs are behind a live share
// link, so an album listing can report hasSharedLink without loading each
// album's links and assets.
//
// A link is active when it has not expired; shared_links is a small table, so
// the lookup is a chunked range scan over the requested ids.
func (s *Store) AlbumsWithActiveSharedLinks(albumIDs []string) (map[string]bool, error) {
	out := make(map[string]bool, len(albumIDs))
	ids := uniqueStrings(albumIDs)
	if len(ids) == 0 {
		return out, nil
	}
	now := ts(time.Now().UTC())
	for start := 0; start < len(ids); start += batchChunk {
		end := start + batchChunk
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		args := append(stringArgs(chunk), now)
		rows, err := s.reader().Query(`SELECT DISTINCT sl.album_id FROM shared_links sl
			WHERE sl.album_id IN (`+placeholders(len(chunk))+`)
			  AND sl.type = 'ALBUM'
			  AND (sl.expires_at IS NULL OR sl.expires_at > ?)`, args...)
		if err != nil {
			return nil, fmt.Errorf("store: albums with shared links: %w", err)
		}
		for rows.Next() {
			var albumID sql.NullString
			if err := rows.Scan(&albumID); err != nil {
				rows.Close()
				return nil, fmt.Errorf("store: albums with shared links: %w", err)
			}
			if albumID.Valid {
				out[albumID.String] = true
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: albums with shared links: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("store: albums with shared links: %w", err)
		}
	}
	return out, nil
}

// UpdateAlbum edits album metadata. Only the owner may do so.
func (s *Store) UpdateAlbum(userID, id string, name, desc, thumbAssetID, order *string, actEnabled *bool) (*Album, error) {
	sets := make([]string, 0, 6)
	args := make([]any, 0, 8)
	if name != nil {
		sets = append(sets, "name = ?")
		args = append(args, *name)
	}
	if desc != nil {
		sets = append(sets, "description = ?")
		args = append(args, *desc)
	}
	if thumbAssetID != nil {
		sets = append(sets, "thumbnail_asset_id = ?")
		args = append(args, *thumbAssetID)
	}
	if order != nil {
		sets = append(sets, "sort_order = ?")
		args = append(args, *order)
	}
	if actEnabled != nil {
		sets = append(sets, "is_activity_enabled = ?")
		args = append(args, b2i(*actEnabled))
	}
	if len(sets) == 0 {
		return s.getAlbumMeta(id)
	}
	sets = append(sets, "updated_at = ?", "update_id = ?")
	args = append(args, ts(time.Now().UTC()), NewUpdateID(), userID, id)
	res, err := s.db.Exec(`UPDATE albums SET `+strings.Join(sets, ", ")+
		` WHERE owner_id = ? AND id = ? AND deleted_at IS NULL`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: update album: %w", err)
	}
	if err := s.requireAffected(res, "album", id); err != nil {
		return nil, err
	}
	return s.getAlbumMeta(id)
}

// SetAlbumPinned pins or unpins an album for its owner.
//
// update_id moves with the pin, which is what makes it reach the phone:
// AlbumsV3 pages rows past the client's cursor, so a pin that only touched
// is_pinned would never be streamed and the app would keep showing the old
// order until something else changed the album. updated_at moves with it
// because the row really is newer.
func (s *Store) SetAlbumPinned(ownerID, albumID string, pinned bool) (*Album, error) {
	res, err := s.db.Exec(`UPDATE albums SET is_pinned = ?, updated_at = ?, update_id = ?
		WHERE id = ? AND owner_id = ? AND deleted_at IS NULL`,
		b2i(pinned), ts(time.Now().UTC()), NewUpdateID(), albumID, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: set album pinned: %w", err)
	}
	if err := s.requireAffected(res, "album", albumID); err != nil {
		return nil, err
	}
	return s.getAlbumMeta(albumID)
}

func (s *Store) getAlbumMeta(id string) (*Album, error) {
	row := s.reader().QueryRow(`SELECT `+albumSelectColumns+` FROM albums al WHERE al.id = ?`, id)
	al, err := scanAlbum(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get album %q: %w", id, err)
	}
	return al, nil
}

// DeleteAlbum soft-deletes an album and records an AlbumDeleteV1 tombstone.
func (s *Store) DeleteAlbum(userID, id string) error {
	now := time.Now().UTC()
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: delete album: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.Exec(`UPDATE albums SET deleted_at = ?, updated_at = ?, update_id = ?
		WHERE owner_id = ? AND id = ? AND deleted_at IS NULL`,
		ts(now), ts(now), NewUpdateID(), userID, id)
	if err != nil {
		return fmt.Errorf("store: delete album: %w", err)
	}
	if err := s.requireAffected(res, "album", id); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO sync_deletes
		(entity_type, entity_id, parent_id, owner_id, deleted_at, update_id)
		VALUES('AlbumDeleteV1', ?, '', ?, ?, ?)
		ON CONFLICT(entity_type, entity_id, parent_id) DO UPDATE SET
			deleted_at = excluded.deleted_at, update_id = excluded.update_id`,
		id, userID, ts(now), NewUpdateID()); err != nil {
		return fmt.Errorf("store: album tombstone: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: delete album: %w", err)
	}
	return nil
}

// AddAssetsToAlbum links assets and returns the ids actually inserted.
func (s *Store) AddAssetsToAlbum(albumID string, assetIDs []string) ([]string, error) {
	if albumID == "" || len(assetIDs) == 0 {
		return nil, nil
	}
	now := time.Now().UTC()
	added := make([]string, 0, len(assetIDs))
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: add album assets: %w", err)
	}
	defer tx.Rollback()
	for _, assetID := range assetIDs {
		res, err := tx.Exec(`INSERT INTO album_assets (`+strings.Join(albumAssetColumns, ", ")+`)
			VALUES (`+placeholders(len(albumAssetColumns))+`)
			ON CONFLICT(album_id, asset_id) DO NOTHING`,
			albumID, assetID, ts(now), ts(now), NewUpdateID())
		if err != nil {
			return nil, fmt.Errorf("store: add album asset %q: %w", assetID, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return nil, fmt.Errorf("store: add album asset %q: %w", assetID, err)
		}
		if n > 0 {
			added = append(added, assetID)
		}
	}
	if len(added) > 0 {
		if _, err := tx.Exec(`UPDATE albums SET updated_at = ?, update_id = ? WHERE id = ?`,
			ts(now), NewUpdateID(), albumID); err != nil {
			return nil, fmt.Errorf("store: touch album: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: add album assets: %w", err)
	}
	return added, nil
}

// RemoveAssetsFromAlbum unlinks assets and records AlbumToAssetDeleteV1
// tombstones so mobile clients drop them.
func (s *Store) RemoveAssetsFromAlbum(albumID string, assetIDs []string) error {
	if albumID == "" || len(assetIDs) == 0 {
		return nil
	}
	now := time.Now().UTC()
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: remove album assets: %w", err)
	}
	defer tx.Rollback()
	var ownerID string
	if err := tx.QueryRow(`SELECT owner_id FROM albums WHERE id = ?`, albumID).Scan(&ownerID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("store: remove album assets: %w", err)
	}
	removed := 0
	for _, assetID := range assetIDs {
		res, err := tx.Exec(`DELETE FROM album_assets WHERE album_id = ? AND asset_id = ?`,
			albumID, assetID)
		if err != nil {
			return fmt.Errorf("store: remove album asset: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("store: remove album asset: %w", err)
		}
		if n == 0 {
			continue
		}
		removed++
		if _, err := tx.Exec(`INSERT INTO sync_deletes
			(entity_type, entity_id, parent_id, owner_id, deleted_at, update_id)
			VALUES('AlbumToAssetDeleteV1', ?, ?, ?, ?, ?)
			ON CONFLICT(entity_type, entity_id, parent_id) DO UPDATE SET
				deleted_at = excluded.deleted_at, update_id = excluded.update_id`,
			assetID, albumID, ownerID, ts(now), NewUpdateID()); err != nil {
			return fmt.Errorf("store: album asset tombstone: %w", err)
		}
	}
	if removed > 0 {
		if _, err := tx.Exec(`UPDATE albums SET updated_at = ?, update_id = ? WHERE id = ?`,
			ts(now), NewUpdateID(), albumID); err != nil {
			return fmt.Errorf("store: touch album: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: remove album assets: %w", err)
	}
	return nil
}

// AddAlbumUsers shares an album with users (or updates their role).
func (s *Store) AddAlbumUsers(albumID string, users []AlbumUser) error {
	if albumID == "" || len(users) == 0 {
		return nil
	}
	now := time.Now().UTC()
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: add album users: %w", err)
	}
	defer tx.Rollback()
	for _, au := range users {
		if au.UserID == "" {
			continue
		}
		role := au.Role
		if role == "" {
			role = "viewer"
		}
		created := au.CreatedAt
		if created.IsZero() {
			created = now
		}
		updateID := au.UpdateID
		if updateID == "" {
			updateID = NewUpdateID()
		}
		if _, err := tx.Exec(`INSERT INTO album_users (`+strings.Join(albumUserColumns, ", ")+`)
			VALUES (`+placeholders(len(albumUserColumns))+`)
			ON CONFLICT(album_id, user_id) DO UPDATE SET role = excluded.role,
				updated_at = excluded.updated_at, update_id = excluded.update_id`,
			albumID, au.UserID, role, ts(created), ts(now), updateID); err != nil {
			return fmt.Errorf("store: add album user %q: %w", au.UserID, err)
		}
	}
	if _, err := tx.Exec(`UPDATE albums SET updated_at = ?, update_id = ? WHERE id = ?`,
		ts(now), NewUpdateID(), albumID); err != nil {
		return fmt.Errorf("store: touch album: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: add album users: %w", err)
	}
	return nil
}

// RemoveAlbumUser revokes a user's album membership. The owner stays.
func (s *Store) RemoveAlbumUser(albumID, userID string) error {
	var role string
	err := s.reader().QueryRow(`SELECT role FROM album_users WHERE album_id = ? AND user_id = ?`,
		albumID, userID).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: remove album user: %w", err)
	}
	if role == "owner" {
		return errors.New("store: cannot remove the album owner")
	}
	res, err := s.db.Exec(`DELETE FROM album_users WHERE album_id = ? AND user_id = ?`,
		albumID, userID)
	if err != nil {
		return fmt.Errorf("store: remove album user: %w", err)
	}
	return s.requireAffected(res, "album user", userID)
}

// GetAlbumAssets returns the assets of an album, oldest link first.
func (s *Store) GetAlbumAssets(albumID string) ([]Asset, error) {
	rows, err := s.reader().Query(`SELECT `+assetSelectColumns+`
		FROM assets a JOIN album_assets aa ON aa.asset_id = a.id
		WHERE aa.album_id = ? AND a.deleted_at IS NULL AND a.visibility <> 'locked'
		ORDER BY aa.created_at ASC, a.id ASC`, albumID)
	if err != nil {
		return nil, fmt.Errorf("store: album assets: %w", err)
	}
	assets := make([]Asset, 0, 32)
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: album assets: %w", err)
		}
		assets = append(assets, *a)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: album assets: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: album assets: %w", err)
	}
	if err := s.attachExif(assets); err != nil {
		return nil, err
	}
	return assets, nil
}

// AlbumContributions returns the per-owner asset counts behind the Immich
// v4.0.1 GET /api/albums/{id}/contributions response. Only live, unlocked
// assets count, matching the album's own asset list and assetCount: a locked
// photo keeps its album_assets row but is not part of either number. Rows are
// ordered by count descending, then owner id ascending for a stable tiebreak.
func (s *Store) AlbumContributions(albumID string) ([]AlbumContribution, error) {
	rows, err := s.reader().Query(`SELECT a.owner_id, COUNT(*)
		FROM album_assets aa
		JOIN assets a ON a.id = aa.asset_id
		WHERE aa.album_id = ?
		  AND a.deleted_at IS NULL
		  AND a.visibility <> 'locked'
		GROUP BY a.owner_id
		ORDER BY COUNT(*) DESC, a.owner_id ASC`, albumID)
	if err != nil {
		return nil, fmt.Errorf("store: album contributions: %w", err)
	}
	contributions := make([]AlbumContribution, 0, 4)
	for rows.Next() {
		var c AlbumContribution
		if err := rows.Scan(&c.UserID, &c.AssetCount); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: album contributions: %w", err)
		}
		contributions = append(contributions, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: album contributions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: album contributions: %w", err)
	}
	return contributions, nil
}

// syncAlbumMembershipForLock keeps the mobile app's album views in step with
// the locked folder. Immich's app filters album assets by deletedAt only, not
// visibility, so locked assets keep showing there. The actual album_assets rows
// stay intact; we emit sync tombstones on lock and fresh add events on unlock.
func (s *Store) syncAlbumMembershipForLock(ownerID, assetID string, locked bool) error {
	rows, err := s.reader().Query(`SELECT album_id FROM album_assets WHERE asset_id = ?`, assetID)
	if err != nil {
		return fmt.Errorf("store: locked album memberships: %w", err)
	}
	albums := make([]string, 0, 4)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("store: locked album memberships: %w", err)
		}
		albums = append(albums, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("store: locked album memberships: %w", err)
	}
	rows.Close()
	if len(albums) == 0 {
		return nil
	}
	now := ts(time.Now().UTC())
	for _, albumID := range albums {
		if locked {
			if _, err := s.db.Exec(`INSERT INTO sync_deletes
				(entity_type, entity_id, parent_id, owner_id, deleted_at, update_id)
				VALUES('AlbumToAssetDeleteV1', ?, ?, ?, ?, ?)
				ON CONFLICT(entity_type, entity_id, parent_id) DO UPDATE SET
					deleted_at = excluded.deleted_at, update_id = excluded.update_id`,
				assetID, albumID, ownerID, now, NewUpdateID()); err != nil {
				return fmt.Errorf("store: lock album tombstone: %w", err)
			}
		} else {
			if _, err := s.db.Exec(`DELETE FROM sync_deletes
				WHERE entity_type = 'AlbumToAssetDeleteV1' AND entity_id = ? AND parent_id = ?`,
				assetID, albumID); err != nil {
				return fmt.Errorf("store: unlock album tombstone: %w", err)
			}
			if _, err := s.db.Exec(`UPDATE album_assets SET updated_at = ?, update_id = ?
				WHERE album_id = ? AND asset_id = ?`, now, NewUpdateID(), albumID, assetID); err != nil {
				return fmt.Errorf("store: unlock album membership: %w", err)
			}
		}
	}
	return nil
}

// UpdateAlbumUserRole changes a collaborator's role. Only the album owner may do
// it, and only for somebody already on the album.
func (s *Store) UpdateAlbumUserRole(ownerID, albumID, userID, role string) error {
	album, _, _, err := s.GetAlbum(albumID, false)
	if err != nil {
		return err
	}
	if album.OwnerID != ownerID {
		return ErrNotFound
	}
	if album.OwnerID == userID {
		return ErrNotFound
	}
	res, err := s.db.Exec(`UPDATE album_users SET role = ?, updated_at = ?, update_id = ?
		WHERE album_id = ? AND user_id = ?`, role, ts(time.Now().UTC()), NewUpdateID(), albumID, userID)
	if err != nil {
		return fmt.Errorf("store: update album user role: %w", err)
	}
	return s.requireAffected(res, "album user", userID)
}
