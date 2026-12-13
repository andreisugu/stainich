package store

// Sync Stream v2's remaining entity types: partners, partner assets and EXIFs,
// stacks, OCR entries and edits. What each one has to answer is the same three
// questions — does it stream, does the cursor resume where it stopped, and does
// a removal leave a tombstone — with one extra rule for the partner types: a
// locked asset never leaves its owner's session.

import (
	"encoding/json"
	"testing"
	"time"
)

// drainPages walks a paged list the way the stream does: one page at a time,
// advancing the cursor to the last update_id seen.
func drainPages[T any](t *testing.T, page func(after string, limit int) ([]T, string, error)) []T {
	t.Helper()
	const pageSize = 1
	out := make([]T, 0, 8)
	after := ""
	for i := 0; i < 64; i++ {
		items, last, err := page(after, pageSize)
		if err != nil {
			t.Fatalf("page after %q: %v", after, err)
		}
		out = append(out, items...)
		if len(items) < pageSize {
			return out
		}
		if last == after {
			t.Fatalf("cursor did not advance past %q", after)
		}
		after = last
	}
	t.Fatalf("paging did not terminate")
	return out
}

// TestPartnerSyncEntities: a partnership is one row with two sides, and both
// sides have to see it appear and, after a removal, disappear.
func TestPartnerSyncEntities(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	me := mustUser(t, s, "sync-partner-me@example.com")
	other := mustUser(t, s, "sync-partner-other@example.com")

	if _, err := s.AddPartner(other.ID, me.ID); err != nil {
		t.Fatalf("share from the other side: %v", err)
	}
	if _, err := s.AddPartner(me.ID, other.ID); err != nil {
		t.Fatalf("share from this side: %v", err)
	}

	for _, userID := range []string{me.ID, other.ID} {
		edges := drainPages(t, func(after string, limit int) ([]PartnerEdge, string, error) {
			page, err := s.ListPartnersAfter(userID, after, limit)
			if err != nil || len(page) == 0 {
				return page, "", err
			}
			return page, page[len(page)-1].UpdateID, nil
		})
		if len(edges) != 2 {
			t.Fatalf("user %s sees %d partnerships, want both directions", userID, len(edges))
		}
		seen := map[string]bool{}
		for _, edge := range edges {
			if edge.UpdateID == "" {
				t.Fatalf("partnership %s -> %s has no cursor", edge.SharedByID, edge.SharedWithID)
			}
			if !edge.InTimeline {
				t.Fatalf("partnership %s -> %s lost inTimeline", edge.SharedByID, edge.SharedWithID)
			}
			seen[edge.SharedByID+"->"+edge.SharedWithID] = true
		}
		if !seen[me.ID+"->"+other.ID] || !seen[other.ID+"->"+me.ID] {
			t.Fatalf("user %s partnerships = %v", userID, seen)
		}
	}

	// Toggling the timeline is a change the stream has to carry.
	before, err := s.ListPartnersAfter(me.ID, "", 0)
	if err != nil || len(before) == 0 {
		t.Fatalf("list partners: %v (%d rows)", err, len(before))
	}
	cursor := before[len(before)-1].UpdateID
	if err := s.SetPartnerTimeline(me.ID, other.ID, false); err != nil {
		t.Fatalf("toggle timeline: %v", err)
	}
	changed, err := s.ListPartnersAfter(me.ID, cursor, 0)
	if err != nil {
		t.Fatalf("list partners after toggle: %v", err)
	}
	if len(changed) != 1 || changed[0].InTimeline {
		t.Fatalf("toggle streamed %#v, want exactly the changed partnership", changed)
	}

	// ---- removal leaves a tombstone on both sides -------------------------
	if err := s.RemovePartner(other.ID, me.ID); err != nil {
		t.Fatalf("remove partner: %v", err)
	}
	// Both sides of the removed pairing see the same tombstone: the user who
	// shared and the user they shared with.
	for _, viewer := range []string{me.ID, other.ID} {
		deletes, err := s.ListPartnerTombstonesAfter(viewer, "")
		if err != nil {
			t.Fatalf("partner tombstones for %s: %v", viewer, err)
		}
		if len(deletes) != 1 {
			t.Fatalf("user %s has %d partner tombstones, want 1", viewer, len(deletes))
		}
		rec := deletes[0]
		if rec.ParentID != other.ID || rec.EntityID != me.ID {
			t.Fatalf("tombstone = %s -> %s, want %s -> %s",
				rec.ParentID, rec.EntityID, other.ID, me.ID)
		}
	}
	// A user outside the pairing sees nothing.
	stranger := mustUser(t, s, "sync-partner-stranger@example.com")
	if got, _ := s.ListPartnerTombstonesAfter(stranger.ID, ""); len(got) != 0 {
		t.Fatalf("a stranger received %d partner tombstones", len(got))
	}
	if left, _ := s.ListPartnersAfter(me.ID, "", 0); len(left) != 1 {
		t.Fatalf("partnerships after removal = %d, want the surviving direction", len(left))
	}
}

