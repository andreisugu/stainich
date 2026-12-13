package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

var sharedLinkColumns = []string{
	"id", "key", "user_id", "type", "album_id", "description", "password",
	"expires_at", "allow_upload", "allow_download", "show_metadata", "slug", "created_at",
}

var sharedLinkSelectColumns = withPrefix("sl.", sharedLinkColumns)

func scanSharedLink(sc rowScanner) (*SharedLink, error) {
	var (
		sl          SharedLink
		albumID     sql.NullString
		expiresAt   sql.NullString
		allowUpload int
		allowDown   int
		showMeta    int
		slug        sql.NullString
		createdAt   string
	)
	if err := sc.Scan(&sl.ID, &sl.Key, &sl.UserID, &sl.Type, &albumID,
		&sl.Description, &sl.Password, &expiresAt, &allowUpload, &allowDown,
		&showMeta, &slug, &createdAt); err != nil {
		return nil, err
	}
	sl.Slug = strPtr(slug)
	sl.AlbumID = strPtr(albumID)
	sl.AllowUpload = i2b(allowUpload)
	sl.AllowDownload = i2b(allowDown)
	sl.ShowMetadata = i2b(showMeta)
	var err error
	if sl.ExpiresAt, err = nullTime(expiresAt); err != nil {
		return nil, err
	}
	if sl.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, err
	}
	return &sl, nil
}

// CreateSharedLink stores a public share link and its explicit asset list.
func (s *Store) CreateSharedLink(sl *SharedLink) error {
	if sl == nil {
		return errors.New("store: nil shared link")
	}
	if sl.UserID == "" {
		return errors.New("store: shared link requires a user")
	}
	now := time.Now().UTC()
	if sl.ID == "" {
		sl.ID = NewUUIDv4()
	}
	if sl.Type == "" {
		sl.Type = "INDIVIDUAL"
	}
	if sl.Key == "" {
		key, err := s.uniqueSharedLinkKey()
		if err != nil {
			return err
		}
		sl.Key = key
	}
	if sl.CreatedAt.IsZero() {
		sl.CreatedAt = now
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: create shared link: %w", err)
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO shared_links (id, "key", user_id, type, album_id,
			description, password, expires_at, allow_upload, allow_download,
			show_metadata, slug, created_at)
		VALUES (`+placeholders(len(sharedLinkColumns))+`)`,
		sl.ID, sl.Key, sl.UserID, sl.Type, nullStr(sl.AlbumID), sl.Description,
		sl.Password, tsPtr(sl.ExpiresAt), b2i(sl.AllowUpload),
		b2i(sl.AllowDownload), b2i(sl.ShowMetadata), nullStr(sl.Slug), ts(sl.CreatedAt))
	if err != nil {
		return fmt.Errorf("store: create shared link: %w", err)
	}
	for _, assetID := range sl.AssetIDs {
		if assetID == "" {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO shared_link_assets (shared_link_id, asset_id)
			VALUES(?, ?) ON CONFLICT(shared_link_id, asset_id) DO NOTHING`,
			sl.ID, assetID); err != nil {
			return fmt.Errorf("store: shared link asset: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: create shared link: %w", err)
	}
	return nil
}

func (s *Store) uniqueSharedLinkKey() (string, error) {
	for attempt := 0; attempt < 5; attempt++ {
		key, err := randomToken(16)
		if err != nil {
			return "", err
		}
		var n int
		if err := s.reader().QueryRow(`SELECT COUNT(*) FROM shared_links WHERE "key" = ?`, key).
			Scan(&n); err != nil {
			return "", fmt.Errorf("store: shared link key: %w", err)
		}
		if n == 0 {
			return key, nil
		}
	}
	return "", errors.New("store: could not allocate a unique shared link key")
}

// GetSharedLinkByID loads a shared link by primary key.
func (s *Store) GetSharedLinkByID(id string) (*SharedLink, error) {
	row := s.reader().QueryRow(`SELECT `+sharedLinkSelectColumns+` FROM shared_links sl
		WHERE sl.id = ?`, id)
	sl, err := scanSharedLink(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get shared link %q: %w", id, err)
	}
	if err := s.loadSharedLinkAssets([]*SharedLink{sl}); err != nil {
		return nil, err
	}
	return sl, nil
}

// GetSharedLinkByKey loads a shared link by its public key.
func (s *Store) GetSharedLinkByKey(key string) (*SharedLink, error) {
	if key == "" {
		return nil, ErrNotFound
	}
	row := s.reader().QueryRow(`SELECT `+sharedLinkSelectColumns+` FROM shared_links sl
		WHERE sl."key" = ?`, key)
	sl, err := scanSharedLink(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get shared link by key: %w", err)
	}
	if err := s.loadSharedLinkAssets([]*SharedLink{sl}); err != nil {
		return nil, err
	}
	return sl, nil
}

