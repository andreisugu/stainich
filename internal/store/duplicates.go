package store

import (
	"fmt"
	"strings"
)

// DuplicateGroup is one set of assets sharing a checksum, which is how Immich
// groups duplicates. SuggestedKeep is the oldest asset, the usual safe choice.
type DuplicateGroup struct {
	DuplicateID      string   `json:"duplicateId"`
	AssetIDs         []string `json:"assetIds"`
	SuggestedKeepIDs []string `json:"suggestedKeepAssetIds"`
}

// DuplicateGroups finds checksums that appear more than once for an owner. It
// caps the number of groups so a pathological library cannot make this endpoint
// expensive: duplicates are reviewed by hand, nobody scrolls past a hundred.
func (s *Store) DuplicateGroups(ownerID string, limit int) ([]DuplicateGroup, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	// The predicate matches idx_assets_checksum_unique exactly (owner_id,
	// checksum, WHERE checksum != '' AND deleted_at IS NULL) so the GROUP BY
	// runs index-only. Adding visibility <> 'locked' here instead forces a table
	// page per row: 94 s on a 221k-asset library against 0.5 s index-only.
	// Locked copies are still filtered when the members are loaded below, and a
	// group left with fewer than two members is dropped, so the answer is the
	// same. That index also makes a group of two impossible for live assets.
	rows, err := s.reader().Query(`SELECT checksum, COUNT(*) AS n FROM assets
		WHERE owner_id = ? AND deleted_at IS NULL AND checksum <> ''
		GROUP BY checksum HAVING n > 1 ORDER BY n DESC, checksum LIMIT ?`, ownerID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: duplicate groups: %w", err)
	}
	defer rows.Close()
	checksums := make([]string, 0, limit)
	for rows.Next() {
		var checksum string
		var n int
		if err := rows.Scan(&checksum, &n); err != nil {
			return nil, fmt.Errorf("store: duplicate groups: %w", err)
		}
		checksums = append(checksums, checksum)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: duplicate groups: %w", err)
	}
	out := make([]DuplicateGroup, 0, len(checksums))
	for _, checksum := range checksums {
		arows, err := s.reader().Query(`SELECT id FROM assets
			WHERE owner_id = ? AND checksum = ? AND deleted_at IS NULL AND visibility <> 'locked'
			ORDER BY file_created_at ASC, id ASC`, ownerID, checksum)
		if err != nil {
			return nil, fmt.Errorf("store: duplicate members: %w", err)
		}
		ids := make([]string, 0, 4)
		for arows.Next() {
			var id string
			if err := arows.Scan(&id); err != nil {
				arows.Close()
				return nil, fmt.Errorf("store: duplicate members: %w", err)
			}
			ids = append(ids, id)
		}
		if err := arows.Close(); err != nil {
			return nil, fmt.Errorf("store: duplicate members: %w", err)
		}
		if len(ids) < 2 {
			continue
		}
		out = append(out, DuplicateGroup{DuplicateID: checksum, AssetIDs: ids, SuggestedKeepIDs: ids[:1]})
	}
	return out, nil
}

// AssetsInFolder returns the assets whose original_path sits directly in dir, so
// the app's folder view can list a folder without walking the whole library.
func (s *Store) AssetsInFolder(ownerID, dir string, limit int) ([]Asset, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return nil, fmt.Errorf("store: folder path is required")
	}
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	trimmed := strings.TrimSuffix(dir, "/")
	prefix := trimmed + "/"
	rows, err := s.reader().Query(`SELECT `+assetSelectColumns+` FROM assets a
		WHERE a.owner_id = ? AND a.deleted_at IS NULL AND a.visibility <> 'locked'
		  AND (a.original_path = ? OR (a.original_path LIKE ? ESCAPE '\'
		       AND instr(substr(a.original_path, length(?) + 2), '/') = 0))
		ORDER BY a.original_file_name ASC, a.id ASC LIMIT ?`,
		ownerID, trimmed, prefix+"%", prefix, limit)
	if err != nil {
		return nil, fmt.Errorf("store: folder assets: %w", err)
	}
	defer rows.Close()
	assets := make([]Asset, 0, 32)
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			return nil, fmt.Errorf("store: folder assets: %w", err)
		}
		assets = append(assets, *a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: folder assets: %w", err)
	}
	if err := s.attachExif(assets); err != nil {
		return nil, err
	}
	return assets, nil
}