// TestPartnerAssetSyncEntities: the recipient streams a partner's assets and
// their EXIF rows, and a locked asset stays behind.
func TestPartnerAssetSyncEntities(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	me := mustUser(t, s, "sync-partner-assets-me@example.com")
	owner := mustUser(t, s, "sync-partner-assets-owner@example.com")
	stranger := mustUser(t, s, "sync-partner-assets-stranger@example.com")
	if _, err := s.AddPartner(owner.ID, me.ID); err != nil {
		t.Fatalf("add partner: %v", err)
	}

	now := time.Now().UTC()
	shared := mustAsset(t, s, owner.ID, "shared.jpg", now, "sum-partner-shared")
	locked := mustAsset(t, s, owner.ID, "locked.jpg", now, "sum-partner-locked")
	if _, err := s.UpdateAssetFields(owner.ID, locked.ID, nil, strPtrOf("locked"), nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("lock asset: %v", err)
	}
	own := mustAsset(t, s, me.ID, "mine.jpg", now, "sum-partner-own")

	assets, err := s.ListPartnerAssetsAfter(me.ID, "", 0)
	if err != nil {
		t.Fatalf("partner assets: %v", err)
	}
	if len(assets) != 1 || assets[0].ID != shared.ID {
		t.Fatalf("partner assets = %d rows, want only the shared one", len(assets))
	}
	if assets[0].UpdateID == "" {
		t.Fatal("a partner asset streamed without a cursor")
	}
	if got, _ := s.ListPartnerAssetsAfter(me.ID, assets[0].UpdateID, 0); len(got) != 0 {
		t.Fatalf("cursor did not resume: %d rows after the checkpoint", len(got))
	}

	exifs, err := s.ListPartnerAssetExifsAfter(me.ID, "", 0)
	if err != nil {
		t.Fatalf("partner exifs: %v", err)
	}
	if len(exifs) != 1 || exifs[0].AssetID != shared.ID {
		t.Fatalf("partner exifs = %#v, want only the shared asset's row", exifs)
	}
	if exifs[0].UpdateID == "" {
		t.Fatal("a partner EXIF streamed without a cursor")
	}

	// A user with no partners sees nothing, and never their own library here.
	if got, _ := s.ListPartnerAssetsAfter(stranger.ID, "", 0); len(got) != 0 {
		t.Fatalf("a stranger received %d partner assets", len(got))
	}
	if got, _ := s.ListPartnerAssetsAfter(owner.ID, "", 0); len(got) != 0 {
		t.Fatalf("the owner received %d of their own assets as partner assets", len(got))
	}
	// The owner's own stream still carries both, locked included.
	if got, _ := s.ListAssetsAfter(owner.ID, "", 0); len(got) != 2 {
		t.Fatalf("owner asset stream = %d rows, want 2", len(got))
	}
	// And the recipient's own timeline is untouched by the share.
	if got, _ := s.ListAssetsAfter(me.ID, "", 0); len(got) != 1 || got[0].ID != own.ID {
		t.Fatalf("recipient asset stream = %d rows, want only their own asset", len(got))
	}
}

