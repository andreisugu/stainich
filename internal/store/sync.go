package store

import (
	"fmt"
	"strings"
	"time"
)

// GetSyncCheckpoints returns every stored ack for a session.
func (s *Store) GetSyncCheckpoints(sessionID string) ([]SyncCheckpoint, error) {
	rows, err := s.reader().Query(`SELECT session_id, type, ack, updated_at
		FROM sync_checkpoints WHERE session_id = ? ORDER BY type ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("store: get sync checkpoints: %w", err)
	}
	out := make([]SyncCheckpoint, 0, 16)
	for rows.Next() {
		var (
			cp        SyncCheckpoint
			updatedAt string
		)
		if err := rows.Scan(&cp.SessionID, &cp.Type, &cp.Ack, &updatedAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: get sync checkpoints: %w", err)
		}
		if cp.UpdatedAt, err = parseTime(updatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, cp)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: get sync checkpoints: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: get sync checkpoints: %w", err)
	}
	return out, nil
}

// SetSyncAcks stores "EntityType|updateId" acknowledgements for a session.
func (s *Store) SetSyncAcks(sessionID string, acks []string) error {
	if len(acks) == 0 {
		return nil
	}
	now := ts(time.Now().UTC())
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: set sync acks: %w", err)
	}
	defer tx.Rollback()
	for _, ack := range acks {
		ack = strings.TrimSpace(ack)
		if ack == "" {
			continue
		}
		i := strings.IndexByte(ack, '|')
		if i <= 0 || i == len(ack)-1 {
			return fmt.Errorf("store: malformed sync ack %q", ack)
		}
		entityType := ack[:i]
		if _, err := tx.Exec(`INSERT INTO sync_checkpoints (session_id, type, ack, updated_at)
			VALUES(?, ?, ?, ?)
			ON CONFLICT(session_id, type) DO UPDATE SET ack = excluded.ack,
				updated_at = excluded.updated_at`,
			sessionID, entityType, ack, now); err != nil {
			return fmt.Errorf("store: set sync ack %q: %w", entityType, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: set sync acks: %w", err)
	}
	return nil
}

// SetSyncAckMap upserts the latest ack per entity type for a session. Unlike
// SetSyncAcks it takes the already-reduced map, so a phone echoing hundreds of
// thousands of acks costs one row per entity type, not one per ack.
func (s *Store) SetSyncAckMap(sessionID string, acks map[string]string) error {
	if len(acks) == 0 {
		return nil
	}
	now := ts(time.Now().UTC())
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: set sync acks: %w", err)
	}
	defer tx.Rollback()
	for entityType, ack := range acks {
		if _, err := tx.Exec(`INSERT INTO sync_checkpoints (session_id, type, ack, updated_at)
			VALUES(?, ?, ?, ?)
			ON CONFLICT(session_id, type) DO UPDATE SET ack = excluded.ack,
				updated_at = excluded.updated_at`,
			sessionID, entityType, ack, now); err != nil {
			return fmt.Errorf("store: set sync ack %q: %w", entityType, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: set sync acks: %w", err)
	}
	return nil
}

// DeleteSyncAcks drops checkpoints so the next stream re-sends those types.
func (s *Store) DeleteSyncAcks(sessionID string, types []string) error {
	if len(types) == 0 {
		_, err := s.db.Exec(`DELETE FROM sync_checkpoints WHERE session_id = ?`, sessionID)
		if err != nil {
			return fmt.Errorf("store: delete sync acks: %w", err)
		}
		return nil
	}
	q := `DELETE FROM sync_checkpoints WHERE session_id = ? AND type IN (` +
		placeholders(len(types)) + `)`
	args := append([]any{sessionID}, stringArgs(types)...)
	if _, err := s.db.Exec(q, args...); err != nil {
		return fmt.Errorf("store: delete sync acks: %w", err)
	}
	return nil
}

// ListUsersAfter streams users changed after the cursor.
func (s *Store) ListUsersAfter(afterUpdateID string) ([]User, error) {
	rows, err := s.reader().Query(`SELECT `+userSelectColumns+` FROM users u
		WHERE u.update_id > ? ORDER BY u.update_id ASC`, afterUpdateID)
	if err != nil {
		return nil, fmt.Errorf("store: list users after: %w", err)
	}
	users := make([]User, 0, 16)
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list users after: %w", err)
		}
		users = append(users, *u)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list users after: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list users after: %w", err)
	}
	return users, nil
}

// ListUserAfter streams one user's changes after the cursor. Immich scopes
// AuthUserV1/V2 to the authenticated user, never to the whole user table.
func (s *Store) ListUserAfter(userID, afterUpdateID string) ([]User, error) {
	rows, err := s.reader().Query(`SELECT `+userSelectColumns+` FROM users u
		WHERE u.id = ? AND u.update_id > ? ORDER BY u.update_id ASC`, userID, afterUpdateID)
	if err != nil {
		return nil, fmt.Errorf("store: list user after: %w", err)
	}
	users := make([]User, 0, 1)
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list user after: %w", err)
		}
		users = append(users, *u)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list user after: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list user after: %w", err)
	}
	return users, nil
}

const smallOwnerAssetLimit = 2000

// ownerHasFewAssetsSQL stops at smallOwnerAssetLimit+1 rows. The owner and
// update_id columns are both in idx_assets_owner_update, so this is a bounded
// covering-index probe rather than a count of the owner's whole library.
var ownerHasFewAssetsSQL = `SELECT COUNT(*) FROM (SELECT 1 FROM assets INDEXED BY idx_assets_owner_update WHERE owner_id = ? LIMIT ?)`

// ownerHasFewAssets reports whether driving a child-table join from the
// owner's assets is bounded. Large owners keep the global update-id walk.
func (s *Store) ownerHasFewAssets(ownerID string) (bool, error) {
	var n int
	err := s.reader().QueryRow(ownerHasFewAssetsSQL, ownerID, smallOwnerAssetLimit+1).Scan(&n)
	if err != nil {
		return false, err
	}
	return n <= smallOwnerAssetLimit, nil
}

// syncQueryForOwner selects the bounded owner-driven query only for small
// owners. The large-owner SQL remains the original global cursor walk.
func (s *Store) syncQueryForOwner(ownerID, largeOwnerQuery, smallOwnerQuery string) (string, error) {
	few, err := s.ownerHasFewAssets(ownerID)
	if err != nil {
		return "", err
	}
	if few {
		return smallOwnerQuery, nil
	}
	return largeOwnerQuery, nil
}

// listAssetsAfterSQL pages an owner's changed assets. idx_assets_owner_update
// serves both the owner and the cursor, so a page is one range walk.
var listAssetsAfterSQL = `SELECT ` + assetSelectColumns + ` FROM assets a
	WHERE a.owner_id = ? AND a.update_id > ?
	ORDER BY a.update_id ASC LIMIT ?`

// ListAssetsAfter streams an owner's changed assets, tombstones included.
func (s *Store) ListAssetsAfter(ownerID, afterUpdateID string, limit int) ([]Asset, error) {
	rows, err := s.reader().Query(listAssetsAfterSQL, ownerID, afterUpdateID, limitOrAll(limit))
	if err != nil {
		return nil, fmt.Errorf("store: list assets after: %w", err)
	}
	assets := make([]Asset, 0, 64)
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list assets after: %w", err)
		}
		assets = append(assets, *a)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list assets after: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list assets after: %w", err)
	}
	return assets, nil
}

// listAssetExifsAfterSQL pages the EXIF stream. It is a package variable so the
// plan test can pin the join order SQLite must use.
//
// The cross join is the pin: SQLite may not reorder it, so the page is a cursor
// walk of idx_asset_exif_update with one primary-key lookup per row. Reversed,
// the same query scans every asset the owner has for each page and sorts the
// matches into a temp B-tree.
var listAssetExifsAfterSQL = `SELECT ` + exifSelectColumns + `
	FROM asset_exif e INDEXED BY idx_asset_exif_update
	CROSS JOIN assets a ON a.id = e.asset_id
	WHERE a.owner_id = ? AND e.update_id > ?
	ORDER BY e.update_id ASC LIMIT ?`

// listAssetExifsAfterSmallOwnerSQL drives from the bounded owner index and
// looks each EXIF row up by its asset primary key. The child update-id sort is
// bounded by smallOwnerAssetLimit assets instead of the global EXIF table.
var listAssetExifsAfterSmallOwnerSQL = `SELECT ` + exifSelectColumns + `
	FROM assets a INDEXED BY idx_assets_owner_update
	CROSS JOIN asset_exif e ON e.asset_id = a.id
	WHERE a.owner_id = ? AND e.update_id > ?
	ORDER BY e.update_id ASC LIMIT ?`

// ListAssetExifsAfter streams an owner's changed EXIF rows.
func (s *Store) ListAssetExifsAfter(ownerID, afterUpdateID string, limit int) ([]AssetExif, error) {
	query, err := s.syncQueryForOwner(ownerID, listAssetExifsAfterSQL, listAssetExifsAfterSmallOwnerSQL)
	if err != nil {
		return nil, fmt.Errorf("store: list exifs after: %w", err)
	}
	rows, err := s.reader().Query(query, ownerID, afterUpdateID, limitOrAll(limit))
	if err != nil {
		return nil, fmt.Errorf("store: list exifs after: %w", err)
	}
	out := make([]AssetExif, 0, 64)
	for rows.Next() {
		ex, err := scanExif(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list exifs after: %w", err)
		}
		out = append(out, *ex)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list exifs after: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list exifs after: %w", err)
	}
	return out, nil
}

// albumAccessSQL restricts album rows to owned or shared albums.
const albumAccessSQL = `(al.owner_id = ? OR EXISTS (
	SELECT 1 FROM album_users au2 WHERE au2.album_id = al.id AND au2.user_id = ?))`

// listAlbumsAfterSQL streams albums visible to a user. idx_albums_update covers
// update_id, which is the cursor and the sort, so a page is one range walk.
var listAlbumsAfterSQL = `SELECT ` + albumSelectColumns + ` FROM albums al
	WHERE al.deleted_at IS NULL AND ` + albumAccessSQL + ` AND al.update_id > ?
	ORDER BY al.update_id ASC`

// ListAlbumsAfter streams albums visible to a user.
func (s *Store) ListAlbumsAfter(userID, afterUpdateID string) ([]Album, error) {
	rows, err := s.reader().Query(listAlbumsAfterSQL, userID, userID, afterUpdateID)
	if err != nil {
		return nil, fmt.Errorf("store: list albums after: %w", err)
	}
	albums := make([]Album, 0, 16)
	for rows.Next() {
		al, err := scanAlbum(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list albums after: %w", err)
		}
		albums = append(albums, *al)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list albums after: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list albums after: %w", err)
	}
	return albums, nil
}

// ListAlbumUsersAfter streams memberships of the albums a user can see.
func (s *Store) ListAlbumUsersAfter(userID, afterUpdateID string) ([]AlbumUser, error) {
	rows, err := s.reader().Query(`SELECT `+albumUserSelectColumns+`
		FROM album_users au JOIN albums al ON al.id = au.album_id
		WHERE al.deleted_at IS NULL AND `+albumAccessSQL+` AND au.update_id > ?
		ORDER BY au.update_id ASC`, userID, userID, afterUpdateID)
	if err != nil {
		return nil, fmt.Errorf("store: list album users after: %w", err)
	}
	out := make([]AlbumUser, 0, 16)
	for rows.Next() {
		au, err := scanAlbumUser(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list album users after: %w", err)
		}
		out = append(out, *au)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list album users after: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list album users after: %w", err)
	}
	return out, nil
}

// listAlbumAssetsAfterSQL pages the album links visible to a user. The cursor
// walk is on album_assets, the small table, and each album is one primary-key
// lookup; the album access test stays a correlated probe of album_users.
var listAlbumAssetsAfterSQL = `SELECT ` + albumAssetSelectColumns + `
	FROM album_assets aa INDEXED BY idx_album_assets_update
	CROSS JOIN albums al ON al.id = aa.album_id
	WHERE al.deleted_at IS NULL AND ` + albumAccessSQL + ` AND aa.update_id > ?
	ORDER BY aa.update_id ASC LIMIT ?`

// ListAlbumAssetsAfter streams album-to-asset links visible to a user.
func (s *Store) ListAlbumAssetsAfter(userID, afterUpdateID string, limit int) ([]AlbumAsset, error) {
	rows, err := s.reader().Query(listAlbumAssetsAfterSQL, userID, userID, afterUpdateID, limitOrAll(limit))
	if err != nil {
		return nil, fmt.Errorf("store: list album assets after: %w", err)
	}
	out := make([]AlbumAsset, 0, 64)
	for rows.Next() {
		aa, err := scanAlbumAsset(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list album assets after: %w", err)
		}
		out = append(out, *aa)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list album assets after: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list album assets after: %w", err)
	}
	return out, nil
}

// AlbumAssetV2 is one album link with the asset payload the v2 stream emits.
// Asset is nil when the row outlived its asset, so a caller can skip the line
// without losing its place in the cursor walk.
type AlbumAssetV2 struct {
	AlbumID  string
	AssetID  string
	Asset    *Asset
	UpdateID string
}

// AlbumAssetExif is one album link with its asset's EXIF row.
type AlbumAssetExif struct {
	AlbumID  string
	AssetID  string
	Exif     *AssetExif
	UpdateID string
}

// syncAssetsByIDsSQL reads the asset rows a page named, by primary key. It is a
// package variable so the plan test can pin the walk: written any other way it
// would scan the library once per page.
var syncAssetsByIDsSQL = `SELECT ` + assetSelectColumns + ` FROM assets a WHERE a.id IN (`

// assetsByIDsUnscoped reads asset rows by primary key, in bounded batches.
//
// It is for a caller that has already proved access another way — album
// membership here — so the rows legitimately belong to another user, which is
// why AssetsByIDs with its owner filter cannot serve it. Only the ids the page
// named are read, so nothing walks the library.
func (s *Store) assetsByIDsUnscoped(ids []string) (map[string]*Asset, error) {
	out := make(map[string]*Asset, len(ids))
	for _, chunk := range chunkStrings(ids, batchChunk) {
		q := syncAssetsByIDsSQL + placeholders(len(chunk)) + `)`
		rows, err := s.reader().Query(q, stringArgs(chunk)...)
		if err != nil {
			return nil, fmt.Errorf("store: sync assets by ids: %w", err)
		}
		for rows.Next() {
			a, err := scanAsset(rows)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("store: scan sync asset: %w", err)
			}
			out[a.ID] = a
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: sync assets by ids: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("store: sync assets by ids: %w", err)
		}
	}
	return out, nil
}

// ListAlbumAssetsV2After pages the album links visible to a user together with
// the asset each one names.
//
// The cursor walk is the album-link page the AlbumToAssetsV1 stream already uses,
// so it stays an index range over album_assets; the asset rows are then read by
// primary key in bounded batches. Reading them through the assets table instead
// would scan the library once per page.
func (s *Store) ListAlbumAssetsV2After(userID, afterUpdateID string, limit int) ([]AlbumAssetV2, error) {
	links, err := s.ListAlbumAssetsAfter(userID, afterUpdateID, limit)
	if err != nil || len(links) == 0 {
		return nil, err
	}
	ids := make([]string, 0, len(links))
	for i := range links {
		ids = append(ids, links[i].AssetID)
	}
	assets, err := s.assetsByIDsUnscoped(ids)
	if err != nil {
		return nil, err
	}
	out := make([]AlbumAssetV2, 0, len(links))
	for i := range links {
		out = append(out, AlbumAssetV2{
			AlbumID:  links[i].AlbumID,
			AssetID:  links[i].AssetID,
			Asset:    assets[links[i].AssetID],
			UpdateID: links[i].UpdateID,
		})
	}
	return out, nil
}

// ListAlbumAssetExifsAfter pages the same links with their asset's EXIF row.
func (s *Store) ListAlbumAssetExifsAfter(userID, afterUpdateID string, limit int) ([]AlbumAssetExif, error) {
	links, err := s.ListAlbumAssetsAfter(userID, afterUpdateID, limit)
	if err != nil || len(links) == 0 {
		return nil, err
	}
	ids := make([]string, 0, len(links))
	for i := range links {
		ids = append(ids, links[i].AssetID)
	}
	exifs, err := s.exifByIDs(ids)
	if err != nil {
		return nil, err
	}
	out := make([]AlbumAssetExif, 0, len(links))
	for i := range links {
		out = append(out, AlbumAssetExif{
			AlbumID:  links[i].AlbumID,
			AssetID:  links[i].AssetID,
			Exif:     exifs[links[i].AssetID],
			UpdateID: links[i].UpdateID,
		})
	}
	return out, nil
}

// listPeopleAfterSQL pages an owner's changed people. idx_people_owner_update
// serves the owner and the cursor order in one range; idx_people_update alone
// would walk every other owner's rows first.
var listPeopleAfterSQL = `SELECT ` + personSelectColumns + ` FROM people p
	WHERE p.owner_id = ? AND p.update_id > ?
	ORDER BY p.update_id ASC LIMIT ?`

// ListPeopleAfter streams an owner's changed people.
func (s *Store) ListPeopleAfter(ownerID, afterUpdateID string) ([]Person, error) {
	return s.ListPeopleAfterLimit(ownerID, afterUpdateID, 0)
}

// ListPeopleAfterLimit pages an owner's changed people. A limit of zero or less
// means no limit.
func (s *Store) ListPeopleAfterLimit(ownerID, afterUpdateID string, limit int) ([]Person, error) {
	rows, err := s.reader().Query(listPeopleAfterSQL, ownerID, afterUpdateID, limitOrAll(limit))
	if err != nil {
		return nil, fmt.Errorf("store: list people after: %w", err)
	}
	people := make([]Person, 0, 32)
	for rows.Next() {
		p, err := scanPerson(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list people after: %w", err)
		}
		people = append(people, *p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list people after: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list people after: %w", err)
	}
	return people, nil
}

// listAssetFacesAfterSQL pages an owner's changed faces. There is no owner
// column index on asset_faces, so the cursor walk of idx_asset_faces_update is
// the only order that stops at the page limit; INDEXED BY keeps the planner on
// it instead of driving from assets, which would visit the whole library.
var listAssetFacesAfterSQL = `SELECT ` + faceSelectColumns + ` FROM asset_faces f
	INDEXED BY idx_asset_faces_update
	WHERE f.owner_id = ? AND f.update_id > ?
	ORDER BY f.update_id ASC LIMIT ?`

// listAssetFacesAfterSmallOwnerSQL is the bounded counterpart for owners with
// few assets. Face ownership follows the asset owner; deleted_at is deliberately
// not filtered because the large-owner sync stream includes soft-deleted faces.
var listAssetFacesAfterSmallOwnerSQL = `SELECT ` + faceSelectColumns + ` FROM assets a
	INDEXED BY idx_assets_owner_update
	CROSS JOIN asset_faces f ON f.asset_id = a.id
	WHERE a.owner_id = ? AND f.owner_id = a.owner_id AND f.update_id > ?
	ORDER BY f.update_id ASC LIMIT ?`

// ListAssetFacesAfter streams an owner's changed faces.
func (s *Store) ListAssetFacesAfter(ownerID, afterUpdateID string, limit int) ([]AssetFace, error) {
	query, err := s.syncQueryForOwner(ownerID, listAssetFacesAfterSQL, listAssetFacesAfterSmallOwnerSQL)
	if err != nil {
		return nil, fmt.Errorf("store: list faces after: %w", err)
	}
	rows, err := s.reader().Query(query, ownerID, afterUpdateID, limitOrAll(limit))
	if err != nil {
		return nil, fmt.Errorf("store: list faces after: %w", err)
	}
	out := make([]AssetFace, 0, 64)
	for rows.Next() {
		f, err := scanFace(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list faces after: %w", err)
		}
		out = append(out, *f)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list faces after: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list faces after: %w", err)
	}
	return out, nil
}

// listSyncDeletesAfterSQL scopes the tombstone read to one owner, which is what
// idx_sync_deletes_owner carries. The type is only in the text when the caller
// asked for one: it is the middle column of that index, so dropping it keeps the
// same range walk and skipping it would walk the whole table.
func listSyncDeletesAfterSQL(withType bool) string {
	where := []string{"owner_id = ?", "update_id > ?"}
	if withType {
		where = append(where, "entity_type = ?")
	}
	return `SELECT entity_type, entity_id, parent_id, owner_id,
			deleted_at, update_id
		FROM sync_deletes WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY update_id ASC`
}

// ListSyncDeletesAfter streams tombstones. An empty entityType means all types.
func (s *Store) ListSyncDeletesAfter(ownerID, entityType, afterUpdateID string) ([]SyncDeleteRecord, error) {
	args := []any{ownerID, afterUpdateID}
	if entityType != "" {
		args = append(args, entityType)
	}
	rows, err := s.reader().Query(listSyncDeletesAfterSQL(entityType != ""), args...)
	if err != nil {
		return nil, fmt.Errorf("store: list sync deletes: %w", err)
	}
	out := make([]SyncDeleteRecord, 0, 32)
	for rows.Next() {
		var (
			rec       SyncDeleteRecord
			deletedAt string
		)
		if err := rows.Scan(&rec.EntityType, &rec.EntityID, &rec.ParentID, &rec.OwnerID,
			&deletedAt, &rec.UpdateID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list sync deletes: %w", err)
		}
		if rec.DeletedAt, err = parseTime(deletedAt); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list sync deletes: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list sync deletes: %w", err)
	}
	return out, nil
}

// memoriesOnThisDaySQL is the MemoriesV1 lookup. The month and day are cut out
// of the stored UTC string rather than derived per row with strftime():
// substr(file_created_at, 6, 5) is the same "MM-DD", and
// idx_assets_owner_vis_del_mmdd is an expression index on exactly that text, so
// the home screen reads one small range instead of scanning the library.
var memoriesOnThisDaySQL = `SELECT ` + assetSelectColumns + ` FROM assets a
	WHERE a.owner_id = ? AND a.visibility = 'timeline' AND a.deleted_at IS NULL
	  AND substr(a.file_created_at, 6, 5) = ?
	ORDER BY a.file_created_at DESC, a.id DESC LIMIT 100`

// ListMemoriesOnThisDay returns "N years ago today" candidates for MemoriesV1.
func (s *Store) ListMemoriesOnThisDay(ownerID string, month, day int) ([]Asset, error) {
	mmdd := fmt.Sprintf("%02d-%02d", month, day)
	rows, err := s.reader().Query(memoriesOnThisDaySQL, ownerID, mmdd)
	if err != nil {
		return nil, fmt.Errorf("store: memories on this day: %w", err)
	}
	assets := make([]Asset, 0, 32)
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: memories on this day: %w", err)
		}
		assets = append(assets, *a)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: memories on this day: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: memories on this day: %w", err)
	}
	if err := s.attachExif(assets); err != nil {
		return nil, err
	}
	return assets, nil
}

func limitOrAll(limit int) int {
	if limit <= 0 {
		return -1
	}
	return limit
}
