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

// stackPrimarySchema is created lazily by EnsureStackPrimaryTable so a database
// that never uses stacks pays nothing for it.
var stackPrimarySchema = []string{
	`CREATE TABLE IF NOT EXISTS stack_primary (
		stack_id         TEXT PRIMARY KEY,
		owner_id         TEXT NOT NULL,
		primary_asset_id TEXT NOT NULL
	)`,
}

var stackPrimaryReady bool

func (s *Store) ensureStackPrimary() error {
	if stackPrimaryReady {
		return nil
	}
	for _, stmt := range stackPrimarySchema {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("store: stack schema: %w", err)
		}
	}
	stackPrimaryReady = true
	return nil
}

// ListStacks groups the owner's stacked assets. It reads assets.stack_id rather
// than a separate table, so stacks imported from Immich appear immediately.
func (s *Store) ListStacks(ownerID string) ([]Stack, error) {
	if err := s.ensureStackPrimary(); err != nil {
		return nil, err
	}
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
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: create stack: %w", err)
	}
	defer tx.Rollback()
	applied := make([]string, 0, len(clean))
	for _, assetID := range clean {
		res, err := tx.Exec(`UPDATE assets SET stack_id = ?, updated_at = ?
			WHERE id = ? AND owner_id = ? AND deleted_at IS NULL`, stackID, now, assetID, ownerID)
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
	if err := s.ensureStackPrimary(); err != nil {
		return nil, err
	}
	if _, err := s.db.Exec(`INSERT INTO stack_primary(stack_id, owner_id, primary_asset_id)
		VALUES(?,?,?) ON CONFLICT(stack_id) DO UPDATE SET primary_asset_id = excluded.primary_asset_id`,
		stackID, ownerID, assetID); err != nil {
		return nil, fmt.Errorf("store: set stack primary: %w", err)
	}
	stack.PrimaryAssetID = assetID
	return stack, nil
}

// DeleteStack dissolves a stack: the assets stay, they just stop being grouped.
func (s *Store) DeleteStack(ownerID, stackID string) error {
	if err := s.ensureStackPrimary(); err != nil {
		return err
	}
	now := ts(time.Now().UTC())
	res, err := s.db.Exec(`UPDATE assets SET stack_id = NULL, updated_at = ?
		WHERE owner_id = ? AND stack_id = ?`, now, ownerID, stackID)
	if err != nil {
		return fmt.Errorf("store: delete stack: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	if _, err := s.db.Exec(`DELETE FROM stack_primary WHERE stack_id = ? AND owner_id = ?`, stackID, ownerID); err != nil {
		return fmt.Errorf("store: delete stack primary: %w", err)
	}
	return nil
}

// DeleteAllStacks dissolves every stack the owner has.
func (s *Store) DeleteAllStacks(ownerID string) (int, error) {
	if err := s.ensureStackPrimary(); err != nil {
		return 0, err
	}
	now := ts(time.Now().UTC())
	res, err := s.db.Exec(`UPDATE assets SET stack_id = NULL, updated_at = ?
		WHERE owner_id = ? AND stack_id IS NOT NULL AND stack_id <> ''`, now, ownerID)
	if err != nil {
		return 0, fmt.Errorf("store: delete stacks: %w", err)
	}
	affected, _ := res.RowsAffected()
	if _, err := s.db.Exec(`DELETE FROM stack_primary WHERE owner_id = ?`, ownerID); err != nil {
		return 0, fmt.Errorf("store: delete stack primaries: %w", err)
	}
	return int(affected), nil
}

// RemoveAssetFromStack pulls one asset out of its stack.
func (s *Store) RemoveAssetFromStack(ownerID, stackID, assetID string) error {
	now := ts(time.Now().UTC())
	res, err := s.db.Exec(`UPDATE assets SET stack_id = NULL, updated_at = ?
		WHERE id = ? AND owner_id = ? AND stack_id = ?`, now, assetID, ownerID, stackID)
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