// TestStackSyncEntities: a stack has no row of its own, so its cursor has to
// move when its members change and when its primary is chosen.
func TestStackSyncEntities(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	me := mustUser(t, s, "sync-stack-me@example.com")
	partner := mustUser(t, s, "sync-stack-partner@example.com")
	if _, err := s.AddPartner(partner.ID, me.ID); err != nil {
		t.Fatalf("add partner: %v", err)
	}

	now := time.Now().UTC()
	a1 := mustAsset(t, s, partner.ID, "burst1.jpg", now, "sum-stack-1")
	a2 := mustAsset(t, s, partner.ID, "burst2.jpg", now.Add(time.Second), "sum-stack-2")
	stack, err := s.CreateStack(partner.ID, []string{a1.ID, a2.ID})
	if err != nil {
		t.Fatalf("create stack: %v", err)
	}

	stacks, err := s.ListStacksAfter(partner.ID, "", 0)
	if err != nil {
		t.Fatalf("stacks: %v", err)
	}
	if len(stacks) != 1 || stacks[0].ID != stack.ID {
		t.Fatalf("stacks = %#v, want the created one", stacks)
	}
	got := stacks[0]
	if got.PrimaryAssetID != a1.ID || got.OwnerID != partner.ID {
		t.Fatalf("stack = %#v, want primary %q and owner %q", got, a1.ID, partner.ID)
	}
	if got.UpdateID == "" || got.CreatedAt.IsZero() || got.UpdatedAt.IsZero() {
		t.Fatalf("stack %#v is missing the timestamps or the cursor", got)
	}

	// Choosing a primary is a change of the stack, not of the asset's columns.
	if _, err := s.SetStackPrimary(partner.ID, stack.ID, a2.ID); err != nil {
		t.Fatalf("set primary: %v", err)
	}
	changed, err := s.ListStacksAfter(partner.ID, got.UpdateID, 0)
	if err != nil {
		t.Fatalf("stacks after primary: %v", err)
	}
	if len(changed) != 1 || changed[0].PrimaryAssetID != a2.ID {
		t.Fatalf("primary change streamed %#v, want the stack with the new primary", changed)
	}

	// The partner's share is the recipient's PartnerStacksV1.
	shared, err := s.ListPartnerStacksAfter(me.ID, "", 0)
	if err != nil {
		t.Fatalf("partner stacks: %v", err)
	}
	if len(shared) != 1 || shared[0].ID != stack.ID {
		t.Fatalf("partner stacks = %#v, want the shared stack", shared)
	}

	// Dissolving it leaves a StackDeleteV1 tombstone the partner can see.
	if err := s.DeleteStack(partner.ID, stack.ID); err != nil {
		t.Fatalf("delete stack: %v", err)
	}
	deletes, err := s.ListSyncDeletesAfter(partner.ID, "StackDeleteV1", "")
	if err != nil {
		t.Fatalf("stack deletes: %v", err)
	}
	if len(deletes) != 1 || deletes[0].EntityID != stack.ID {
		t.Fatalf("stack tombstones = %#v, want one for %q", deletes, stack.ID)
	}
	partnerDeletes, err := s.ListPartnerSyncDeletesAfter(me.ID, "StackDeleteV1", "")
	if err != nil {
		t.Fatalf("partner stack deletes: %v", err)
	}
	if len(partnerDeletes) != 1 || partnerDeletes[0].EntityID != stack.ID {
		t.Fatalf("partner stack tombstones = %#v, want one for %q", partnerDeletes, stack.ID)
	}
	if left, _ := s.ListStacksAfter(partner.ID, "", 0); len(left) != 0 {
		t.Fatalf("stacks after dissolve = %d, want 0", len(left))
	}
}

