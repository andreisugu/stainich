package store

// The remaining Sync Stream v2 entity types.
//
// Partners, partner assets and partner EXIFs, stacks, OCR entries and edits were
// the last request types the stream answered with nothing. Each one either had
// no way to say "this row changed" (partners, OCR rows, edit lists carried no
// update_id) or lived somewhere that did not look like a table per row: a stack
// is assets.stack_id, and an OCR entry or an edit is one element of a JSON list
// stored on the asset. This file gives all of them a cursor, a page and a
// tombstone without adding a second copy of the data.

import (
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// PartnerEdge is one partnership row as PartnersV1 needs it, seen from either
// side: the user can be the one sharing or the one shared with.
type PartnerEdge struct {
	SharedByID   string
	SharedWithID string
	InTimeline   bool
	CreatedAt    time.Time
	UpdateID     string
}

// SyncStack is one stack as StackV1 / PartnerStackV1 needs it.
//
// A stack has no row of its own: its members point at it through
// assets.stack_id, so its identity, timestamps and cursor are aggregated from
// them, and its primary is the member the user pinned in stack_primary (or the
// oldest member when nobody pinned one).
type SyncStack struct {
	ID             string
	PrimaryAssetID string
	OwnerID        string
	CreatedAt      time.Time
	UpdatedAt      time.Time
	UpdateID       string
}

// AssetOcrEntry is one recognized text line as AssetOcrV1 needs it: Immich
// publishes a quadrilateral per line, while the stored row keeps a rectangle,
// so the four corners are derived from the box.
type AssetOcrEntry struct {
	ID        string
	AssetID   string
	Text      string
	X1        float64
	Y1        float64
	X2        float64
	Y2        float64
	X3        float64
	Y3        float64
	X4        float64
	Y4        float64
	BoxScore  float64
	TextScore float64
	IsVisible bool
	UpdateID  string
}

// AssetEdit is one action in an asset's non-destructive edit list.
type AssetEdit struct {
	ID         string
	AssetID    string
	Action     string
	Parameters json.RawMessage
	Sequence   int
	UpdateID   string
}

// entityIndexID derives the stable id of one entry inside a list-valued table.
//
// asset_ocr and asset_edits hold a JSON list on the asset, but Sync Stream v2
// publishes one entity per element with an id of its own. Hashing the parent and
// the element's position makes that id reproducible: the same line is the same
// entity on every stream, so an upsert replaces rather than duplicates it, and
// the tombstone for a dropped element names the id the client already has.
func entityIndexID(kind, parentID string, index int) string {
	var b [16]byte
	h := sha256.Sum256([]byte(kind + "\x00" + parentID + "\x00" + strconv.Itoa(index)))
	copy(b[:], h[:16])
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		binary.BigEndian.Uint32(b[0:4]),
		binary.BigEndian.Uint16(b[4:6]),
		binary.BigEndian.Uint16(b[6:8]),
		binary.BigEndian.Uint16(b[8:10]),
		b[10:16])
}

