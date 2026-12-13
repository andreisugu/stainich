package store

// assets_fts is keyed by the asset's own rowid. These tests pin the three things
// that makes true of: every write path keeps the two rowids equal, a database
// written before that is realigned on open (without losing OCR text), and a
// delete by rowid really is a point lookup rather than a scan of the content
// table — which is the whole reason for the layout.

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// assertFTSRowidsAlign checks both directions of the invariant: no search row
// points at a different asset than its rowid, and every asset has a search row.
func assertFTSRowidsAlign(t *testing.T, s *Store) {
	t.Helper()
	var misaligned int
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM assets_fts f
		JOIN assets a ON a.rowid = f.rowid WHERE a.id <> f.asset_id`).Scan(&misaligned); err != nil {
		t.Fatalf("check misaligned fts rows: %v", err)
	}
	if misaligned != 0 {
		t.Fatalf("%d assets_fts rows point at a different asset than their rowid", misaligned)
	}
	var missing int
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM assets a
		WHERE NOT EXISTS (SELECT 1 FROM assets_fts f WHERE f.rowid = a.rowid)`).Scan(&missing); err != nil {
		t.Fatalf("check missing fts rows: %v", err)
	}
	if missing != 0 {
		t.Fatalf("%d assets have no search row at their rowid", missing)
	}
}

// ftsRowidFor returns the rowid the search index holds for an asset, and its
// asset_id as stored there.
func ftsRowidFor(t *testing.T, s *Store, assetID string) int64 {
	t.Helper()
	var rowid int64
	if err := s.reader().QueryRow(`SELECT rowid FROM assets WHERE id = ?`, assetID).Scan(&rowid); err != nil {
		t.Fatalf("rowid of asset %q: %v", assetID, err)
	}
	var stored string
	if err := s.reader().QueryRow(`SELECT asset_id FROM assets_fts WHERE rowid = ?`, rowid).Scan(&stored); err != nil {
		t.Fatalf("fts row at rowid %d: %v", rowid, err)
	}
	if stored != assetID {
		t.Fatalf("fts rowid %d holds %q, want %q", rowid, stored, assetID)
	}
	return rowid
}

func ftsMatchCount(t *testing.T, s *Store, query string) int {
	t.Helper()
	var n int
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM assets_fts WHERE assets_fts MATCH ?`, query).Scan(&n); err != nil {
		t.Fatalf("fts match %q: %v", query, err)
	}
	return n
}

func TestFTSRowidsFollowAssetRowids(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "fts@example.com")
	now := time.Now().UTC()

	first := mustAsset(t, s, u.ID, "harbour.jpg", now, "sum-fts-1")
	assertFTSRowidsAlign(t, s)
	firstRowid := ftsRowidFor(t, s, first.ID)

	// An OCR result rewrites the row; it must land on the same rowid, or the old
	// row stays behind and the new one detaches from the asset.
	if err := s.ApplyOCRResult(first.ID, `{"text":"FARMACIA IBUPROFEN","lines":[]}`); err != nil {
		t.Fatalf("apply ocr: %v", err)
	}
	assertFTSRowidsAlign(t, s)
	if got := ftsRowidFor(t, s, first.ID); got != firstRowid {
		t.Fatalf("ocr moved the fts row from rowid %d to %d", firstRowid, got)
	}
	if n := ftsMatchCount(t, s, "IBUPROFEN"); n != 1 {
		t.Fatalf("ocr text is not searchable (%d hits)", n)
	}

	// A description edit goes through reindexAsset as well.
	if _, err := s.UpdateAssetFields(u.ID, first.ID, nil, nil, ptrString("a ferry at dawn"), nil, nil, nil, nil); err != nil {
		t.Fatalf("update asset fields: %v", err)
	}
	assertFTSRowidsAlign(t, s)
	if n := ftsMatchCount(t, s, "ferry"); n != 1 {
		t.Fatalf("updated description is not searchable (%d hits)", n)
	}

	// A second asset, so a misaligned delete would be visible as the wrong row
	// disappearing.
	second := mustAsset(t, s, u.ID, "station.jpg", now.Add(time.Minute), "sum-fts-2")
	assertFTSRowidsAlign(t, s)
	ftsRowidFor(t, s, second.ID)

	if _, err := s.HardDeleteAssets(u.ID, []string{first.ID}); err != nil {
		t.Fatalf("hard delete: %v", err)
	}
	assertFTSRowidsAlign(t, s)
	var leftover int
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM assets_fts WHERE rowid = ?`, firstRowid).Scan(&leftover); err != nil {
		t.Fatalf("count leftovers: %v", err)
	}
	if leftover != 0 {
		t.Fatalf("the deleted asset's search row survived")
	}
	if n := ftsMatchCount(t, s, "ferry"); n != 0 {
		t.Fatalf("a hard-deleted asset is still searchable (%d hits)", n)
	}
}