// GetSharedLinkByKeyMeta loads a shared link by its public key without its asset
// list, leaving SharedLink.AssetIDs empty.
//
// A shared link answers most requests with its own columns: the type, album,
// password, expiry and download flags. Filling AssetIDs as well made the public
// route read every link row of the link's list — a link to a whole album holds
// one row per asset — to decide whether one asset belongs to it, which
// SharedLinkContainsAsset answers from the primary key. Callers that need the
// list use GetSharedLinkByKey or ListSharedLinkAssetIDs.
func (s *Store) GetSharedLinkByKeyMeta(key string) (*SharedLink, error) {
	if key == "" {
		return nil, ErrNotFound
	}
	row := s.reader().QueryRow(`SELECT `+sharedLinkSelectColumns+` FROM shared_links sl
		WHERE sl."key" = ?`, key)
	sl, err := scanSharedLink(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get shared link by key: %w", err)
	}
	return sl, nil
}

// ListSharedLinkAssetIDs returns the asset ids a link carries, in id order.
func (s *Store) ListSharedLinkAssetIDs(linkID string) ([]string, error) {
	if linkID == "" {
		return nil, nil
	}
	rows, err := s.reader().Query(`SELECT asset_id FROM shared_link_assets
		WHERE shared_link_id = ? ORDER BY asset_id ASC`, linkID)
	if err != nil {
		return nil, fmt.Errorf("store: shared link assets: %w", err)
	}
	defer rows.Close()
	ids := make([]string, 0, 64)
	for rows.Next() {
		var assetID string
		if err := rows.Scan(&assetID); err != nil {
			return nil, fmt.Errorf("store: shared link assets: %w", err)
		}
		ids = append(ids, assetID)
	}
	return ids, rows.Err()
}

// SharedLinkContainsAsset reports whether a link carries one asset. The
// (shared_link_id, asset_id) primary key answers it with a single seek, so a
// public request for one asset never loads the link's whole list.
func (s *Store) SharedLinkContainsAsset(linkID, assetID string) (bool, error) {
	if linkID == "" || assetID == "" {
		return false, nil
	}
	var one int
	err := s.reader().QueryRow(`SELECT 1 FROM shared_link_assets
		WHERE shared_link_id = ? AND asset_id = ? LIMIT 1`, linkID, assetID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: shared link contains asset: %w", err)
	}
	return true, nil
}

// ListSharedLinks returns a user's links, newest first.
func (s *Store) ListSharedLinks(userID string) ([]SharedLink, error) {
	rows, err := s.reader().Query(`SELECT `+sharedLinkSelectColumns+` FROM shared_links sl
		WHERE sl.user_id = ? ORDER BY sl.created_at DESC, sl.id DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("store: list shared links: %w", err)
	}
	links := make([]SharedLink, 0, 8)
	for rows.Next() {
		sl, err := scanSharedLink(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list shared links: %w", err)
		}
		links = append(links, *sl)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list shared links: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list shared links: %w", err)
	}
	ptrs := make([]*SharedLink, len(links))
	for i := range links {
		ptrs[i] = &links[i]
	}
	if err := s.loadSharedLinkAssets(ptrs); err != nil {
		return nil, err
	}
	return links, nil
}

// loadSharedLinkAssets fills AssetIDs after the parent rows are closed.
func (s *Store) loadSharedLinkAssets(links []*SharedLink) error {
	if len(links) == 0 {
		return nil
	}
	byID := make(map[string]*SharedLink, len(links))
	ids := make([]string, 0, len(links))
	for _, sl := range links {
		byID[sl.ID] = sl
		ids = append(ids, sl.ID)
	}
	for start := 0; start < len(ids); start += 200 {
		end := start + 200
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		q := `SELECT shared_link_id, asset_id FROM shared_link_assets
			WHERE shared_link_id IN (` + placeholders(len(chunk)) + `)
			ORDER BY asset_id ASC`
		rows, err := s.reader().Query(q, stringArgs(chunk)...)
		if err != nil {
			return fmt.Errorf("store: shared link assets: %w", err)
		}
		for rows.Next() {
			var linkID, assetID string
			if err := rows.Scan(&linkID, &assetID); err != nil {
				rows.Close()
				return fmt.Errorf("store: shared link assets: %w", err)
			}
			if sl, ok := byID[linkID]; ok {
				sl.AssetIDs = append(sl.AssetIDs, assetID)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("store: shared link assets: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("store: shared link assets: %w", err)
		}
	}
	return nil
}

// DeleteSharedLink removes a link and its asset list.
func (s *Store) DeleteSharedLink(userID, id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: delete shared link: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM shared_link_assets WHERE shared_link_id = ?`, id); err != nil {
		return fmt.Errorf("store: delete shared link assets: %w", err)
	}
	res, err := tx.Exec(`DELETE FROM shared_links WHERE user_id = ? AND id = ?`, userID, id)
	if err != nil {
		return fmt.Errorf("store: delete shared link: %w", err)
	}
	if err := s.requireAffected(res, "shared link", id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: delete shared link: %w", err)
	}
	return nil
}

