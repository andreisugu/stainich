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

// ListAssetsAfter streams an owner's changed assets, tombstones included.
func (s *Store) ListAssetsAfter(ownerID, afterUpdateID string, limit int) ([]Asset, error) {
	rows, err := s.reader().Query(`SELECT `+assetSelectColumns+` FROM assets a
		WHERE a.owner_id = ? AND a.update_id > ?
		ORDER BY a.update_id ASC LIMIT ?`, ownerID, afterUpdateID, limitOrAll(limit))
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
var listAssetExifsAfterSQL = `SELECT ` + exifSelectColumns + `
	FROM asset_exif e INDEXED BY idx_asset_exif_update
	JOIN assets a ON a.id = e.asset_id
	WHERE a.owner_id = ? AND e.update_id > ?
	ORDER BY e.update_id ASC LIMIT ?`

// ListAssetExifsAfter streams an owner's changed EXIF rows.
func (s *Store) ListAssetExifsAfter(ownerID, afterUpdateID string, limit int) ([]AssetExif, error) {
	rows, err := s.reader().Query(listAssetExifsAfterSQL, ownerID, afterUpdateID, limitOrAll(limit))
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

// ListAlbumsAfter streams albums visible to a user.
func (s *Store) ListAlbumsAfter(userID, afterUpdateID string) ([]Album, error) {
	rows, err := s.reader().Query(`SELECT `+albumSelectColumns+` FROM albums al
		WHERE al.deleted_at IS NULL AND `+albumAccessSQL+` AND al.update_id > ?
		ORDER BY al.update_id ASC`, userID, userID, afterUpdateID)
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

// ListAlbumAssetsAfter streams album-to-asset links visible to a user.
func (s *Store) ListAlbumAssetsAfter(userID, afterUpdateID string, limit int) ([]AlbumAsset, error) {
	rows, err := s.reader().Query(`SELECT `+albumAssetSelectColumns+`
		FROM album_assets aa JOIN albums al ON al.id = aa.album_id
		WHERE al.deleted_at IS NULL AND `+albumAccessSQL+` AND aa.update_id > ?
		ORDER BY aa.update_id ASC LIMIT ?`, userID, userID, afterUpdateID, limitOrAll(limit))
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

// ListAssetFacesAfter streams an owner's changed faces.
func (s *Store) ListAssetFacesAfter(ownerID, afterUpdateID string, limit int) ([]AssetFace, error) {
	rows, err := s.reader().Query(`SELECT `+faceSelectColumns+` FROM asset_faces f
		WHERE f.owner_id = ? AND f.update_id > ?
		ORDER BY f.update_id ASC LIMIT ?`, ownerID, afterUpdateID, limitOrAll(limit))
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

// ListSyncDeletesAfter streams tombstones. An empty entityType means all types.
func (s *Store) ListSyncDeletesAfter(ownerID, entityType, afterUpdateID string) ([]SyncDeleteRecord, error) {
	where := []string{"owner_id = ?", "update_id > ?"}
	args := []any{ownerID, afterUpdateID}
	if entityType != "" {
		where = append(where, "entity_type = ?")
		args = append(args, entityType)
	}
	rows, err := s.reader().Query(`SELECT entity_type, entity_id, parent_id, owner_id,
			deleted_at, update_id
		FROM sync_deletes WHERE `+strings.Join(where, " AND ")+`
		ORDER BY update_id ASC`, args...)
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
