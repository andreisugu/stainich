package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Tag is one label an owner can attach to assets. Value is the lowercased name and
// is unique per owner, which is what Immich uses to deduplicate tags.
type Tag struct {
	ID        string    `json:"id"`
	OwnerID   string    `json:"ownerId"`
	Name      string    `json:"name"`
	Value     string    `json:"value"`
	Color     string    `json:"color"`
	ParentID  *string   `json:"parentId"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	UpdateID  string    `json:"updateId"`
}

// tagColumns is a tag row in the order scanTag reads it. The qualified form is
// what a query that joins tag_asset onto tags needs, because unqualified names
// would be ambiguous to the reader even where SQLite resolves them.
var (
	tagColumns           = []string{"id", "owner_id", "name", "value", "color", "parent_id", "created_at", "updated_at", "update_id"}
	tagSelectColumns     = strings.Join(tagColumns, ", ")
	tagJoinSelectColumns = withPrefix("t.", tagColumns)
)

func scanTag(sc rowScanner) (*Tag, error) {
	var (
		t         Tag
		parent    sql.NullString
		createdAt string
		updatedAt string
	)
	if err := sc.Scan(&t.ID, &t.OwnerID, &t.Name, &t.Value, &t.Color, &parent,
		&createdAt, &updatedAt, &t.UpdateID); err != nil {
		return nil, err
	}
	t.ParentID = strPtr(parent)
	var err error
	if t.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, err
	}
	if t.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	return &t, nil
}

// CreateTag inserts one tag. An empty name is rejected and a duplicate name for
// the same owner is an error, so the app cannot create "Holidays" twice.
func (s *Store) CreateTag(ownerID, name, color string, parentID *string) (*Tag, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("store: tag name is required")
	}
	now := time.Now().UTC()
	t := &Tag{
		ID:        NewUUIDv4(),
		OwnerID:   ownerID,
		Name:      name,
		Value:     strings.ToLower(name),
		Color:     color,
		ParentID:  parentID,
		CreatedAt: now,
		UpdatedAt: now,
		UpdateID:  NewUpdateID(),
	}
	if _, err := s.db.Exec(`INSERT INTO tags(`+tagSelectColumns+`) VALUES(?,?,?,?,?,?,?,?,?)`,
		t.ID, t.OwnerID, t.Name, t.Value, t.Color, t.ParentID, ts(t.CreatedAt), ts(t.UpdatedAt), t.UpdateID); err != nil {
		return nil, fmt.Errorf("store: create tag: %w", err)
	}
	return t, nil
}

// ListTags returns an owner's tags in name order.
func (s *Store) ListTags(ownerID string) ([]Tag, error) {
	rows, err := s.reader().Query(`SELECT `+tagSelectColumns+` FROM tags WHERE owner_id = ? ORDER BY name COLLATE NOCASE`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: list tags: %w", err)
	}
	defer rows.Close()
	out := make([]Tag, 0, 8)
	for rows.Next() {
		t, err := scanTag(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list tags: %w", err)
		}
		out = append(out, *t)
	}
	return out, rows.Err()
}

// GetTag returns one owned tag.
func (s *Store) GetTag(ownerID, id string) (*Tag, error) {
	t, err := scanTag(s.reader().QueryRow(
		`SELECT `+tagSelectColumns+` FROM tags WHERE id = ? AND owner_id = ?`, id, ownerID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get tag: %w", err)
	}
	return t, nil
}

// UpdateTag renames and/or recolours a tag. Passing nil leaves a field alone.
func (s *Store) UpdateTag(ownerID, id string, name, color *string) (*Tag, error) {
	tag, err := s.GetTag(ownerID, id)
	if err != nil {
		return nil, err
	}
	if name != nil {
		trimmed := strings.TrimSpace(*name)
		if trimmed == "" {
			return nil, errors.New("store: tag name is required")
		}
		tag.Name = trimmed
		tag.Value = strings.ToLower(trimmed)
	}
	if color != nil {
		tag.Color = *color
	}
	tag.UpdatedAt = time.Now().UTC()
	tag.UpdateID = NewUpdateID()
	if _, err := s.db.Exec(`UPDATE tags SET name = ?, value = ?, color = ?, updated_at = ?, update_id = ?
		WHERE id = ? AND owner_id = ?`,
		tag.Name, tag.Value, tag.Color, ts(tag.UpdatedAt), tag.UpdateID, id, ownerID); err != nil {
		return nil, fmt.Errorf("store: update tag: %w", err)
	}
	return tag, nil
}

// DeleteTag removes a tag and its links; the assets themselves are untouched.
func (s *Store) DeleteTag(ownerID, id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: delete tag: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM tags WHERE id = ? AND owner_id = ?`, id, ownerID)
	if err != nil {
		return fmt.Errorf("store: delete tag: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: delete tag: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec(`DELETE FROM tag_asset WHERE tag_id = ?`, id); err != nil {
		return fmt.Errorf("store: delete tag links: %w", err)
	}
	return tx.Commit()
}

