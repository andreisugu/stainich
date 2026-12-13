package store

import (
	"fmt"
	"strings"
	"time"
)

// Named cleanup jobs the app can trigger. These are bounded deletes, not scans,
// so they cost a few table lookups rather than a pass over the library.
func (s *Store) RunNamedJob(ownerID, name string) (int, error) {
	switch name {
	case "PersonCleanup":
		// The people this removes are invisible to the clustering path, so its
		// resident centroids are dropped first: an id that no longer exists would
		// otherwise be handed to the next face it clusters.
		s.invalidateCentroids(ownerID)
		res, err := s.db.Exec(`DELETE FROM people WHERE owner_id = ?
			AND NOT EXISTS (SELECT 1 FROM asset_faces f WHERE f.person_id = people.id AND f.deleted_at IS NULL)`,
			ownerID)
		if err != nil {
			return 0, fmt.Errorf("store: person cleanup: %w", err)
		}
		n, _ := res.RowsAffected()
		return int(n), nil
	case "TagCleanup":
		res, err := s.db.Exec(`DELETE FROM tags WHERE owner_id = ?
			AND NOT EXISTS (SELECT 1 FROM tag_asset ta WHERE ta.tag_id = tags.id)`, ownerID)
		if err != nil {
			return 0, fmt.Errorf("store: tag cleanup: %w", err)
		}
		n, _ := res.RowsAffected()
		return int(n), nil
	case "MemoryCleanup":
		res, err := s.db.Exec(`DELETE FROM memories WHERE owner_id = ? AND deleted_at IS NOT NULL`, ownerID)
		if err != nil {
			return 0, fmt.Errorf("store: memory cleanup: %w", err)
		}
		n, _ := res.RowsAffected()
		return int(n), nil
	case "SessionCleanup":
		// Nothing expires in this server: sessions live until revoked.
		return 0, nil
	}
	return 0, fmt.Errorf("store: unsupported job %q", strings.TrimSpace(name))
}

// MarkAssetOffline records that an asset no longer has a file on storage. The row
// stays so the trash, albums and faces that reference it remain coherent.
func (s *Store) MarkAssetOffline(id string) error {
	res, err := s.db.Exec(`UPDATE assets SET is_offline = 1, updated_at = ? WHERE id = ?`,
		ts(time.Now().UTC()), id)
	if err != nil {
		return fmt.Errorf("store: mark asset offline: %w", err)
	}
	return s.requireAffected(res, "asset", id)
}
