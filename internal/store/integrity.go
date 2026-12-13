package store

import (
	"fmt"
)

// The integrity walk compares one storage directory against the rows that name
// that directory, so the expensive half is the database side: asking "what does
// the library expect in this folder" once per directory. PathSizesInDir answers
// that from idx_assets_path_size, one directory at a time. What it cannot answer
// is the root of the tree, which has no prefix to range over, and the pass that
// catches an asset whose folder was never reached at all — both are here.

// rootPathSizesSQL reads the assets that sit at the top of the storage tree, the
// ones with no directory component. It is a single covering scan of
// idx_assets_path_size, and only runs when a walk starts at the root.
var rootPathSizesSQL = `SELECT original_path, size_bytes FROM assets
	WHERE original_path <> '' AND instr(original_path, '/') = 0`

// PathSizesAtRoot is PathSizesInDir for the storage root, keyed by path.
func (s *Store) PathSizesAtRoot() (map[string]int64, error) {
	rows, err := s.reader().Query(rootPathSizesSQL)
	if err != nil {
		return nil, fmt.Errorf("store: path sizes at root: %w", err)
	}
	defer rows.Close()
	out := make(map[string]int64, 8)
	for rows.Next() {
		var (
			originalPath string
			size         int64
		)
		if err := rows.Scan(&originalPath, &size); err != nil {
			return nil, fmt.Errorf("store: path sizes at root: %w", err)
		}
		out[originalPath] = size
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: path sizes at root: %w", err)
	}
	return out, nil
}

// AssetFolderPath is assetFolderPath for callers outside the package. The
// integrity walk has to agree with the column the database computed on write,
// and a second copy of the rule would drift from it.
func AssetFolderPath(originalPath string) string { return assetFolderPath(originalPath) }

// allAssetPathsSQL is the second half of the walk: after every reachable
// directory has been listed, whatever still has no folder on storage is a
// missing file. It reads one row at a time and never collects them, so the
// library size does not become the caller's heap.
var allAssetPathsSQL = `SELECT original_path, size_bytes FROM assets WHERE original_path <> ''`

// ForEachAssetPath calls fn with each asset path and size, in whatever order
// SQLite returns them. It stops at the first error fn returns, which is how a
// cancelled walk leaves the scan without reading the rest of the library.
func (s *Store) ForEachAssetPath(fn func(originalPath string, size int64) error) error {
	rows, err := s.reader().Query(allAssetPathsSQL)
	if err != nil {
		return fmt.Errorf("store: stream asset paths: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			originalPath string
			size         int64
		)
		if err := rows.Scan(&originalPath, &size); err != nil {
			return fmt.Errorf("store: stream asset paths: %w", err)
		}
		if err := fn(originalPath, size); err != nil {
			return err
		}
	}
	return rows.Err()
}
