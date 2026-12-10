package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// FaceReassign moves the face found on one asset from the person it belongs to
// towards another person (or to nobody, when PersonID is empty).
type FaceReassign struct {
	AssetID  string
	PersonID string
}

// PersonUser is one row of person sharing: a person the owner let another user
// see. The role is Immich's ("editor", "viewer") and is stored, not enforced.
type PersonUser struct {
	PersonID  string    `json:"personId"`
	UserID    string    `json:"userId"`
	Role      string    `json:"role"`
	CreatedAt time.Time `json:"createdAt"`
}

// ReassignFaces repoints faces on the named assets from fromPersonID to the
// person each item names, and reports which people were touched.
func (s *Store) ReassignFaces(ownerID, fromPersonID string, items []FaceReassign) ([]string, error) {
	if _, err := s.GetPerson(ownerID, fromPersonID); err != nil {
		return nil, err
	}
	touched := make(map[string]bool, len(items))
	now := ts(time.Now().UTC())
	for _, item := range items {
		assetID := strings.TrimSpace(item.AssetID)
		if assetID == "" {
			continue
		}
		target := strings.TrimSpace(item.PersonID)
		if target != "" {
			// The target has to be the owner's person, or the move would attach
			// this face to somebody else's people list.
			if _, err := s.GetPerson(ownerID, target); err != nil {
				return nil, err
			}
		} else {
			target = ""
		}
		var res sql.Result
		var err error
		if target == "" {
			res, err = s.db.Exec(`UPDATE asset_faces SET person_id = NULL, updated_at = ?
				WHERE asset_id = ? AND person_id = ? AND owner_id = ?`, now, assetID, fromPersonID, ownerID)
		} else {
			res, err = s.db.Exec(`UPDATE asset_faces SET person_id = ?, updated_at = ?
				WHERE asset_id = ? AND person_id = ? AND owner_id = ?`, target, now, assetID, fromPersonID, ownerID)
		}
		if err != nil {
			return nil, fmt.Errorf("store: reassign face: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil && n > 0 && target != "" {
			touched[target] = true
		}
	}
	out := make([]string, 0, len(touched))
	for id := range touched {
		out = append(out, id)
	}
	return out, nil
}

// DeletePeople removes several people in one transaction, keeping their faces.
func (s *Store) DeletePeople(ownerID string, ids []string) (int, error) {
	deleted := 0
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if err := s.DeletePerson(ownerID, id); err != nil {
			if errors.Is(err, ErrNotFound) {
				continue
			}
			return deleted, err
		}
		deleted++
	}
	return deleted, nil
}

// ListPersonUsers returns the sharing rows for the owner's people.
func (s *Store) ListPersonUsers(ownerID string) ([]PersonUser, error) {
	rows, err := s.reader().Query(`SELECT pu.person_id, pu.user_id, pu.role, pu.created_at
		FROM person_users pu JOIN people p ON p.id = pu.person_id
		WHERE p.owner_id = ? ORDER BY pu.created_at, pu.person_id, pu.user_id`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: list person users: %w", err)
	}
	defer rows.Close()
	out := make([]PersonUser, 0, 4)
	for rows.Next() {
		var (
			pu      PersonUser
			created string
		)
		if err := rows.Scan(&pu.PersonID, &pu.UserID, &pu.Role, &created); err != nil {
			return nil, fmt.Errorf("store: scan person user: %w", err)
		}
		if pu.CreatedAt, err = parseTime(created); err != nil {
			return nil, err
		}
		out = append(out, pu)
	}
	return out, rows.Err()
}

// UpsertPersonUsers grants the owner's people to other users. Person ids that are
// not the owner's are refused outright rather than silently dropped.
func (s *Store) UpsertPersonUsers(ownerID string, personIDs, sharedWithIDs []string, role string) (int, error) {
	if len(personIDs) == 0 {
		return 0, errors.New("store: person ids are required")
	}
	if len(sharedWithIDs) == 0 {
		return 0, errors.New("store: shared with ids are required")
	}
	for _, personID := range personIDs {
		if _, err := s.GetPerson(ownerID, personID); err != nil {
			return 0, err
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("store: upsert person users: %w", err)
	}
	defer tx.Rollback()
	now := ts(time.Now().UTC())
	written := 0
	for _, personID := range personIDs {
		for _, userID := range sharedWithIDs {
			if _, err := tx.Exec(`INSERT INTO person_users(person_id, user_id, role, created_at)
				VALUES(?, ?, ?, ?)
				ON CONFLICT(person_id, user_id) DO UPDATE SET role = excluded.role`,
				personID, userID, role, now); err != nil {
				return 0, fmt.Errorf("store: upsert person user: %w", err)
			}
			written++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: upsert person users commit: %w", err)
	}
	return written, nil
}

// DeletePersonUsers revokes sharing rows, reporting how many were removed.
func (s *Store) DeletePersonUsers(ownerID string, personIDs, sharedWithIDs []string) (int, error) {
	if len(personIDs) == 0 {
		return 0, errors.New("store: person ids are required")
	}
	removed := 0
	for _, personID := range personIDs {
		if _, err := s.GetPerson(ownerID, personID); err != nil {
			return removed, err
		}
		query := `DELETE FROM person_users WHERE person_id = ?`
		args := []any{personID}
		if len(sharedWithIDs) > 0 {
			placeholders := make([]string, 0, len(sharedWithIDs))
			for _, userID := range sharedWithIDs {
				placeholders = append(placeholders, "?")
				args = append(args, userID)
			}
			query += ` AND user_id IN (` + strings.Join(placeholders, ",") + `)`
		}
		res, err := s.db.Exec(query, args...)
		if err != nil {
			return removed, fmt.Errorf("store: delete person users: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			removed += int(n)
		}
	}
	return removed, nil
}