// TagAssets links assets to a tag and returns how many links were new, so a
// repeated request reports 0 instead of failing.
func (s *Store) TagAssets(ownerID, tagID string, assetIDs []string) (int, error) {
	if _, err := s.GetTag(ownerID, tagID); err != nil {
		return 0, err
	}
	added := 0
	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("store: tag assets: %w", err)
	}
	defer tx.Rollback()
	for _, assetID := range assetIDs {
		assetID = strings.TrimSpace(assetID)
		if assetID == "" {
			continue
		}
		var owned int
		err := tx.QueryRow(`SELECT 1 FROM assets WHERE id = ? AND owner_id = ?`, assetID, ownerID).Scan(&owned)
		if errors.Is(err, sql.ErrNoRows) {
			continue // someone else's asset, or gone: skip rather than fail the batch
		}
		if err != nil {
			return 0, fmt.Errorf("store: tag asset lookup: %w", err)
		}
		res, err := tx.Exec(`INSERT INTO tag_asset(tag_id, asset_id) VALUES(?, ?)
			ON CONFLICT DO NOTHING`, tagID, assetID)
		if err != nil {
			return 0, fmt.Errorf("store: tag asset: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			added += int(n)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: tag assets commit: %w", err)
	}
	return added, nil
}

// UntagAssets removes asset links and returns how many were removed.
func (s *Store) UntagAssets(ownerID, tagID string, assetIDs []string) (int, error) {
	if _, err := s.GetTag(ownerID, tagID); err != nil {
		return 0, err
	}
	removed := 0
	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("store: untag assets: %w", err)
	}
	defer tx.Rollback()
	for _, assetID := range assetIDs {
		assetID = strings.TrimSpace(assetID)
		if assetID == "" {
			continue
		}
		res, err := tx.Exec(`DELETE FROM tag_asset WHERE tag_id = ? AND asset_id = ?`, tagID, assetID)
		if err != nil {
			return 0, fmt.Errorf("store: untag asset: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			removed += int(n)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: untag assets commit: %w", err)
	}
	return removed, nil
}

