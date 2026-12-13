package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Stack is a group of assets the app shows as one entry (a burst, a RAW+JPEG
// pair). Membership already lives in assets.stack_id, so the only extra state is
// which asset the user chose as the primary; imported stacks work without it.
type Stack struct {
	ID             string   `json:"id"`
	PrimaryAssetID string   `json:"primaryAssetId"`
	AssetIDs       []string `json:"assetIds"`
}

// stackTombstone records a StackDeleteV1 tombstone so the app drops a stack
// that was dissolved, from either side of the share.
func stackTombstone(ex execer, ownerID, stackID, deletedAt, updateID string) error {
	_, err := ex.Exec(`INSERT INTO sync_deletes
		(entity_type, entity_id, parent_id, owner_id, deleted_at, update_id)
		VALUES('StackDeleteV1', ?, '', ?, ?, ?)
		ON CONFLICT(entity_type, entity_id, parent_id) DO UPDATE SET
			deleted_at = excluded.deleted_at, update_id = excluded.update_id`,
		stackID, ownerID, deletedAt, updateID)
	if err != nil {
		return fmt.Errorf("store: stack tombstone: %w", err)
	}
	return nil
}

// ListStacks groups the owner's stacked assets. It reads assets.stack_id rather
// than a separate table, so stacks imported from Immich appear immediately.
func (s *Store) ListStacks(ownerID string) ([]Stack, error) {
	rows, err := s.reader().Query(`SELECT stack_id, id FROM assets
		WHERE owner_id = ? AND stack_id IS NOT NULL AND stack_id <> '' AND deleted_at IS NULL
		ORDER BY stack_id, file_created_at ASC, id ASC`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: list stacks: %w", err)
	}
	defer rows.Close()
	order := make([]string, 0, 8)
	members := map[string][]string{}
	for rows.Next() {
		var stackID, assetID string
		if err := rows.Scan(&stackID, &assetID); err != nil {
			return nil, fmt.Errorf("store: list stacks: %w", err)
		}
		if _, seen := members[stackID]; !seen {
			order = append(order, stackID)
		}
		members[stackID] = append(members[stackID], assetID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list stacks: %w", err)
	}
	primaries := map[string]string{}
	prows, err := s.reader().Query(`SELECT stack_id, primary_asset_id FROM stack_primary WHERE owner_id = ?`, ownerID)
	if err == nil {
		defer prows.Close()
		for prows.Next() {
			var stackID, primary string
			if err := prows.Scan(&stackID, &primary); err == nil {
				primaries[stackID] = primary
			}
		}
	}
	out := make([]Stack, 0, len(order))
	for _, id := range order {
		primary := primaries[id]
		if primary == "" {
			primary = members[id][0]
		}
		out = append(out, Stack{ID: id, PrimaryAssetID: primary, AssetIDs: members[id]})
	}
	return out, nil
}

// GetStack returns one stack with its member ids.
func (s *Store) GetStack(ownerID, stackID string) (*Stack, error) {
	stacks, err := s.ListStacks(ownerID)
	if err != nil {
		return nil, err
	}
	for i := range stacks {
		if stacks[i].ID == stackID {
			return &stacks[i], nil
		}
	}
	return nil, ErrNotFound
}

// CreateStack groups assets under a new stack id. Every id must belong to the
// owner; unknown or foreign ids are skipped rather than failing the batch.
func (s *Store) CreateStack(ownerID string, assetIDs []string) (*Stack, error) {
	clean := make([]string, 0, len(assetIDs))
	for _, id := range assetIDs {
		if trimmed := strings.TrimSpace(id); trimmed != "" {
			clean = append(clean, trimmed)
		}
	}
	if len(clean) < 2 {
		return nil, errors.New("store: a stack needs at least two assets")
	}
	stackID := NewUUIDv4()
	now := ts(time.Now().UTC())
	// Every member carries the same update_id: a stack has no row of its own in
	// Sync Stream v2, so its cursor is the newest update_id among its assets.
	updateID := NewUpdateID()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: create stack: %w", err)
	}
	defer tx.Rollback()
	applied := make([]string, 0, len(clean))
	for _, assetID := range clean {
		res, err := tx.Exec(`UPDATE assets SET stack_id = ?, updated_at = ?, update_id = ?
			WHERE id = ? AND owner_id = ? AND deleted_at IS NULL`,
			stackID, now, updateID, assetID, ownerID)
		if err != nil {
			return nil, fmt.Errorf("store: create stack: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil && n > 0 {
			applied = append(applied, assetID)
		}
	}
	if len(applied) < 2 {
		return nil, errors.New("store: a stack needs at least two of the owner's assets")
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: create stack commit: %w", err)
	}
	return &Stack{ID: stackID, PrimaryAssetID: applied[0], AssetIDs: applied}, nil
}

// SetStackPrimary records which asset represents the stack in the timeline.
func (s *Store) SetStackPrimary(ownerID, stackID, assetID string) (*Stack, error) {
	stack, err := s.GetStack(ownerID, stackID)
	if err != nil {
		return nil, err
	}
	found := false
	for _, id := range stack.AssetIDs {
		if id == assetID {
			found = true
			break
		}
	}
	if !found {
		return nil, errors.New("store: primary asset is not part of the stack")
	}
	updateID := NewUpdateID()
	if _, err := s.db.Exec(`INSERT INTO stack_primary(stack_id, owner_id, primary_asset_id)
		VALUES(?,?,?) ON CONFLICT(stack_id) DO UPDATE SET primary_asset_id = excluded.primary_asset_id`,
		stackID, ownerID, assetID); err != nil {
		return nil, fmt.Errorf("store: set stack primary: %w", err)
	}
	// The primary is not an asset column, so the stack's cursor is advanced
	// through its members: without this a new primary never reached the app.
	if _, err := s.db.Exec(`UPDATE assets SET update_id = ?
		WHERE owner_id = ? AND stack_id = ?`, updateID, ownerID, stackID); err != nil {
		return nil, fmt.Errorf("store: set stack primary: %w", err)
	}
	stack.PrimaryAssetID = assetID
	return stack, nil
}

// DeleteStack dissolves a stack: the assets stay, they just stop being grouped.
func (s *Store) DeleteStack(ownerID, stackID string) error {
	now := ts(time.Now().UTC())
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: delete stack: %w", err)
	}
	defer tx.Rollback()
	updateID := NewUpdateID()
	res, err := tx.Exec(`UPDATE assets SET stack_id = NULL, updated_at = ?, update_id = ?
		WHERE owner_id = ? AND stack_id = ?`, now, updateID, ownerID, stackID)
	if err != nil {
		return fmt.Errorf("store: delete stack: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec(`DELETE FROM stack_primary WHERE stack_id = ? AND owner_id = ?`, stackID, ownerID); err != nil {
		return fmt.Errorf("store: delete stack primary: %w", err)
	}
	if err := stackTombstone(tx, ownerID, stackID, now, updateID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: delete stack: %w", err)
	}
	return nil
}

// DeleteAllStacks dissolves every stack the owner has.
func (s *Store) DeleteAllStacks(ownerID string) (int, error) {
	now := ts(time.Now().UTC())
	rows, err := s.reader().Query(`SELECT DISTINCT stack_id FROM assets
		WHERE owner_id = ? AND stack_id IS NOT NULL AND stack_id <> ''`, ownerID)
	if err != nil {
		return 0, fmt.Errorf("store: delete stacks: %w", err)
	}
	ids := make([]string, 0, 8)
	for rows.Next() {
		var stackID string
		if err := rows.Scan(&stackID); err != nil {
			rows.Close()
			return 0, fmt.Errorf("store: delete stacks: %w", err)
		}
		ids = append(ids, stackID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("store: delete stacks: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("store: delete stacks: %w", err)
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("store: delete stacks: %w", err)
	}
	defer tx.Rollback()
	updateID := NewUpdateID()
	res, err := tx.Exec(`UPDATE assets SET stack_id = NULL, updated_at = ?, update_id = ?
		WHERE owner_id = ? AND stack_id IS NOT NULL AND stack_id <> ''`, now, updateID, ownerID)
	if err != nil {
		return 0, fmt.Errorf("store: delete stacks: %w", err)
	}
	affected, _ := res.RowsAffected()
	if _, err := tx.Exec(`DELETE FROM stack_primary WHERE owner_id = ?`, ownerID); err != nil {
		return 0, fmt.Errorf("store: delete stack primaries: %w", err)
	}
	for _, stackID := range ids {
		if err := stackTombstone(tx, ownerID, stackID, now, NewUpdateID()); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: delete stacks: %w", err)
	}
	return int(affected), nil
}

// RemoveAssetFromStack pulls one asset out of its stack.
func (s *Store) RemoveAssetFromStack(ownerID, stackID, assetID string) error {
	now := ts(time.Now().UTC())
	res, err := s.db.Exec(`UPDATE assets SET stack_id = NULL, updated_at = ?, update_id = ?
		WHERE id = ? AND owner_id = ? AND stack_id = ?`,
		now, NewUpdateID(), assetID, ownerID, stackID)
	if err != nil {
		return fmt.Errorf("store: remove asset from stack: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// StackForAsset reports the stack id an asset belongs to, if any.
func (s *Store) StackForAsset(assetID string) (string, error) {
	var stackID sql.NullString
	if err := s.reader().QueryRow(`SELECT stack_id FROM assets WHERE id = ?`, assetID).Scan(&stackID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("store: stack for asset: %w", err)
	}
	if !stackID.Valid {
		return "", nil
	}
	return stackID.String, nil
}
