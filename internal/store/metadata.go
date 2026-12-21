package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// AssetMetadata is one key-value pair the app attaches to an asset. Value is a
// JSON object, kept as text so it comes back byte for byte as it was sent.
type AssetMetadata struct {
	AssetID   string          `json:"assetId"`
	Key       string          `json:"key"`
	Value     json.RawMessage `json:"value"`
	UpdatedAt time.Time       `json:"updatedAt"`
	UpdateID  string          `json:"-"`
}

// AssetMetadataUpsert is one pair to write. AssetID is set by the bulk endpoint
// and by the single-asset handler, which knows its asset from the path.
type AssetMetadataUpsert struct {
	AssetID string
	Key     string
	Value   json.RawMessage
}

// AssetMetadataDelete names one pair to remove.
type AssetMetadataDelete struct {
	AssetID string
	Key     string
}

const assetMetadataSelectColumns = `asset_id, key, value, updated_at, update_id`

func scanAssetMetadata(sc rowScanner) (*AssetMetadata, error) {
	var (
		m       AssetMetadata
		value   string
		updated string
	)
	if err := sc.Scan(&m.AssetID, &m.Key, &value, &updated, &m.UpdateID); err != nil {
		return nil, err
	}
	m.Value = json.RawMessage(value)
	parsed, err := parseTime(updated)
	if err != nil {
		return nil, err
	}
	m.UpdatedAt = parsed
	return &m, nil
}

// requireOwnedAsset reports ErrNotFound when an asset is gone or belongs to
// somebody else, so a stray id cannot be distinguished from another user's.
func (s *Store) requireOwnedAsset(ownerID, assetID string) error {
	var one int
	err := s.reader().QueryRow(`SELECT 1 FROM assets WHERE id = ? AND owner_id = ?`, assetID, ownerID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: asset lookup: %w", err)
	}
	return nil
}

// GetAssetMetadata returns every pair on one asset, ordered by key.
func (s *Store) GetAssetMetadata(ownerID, assetID string) ([]AssetMetadata, error) {
	if err := s.requireOwnedAsset(ownerID, assetID); err != nil {
		return nil, err
	}
	rows, err := s.reader().Query(`SELECT `+assetMetadataSelectColumns+` FROM asset_metadata
		WHERE asset_id = ? ORDER BY key`, assetID)
	if err != nil {
		return nil, fmt.Errorf("store: list asset metadata: %w", err)
	}
	out := make([]AssetMetadata, 0, 4)
	for rows.Next() {
		item, err := scanAssetMetadata(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: scan asset metadata: %w", err)
		}
		out = append(out, *item)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list asset metadata: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list asset metadata: %w", err)
	}
	return out, nil
}