// SharedLinkUpdate carries the editable fields of a link. A nil field is left
// alone, so an edit can send one key; ClearExpiry drops the date rather than
// leaving the old one in place.
type SharedLinkUpdate struct {
	Description   *string
	Password      *string
	ExpiresAt     *time.Time
	ClearExpiry   bool
	AllowUpload   *bool
	AllowDownload *bool
	ShowMetadata  *bool
	Slug          *string
}

// ownedSharedLink resolves a link for an owner, reporting ErrNotFound for
// somebody else's so a stray id is indistinguishable from a missing one.
func (s *Store) ownedSharedLink(userID, id string) (*SharedLink, error) {
	link, err := s.GetSharedLinkByID(id)
	if err != nil {
		return nil, err
	}
	if link.UserID != userID {
		return nil, ErrNotFound
	}
	return link, nil
}

// UpdateSharedLink applies an edit and returns the link as stored.
func (s *Store) UpdateSharedLink(userID, id string, update SharedLinkUpdate) (*SharedLink, error) {
	link, err := s.ownedSharedLink(userID, id)
	if err != nil {
		return nil, err
	}
	if update.Description != nil {
		link.Description = *update.Description
	}
	if update.Password != nil {
		link.Password = *update.Password
	}
	if update.ClearExpiry {
		link.ExpiresAt = nil
	} else if update.ExpiresAt != nil {
		link.ExpiresAt = update.ExpiresAt
	}
	if update.AllowUpload != nil {
		link.AllowUpload = *update.AllowUpload
	}
	if update.AllowDownload != nil {
		link.AllowDownload = *update.AllowDownload
	}
	if update.ShowMetadata != nil {
		link.ShowMetadata = *update.ShowMetadata
	}
	if update.Slug != nil {
		if trimmed := strings.TrimSpace(*update.Slug); trimmed == "" {
			link.Slug = nil
		} else {
			link.Slug = &trimmed
		}
	}
	if _, err := s.db.Exec(`UPDATE shared_links SET description = ?, password = ?, expires_at = ?,
		allow_upload = ?, allow_download = ?, show_metadata = ?, slug = ? WHERE id = ?`,
		link.Description, link.Password, tsPtr(link.ExpiresAt),
		b2i(link.AllowUpload), b2i(link.AllowDownload), b2i(link.ShowMetadata), nullStr(link.Slug), id); err != nil {
		return nil, fmt.Errorf("store: update shared link: %w", err)
	}
	return s.GetSharedLinkByID(id)
}

// AddSharedLinkAssets links assets the owner actually has, skipping the rest so a
// stale id in a batch cannot fail the whole edit.
func (s *Store) AddSharedLinkAssets(userID, id string, assetIDs []string) (*SharedLink, error) {
	if _, err := s.ownedSharedLink(userID, id); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: add shared link assets: %w", err)
	}
	defer tx.Rollback()
	for _, assetID := range assetIDs {
		assetID = strings.TrimSpace(assetID)
		if assetID == "" {
			continue
		}
		var owned int
		err := tx.QueryRow(`SELECT 1 FROM assets WHERE id = ? AND owner_id = ?`, assetID, userID).Scan(&owned)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("store: shared link asset lookup: %w", err)
		}
		if _, err := tx.Exec(`INSERT INTO shared_link_assets(shared_link_id, asset_id)
			VALUES(?, ?) ON CONFLICT(shared_link_id, asset_id) DO NOTHING`, id, assetID); err != nil {
			return nil, fmt.Errorf("store: add shared link asset: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: add shared link assets commit: %w", err)
	}
	return s.GetSharedLinkByID(id)
}

// RemoveSharedLinkAssets unlinks assets. Removing something that is not there is
// not an error, so a double tap on a phone is harmless.
func (s *Store) RemoveSharedLinkAssets(userID, id string, assetIDs []string) (*SharedLink, error) {
	if _, err := s.ownedSharedLink(userID, id); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: remove shared link assets: %w", err)
	}
	defer tx.Rollback()
	for _, assetID := range assetIDs {
		assetID = strings.TrimSpace(assetID)
		if assetID == "" {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM shared_link_assets WHERE shared_link_id = ? AND asset_id = ?`,
			id, assetID); err != nil {
			return nil, fmt.Errorf("store: remove shared link asset: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: remove shared link assets commit: %w", err)
	}
	return s.GetSharedLinkByID(id)
}
