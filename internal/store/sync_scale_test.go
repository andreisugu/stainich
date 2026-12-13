package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestSyncAssetExifsQueryPinsUpdateIndex keeps the EXIF stream linear. Driving
// the join from assets and sorting the owner's whole EXIF set for every page
// costs seconds per 500 rows on the live library; the stream must instead walk
// idx_asset_exif_update and stop at the page limit.
func TestSyncAssetExifsQueryPinsUpdateIndex(t *testing.T) {
	s := newTestStore(t)

	rows, err := s.reader().Query("EXPLAIN QUERY PLAN "+listAssetExifsAfterSQL, "owner", "", 500)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			rows.Close()
			t.Fatalf("explain scan: %v", err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("explain close: %v", err)
	}
	joined := strings.Join(plan, "\n")
	if !strings.Contains(joined, "idx_asset_exif_update") {
		t.Fatalf("sync EXIF query does not walk idx_asset_exif_update:\n%s", joined)
	}
	if strings.Contains(joined, "TEMP B-TREE") {
		t.Fatalf("sync EXIF query sorts every row for each page:\n%s", joined)
	}
}

// TestSyncAssetExifsScale220k pins the per-page cost on a production-sized
// library. The old plan sorted the whole EXIF set for every page and spent
// minutes on this loop; a single ordered walk finishes in seconds.
func TestSyncAssetExifsScale220k(t *testing.T) {
	if testing.Short() {
		t.Skip("scale fixture")
	}
	s, err := Open(filepath.Join(t.TempDir(), "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()

	u, err := s.CreateUser("sync-scale@example.com", "Sync Scale", "correct horse battery", true, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	const rows = 220980
	seedLargeLibrary(t, s, u.ID, rows)
	if _, err := s.db.Exec(`INSERT INTO asset_exif (asset_id, updated_at, update_id)
		SELECT a.id, '2026-01-01T00:00:00.000000000Z', 'exif-' || substr(a.id, 6)
		FROM assets a WHERE a.owner_id = ?`, u.ID); err != nil {
		t.Fatalf("seed exif rows: %v", err)
	}

	started := time.Now()
	total := 0
	after := ""
	for {
		page, err := s.ListAssetExifsAfter(u.ID, after, 500)
		if err != nil {
			t.Fatalf("ListAssetExifsAfter: %v", err)
		}
		total += len(page)
		if len(page) < 500 {
			break
		}
		after = page[len(page)-1].UpdateID
	}
	elapsed := time.Since(started)
	if total != rows {
		t.Fatalf("streamed %d exif rows, want %d", total, rows)
	}
	if elapsed > 30*time.Second {
		t.Fatalf("streaming %d exif rows took %v, want < 30s", rows, elapsed)
	}
}