// GetAssetMetadataByKey returns one pair, or ErrNotFound when the key is not set.
func (s *Store) GetAssetMetadataByKey(ownerID, assetID, key string) (*AssetMetadata, error) {
	if err := s.requireOwnedAsset(ownerID, assetID); err != nil {
		return nil, err
	}
	item, err := scanAssetMetadata(s.reader().QueryRow(
		`SELECT `+assetMetadataSelectColumns+` FROM asset_metadata WHERE asset_id = ? AND key = ?`,
		assetID, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get asset metadata %q: %w", key, err)
	}
	return item, nil
}

// UpsertAssetMetadata writes pairs on one asset and returns them as stored, so
// the caller answers with what was written instead of re-reading it.
func (s *Store) UpsertAssetMetadata(ownerID string, items []AssetMetadataUpsert) ([]AssetMetadata, error) {
	if err := s.requireOwnedAssets(ownerID, items); err != nil {
		return nil, err
	}
	return s.upsertAssetMetadata(items)
}

// UpsertBulkAssetMetadata is the same write for pairs that name their own assets.
func (s *Store) UpsertBulkAssetMetadata(ownerID string, items []AssetMetadataUpsert) ([]AssetMetadata, error) {
	if err := s.requireOwnedAssets(ownerID, items); err != nil {
		return nil, err
	}
	return s.upsertAssetMetadata(items)
}

func (s *Store) requireOwnedAssets(ownerID string, items []AssetMetadataUpsert) error {
	checked := make(map[string]bool, len(items))
	for _, item := range items {
		if checked[item.AssetID] {
			continue
		}
		checked[item.AssetID] = true
		if err := s.requireOwnedAsset(ownerID, item.AssetID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) upsertAssetMetadata(items []AssetMetadataUpsert) ([]AssetMetadata, error) {
	if len(items) == 0 {
		return []AssetMetadata{}, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: upsert asset metadata: %w", err)
	}
	defer tx.Rollback()
	now := time.Now().UTC()
	out := make([]AssetMetadata, 0, len(items))
	for _, item := range items {
		updateID := NewUpdateID()
		if _, err := tx.Exec(`INSERT INTO asset_metadata(asset_id, key, value, update_id, updated_at)
			VALUES(?, ?, ?, ?, ?)
			ON CONFLICT(asset_id, key) DO UPDATE SET
				value = excluded.value,
				update_id = excluded.update_id,
				updated_at = excluded.updated_at`,
			item.AssetID, item.Key, string(item.Value), updateID, ts(now)); err != nil {
			return nil, fmt.Errorf("store: upsert asset metadata %q: %w", item.Key, err)
		}
		out = append(out, AssetMetadata{
			AssetID:   item.AssetID,
			Key:       item.Key,
			Value:     item.Value,
			UpdateID:  updateID,
			UpdatedAt: now,
		})
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: upsert asset metadata commit: %w", err)
	}
	return out, nil
}

// DeleteAssetMetadataByKey removes one pair. Removing a pair that is not there is
// not an error: the app retries deletes freely.
func (s *Store) DeleteAssetMetadataByKey(ownerID, assetID, key string) error {
	if err := s.requireOwnedAsset(ownerID, assetID); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM asset_metadata WHERE asset_id = ? AND key = ?`, assetID, key); err != nil {
		return fmt.Errorf("store: delete asset metadata %q: %w", key, err)
	}
	return s.recordAssetMetadataDelete(ownerID, assetID, key)
}

// recordAssetMetadataDelete leaves a tombstone so other devices drop the pair too.
func (s *Store) recordAssetMetadataDelete(ownerID, assetID, key string) error {
	if _, err := s.db.Exec(`INSERT INTO sync_deletes(entity_type, entity_id, parent_id, owner_id,
		deleted_at, update_id) VALUES('AssetMetadataDeleteV1', ?, ?, ?, ?, ?)
		ON CONFLICT(entity_type, entity_id, parent_id) DO UPDATE SET
			deleted_at = excluded.deleted_at, update_id = excluded.update_id`,
		assetID, key, ownerID, ts(time.Now().UTC()), NewUpdateID()); err != nil {
		return fmt.Errorf("store: asset metadata delete tombstone: %w", err)
	}
	return nil
}

// DeleteBulkAssetMetadata removes many pairs in one transaction.
func (s *Store) DeleteBulkAssetMetadata(ownerID string, items []AssetMetadataDelete) error {
	checked := make(map[string]bool, len(items))
	for _, item := range items {
		if checked[item.AssetID] {
			continue
		}
		checked[item.AssetID] = true
		if err := s.requireOwnedAsset(ownerID, item.AssetID); err != nil {
			return err
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: delete asset metadata: %w", err)
	}
	defer tx.Rollback()
	for _, item := range items {
		if _, err := tx.Exec(`DELETE FROM asset_metadata WHERE asset_id = ? AND key = ?`,
			item.AssetID, item.Key); err != nil {
			return fmt.Errorf("store: delete asset metadata %q: %w", item.Key, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: delete asset metadata commit: %w", err)
	}
	return nil
}

// listAssetMetadataAfterSQL walks idx_asset_metadata_update from the cursor and
// checks the owner on the asset it lands on, so each page costs the changed
// pairs plus one primary-key lookup each. Driving from assets instead scanned
// every asset the owner has, then sorted the matches in a temp B-tree.
func listAssetMetadataAfterSQL() string {
	return `SELECT m.asset_id, m.key, m.value, m.updated_at, m.update_id
		FROM asset_metadata m INDEXED BY idx_asset_metadata_update
		CROSS JOIN assets a ON a.id = m.asset_id
		WHERE a.owner_id = ? AND m.update_id > ?
		ORDER BY m.update_id LIMIT ?`
}

// listAssetMetadataAfterSmallOwnerSQL preserves the metadata cursor order and
// key column while driving from the bounded owner asset index.
var listAssetMetadataAfterSmallOwnerSQL = `SELECT m.asset_id, m.key, m.value, m.updated_at, m.update_id
	FROM assets a INDEXED BY idx_assets_owner_update
	CROSS JOIN asset_metadata m ON m.asset_id = a.id
	WHERE a.owner_id = ? AND m.update_id > ?
	ORDER BY m.update_id LIMIT ?`

// ListAssetMetadataAfter returns the pairs written after the checkpoint.
func (s *Store) ListAssetMetadataAfter(ownerID, afterUpdateID string, limit int) ([]AssetMetadata, error) {
	query, err := s.syncQueryForOwner(ownerID, listAssetMetadataAfterSQL(), listAssetMetadataAfterSmallOwnerSQL)
	if err != nil {
		return nil, fmt.Errorf("store: list asset metadata after: %w", err)
	}
	rows, err := s.reader().Query(query, ownerID, afterUpdateID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list asset metadata after: %w", err)
	}
	defer rows.Close()
	out := make([]AssetMetadata, 0, limit)
	for rows.Next() {
		item, err := scanAssetMetadata(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan asset metadata: %w", err)
		}
		out = append(out, *item)
	}
	return out, rows.Err()
}