// AssetsForTag lists the asset ids carrying a tag, so a caller can render or
// verify the links.
func (s *Store) AssetsForTag(ownerID, tagID string) ([]string, error) {
	if _, err := s.GetTag(ownerID, tagID); err != nil {
		return nil, err
	}
	rows, err := s.reader().Query(`SELECT asset_id FROM tag_asset WHERE tag_id = ? ORDER BY asset_id`, tagID)
	if err != nil {
		return nil, fmt.Errorf("store: assets for tag: %w", err)
	}
	defer rows.Close()
	out := make([]string, 0, 16)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: assets for tag: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// bulkTagChunk bounds the two id lists of one bulk untag statement. tag_asset is
// keyed by (tag_id, asset_id), so a chunk of each stays inside a bounded number
// of bound parameters and still deletes whole ranges of the key.
const bulkTagChunk = 100

// BulkUntagAssets removes the links named by a set of tags and a set of assets
// in one transaction and returns how many links were actually removed. It is
// DELETE /api/tags/assets, where a missing link is not an error: the client
// sends the labels it took off a selection, and sending the same request twice
// has to report 0 the second time rather than fail.
//
// Every tag id has to belong to ownerID, or the request would be a way to strip
// links off somebody else's tags by guessing ids. One unknown or foreign tag
// fails the batch with ErrNotFound and nothing is deleted.
func (s *Store) BulkUntagAssets(ownerID string, tagIDs, assetIDs []string) (int, error) {
	tags := uniqueStrings(tagIDs)
	assets := uniqueStrings(assetIDs)
	if len(tags) == 0 || len(assets) == 0 {
		return 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("store: bulk untag assets: %w", err)
	}
	defer tx.Rollback()
	// id is the primary key of tags, so the count equals len(tags) only when
	// every id in the request is a tag this owner has.
	owned := 0
	for _, chunk := range chunkRows(tags, batchChunk) {
		args := append([]any{ownerID}, stringArgs(chunk)...)
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM tags
			WHERE owner_id = ? AND id IN (`+placeholders(len(chunk))+`)`, args...).Scan(&n); err != nil {
			return 0, fmt.Errorf("store: bulk untag tag lookup: %w", err)
		}
		owned += n
	}
	if owned != len(tags) {
		return 0, ErrNotFound
	}
	removed := 0
	for _, tagChunk := range chunkRows(tags, bulkTagChunk) {
		for _, assetChunk := range chunkRows(assets, bulkTagChunk) {
			res, err := tx.Exec(`DELETE FROM tag_asset
				WHERE tag_id IN (`+placeholders(len(tagChunk))+`)
				  AND asset_id IN (`+placeholders(len(assetChunk))+`)`,
				append(stringArgs(tagChunk), stringArgs(assetChunk)...)...)
			if err != nil {
				return 0, fmt.Errorf("store: bulk untag assets: %w", err)
			}
			if n, err := res.RowsAffected(); err == nil {
				removed += int(n)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: bulk untag assets commit: %w", err)
	}
	return removed, nil
}

// TagsForAssets returns the tags each of assetIDs carries, keyed by asset id, so
// a caller holding a selection can label it in one pass. It is POST
// /api/tags/assets/search, which otherwise costs a query per asset.
//
// Only this owner's tags are selected: an asset shared into an album may carry
// labels from another account, and those must not surface here. Order is by
// tag value inside each asset, matching ListTags, and an asset with no tag is
// simply absent from the map.
func (s *Store) TagsForAssets(ownerID string, assetIDs []string) (map[string][]Tag, error) {
	ids := uniqueStrings(assetIDs)
	out := make(map[string][]Tag, len(ids))
	for _, chunk := range chunkRows(ids, batchChunk) {
		args := append([]any{ownerID}, stringArgs(chunk)...)
		rows, err := s.reader().Query(`SELECT ta.asset_id, `+tagJoinSelectColumns+`
			FROM tag_asset ta JOIN tags t ON t.id = ta.tag_id
			WHERE t.owner_id = ? AND ta.asset_id IN (`+placeholders(len(chunk))+`)
			ORDER BY t.value ASC`, args...)
		if err != nil {
			return nil, fmt.Errorf("store: tags for assets: %w", err)
		}
		for rows.Next() {
			var (
				assetID   string
				t         Tag
				parent    sql.NullString
				createdAt string
				updatedAt string
			)
			if err := rows.Scan(&assetID, &t.ID, &t.OwnerID, &t.Name, &t.Value, &t.Color,
				&parent, &createdAt, &updatedAt, &t.UpdateID); err != nil {
				rows.Close()
				return nil, fmt.Errorf("store: tags for assets: %w", err)
			}
			t.ParentID = strPtr(parent)
			if t.CreatedAt, err = parseTime(createdAt); err != nil {
				rows.Close()
				return nil, err
			}
			if t.UpdatedAt, err = parseTime(updatedAt); err != nil {
				rows.Close()
				return nil, err
			}
			out[assetID] = append(out[assetID], t)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: tags for assets: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// FindTagByValue looks a tag up by its lowercased value, which PUT /tags needs to
// reuse an existing tag instead of failing on the unique index.
func (s *Store) FindTagByValue(ownerID, value string) (*Tag, error) {
	t, err := scanTag(s.reader().QueryRow(
		`SELECT `+tagSelectColumns+` FROM tags WHERE owner_id = ? AND value = ?`, ownerID, value))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: find tag: %w", err)
	}
	return t, nil
}