// TestAssetOcrSyncEntities: one stored line list is published as one entity per
// line, each with a stable id, and a shorter list leaves tombstones behind.
func TestAssetOcrSyncEntities(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "sync-ocr@example.com")
	now := time.Now().UTC()
	asset := mustAsset(t, s, u.ID, "sign.jpg", now, "sum-ocr")

	two := OCRResult{Text: "SALE 50%", Lines: []OCRLine{
		{Text: "SALE", X1: 0.1, Y1: 0.2, X2: 0.5, Y2: 0.4, Conf: 0.9},
		{Text: "50%", X1: 0.6, Y1: 0.7, X2: 0.9, Y2: 0.8, Conf: 0.5},
	}}
	payload, err := json.Marshal(two)
	if err != nil {
		t.Fatalf("encode ocr: %v", err)
	}
	if err := s.ApplyOCRResult(asset.ID, string(payload)); err != nil {
		t.Fatalf("apply ocr: %v", err)
	}

	entries, err := s.ListAssetOcrAfter(u.ID, "", 0)
	if err != nil {
		t.Fatalf("ocr entries: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("ocr entries = %d, want one per line", len(entries))
	}
	first := entries[0]
	if first.Text != "SALE" || first.AssetID != asset.ID {
		t.Fatalf("first entry = %#v", first)
	}
	// The rectangle becomes the quadrilateral Immich expects.
	if first.X1 != 0.1 || first.Y1 != 0.2 || first.X2 != 0.5 || first.Y2 != 0.2 ||
		first.X3 != 0.5 || first.Y3 != 0.4 || first.X4 != 0.1 || first.Y4 != 0.4 {
		t.Fatalf("corners = %v %v %v %v", first, first.X2, first.X3, first.X4)
	}
	if first.BoxScore != 0.9 || first.TextScore != 0.9 || !first.IsVisible {
		t.Fatalf("scores = %v / %v visible=%v", first.BoxScore, first.TextScore, first.IsVisible)
	}
	if entries[0].ID == entries[1].ID {
		t.Fatal("two lines share one entry id")
	}
	for _, entry := range entries {
		if entry.UpdateID == "" {
			t.Fatal("an OCR entry streamed without a cursor")
		}
	}

	// Re-running OCR with fewer lines: the ids of the survivors are stable and
	// the dropped line leaves a tombstone.
	one := OCRResult{Text: "SALE", Lines: []OCRLine{
		{Text: "SALE", X1: 0.1, Y1: 0.2, X2: 0.5, Y2: 0.4, Conf: 0.9},
	}}
	payload, err = json.Marshal(one)
	if err != nil {
		t.Fatalf("encode ocr: %v", err)
	}
	if err := s.ApplyOCRResult(asset.ID, string(payload)); err != nil {
		t.Fatalf("re-apply ocr: %v", err)
	}
	after, err := s.ListAssetOcrAfter(u.ID, entries[1].UpdateID, 0)
	if err != nil {
		t.Fatalf("ocr entries after: %v", err)
	}
	if len(after) != 1 || after[0].ID != first.ID {
		t.Fatalf("ocr entries after re-run = %#v, want the surviving line with its old id", after)
	}
	deletes, err := s.ListSyncDeletesAfter(u.ID, "AssetOcrDeleteV1", "")
	if err != nil {
		t.Fatalf("ocr deletes: %v", err)
	}
	if len(deletes) != 1 || deletes[0].EntityID != entries[1].ID || deletes[0].ParentID != asset.ID {
		t.Fatalf("ocr tombstones = %#v, want one for the dropped line", deletes)
	}
	if !deletes[0].DeletedAt.After(time.Time{}) {
		t.Fatal("the OCR tombstone has no deletion time")
	}
}

// TestAssetEditSyncEntities: one stored action list is published as one entity
// per action, and removing an action or the whole list leaves tombstones.
func TestAssetEditSyncEntities(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "sync-edits@example.com")
	now := time.Now().UTC()
	asset := mustAsset(t, s, u.ID, "edit.jpg", now, "sum-edits")

	if err := s.SetAssetEdits(u.ID, asset.ID, json.RawMessage(`[
		{"action":"crop","parameters":{"x":1,"y":2,"width":3,"height":4}},
		{"action":"rotate","parameters":{"angle":90}}]`)); err != nil {
		t.Fatalf("set edits: %v", err)
	}
	edits, err := s.ListAssetEditsAfter(u.ID, "", 0)
	if err != nil {
		t.Fatalf("edits: %v", err)
	}
	if len(edits) != 2 {
		t.Fatalf("edits = %d, want one per action", len(edits))
	}
	if edits[0].Action != "crop" || edits[0].Sequence != 0 || edits[1].Sequence != 1 {
		t.Fatalf("edits = %#v", edits)
	}
	if edits[0].AssetID != asset.ID || edits[0].UpdateID == "" {
		t.Fatalf("first edit = %#v", edits[0])
	}
	var params map[string]any
	if err := json.Unmarshal(edits[0].Parameters, &params); err != nil || params["width"] != float64(3) {
		t.Fatalf("crop parameters = %s (%v)", edits[0].Parameters, err)
	}

	// Dropping the second action leaves a tombstone naming its id.
	if err := s.SetAssetEdits(u.ID, asset.ID, json.RawMessage(`[
		{"action":"crop","parameters":{"x":1,"y":2,"width":3,"height":4}}]`)); err != nil {
		t.Fatalf("shrink edits: %v", err)
	}
	remaining, err := s.ListAssetEditsAfter(u.ID, "", 0)
	if err != nil {
		t.Fatalf("edits after shrink: %v", err)
	}
	if len(remaining) != 1 || remaining[0].ID != edits[0].ID {
		t.Fatalf("edits after shrink = %#v, want the crop with its old id", remaining)
	}
	deletes, err := s.ListSyncDeletesAfter(u.ID, "AssetEditDeleteV1", "")
	if err != nil {
		t.Fatalf("edit deletes: %v", err)
	}
	if len(deletes) != 1 || deletes[0].EntityID != edits[1].ID {
		t.Fatalf("edit tombstones = %#v, want one for the dropped action", deletes)
	}

	// Clearing the list leaves a tombstone for what was left.
	if err := s.DeleteAssetEdits(u.ID, asset.ID); err != nil {
		t.Fatalf("delete edits: %v", err)
	}
	deletes, err = s.ListSyncDeletesAfter(u.ID, "AssetEditDeleteV1", "")
	if err != nil {
		t.Fatalf("edit deletes: %v", err)
	}
	if len(deletes) != 2 {
		t.Fatalf("edit tombstones = %d, want both actions", len(deletes))
	}
	if left, _ := s.ListAssetEditsAfter(u.ID, "", 0); len(left) != 0 {
		t.Fatalf("edits after clearing = %d, want 0", len(left))
	}
	if stored, err := s.GetAssetEdits(u.ID, asset.ID); err != nil || string(stored) != "[]" {
		t.Fatalf("stored edits = %s (%v), want an empty list", stored, err)
	}
}

