package store

import (
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

// LibraryPrefix identifies one configured library by the storage prefix it
// maps. Assets belong to the library whose prefix is the longest match on
// their persisted original_path, mirroring how the scanner walks libraries.
type LibraryPrefix struct {
	ID     string
	Prefix string
}

// CountAssetsByLibrary returns, per library ID, the number of live assets
// stored under that library's prefix. Callers derive IDs from config; the
// store only attributes persisted rows.
//
// Ownership is decided by original_path, the same value the scanner walks and
// the importer persists, so scanned and imported assets are counted alike even
// when an imported row carries an upstream library id. Nested prefixes resolve
// to the longest match, which counts each asset at most once; trashed rows are
// excluded.
func (s *Store) CountAssetsByLibrary(libraries []LibraryPrefix) (map[string]int, error) {
	ordered := make([]LibraryPrefix, 0, len(libraries))
	seen := make(map[string]bool, len(libraries))
	for _, lib := range libraries {
		prefix := strings.Trim(strings.TrimSpace(lib.Prefix), "/")
		if lib.ID == "" || prefix == "" || seen[lib.ID] {
			continue
		}
		seen[lib.ID] = true
		ordered = append(ordered, LibraryPrefix{ID: lib.ID, Prefix: prefix})
	}
	counts := make(map[string]int, len(ordered))
	if len(ordered) == 0 {
		return counts, nil
	}
	// Longest prefix first so a nested library wins over its parent and no
	// asset is attributed to two libraries.
	sort.SliceStable(ordered, func(i, j int) bool {
		return len(ordered[i].Prefix) > len(ordered[j].Prefix)
	})

	var query strings.Builder
	query.WriteString("SELECT CASE")
	args := make([]any, 0, len(ordered)*3)
	for _, lib := range ordered {
		// "prefix/" <= path < "prefix0" is the byte-exact half-open range of
		// descendants of prefix: '/' (0x2F) immediately precedes '0' (0x30).
		query.WriteString(" WHEN original_path >= ? AND original_path < ? THEN ?")
		args = append(args, lib.Prefix+"/", lib.Prefix+"0", lib.ID)
	}
	// The alias deliberately avoids "library_id": that is also a column of
	// assets, and SQLite would resolve GROUP BY to the stored column (NULL for
	// scanned rows) instead of the CASE result.
	query.WriteString(" END AS lib_key, COUNT(*) FROM assets" +
		" WHERE deleted_at IS NULL AND original_path <> '' GROUP BY lib_key")

	rows, err := s.reader().Query(query.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("store: count assets by library: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var id sql.NullString
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("store: scan library count: %w", err)
		}
		if id.Valid {
			counts[id.String] = n
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: count assets by library: %w", err)
	}
	return counts, nil
}