// TestFTSRowidBackfillRealignsExistingIndex covers the upgrade path: a database
// whose assets_fts rows were inserted with their own rowids is realigned once on
// open, and the rebuild keeps every column — an earlier bulk rebuild here dropped
// the OCR text and lost every recognized word from search.
func TestFTSRowidBackfillRealignsExistingIndex(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "fts.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	u := mustUser(t, s, "old@example.com")
	now := time.Now().UTC()
	first := mustAsset(t, s, u.ID, "receipt.jpg", now, "sum-old-1")
	second := mustAsset(t, s, u.ID, "tram.jpg", now.Add(time.Minute), "sum-old-2")
	if err := s.ApplyOCRResult(first.ID, `{"text":"TOTAL DUE 1492 RON","lines":[]}`); err != nil {
		t.Fatalf("apply ocr: %v", err)
	}

	// Rewind to the old layout: search rows numbered 1..n by insertion instead of
	// sharing the asset's rowid, plus the stale text a real old database has.
	if _, err := s.db.Exec(`DELETE FROM assets_fts`); err != nil {
		t.Fatalf("clear fts: %v", err)
	}
	for i, id := range []string{second.ID, first.ID} {
		if _, err := s.db.Exec(`INSERT INTO assets_fts(rowid, asset_id, text) VALUES(?, ?, 'stale text')`,
			int64(900+i), id); err != nil {
			t.Fatalf("insert misaligned fts row: %v", err)
		}
	}
	if _, err := s.db.Exec(`DELETE FROM meta WHERE "key" = ?`, ftsRowidMarker); err != nil {
		t.Fatalf("drop marker: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	reopened, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	assertFTSRowidsAlign(t, reopened)
	ftsRowidFor(t, reopened, first.ID)
	ftsRowidFor(t, reopened, second.ID)
	// The rebuild is what the marker claims it is.
	var marker string
	if err := reopened.reader().QueryRow(`SELECT value FROM meta WHERE "key" = ?`, ftsRowidMarker).Scan(&marker); err != nil {
		t.Fatalf("read marker: %v", err)
	}
	if marker != "1" {
		t.Fatalf("marker is %q, want \"1\"", marker)
	}
	// Every column the index is meant to hold survived the rebuild: the EXIF
	// description, the EXIF profile description, and the OCR text.
	if n := ftsMatchCount(t, reopened, "TOTAL"); n != 1 {
		t.Fatalf("the backfill dropped the OCR text (%d hits)", n)
	}
	if n := ftsMatchCount(t, reopened, "receipt"); n != 1 {
		t.Fatalf("the backfill dropped the file name (%d hits)", n)
	}
	if n := ftsMatchCount(t, reopened, "stale"); n != 0 {
		t.Fatalf("the stale text survived the backfill (%d hits)", n)
	}
	var withText int
	if err := reopened.reader().QueryRow(`SELECT COUNT(*) FROM assets_fts WHERE text <> ''`).Scan(&withText); err != nil {
		t.Fatalf("count indexed text: %v", err)
	}
	if withText != 2 {
		t.Fatalf("%d of 2 search rows carry text", withText)
	}
}

// TestFTSDeleteByRowidIsPointLookup pins the reason for the layout. asset_id is
// UNINDEXED, so a delete by asset_id has nothing to search on and the statement
// opens a cursor over every row (VNext); a delete by rowid filters inside the
// virtual table and never iterates (VFilter alone). FTS5 also marks the planned
// rowid constraint with a trailing '=' in the query plan.
func TestFTSDeleteByRowidIsPointLookup(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "plan@example.com")
	mustAsset(t, s, u.ID, "plan.jpg", time.Now().UTC(), "sum-plan-1")

	plan := func(query string) string {
		t.Helper()
		rows, err := s.db.Query(query, int64(1))
		if err != nil {
			t.Fatalf("explain %q: %v", query, err)
		}
		defer rows.Close()
		var details []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("scan plan: %v", err)
			}
			details = append(details, detail)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("plan rows: %v", err)
		}
		return strings.Join(details, " | ")
	}
	vmOps := func(query string) []string {
		t.Helper()
		rows, err := s.db.Query(query, int64(1))
		if err != nil {
			t.Fatalf("explain %q: %v", query, err)
		}
		defer rows.Close()
		var ops []string
		for rows.Next() {
			var addr, p1, p2, p3 int
			var op string
			var p4, p5, comment sql.NullString
			if err := rows.Scan(&addr, &op, &p1, &p2, &p3, &p4, &p5, &comment); err != nil {
				t.Fatalf("scan bytecode: %v", err)
			}
			ops = append(ops, op)
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("bytecode rows: %v", err)
		}
		return ops
	}

	byRowid := plan(`EXPLAIN QUERY PLAN DELETE FROM assets_fts WHERE rowid = ?`)
	if !strings.HasSuffix(strings.TrimSpace(byRowid), "=") {
		t.Fatalf("the rowid delete is not planned as a rowid lookup: %q", byRowid)
	}
	ops := vmOps(`EXPLAIN DELETE FROM assets_fts WHERE rowid = ?`)
	if !slices.Contains(ops, "VFilter") {
		t.Fatalf("no vtab filter in the rowid delete: %v", ops)
	}
	if slices.Contains(ops, "VNext") {
		t.Fatalf("the rowid delete still walks the content table: %v", ops)
	}
	if slices.Contains(ops, "VColumn") {
		t.Fatalf("the rowid delete still reads a column per row: %v", ops)
	}

	// The old shape, for contrast: deleting by the UNINDEXED column opens a
	// cursor and iterates it. Kept as documentation of what was fixed rather than
	// as a load-bearing assertion.
	if old := plan(`EXPLAIN QUERY PLAN DELETE FROM assets_fts WHERE asset_id = ?`); strings.HasSuffix(strings.TrimSpace(old), "=") {
		t.Fatalf("deleting by asset_id was planned as a lookup after all: %q", old)
	}
}