// TestExtraUpdateIDsBackfill: partner rows, OCR rows and edit lists that existed
// before the sync columns were added have to gain a cursor, once, or the stream
// would skip them forever.
func TestExtraUpdateIDsBackfill(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "sync-backfill@example.com")
	partner := mustUser(t, s, "sync-backfill-partner@example.com")

	now := ts(time.Now().UTC())
	if _, err := s.db.Exec(`INSERT INTO partners(owner_id, partner_id, in_timeline, created_at, update_id)
		VALUES(?, ?, 1, ?, '')`, u.ID, partner.ID, now); err != nil {
		t.Fatalf("insert partner: %v", err)
	}
	asset := mustAsset(t, s, u.ID, "old.jpg", time.Now().UTC(), "sum-old")
	for _, stmt := range []string{
		`INSERT INTO asset_ocr(asset_id, text, lines, updated_at, update_id) VALUES(?, 'x', '[]', ?, '')`,
		`INSERT INTO asset_edits(asset_id, edits, updated_at, update_id) VALUES(?, '[]', ?, '')`,
	} {
		if _, err := s.db.Exec(stmt, asset.ID, now); err != nil {
			t.Fatalf("insert row: %v", err)
		}
	}
	if _, err := s.db.Exec(`DELETE FROM meta WHERE "key" = ?`, extraUpdateIDsMarker); err != nil {
		t.Fatalf("clear marker: %v", err)
	}

	if err := s.backfillExtraUpdateIDs(); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	var missing int
	for _, table := range []string{"partners", "asset_ocr", "asset_edits"} {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM ` + table + ` WHERE update_id = ''`).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		missing += n
	}
	if missing != 0 {
		t.Fatalf("%d rows still have no cursor after the backfill", missing)
	}
	if edges, err := s.ListPartnersAfter(u.ID, "", 0); err != nil || len(edges) != 1 {
		t.Fatalf("backfilled partnership = %d rows (%v)", len(edges), err)
	}
	// Running it again is a no-op: the marker stops it and it never rewrites a
	// row that already has a value.
	var before, after string
	if err := s.db.QueryRow(`SELECT update_id FROM partners WHERE owner_id = ? AND partner_id = ?`,
		u.ID, partner.ID).Scan(&before); err != nil {
		t.Fatalf("read cursor: %v", err)
	}
	if err := s.backfillExtraUpdateIDs(); err != nil {
		t.Fatalf("second backfill: %v", err)
	}
	if err := s.db.QueryRow(`SELECT update_id FROM partners WHERE owner_id = ? AND partner_id = ?`,
		u.ID, partner.ID).Scan(&after); err != nil {
		t.Fatalf("read cursor: %v", err)
	}
	if before != after {
		t.Fatalf("the second backfill rewrote a cursor: %q -> %q", before, after)
	}
}

// strPtrOf is a local pointer helper for the visibility argument above.
func strPtrOf(v string) *string { return &v }
