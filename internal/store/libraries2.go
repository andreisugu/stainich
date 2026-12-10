package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Library is an external library record: a named set of import paths the app can
// manage. Assets join it through assets.library_id, which the importer fills from
// Immich's own dump, so a library created here starts empty and gains assets when
// the importer reads them.
type Library struct {
	ID                string     `json:"id"`
	OwnerID           string     `json:"ownerId"`
	Name              string     `json:"name"`
	ImportPaths       []string   `json:"importPaths"`
	ExclusionPatterns []string   `json:"exclusionPatterns"`
	RefreshedAt       *time.Time `json:"refreshedAt"`
	CreatedAt         time.Time  `json:"createdAt"`
	UpdatedAt         time.Time  `json:"updatedAt"`
}

const librarySelectColumns = `id, owner_id, name, import_paths, exclusion_patterns,
	refreshed_at, created_at, updated_at`

func scanLibrary(sc rowScanner) (*Library, error) {
	var (
		lib                  Library
		paths, exclusions    string
		refreshed            sql.NullString
		createdAt, updatedAt string
	)
	if err := sc.Scan(&lib.ID, &lib.OwnerID, &lib.Name, &paths, &exclusions,
		&refreshed, &createdAt, &updatedAt); err != nil {
		return nil, err
	}
	lib.ImportPaths = decodeStringList(paths)
	lib.ExclusionPatterns = decodeStringList(exclusions)
	var err error
	if lib.RefreshedAt, err = parseNullTime(refreshed); err != nil {
		return nil, err
	}
	if lib.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, err
	}
	if lib.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	return &lib, nil
}

func decodeStringList(raw string) []string {
	out := make([]string, 0, 4)
	if strings.TrimSpace(raw) == "" {
		return out
	}
	_ = json.Unmarshal([]byte(raw), &out)
	if out == nil {
		out = make([]string, 0, 4)
	}
	return out
}

func encodeStringList(values []string) string {
	if values == nil {
		values = []string{}
	}
	encoded, _ := json.Marshal(values)
	return string(encoded)
}

// CreateLibrary stores a library record.
func (s *Store) CreateLibrary(lib *Library) error {
	if lib == nil || lib.OwnerID == "" {
		return errors.New("store: library requires an owner")
	}
	now := time.Now().UTC()
	if lib.ID == "" {
		lib.ID = NewUUIDv4()
	}
	if lib.CreatedAt.IsZero() {
		lib.CreatedAt = now
	}
	lib.UpdatedAt = now
	if _, err := s.db.Exec(`INSERT INTO libraries(id, owner_id, name, import_paths,
		exclusion_patterns, refreshed_at, created_at, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?)`,
		lib.ID, lib.OwnerID, lib.Name, encodeStringList(lib.ImportPaths),
		encodeStringList(lib.ExclusionPatterns), tsPtr(lib.RefreshedAt),
		ts(lib.CreatedAt), ts(lib.UpdatedAt)); err != nil {
		return fmt.Errorf("store: create library: %w", err)
	}
	return nil
}

// GetLibrary returns a library the owner holds.
func (s *Store) GetLibrary(ownerID, id string) (*Library, error) {
	lib, err := scanLibrary(s.reader().QueryRow(`SELECT `+librarySelectColumns+`
		FROM libraries WHERE id = ? AND owner_id = ?`, id, ownerID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get library: %w", err)
	}
	return lib, nil
}

// UpdateLibrary applies the editable fields; nil leaves one alone.
func (s *Store) UpdateLibrary(ownerID, id string, name *string, importPaths, exclusionPatterns *[]string) (*Library, error) {
	lib, err := s.GetLibrary(ownerID, id)
	if err != nil {
		return nil, err
	}
	if name != nil {
		lib.Name = strings.TrimSpace(*name)
	}
	if importPaths != nil {
		lib.ImportPaths = *importPaths
	}
	if exclusionPatterns != nil {
		lib.ExclusionPatterns = *exclusionPatterns
	}
	lib.UpdatedAt = time.Now().UTC()
	if _, err := s.db.Exec(`UPDATE libraries SET name = ?, import_paths = ?,
		exclusion_patterns = ?, updated_at = ? WHERE id = ? AND owner_id = ?`,
		lib.Name, encodeStringList(lib.ImportPaths), encodeStringList(lib.ExclusionPatterns),
		ts(lib.UpdatedAt), id, ownerID); err != nil {
		return nil, fmt.Errorf("store: update library: %w", err)
	}
	return lib, nil
}

// DeleteLibrary removes the record. Assets keep their library_id, which is how
// Immich behaves: deleting a library does not delete the pictures.
func (s *Store) DeleteLibrary(ownerID, id string) error {
	res, err := s.db.Exec(`DELETE FROM libraries WHERE id = ? AND owner_id = ?`, id, ownerID)
	if err != nil {
		return fmt.Errorf("store: delete library: %w", err)
	}
	return s.requireAffected(res, "library", id)
}

// TouchLibraryScan records that a scan ran for the library.
func (s *Store) TouchLibraryScan(ownerID, id string) error {
	res, err := s.db.Exec(`UPDATE libraries SET refreshed_at = ?, updated_at = ?
		WHERE id = ? AND owner_id = ?`, ts(time.Now().UTC()), ts(time.Now().UTC()), id, ownerID)
	if err != nil {
		return fmt.Errorf("store: touch library: %w", err)
	}
	return s.requireAffected(res, "library", id)
}

// CountLibraryAssets returns how many assets and how many bytes belong to a
// library, splitting photos from videos.
func (s *Store) CountLibraryAssets(libraryID string) (total, photos, videos int, usage int64, err error) {
	rows, err := s.reader().Query(`SELECT type, count(*), coalesce(sum(size_bytes), 0)
		FROM assets WHERE library_id = ? AND deleted_at IS NULL GROUP BY type`, libraryID)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("store: count library assets: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var count int
		var bytes int64
		if err := rows.Scan(&kind, &count, &bytes); err != nil {
			return 0, 0, 0, 0, fmt.Errorf("store: scan library stats: %w", err)
		}
		total += count
		usage += bytes
		if kind == "VIDEO" {
			videos += count
		} else {
			photos += count
		}
	}
	return total, photos, videos, usage, rows.Err()
}

// RestoreUser clears a soft delete, which is what the admin restore endpoint
// needs and nothing else in the store does.
func (s *Store) RestoreUser(id string) error {
	res, err := s.db.Exec(`UPDATE users SET deleted_at = NULL, updated_at = ? WHERE id = ?`,
		ts(time.Now().UTC()), id)
	if err != nil {
		return fmt.Errorf("store: restore user: %w", err)
	}
	return s.requireAffected(res, "user", id)
}
