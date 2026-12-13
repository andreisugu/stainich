package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Memory is one memory the app created or saved. The data column holds the
// type-specific JSON the client sent, kept verbatim.
type Memory struct {
	ID        string          `json:"id"`
	OwnerID   string          `json:"ownerId"`
	Type      string          `json:"type"`
	Data      json.RawMessage `json:"data"`
	MemoryAt  time.Time       `json:"memoryAt"`
	SeenAt    *time.Time      `json:"seenAt"`
	ShowAt    *time.Time      `json:"showAt"`
	HideAt    *time.Time      `json:"hideAt"`
	IsSaved   bool            `json:"isSaved"`
	UpdateID  string          `json:"-"`
	CreatedAt time.Time       `json:"createdAt"`
	UpdatedAt time.Time       `json:"updatedAt"`
	AssetIDs  []string        `json:"assetIds,omitempty"`
}

const memorySelectColumns = `id, owner_id, type, data, memory_at, seen_at, show_at, hide_at,
	is_saved, update_id, created_at, updated_at`

func scanMemory(sc rowScanner) (*Memory, error) {
	var (
		m        Memory
		data     string
		memoryAt string
		seen     sql.NullString
		show     sql.NullString
		hide     sql.NullString
		saved    int
		created  string
		updated  string
	)
	if err := sc.Scan(&m.ID, &m.OwnerID, &m.Type, &data, &memoryAt, &seen, &show, &hide,
		&saved, &m.UpdateID, &created, &updated); err != nil {
		return nil, err
	}
	m.Data = json.RawMessage(data)
	m.IsSaved = i2b(saved)
	var err error
	if m.MemoryAt, err = parseTime(memoryAt); err != nil {
		return nil, err
	}
	if m.CreatedAt, err = parseTime(created); err != nil {
		return nil, err
	}
	if m.UpdatedAt, err = parseTime(updated); err != nil {
		return nil, err
	}
	if m.SeenAt, err = parseNullTime(seen); err != nil {
		return nil, err
	}
	if m.ShowAt, err = parseNullTime(show); err != nil {
		return nil, err
	}
	if m.HideAt, err = parseNullTime(hide); err != nil {
		return nil, err
	}
	return &m, nil
}