// backfillExtraUpdateIDs gives every row that predates the sync-only columns a
// distinct update_id, once.
//
// The values are generated now, not derived from the row's age: a client that
// has never seen these entities has to receive them all, and any value after its
// checkpoint does that. Rows are collected before they are updated because a
// *sql.Rows on the writer owns the only connection.
func (s *Store) backfillExtraUpdateIDs() error {
	var marker string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE "key" = ?`, extraUpdateIDsMarker).Scan(&marker)
	if err == nil && marker == "1" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: extra update ids marker: %w", err)
	}

	type partnerKey struct{ ownerID, partnerID string }
	var partners []partnerKey
	rows, err := s.db.Query(`SELECT owner_id, partner_id FROM partners WHERE update_id = ''`)
	if err != nil {
		return fmt.Errorf("store: extra update ids: %w", err)
	}
	for rows.Next() {
		var k partnerKey
		if err := rows.Scan(&k.ownerID, &k.partnerID); err != nil {
			rows.Close()
			return fmt.Errorf("store: extra update ids: %w", err)
		}
		partners = append(partners, k)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("store: extra update ids: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("store: extra update ids: %w", err)
	}

	assetTables := map[string][]string{}
	for _, table := range []string{"asset_ocr", "asset_edits"} {
		ids, err := s.assetIDsMissingUpdateID(table)
		if err != nil {
			return err
		}
		assetTables[table] = ids
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: extra update ids: %w", err)
	}
	defer tx.Rollback()
	for _, k := range partners {
		if _, err := tx.Exec(`UPDATE partners SET update_id = ? WHERE owner_id = ? AND partner_id = ?`,
			NewUpdateID(), k.ownerID, k.partnerID); err != nil {
			return fmt.Errorf("store: extra update ids: %w", err)
		}
	}
	for table, ids := range assetTables {
		for _, id := range ids {
			if _, err := tx.Exec(`UPDATE `+table+` SET update_id = ? WHERE asset_id = ?`,
				NewUpdateID(), id); err != nil {
				return fmt.Errorf("store: extra update ids: %w", err)
			}
		}
	}
	if _, err := tx.Exec(`INSERT INTO meta("key", value) VALUES(?, '1')
		ON CONFLICT("key") DO UPDATE SET value = excluded.value`, extraUpdateIDsMarker); err != nil {
		return fmt.Errorf("store: extra update ids marker: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: extra update ids: %w", err)
	}
	return nil
}

// assetIDsMissingUpdateID lists the rows of an asset-keyed table that predate
// the update_id column.
func (s *Store) assetIDsMissingUpdateID(table string) ([]string, error) {
	rows, err := s.db.Query(`SELECT asset_id FROM ` + table + ` WHERE update_id = ''`)
	if err != nil {
		return nil, fmt.Errorf("store: extra update ids: %w", err)
	}
	ids := make([]string, 0, 16)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: extra update ids: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: extra update ids: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: extra update ids: %w", err)
	}
	return ids, nil
}

// pruneOCRLineTombstones records AssetOcrDeleteV1 for every line the new OCR
// result no longer has. Their ids are positional, so the client can drop exactly
// the entries that disappeared instead of keeping stale text on the image.
func pruneOCRLineTombstones(ex execer, ownerID, assetID, previousLines string, newCount int, deletedAt string) error {
	var previous []json.RawMessage
	_ = json.Unmarshal([]byte(previousLines), &previous)
	if len(previous) <= newCount {
		return nil
	}
	for i := newCount; i < len(previous); i++ {
		_, err := ex.Exec(`INSERT INTO sync_deletes
			(entity_type, entity_id, parent_id, owner_id, deleted_at, update_id)
			VALUES('AssetOcrDeleteV1', ?, ?, ?, ?, ?)
			ON CONFLICT(entity_type, entity_id, parent_id) DO UPDATE SET
				deleted_at = excluded.deleted_at, update_id = excluded.update_id`,
			entityIndexID("ocr", assetID, i), assetID, ownerID, deletedAt, NewUpdateID())
		if err != nil {
			return fmt.Errorf("store: ocr tombstone: %w", err)
		}
	}
	return nil
}

// ListPartnersAfter streams the partnerships a user is part of, from either
// side: Immich publishes PartnerV1 to the sharer and to the recipient.
func (s *Store) ListPartnersAfter(userID, afterUpdateID string, limit int) ([]PartnerEdge, error) {
	rows, err := s.reader().Query(`SELECT owner_id, partner_id, in_timeline, created_at, update_id
		FROM partners
		WHERE (owner_id = ? OR partner_id = ?) AND update_id > ?
		ORDER BY update_id ASC LIMIT ?`, userID, userID, afterUpdateID, limitOrAll(limit))
	if err != nil {
		return nil, fmt.Errorf("store: list partners after: %w", err)
	}
	out := make([]PartnerEdge, 0, 8)
	for rows.Next() {
		var (
			edge      PartnerEdge
			inTime    int
			createdAt string
		)
		if err := rows.Scan(&edge.SharedByID, &edge.SharedWithID, &inTime, &createdAt, &edge.UpdateID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list partners after: %w", err)
		}
		edge.InTimeline = inTime != 0
		if edge.CreatedAt, err = parseTime(createdAt); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, edge)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list partners after: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list partners after: %w", err)
	}
	return out, nil
}

// ListPartnerAssetsAfter pages the assets partners shared with this user. Locked
// assets never leave their owner's session, so they are excluded here rather
// than filtered afterwards.
func (s *Store) ListPartnerAssetsAfter(userID, afterUpdateID string, limit int) ([]Asset, error) {
	rows, err := s.reader().Query(`SELECT `+assetSelectColumns+` FROM assets a
		JOIN partners p ON p.owner_id = a.owner_id
		WHERE p.partner_id = ? AND a.visibility <> 'locked' AND a.update_id > ?
		ORDER BY a.update_id ASC LIMIT ?`, userID, afterUpdateID, limitOrAll(limit))
	if err != nil {
		return nil, fmt.Errorf("store: list partner assets after: %w", err)
	}
	out := make([]Asset, 0, 64)
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list partner assets after: %w", err)
		}
		out = append(out, *a)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list partner assets after: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list partner assets after: %w", err)
	}
	return out, nil
}

// ListPartnerAssetExifsAfter pages the EXIF rows of the partner assets above,
// under the same locked-asset rule.
func (s *Store) ListPartnerAssetExifsAfter(userID, afterUpdateID string, limit int) ([]AssetExif, error) {
	rows, err := s.reader().Query(`SELECT `+exifSelectColumns+` FROM asset_exif e
		JOIN assets a ON a.id = e.asset_id
		JOIN partners p ON p.owner_id = a.owner_id
		WHERE p.partner_id = ? AND a.visibility <> 'locked' AND e.update_id > ?
		ORDER BY e.update_id ASC LIMIT ?`, userID, afterUpdateID, limitOrAll(limit))
	if err != nil {
		return nil, fmt.Errorf("store: list partner exifs after: %w", err)
	}
	out := make([]AssetExif, 0, 64)
	for rows.Next() {
		ex, err := scanExif(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list partner exifs after: %w", err)
		}
		out = append(out, *ex)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list partner exifs after: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list partner exifs after: %w", err)
	}
	return out, nil
}

// stackSyncSelect is shared by the owner and partner stack streams. The cursor
// is the newest update_id among the members, which is why every stack mutation
// (create, primary change, dissolve) bumps them.
//
// The primary is looked up by the partial index idx_assets_stack in both
// subqueries, so this stays a walk of the stacked rows only, not the library.
const stackSyncSelect = `SELECT a.stack_id, MIN(a.created_at), MAX(a.updated_at),
		MAX(a.update_id) AS uid, a.owner_id,
		COALESCE(
			(SELECT sp.primary_asset_id FROM stack_primary sp
				WHERE sp.stack_id = a.stack_id AND sp.owner_id = a.owner_id),
			(SELECT m.id FROM assets m
				WHERE m.owner_id = a.owner_id AND m.stack_id = a.stack_id AND m.deleted_at IS NULL
				ORDER BY m.file_created_at ASC, m.id ASC LIMIT 1)
		) AS primary_asset_id
	FROM assets a
	WHERE a.deleted_at IS NULL AND a.stack_id IS NOT NULL AND a.stack_id <> '' AND `

// listStacksAfterSQL pages one owner's stacks.
var listStacksAfterSQL = stackSyncSelect + `a.owner_id = ?
	GROUP BY a.stack_id, a.owner_id
	HAVING MAX(a.update_id) > ?
	ORDER BY uid ASC LIMIT ?`

// listPartnerStacksAfterSQL pages the stacks owned by this user's partners.
var listPartnerStacksAfterSQL = stackSyncSelect + `a.owner_id IN
		(SELECT p.owner_id FROM partners p WHERE p.partner_id = ?)
	  AND a.visibility <> 'locked'
	GROUP BY a.stack_id, a.owner_id
	HAVING MAX(a.update_id) > ?
	ORDER BY uid ASC LIMIT ?`

// ListStacksAfter streams an owner's changed stacks.
func (s *Store) ListStacksAfter(ownerID, afterUpdateID string, limit int) ([]SyncStack, error) {
	return s.listStacks(listStacksAfterSQL, ownerID, afterUpdateID, limit)
}

// ListPartnerStacksAfter streams the stacks of the users who shared with this
// one, under the same locked-asset rule as the partner assets.
func (s *Store) ListPartnerStacksAfter(userID, afterUpdateID string, limit int) ([]SyncStack, error) {
	return s.listStacks(listPartnerStacksAfterSQL, userID, afterUpdateID, limit)
}

func (s *Store) listStacks(query, ownerID, afterUpdateID string, limit int) ([]SyncStack, error) {
	rows, err := s.reader().Query(query, ownerID, afterUpdateID, limitOrAll(limit))
	if err != nil {
		return nil, fmt.Errorf("store: list stacks after: %w", err)
	}
	out := make([]SyncStack, 0, 8)
	for rows.Next() {
		var (
			stack     SyncStack
			createdAt string
			updatedAt string
			primary   sql.NullString
		)
		if err := rows.Scan(&stack.ID, &createdAt, &updatedAt, &stack.UpdateID,
			&stack.OwnerID, &primary); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list stacks after: %w", err)
		}
		stack.PrimaryAssetID = primary.String
		var scanErr error
		if stack.CreatedAt, scanErr = parseTime(createdAt); scanErr != nil {
			rows.Close()
			return nil, scanErr
		}
		if stack.UpdatedAt, scanErr = parseTime(updatedAt); scanErr != nil {
			rows.Close()
			return nil, scanErr
		}
		out = append(out, stack)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list stacks after: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list stacks after: %w", err)
	}
	return out, nil
}

// ListAssetOcrAfter pages an owner's OCR rows and expands each stored line list
// into one AssetOcrV1 entity per line.
func (s *Store) ListAssetOcrAfter(ownerID, afterUpdateID string, limit int) ([]AssetOcrEntry, error) {
	rows, err := s.reader().Query(`SELECT oc.asset_id, oc.lines, oc.update_id
		FROM asset_ocr oc JOIN assets a ON a.id = oc.asset_id
		WHERE a.owner_id = ? AND oc.update_id > ?
		ORDER BY oc.update_id ASC LIMIT ?`, ownerID, afterUpdateID, limitOrAll(limit))
	if err != nil {
		return nil, fmt.Errorf("store: list ocr after: %w", err)
	}
	out := make([]AssetOcrEntry, 0, 64)
	for rows.Next() {
		var (
			assetID  string
			lines    string
			updateID string
		)
		if err := rows.Scan(&assetID, &lines, &updateID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list ocr after: %w", err)
		}
		var parsed []OCRLine
		if lines != "" {
			_ = json.Unmarshal([]byte(lines), &parsed)
		}
		for i := range parsed {
			line := &parsed[i]
			out = append(out, AssetOcrEntry{
				ID:        entityIndexID("ocr", assetID, i),
				AssetID:   assetID,
				Text:      line.Text,
				X1:        line.X1,
				Y1:        line.Y1,
				X2:        line.X2,
				Y2:        line.Y1,
				X3:        line.X2,
				Y3:        line.Y2,
				X4:        line.X1,
				Y4:        line.Y2,
				BoxScore:  line.Conf,
				TextScore: line.Conf,
				IsVisible: true,
				UpdateID:  updateID,
			})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list ocr after: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list ocr after: %w", err)
	}
	return out, nil
}

// ListAssetEditsAfter pages an owner's edit lists and expands each list into one
// AssetEditV1 entity per action, in the order the app sent them.
func (s *Store) ListAssetEditsAfter(ownerID, afterUpdateID string, limit int) ([]AssetEdit, error) {
	rows, err := s.reader().Query(`SELECT e.asset_id, e.edits, e.update_id
		FROM asset_edits e JOIN assets a ON a.id = e.asset_id
		WHERE a.owner_id = ? AND e.update_id > ?
		ORDER BY e.update_id ASC LIMIT ?`, ownerID, afterUpdateID, limitOrAll(limit))
	if err != nil {
		return nil, fmt.Errorf("store: list edits after: %w", err)
	}
	out := make([]AssetEdit, 0, 16)
	for rows.Next() {
		var (
			assetID  string
			raw      string
			updateID string
		)
		if err := rows.Scan(&assetID, &raw, &updateID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list edits after: %w", err)
		}
		var actions []struct {
			Action     string          `json:"action"`
			Parameters json.RawMessage `json:"parameters"`
		}
		if raw != "" {
			if err := json.Unmarshal([]byte(raw), &actions); err != nil {
				rows.Close()
				return nil, fmt.Errorf("store: list edits after: malformed edit list for %q: %w", assetID, err)
			}
		}
		for i, action := range actions {
			params := action.Parameters
			if len(params) == 0 {
				params = json.RawMessage("{}")
			}
			out = append(out, AssetEdit{
				ID:         entityIndexID("edit", assetID, i),
				AssetID:    assetID,
				Action:     action.Action,
				Parameters: params,
				Sequence:   i,
				UpdateID:   updateID,
			})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list edits after: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list edits after: %w", err)
	}
	return out, nil
}

// ListPartnerTombstonesAfter streams the PartnerDeleteV1 rows a user is part of.
//
// A partnership tombstone names the pair rather than an owner, because the user
// it has to reach may be the recipient, whose id is not the row's owner_id. It
// therefore matches when the user appears on either side, which no other
// tombstone type can mis-hit.
func (s *Store) ListPartnerTombstonesAfter(userID, afterUpdateID string) ([]SyncDeleteRecord, error) {
	rows, err := s.reader().Query(`SELECT d.entity_type, d.entity_id, d.parent_id, d.owner_id,
			d.deleted_at, d.update_id
		FROM sync_deletes d
		WHERE d.entity_type = 'PartnerDeleteV1' AND (d.entity_id = ? OR d.parent_id = ?)
		  AND d.update_id > ?
		ORDER BY d.update_id ASC`, userID, userID, afterUpdateID)
	if err != nil {
		return nil, fmt.Errorf("store: list partner tombstones: %w", err)
	}
	out := make([]SyncDeleteRecord, 0, 8)
	for rows.Next() {
		var (
			rec       SyncDeleteRecord
			deletedAt string
		)
		if err := rows.Scan(&rec.EntityType, &rec.EntityID, &rec.ParentID, &rec.OwnerID,
			&deletedAt, &rec.UpdateID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list partner tombstones: %w", err)
		}
		if rec.DeletedAt, err = parseTime(deletedAt); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list partner tombstones: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list partner tombstones: %w", err)
	}
	return out, nil
}

// ListPartnerSyncDeletesAfter streams the tombstones for rows a partner owns.
//
// The recipient cannot join partners to find them: an AssetDeleteV1 tombstone is
// written under the owner's id, which is the partner's, and the partnership row
// itself may already be gone. The join is therefore on the partners table only,
// which is exactly the set of owners the user is allowed to see.
func (s *Store) ListPartnerSyncDeletesAfter(userID, entityType, afterUpdateID string) ([]SyncDeleteRecord, error) {
	rows, err := s.reader().Query(`SELECT d.entity_type, d.entity_id, d.parent_id, d.owner_id,
			d.deleted_at, d.update_id
		FROM sync_deletes d JOIN partners p ON p.owner_id = d.owner_id
		WHERE p.partner_id = ? AND d.entity_type = ? AND d.update_id > ?
		ORDER BY d.update_id ASC`, userID, entityType, afterUpdateID)
	if err != nil {
		return nil, fmt.Errorf("store: list partner deletes: %w", err)
	}
	out := make([]SyncDeleteRecord, 0, 32)
	for rows.Next() {
		var (
			rec       SyncDeleteRecord
			deletedAt string
		)
		if err := rows.Scan(&rec.EntityType, &rec.EntityID, &rec.ParentID, &rec.OwnerID,
			&deletedAt, &rec.UpdateID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list partner deletes: %w", err)
		}
		if rec.DeletedAt, err = parseTime(deletedAt); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list partner deletes: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list partner deletes: %w", err)
	}
	return out, nil
}
