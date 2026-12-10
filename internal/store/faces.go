package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Faces: the bounding boxes the app draws, created by hand or by the worker, and
// the non-destructive edit list the app keeps per asset.

// ListAssetFaces returns the visible faces of one asset.
func (s *Store) ListAssetFaces(ownerID, assetID string) ([]AssetFace, error) {
	if err := s.requireOwnedAsset(ownerID, assetID); err != nil {
		return nil, err
	}
	rows, err := s.reader().Query(`SELECT `+faceSelectColumns+` FROM asset_faces f
		WHERE f.asset_id = ? AND f.owner_id = ? AND f.deleted_at IS NULL
		ORDER BY f.id`, assetID, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: list asset faces: %w", err)
	}
	defer rows.Close()
	out := make([]AssetFace, 0, 4)
	for rows.Next() {
		face, err := scanFace(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan asset face: %w", err)
		}
		out = append(out, *face)
	}
	return out, rows.Err()
}

// GetAssetFace returns one face the owner holds.
func (s *Store) GetAssetFace(ownerID, id string) (*AssetFace, error) {
	face, err := scanFace(s.reader().QueryRow(`SELECT `+faceSelectColumns+` FROM asset_faces f
		WHERE f.id = ? AND f.owner_id = ? AND f.deleted_at IS NULL`, id, ownerID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get asset face: %w", err)
	}
	return face, nil
}

// CreateAssetFace stores a hand-drawn face. The asset and the person both have to
// belong to the caller, so a stray id cannot attach a face to somebody else.
func (s *Store) CreateAssetFace(face *AssetFace) error {
	if face == nil || face.AssetID == "" || face.OwnerID == "" {
		return errors.New("store: face requires asset and owner ids")
	}
	if err := s.requireOwnedAsset(face.OwnerID, face.AssetID); err != nil {
		return err
	}
	if face.PersonID != nil && strings.TrimSpace(*face.PersonID) != "" {
		if _, err := s.GetPerson(face.OwnerID, *face.PersonID); err != nil {
			return err
		}
	} else {
		face.PersonID = nil
	}
	if face.SourceType == "" {
		face.SourceType = "manual"
	}
	return s.UpsertAssetFace(face)
}

// DeleteAssetFace soft-deletes a face, keeping the row so a sync can carry the
// removal instead of silently dropping it.
func (s *Store) DeleteAssetFace(ownerID, id string) error {
	if _, err := s.GetAssetFace(ownerID, id); err != nil {
		return err
	}
	if _, err := s.db.Exec(`UPDATE asset_faces SET deleted_at = ?, updated_at = ?
		WHERE id = ? AND owner_id = ?`, ts(time.Now().UTC()), ts(time.Now().UTC()), id, ownerID); err != nil {
		return fmt.Errorf("store: delete asset face: %w", err)
	}
	return nil
}

// SetFacePerson attaches a face to a person, or detaches it when personID is empty.
func (s *Store) SetFacePerson(ownerID, faceID, personID string) (*AssetFace, error) {
	face, err := s.GetAssetFace(ownerID, faceID)
	if err != nil {
		return nil, err
	}
	personID = strings.TrimSpace(personID)
	if personID == "" {
		face.PersonID = nil
	} else {
		if _, err := s.GetPerson(ownerID, personID); err != nil {
			return nil, err
		}
		face.PersonID = &personID
	}
	face.UpdatedAt = time.Now().UTC()
	face.UpdateID = NewUpdateID()
	if err := s.UpsertAssetFace(face); err != nil {
		return nil, err
	}
	return face, nil
}

// GetAssetEdits returns the stored edit list as the app sent it.
func (s *Store) GetAssetEdits(ownerID, assetID string) (json.RawMessage, error) {
	if err := s.requireOwnedAsset(ownerID, assetID); err != nil {
		return nil, err
	}
	var raw string
	err := s.reader().QueryRow(`SELECT edits FROM asset_edits WHERE asset_id = ?`, assetID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return json.RawMessage("[]"), nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: get asset edits: %w", err)
	}
	if strings.TrimSpace(raw) == "" {
		return json.RawMessage("[]"), nil
	}
	return json.RawMessage(raw), nil
}

// SetAssetEdits replaces an asset's edit list.
func (s *Store) SetAssetEdits(ownerID, assetID string, edits json.RawMessage) error {
	if err := s.requireOwnedAsset(ownerID, assetID); err != nil {
		return err
	}
	if len(edits) == 0 {
		edits = json.RawMessage("[]")
	}
	if _, err := s.db.Exec(`INSERT INTO asset_edits(asset_id, edits, updated_at) VALUES(?, ?, ?)
		ON CONFLICT(asset_id) DO UPDATE SET edits = excluded.edits, updated_at = excluded.updated_at`,
		assetID, string(edits), ts(time.Now().UTC())); err != nil {
		return fmt.Errorf("store: set asset edits: %w", err)
	}
	return nil
}

// DeleteAssetEdits drops the edit list, so the asset renders unedited again.
func (s *Store) DeleteAssetEdits(ownerID, assetID string) error {
	if err := s.requireOwnedAsset(ownerID, assetID); err != nil {
		return err
	}
	if _, err := s.db.Exec(`DELETE FROM asset_edits WHERE asset_id = ?`, assetID); err != nil {
		return fmt.Errorf("store: delete asset edits: %w", err)
	}
	return nil
}
