package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path"
	"strings"
)

// folderCountsSchema keeps the folder browser answerable from an index.
//
// assets.folder_path is the normalized directory of original_path, computed in
// Go on every write (see assetFolderPath) so the app can ask "what is directly
// in this folder" with one equality instead of a LIKE plus an instr() over the
// whole library. asset_folder_counts is the aggregate behind the sidebar: one
// row per (owner, visibility, trashed, folder) instead of a DISTINCT over every
// asset row.
//
// The triggers live here rather than in schemaStatements because they name
// assets.folder_path, a column older databases only gain in migrate().
var folderCountsSchema = []string{
	`CREATE TABLE IF NOT EXISTS asset_folder_counts (
		owner_id    TEXT NOT NULL,
		visibility  TEXT NOT NULL,
		trashed     INTEGER NOT NULL,
		folder_path TEXT NOT NULL,
		count       INTEGER NOT NULL,
		PRIMARY KEY (owner_id, visibility, trashed, folder_path)
	) WITHOUT ROWID`,
	`CREATE TRIGGER IF NOT EXISTS assets_folder_insert AFTER INSERT ON assets
	BEGIN
		INSERT INTO asset_folder_counts (owner_id, visibility, trashed, folder_path, count)
		VALUES (new.owner_id, new.visibility,
			CASE WHEN new.deleted_at IS NULL THEN 0 ELSE 1 END,
			new.folder_path, 1)
		ON CONFLICT(owner_id, visibility, trashed, folder_path)
		DO UPDATE SET count = count + 1;
	END`,
	`CREATE TRIGGER IF NOT EXISTS assets_folder_delete AFTER DELETE ON assets
	BEGIN
		UPDATE asset_folder_counts SET count = count - 1
		WHERE owner_id = old.owner_id AND visibility = old.visibility
		  AND trashed = CASE WHEN old.deleted_at IS NULL THEN 0 ELSE 1 END
		  AND folder_path = old.folder_path;
		DELETE FROM asset_folder_counts
		WHERE owner_id = old.owner_id AND visibility = old.visibility
		  AND trashed = CASE WHEN old.deleted_at IS NULL THEN 0 ELSE 1 END
		  AND folder_path = old.folder_path AND count <= 0;
	END`,
	`CREATE TRIGGER IF NOT EXISTS assets_folder_update
	AFTER UPDATE OF owner_id, visibility, deleted_at, folder_path, original_path ON assets
	WHEN old.owner_id IS NOT new.owner_id
	  OR old.visibility IS NOT new.visibility
	  OR (old.deleted_at IS NULL) <> (new.deleted_at IS NULL)
	  OR old.folder_path IS NOT new.folder_path
	BEGIN
		UPDATE asset_folder_counts SET count = count - 1
		WHERE owner_id = old.owner_id AND visibility = old.visibility
		  AND trashed = CASE WHEN old.deleted_at IS NULL THEN 0 ELSE 1 END
		  AND folder_path = old.folder_path;
		DELETE FROM asset_folder_counts
		WHERE owner_id = old.owner_id AND visibility = old.visibility
		  AND trashed = CASE WHEN old.deleted_at IS NULL THEN 0 ELSE 1 END
		  AND folder_path = old.folder_path AND count <= 0;
		INSERT INTO asset_folder_counts (owner_id, visibility, trashed, folder_path, count)
		VALUES (new.owner_id, new.visibility,
			CASE WHEN new.deleted_at IS NULL THEN 0 ELSE 1 END,
			new.folder_path, 1)
		ON CONFLICT(owner_id, visibility, trashed, folder_path)
		DO UPDATE SET count = count + 1;
	END`,
}

// assetFolderPath is the directory an asset's original path sits in, normalized
// for both storage and lookup: no leading or trailing separator, and the empty
// string for a file at the root. "photos/2025/summer/img.jpg" is
// "photos/2025/summer" and "img.jpg" is "".
func assetFolderPath(originalPath string) string {
	p := strings.Trim(strings.TrimSpace(originalPath), "/")
	if p == "" || !strings.Contains(p, "/") {
		return ""
	}
	return path.Dir(p)
}

