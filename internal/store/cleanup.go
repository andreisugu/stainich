package store

import (
	"fmt"
	"strings"
)

// Named cleanup jobs the app can trigger. These are bounded deletes, not scans,
// so they cost a few table lookups rather than a pass over the library.
func (s *Store) RunNamedJob(ownerID, name string) (int, error) {
	switch name {
	case "PersonCleanup":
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