// parseNullTime reads a nullable timestamp column.
func parseNullTime(value sql.NullString) (*time.Time, error) {
	if !value.Valid || strings.TrimSpace(value.String) == "" {
		return nil, nil
	}
	parsed, err := parseTime(value.String)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

// CreateMemory stores a memory and links the assets it names that the owner has.
func (s *Store) CreateMemory(m *Memory) error {
	if m == nil {
		return errors.New("store: nil memory")
	}
	if m.OwnerID == "" {
		return errors.New("store: memory requires an owner")
	}
	if m.Type == "" {
		return errors.New("store: memory requires a type")
	}
	if len(m.Data) == 0 {
		m.Data = json.RawMessage(`{}`)
	}
	now := time.Now().UTC()
	if m.ID == "" {
		m.ID = NewUUIDv4()
	}
	if m.MemoryAt.IsZero() {
		m.MemoryAt = now
	}
	if m.CreatedAt.IsZero() {
		m.CreatedAt = now
	}
	if m.UpdatedAt.IsZero() {
		m.UpdatedAt = now
	}
	if m.UpdateID == "" {
		m.UpdateID = NewUpdateID()
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: create memory: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO memories(id, owner_id, type, data, memory_at, seen_at,
		show_at, hide_at, is_saved, update_id, created_at, updated_at)
		VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, m.OwnerID, m.Type, string(m.Data), ts(m.MemoryAt), tsPtr(m.SeenAt), tsPtr(m.ShowAt),
		tsPtr(m.HideAt), b2i(m.IsSaved), m.UpdateID, ts(m.CreatedAt), ts(m.UpdatedAt)); err != nil {
		return fmt.Errorf("store: create memory: %w", err)
	}
	for _, assetID := range m.AssetIDs {
		assetID = strings.TrimSpace(assetID)
		if assetID == "" {
			continue
		}
		var owned int
		err := tx.QueryRow(`SELECT 1 FROM assets WHERE id = ? AND owner_id = ?`, assetID, m.OwnerID).Scan(&owned)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("store: memory asset lookup: %w", err)
		}
		if _, err := tx.Exec(`INSERT INTO memory_assets(memory_id, asset_id) VALUES(?, ?)
			ON CONFLICT(memory_id, asset_id) DO NOTHING`, m.ID, assetID); err != nil {
			return fmt.Errorf("store: memory asset: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: create memory commit: %w", err)
	}
	return nil
}

func (s *Store) loadMemoryAssets(memories []Memory) error {
	if len(memories) == 0 {
		return nil
	}
	byID := make(map[string]*Memory, len(memories))
	placeholders := make([]string, 0, len(memories))
	args := make([]any, 0, len(memories))
	for i := range memories {
		byID[memories[i].ID] = &memories[i]
		placeholders = append(placeholders, "?")
		args = append(args, memories[i].ID)
	}
	rows, err := s.reader().Query(`SELECT memory_id, asset_id FROM memory_assets
		WHERE memory_id IN (`+strings.Join(placeholders, ",")+`) ORDER BY asset_id`, args...)
	if err != nil {
		return fmt.Errorf("store: list memory assets: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var memoryID, assetID string
		if err := rows.Scan(&memoryID, &assetID); err != nil {
			return fmt.Errorf("store: scan memory asset: %w", err)
		}
		if m := byID[memoryID]; m != nil {
			m.AssetIDs = append(m.AssetIDs, assetID)
		}
	}
	return rows.Err()
}

// ListMemories returns the stored memories of one owner, newest date first.
func (s *Store) ListMemories(ownerID string) ([]Memory, error) {
	rows, err := s.reader().Query(`SELECT `+memorySelectColumns+` FROM memories
		WHERE owner_id = ? AND deleted_at IS NULL ORDER BY memory_at DESC, id DESC`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: list memories: %w", err)
	}
	out := make([]Memory, 0, 8)
	for rows.Next() {
		m, err := scanMemory(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: scan memory: %w", err)
		}
		out = append(out, *m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list memories: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := s.loadMemoryAssets(out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetMemory returns one stored memory, ErrNotFound when it is not the owner's.
func (s *Store) GetMemory(ownerID, id string) (*Memory, error) {
	m, err := scanMemory(s.reader().QueryRow(`SELECT `+memorySelectColumns+` FROM memories
		WHERE id = ? AND owner_id = ? AND deleted_at IS NULL`, id, ownerID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get memory: %w", err)
	}
	m.AssetIDs = []string{}
	loaded := []Memory{*m}
	if err := s.loadMemoryAssets(loaded); err != nil {
		return nil, err
	}
	m.AssetIDs = loaded[0].AssetIDs
	return m, nil
}

// UpdateMemory applies the three editable fields. Nil leaves a field alone.
func (s *Store) UpdateMemory(ownerID, id string, isSaved *bool, memoryAt, seenAt *time.Time) (*Memory, error) {
	m, err := s.GetMemory(ownerID, id)
	if err != nil {
		return nil, err
	}
	if isSaved != nil {
		m.IsSaved = *isSaved
	}
	if memoryAt != nil && !memoryAt.IsZero() {
		m.MemoryAt = *memoryAt
	}
	if seenAt != nil && !seenAt.IsZero() {
		m.SeenAt = seenAt
	}
	if _, err := s.db.Exec(`UPDATE memories SET memory_at = ?, seen_at = ?, is_saved = ?,
		update_id = ?, updated_at = ? WHERE id = ? AND owner_id = ?`,
		ts(m.MemoryAt), tsPtr(m.SeenAt), b2i(m.IsSaved), NewUpdateID(), ts(time.Now().UTC()), id, ownerID); err != nil {
		return nil, fmt.Errorf("store: update memory: %w", err)
	}
	return s.GetMemory(ownerID, id)
}

// DeleteMemory soft-deletes by stamping deleted_at, so a sync in flight cannot
// resurrect it from a stale list.
func (s *Store) DeleteMemory(ownerID, id string) error {
	res, err := s.db.Exec(`UPDATE memories SET deleted_at = ?, updated_at = ?
		WHERE id = ? AND owner_id = ? AND deleted_at IS NULL`, ts(time.Now().UTC()), ts(time.Now().UTC()), id, ownerID)
	if err != nil {
		return fmt.Errorf("store: delete memory: %w", err)
	}
	if err := s.requireAffected(res, "memory", id); err != nil {
		return err
	}
	// A soft delete still has to reach other devices, so it becomes a tombstone.
	if _, err := s.db.Exec(`INSERT INTO sync_deletes(entity_type, entity_id, parent_id, owner_id,
		deleted_at, update_id) VALUES('MemoryDeleteV1', ?, '', ?, ?, ?)
		ON CONFLICT(entity_type, entity_id, parent_id) DO UPDATE SET
			deleted_at = excluded.deleted_at, update_id = excluded.update_id`,
		id, ownerID, ts(time.Now().UTC()), NewUpdateID()); err != nil {
		return fmt.Errorf("store: memory delete tombstone: %w", err)
	}
	return nil
}

// CountMemories is the number the statistics endpoint reports.
func (s *Store) CountMemories(ownerID string) (int, error) {
	var total int
	if err := s.reader().QueryRow(`SELECT count(*) FROM memories
		WHERE owner_id = ? AND deleted_at IS NULL`, ownerID).Scan(&total); err != nil {
		return 0, fmt.Errorf("store: count memories: %w", err)
	}
	return total, nil
}

// AddMemoryAssets links the owner's assets to a memory.
func (s *Store) AddMemoryAssets(ownerID, id string, assetIDs []string) (*Memory, error) {
	if _, err := s.GetMemory(ownerID, id); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: add memory assets: %w", err)
	}
	defer tx.Rollback()
	for _, assetID := range assetIDs {
		assetID = strings.TrimSpace(assetID)
		if assetID == "" {
			continue
		}
		var owned int
		err := tx.QueryRow(`SELECT 1 FROM assets WHERE id = ? AND owner_id = ?`, assetID, ownerID).Scan(&owned)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("store: memory asset lookup: %w", err)
		}
		if _, err := tx.Exec(`INSERT INTO memory_assets(memory_id, asset_id) VALUES(?, ?)
			ON CONFLICT(memory_id, asset_id) DO NOTHING`, id, assetID); err != nil {
			return nil, fmt.Errorf("store: add memory asset: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: add memory assets commit: %w", err)
	}
	if err := s.bumpMemoryUpdateID(ownerID, id); err != nil {
		return nil, err
	}
	return s.GetMemory(ownerID, id)
}

// RemoveMemoryAssets unlinks assets, ignoring ones that were not linked.
func (s *Store) RemoveMemoryAssets(ownerID, id string, assetIDs []string) (*Memory, error) {
	if _, err := s.GetMemory(ownerID, id); err != nil {
		return nil, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: remove memory assets: %w", err)
	}
	defer tx.Rollback()
	for _, assetID := range assetIDs {
		assetID = strings.TrimSpace(assetID)
		if assetID == "" {
			continue
		}
		if _, err := tx.Exec(`DELETE FROM memory_assets WHERE memory_id = ? AND asset_id = ?`,
			id, assetID); err != nil {
			return nil, fmt.Errorf("store: remove memory asset: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: remove memory assets commit: %w", err)
	}
	if err := s.bumpMemoryUpdateID(ownerID, id); err != nil {
		return nil, err
	}
	return s.GetMemory(ownerID, id)
}

// bumpMemoryUpdateID marks a memory as changed so its asset set re-streams.
func (s *Store) bumpMemoryUpdateID(ownerID, id string) error {
	if _, err := s.db.Exec(`UPDATE memories SET update_id = ?, updated_at = ?
		WHERE id = ? AND owner_id = ?`, NewUpdateID(), ts(time.Now().UTC()), id, ownerID); err != nil {
		return fmt.Errorf("store: bump memory update id: %w", err)
	}
	return nil
}

// MemoryAssetLink is one memory-to-asset row as the sync stream sends it.
type MemoryAssetLink struct {
	MemoryID string
	AssetID  string
	UpdateID string
}

// listMemoriesAfterSQL is one range of idx_memories_update per owner. The table
// is small, but the plan is pinned with the rest of the stream so a later edit
// cannot swap it for an owner scan.
var listMemoriesAfterSQL = `SELECT ` + memorySelectColumns + ` FROM memories
		WHERE owner_id = ? AND update_id > ? AND deleted_at IS NULL
		ORDER BY update_id LIMIT ?`

// ListMemoriesAfter returns the owner's memories changed after the checkpoint.
func (s *Store) ListMemoriesAfter(ownerID, afterUpdateID string, limit int) ([]Memory, error) {
	rows, err := s.reader().Query(listMemoriesAfterSQL, ownerID, afterUpdateID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list memories after: %w", err)
	}
	out := make([]Memory, 0, limit)
	for rows.Next() {
		m, err := scanMemory(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: scan memory: %w", err)
		}
		out = append(out, *m)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list memories after: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := s.loadMemoryAssets(out); err != nil {
		return nil, err
	}
	return out, nil
}

// listMemoryAssetsAfterSQL pages the links of the memories past the cursor. Both
// tables are bounded by what the user created, so the only thing pinned here is
// that the cursor stays on idx_memories_update.
var listMemoryAssetsAfterSQL = `SELECT ma.memory_id, ma.asset_id, m.update_id
		FROM memory_assets ma JOIN memories m ON m.id = ma.memory_id
		WHERE m.owner_id = ? AND m.update_id > ? AND m.deleted_at IS NULL
		ORDER BY m.update_id, ma.asset_id LIMIT ?`

// ListMemoryAssetsAfter returns the links of memories changed after the checkpoint.
func (s *Store) ListMemoryAssetsAfter(ownerID, afterUpdateID string, limit int) ([]MemoryAssetLink, error) {
	rows, err := s.reader().Query(listMemoryAssetsAfterSQL, ownerID, afterUpdateID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list memory assets after: %w", err)
	}
	defer rows.Close()
	out := make([]MemoryAssetLink, 0, limit)
	for rows.Next() {
		var link MemoryAssetLink
		if err := rows.Scan(&link.MemoryID, &link.AssetID, &link.UpdateID); err != nil {
			return nil, fmt.Errorf("store: scan memory asset link: %w", err)
		}
		out = append(out, link)
	}
	return out, rows.Err()
}