// backfillFolderCounts fills assets.folder_path and asset_folder_counts once for
// a database that predates them (and trivially for a fresh one).
//
// The marker is what makes this a one-time cost: afterwards every write reaches
// both through UpsertAsset and the triggers above.
func (s *Store) backfillFolderCounts() error {
	var marker string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE "key" = ?`, folderCountsMarker).Scan(&marker)
	if err == nil && marker == "1" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: folder counts marker: %w", err)
	}
	return s.refreshFolderCounts()
}

// refreshFolderCounts recomputes folder_path for every asset that has none and
// rebuilds the aggregate, then records the backfill marker.
//
// FinalizeImport calls it: an SQL import inserts assets without the column, and
// the folder browser reading a stale aggregate is worse than an empty one.
func (s *Store) refreshFolderCounts() error {
	if err := s.backfillFolderPaths(); err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: folder counts rebuild: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM asset_folder_counts`); err != nil {
		return fmt.Errorf("store: folder counts rebuild: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO asset_folder_counts
			(owner_id, visibility, trashed, folder_path, count)
		SELECT owner_id, visibility,
			CASE WHEN deleted_at IS NULL THEN 0 ELSE 1 END,
			folder_path, COUNT(*)
		FROM assets
		GROUP BY owner_id, visibility,
			CASE WHEN deleted_at IS NULL THEN 0 ELSE 1 END, folder_path`); err != nil {
		return fmt.Errorf("store: folder counts rebuild: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO meta("key", value) VALUES(?, '1')
		ON CONFLICT("key") DO UPDATE SET value = excluded.value`, folderCountsMarker); err != nil {
		return fmt.Errorf("store: folder counts marker: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: folder counts rebuild: %w", err)
	}
	return nil
}

// backfillFolderPaths recomputes folder_path from original_path in keyed
// chunks. The walk advances on the asset id, not on "still empty": a file at the
// root of the tree normalizes to the empty string and would otherwise be
// selected again forever.
func (s *Store) backfillFolderPaths() error {
	const chunk = 500
	after := ""
	for {
		rows, err := s.db.Query(`SELECT id, original_path FROM assets
			WHERE id > ? ORDER BY id ASC LIMIT ?`, after, chunk)
		if err != nil {
			return fmt.Errorf("store: folder path backfill: %w", err)
		}
		type pending struct{ id, folder string }
		batch := make([]pending, 0, chunk)
		scanned := 0
		for rows.Next() {
			var id, originalPath string
			if err := rows.Scan(&id, &originalPath); err != nil {
				rows.Close()
				return fmt.Errorf("store: folder path backfill: %w", err)
			}
			scanned++
			after = id
			folder := assetFolderPath(originalPath)
			if folder == "" {
				continue
			}
			batch = append(batch, pending{id: id, folder: folder})
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("store: folder path backfill: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("store: folder path backfill: %w", err)
		}
		if len(batch) > 0 {
			tx, err := s.db.Begin()
			if err != nil {
				return fmt.Errorf("store: folder path backfill: %w", err)
			}
			stmt, err := tx.Prepare(`UPDATE assets SET folder_path = ? WHERE id = ? AND folder_path <> ?`)
			if err != nil {
				tx.Rollback()
				return fmt.Errorf("store: folder path backfill: %w", err)
			}
			for _, p := range batch {
				if _, err := stmt.Exec(p.folder, p.id, p.folder); err != nil {
					stmt.Close()
					tx.Rollback()
					return fmt.Errorf("store: folder path backfill: %w", err)
				}
			}
			if err := stmt.Close(); err != nil {
				tx.Rollback()
				return fmt.Errorf("store: folder path backfill: %w", err)
			}
			if err := tx.Commit(); err != nil {
				return fmt.Errorf("store: folder path backfill: %w", err)
			}
		}
		// A short page means the walk reached the end.
		if scanned < chunk {
			return nil
		}
	}
}

// uniqueFolderPathsSQL is the sidebar query. It is a package variable so the
// plan test can pin the aggregate as the table SQLite reads.
var uniqueFolderPathsSQL = `SELECT DISTINCT folder_path FROM asset_folder_counts
	WHERE owner_id = ? AND trashed = 0 AND visibility <> 'locked' AND folder_path <> ''
	ORDER BY folder_path ASC`

// UniqueFolderPaths lists the folders this owner can browse: every folder that
// holds at least one visible, non-trashed asset, sorted. It reads the aggregate,
// so the answer is one primary-key range rather than a DISTINCT over the library.
func (s *Store) UniqueFolderPaths(ownerID string) ([]string, error) {
	rows, err := s.reader().Query(uniqueFolderPathsSQL, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: unique folder paths: %w", err)
	}
	defer rows.Close()
	out := make([]string, 0, 32)
	for rows.Next() {
		var folder string
		if err := rows.Scan(&folder); err != nil {
			return nil, fmt.Errorf("store: unique folder paths: %w", err)
		}
		out = append(out, folder)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: unique folder paths: %w", err)
	}
	return out, nil
}
