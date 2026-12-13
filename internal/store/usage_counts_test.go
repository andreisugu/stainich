package store

// asset_usage_counts is the storage-totals aggregate the API reads for
// /api/users/me, /api/server/stats and search statistics. These tests pin every
// way the table can change: the three triggers, the one-time backfill, and the
// rebuild that finishes an import.

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// usageRow reads one aggregate cell. It returns ok=false when no row exists,
// which is what an emptied bucket must look like: a leftover row with count 0
// would make the primary-key sum right and every per-bucket question wrong.
func usageRow(t *testing.T, s *Store, ownerID, visibility string, trashed int, assetType string) (count, bytes int64, ok bool) {
	t.Helper()
	err := s.reader().QueryRow(`SELECT count, bytes FROM asset_usage_counts
		WHERE owner_id = ? AND visibility = ? AND trashed = ? AND type = ?`,
		ownerID, visibility, trashed, assetType).Scan(&count, &bytes)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, false
	}
	if err != nil {
		t.Fatalf("read usage row %s/%s/%d/%s: %v", ownerID, visibility, trashed, assetType, err)
	}
	return count, bytes, true
}

func usageKey(ownerID, visibility string, trashed int, assetType string) string {
	return ownerID + "|" + visibility + "|" + strconv.Itoa(trashed) + "|" + assetType
}

// assertUsageMatchesAssets compares the whole aggregate with a fresh scan of the
// assets table. Anything the triggers missed shows up here as a missing row.
func assertUsageMatchesAssets(t *testing.T, s *Store, context string) {
	t.Helper()
	rows, err := s.reader().Query(`SELECT owner_id, visibility,
			CASE WHEN deleted_at IS NULL THEN 0 ELSE 1 END, type, COUNT(*), COALESCE(SUM(size_bytes), 0)
		FROM assets GROUP BY 1, 2, 3, 4`)
	if err != nil {
		t.Fatalf("%s: usage oracle: %v", context, err)
	}
	want := map[string][2]int64{}
	for rows.Next() {
		var owner, visibility, assetType string
		var trashed int
		var count, bytes int64
		if err := rows.Scan(&owner, &visibility, &trashed, &assetType, &count, &bytes); err != nil {
			rows.Close()
			t.Fatalf("%s: usage oracle scan: %v", context, err)
		}
		want[usageKey(owner, visibility, trashed, assetType)] = [2]int64{count, bytes}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("%s: usage oracle rows: %v", context, err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("%s: usage oracle close: %v", context, err)
	}

	rows, err = s.reader().Query(`SELECT owner_id, visibility, trashed, type, count, bytes FROM asset_usage_counts`)
	if err != nil {
		t.Fatalf("%s: read aggregate: %v", context, err)
	}
	got := map[string][2]int64{}
	for rows.Next() {
		var owner, visibility, assetType string
		var trashed int
		var count, bytes int64
		if err := rows.Scan(&owner, &visibility, &trashed, &assetType, &count, &bytes); err != nil {
			rows.Close()
			t.Fatalf("%s: aggregate scan: %v", context, err)
		}
		got[usageKey(owner, visibility, trashed, assetType)] = [2]int64{count, bytes}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("%s: aggregate rows: %v", context, err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("%s: aggregate close: %v", context, err)
	}

	if len(got) != len(want) {
		t.Fatalf("%s: %d aggregate rows, %d in assets: got %v, want %v", context, len(got), len(want), got, want)
	}
	for key, wantRow := range want {
		gotRow, ok := got[key]
		if !ok {
			t.Fatalf("%s: aggregate is missing %s (want %v)", context, key, wantRow)
		}
		if gotRow != wantRow {
			t.Fatalf("%s: aggregate row %s = %v, want %v", context, key, gotRow, wantRow)
		}
	}
}

// TestUsageCountsTrackInserts checks the insert trigger, including that the byte
// total is the sum of size_bytes rather than the row count.
func TestUsageCountsTrackInserts(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "usage-insert@example.com")
	other := mustUser(t, s, "usage-insert-other@example.com")
	base := time.Date(2024, time.June, 1, 12, 0, 0, 0, time.UTC)

	image := mustAsset(t, s, owner.ID, "usage-image.jpg", base, "c-usage-image")
	video := &Asset{
		OwnerID:       owner.ID,
		Type:          "VIDEO",
		OriginalPath:  "immich/library/usage-video.mp4",
		Checksum:      "c-usage-video",
		SizeBytes:     4096,
		FileCreatedAt: base.Add(time.Hour),
	}
	if err := s.UpsertAsset(video); err != nil {
		t.Fatalf("upsert video: %v", err)
	}
	mustAsset(t, s, other.ID, "usage-foreign.jpg", base, "c-usage-foreign")

	if count, bytes, ok := usageRow(t, s, owner.ID, "timeline", 0, "IMAGE"); !ok || count != 1 || bytes != image.SizeBytes {
		t.Fatalf("image bucket = %d/%d (ok=%v), want 1/%d", count, bytes, ok, image.SizeBytes)
	}
	if count, bytes, ok := usageRow(t, s, owner.ID, "timeline", 0, "VIDEO"); !ok || count != 1 || bytes != 4096 {
		t.Fatalf("video bucket = %d/%d (ok=%v), want 1/4096", count, bytes, ok)
	}
	if count, _, ok := usageRow(t, s, other.ID, "timeline", 0, "IMAGE"); !ok || count != 1 {
		t.Fatalf("second owner's bucket = %d (ok=%v), want 1", count, ok)
	}
	assertUsageMatchesAssets(t, s, "after inserts")
}

// TestUsageCountsTrackSizeUpdate covers the update trigger's bytes column: a
// re-upload that corrects a file size must move the total, not just the count.
func TestUsageCountsTrackSizeUpdate(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "usage-size@example.com")
	base := time.Date(2024, time.June, 2, 12, 0, 0, 0, time.UTC)
	asset := mustAsset(t, s, owner.ID, "usage-size.jpg", base, "c-usage-size")

	if _, err := s.db.Exec(`UPDATE assets SET size_bytes = 8192 WHERE id = ?`, asset.ID); err != nil {
		t.Fatalf("update size: %v", err)
	}
	if count, bytes, ok := usageRow(t, s, owner.ID, "timeline", 0, "IMAGE"); !ok || count != 1 || bytes != 8192 {
		t.Fatalf("bucket after size update = %d/%d (ok=%v), want 1/8192", count, bytes, ok)
	}
	assertUsageMatchesAssets(t, s, "after size update")

	// The same asset upserted again with a new size is the path a re-upload takes.
	asset.SizeBytes = 2048
	if err := s.UpsertAsset(asset); err != nil {
		t.Fatalf("re-upsert asset: %v", err)
	}
	if count, bytes, ok := usageRow(t, s, owner.ID, "timeline", 0, "IMAGE"); !ok || count != 1 || bytes != 2048 {
		t.Fatalf("bucket after re-upsert = %d/%d (ok=%v), want 1/2048", count, bytes, ok)
	}
	assertUsageMatchesAssets(t, s, "after re-upsert")
}

// TestUsageCountsFollowVisibilityAndTrash walks an asset through the states that
// move it between rows: timeline, archive, locked, the trash and back, then a hard
// delete that empties its bucket entirely.
func TestUsageCountsFollowVisibilityAndTrash(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "usage-move@example.com")
	base := time.Date(2024, time.July, 1, 12, 0, 0, 0, time.UTC)
	asset := mustAsset(t, s, owner.ID, "usage-move.jpg", base, "c-usage-move")

	setVisibility := func(value string) {
		t.Helper()
		v := value
		if _, err := s.UpdateAssetFields(owner.ID, asset.ID, nil, &v, nil, nil, nil, nil, nil); err != nil {
			t.Fatalf("set visibility %q: %v", value, err)
		}
	}

	setVisibility("archive")
	if _, _, ok := usageRow(t, s, owner.ID, "timeline", 0, "IMAGE"); ok {
		t.Fatal("timeline bucket still exists after moving the asset to the archive")
	}
	if count, bytes, ok := usageRow(t, s, owner.ID, "archive", 0, "IMAGE"); !ok || count != 1 || bytes != asset.SizeBytes {
		t.Fatalf("archive bucket = %d/%d (ok=%v), want 1/%d", count, bytes, ok, asset.SizeBytes)
	}
	assertUsageMatchesAssets(t, s, "after archive")

	setVisibility("locked")
	if count, _, ok := usageRow(t, s, owner.ID, "locked", 0, "IMAGE"); !ok || count != 1 {
		t.Fatalf("locked bucket = %d (ok=%v), want 1", count, ok)
	}
	if _, _, ok := usageRow(t, s, owner.ID, "archive", 0, "IMAGE"); ok {
		t.Fatal("archive bucket survived the move to the locked folder")
	}
	assertUsageMatchesAssets(t, s, "after locked")

	if err := s.TrashAssets(owner.ID, []string{asset.ID}); err != nil {
		t.Fatalf("trash asset: %v", err)
	}
	if count, bytes, ok := usageRow(t, s, owner.ID, "locked", 1, "IMAGE"); !ok || count != 1 || bytes != asset.SizeBytes {
		t.Fatalf("trashed bucket = %d/%d (ok=%v), want 1/%d", count, bytes, ok, asset.SizeBytes)
	}
	if _, _, ok := usageRow(t, s, owner.ID, "locked", 0, "IMAGE"); ok {
		t.Fatal("live bucket survived the trash")
	}
	assertUsageMatchesAssets(t, s, "after trash")

	if err := s.RestoreAssets(owner.ID, []string{asset.ID}); err != nil {
		t.Fatalf("restore asset: %v", err)
	}
	if count, _, ok := usageRow(t, s, owner.ID, "locked", 0, "IMAGE"); !ok || count != 1 {
		t.Fatalf("restored bucket = %d (ok=%v), want 1", count, ok)
	}
	if _, _, ok := usageRow(t, s, owner.ID, "locked", 1, "IMAGE"); ok {
		t.Fatal("trashed bucket survived the restore")
	}
	assertUsageMatchesAssets(t, s, "after restore")

	if _, err := s.HardDeleteAssets(owner.ID, []string{asset.ID}); err != nil {
		t.Fatalf("hard delete asset: %v", err)
	}
	if _, _, ok := usageRow(t, s, owner.ID, "locked", 0, "IMAGE"); ok {
		t.Fatal("the last asset's bucket was not removed by the delete trigger")
	}
	assertUsageMatchesAssets(t, s, "after hard delete")
}

// TestUsageCountsRebuildAfterFinalizeImport checks the import path: whatever the
// rows say before FinalizeImport, the aggregate is exact afterwards.
func TestUsageCountsRebuildAfterFinalizeImport(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "usage-import@example.com")
	base := time.Date(2024, time.August, 1, 12, 0, 0, 0, time.UTC)
	mustAsset(t, s, owner.ID, "usage-import-a.jpg", base, "c-usage-import-a")
	mustAsset(t, s, owner.ID, "usage-import-b.jpg", base.Add(time.Hour), "c-usage-import-b")

	// An import that wrote assets while the triggers could not see them leaves
	// either nothing or a stale total; the rebuild repairs both.
	if _, err := s.db.Exec(`DELETE FROM asset_usage_counts`); err != nil {
		t.Fatalf("clear aggregate: %v", err)
	}
	if err := s.SetForeignKeys(false); err != nil {
		t.Fatalf("disable foreign keys: %v", err)
	}
	if err := s.FinalizeImport(); err != nil {
		t.Fatalf("FinalizeImport: %v", err)
	}
	if count, _, ok := usageRow(t, s, owner.ID, "timeline", 0, "IMAGE"); !ok || count != 2 {
		t.Fatalf("bucket after FinalizeImport = %d (ok=%v), want 2", count, ok)
	}
	assertUsageMatchesAssets(t, s, "after FinalizeImport")
}

// TestUsageCountsBackfillOnLegacyDatabase starts from a database that predates
// the table: the triggers are dropped, the aggregate is emptied and the marker is
// removed, then an asset is inserted through raw SQL. Reopening must rebuild.
func TestUsageCountsBackfillOnLegacyDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	owner := mustUser(t, s, "usage-legacy@example.com")
	base := time.Date(2024, time.September, 1, 12, 0, 0, 0, time.UTC)
	mustAsset(t, s, owner.ID, "usage-legacy-a.jpg", base, "c-usage-legacy-a")

	for _, trigger := range []string{"assets_usage_insert", "assets_usage_delete", "assets_usage_update"} {
		if _, err := s.db.Exec(`DROP TRIGGER ` + trigger); err != nil {
			t.Fatalf("drop trigger %s: %v", trigger, err)
		}
	}
	if _, err := s.db.Exec(`DELETE FROM asset_usage_counts`); err != nil {
		t.Fatalf("clear aggregate: %v", err)
	}
	if _, err := s.db.Exec(`DELETE FROM meta WHERE "key" = ?`, usageCountsMarker); err != nil {
		t.Fatalf("clear marker: %v", err)
	}
	// The same insert the old code would have made: no trigger, no aggregate row.
	if _, err := s.db.Exec(`INSERT INTO assets (id, owner_id, type, visibility, original_path, checksum,
			file_created_at, created_at, updated_at, update_id, size_bytes)
		VALUES ('legacy-2', ?, 'VIDEO', 'archive', 'immich/library/legacy.mp4', 'c-usage-legacy-b',
			?, ?, ?, 'legacy-update', 4096)`,
		owner.ID, ts(base.Add(time.Hour)), ts(base), ts(base)); err != nil {
		t.Fatalf("insert legacy asset: %v", err)
	}
	if _, _, ok := usageRow(t, s, owner.ID, "archive", 0, "VIDEO"); ok {
		t.Fatal("the aggregate already has a row for the asset inserted without triggers")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	s, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if count, bytes, ok := usageRow(t, s, owner.ID, "timeline", 0, "IMAGE"); !ok || count != 1 {
		t.Fatalf("backfilled image bucket = %d/%d (ok=%v), want 1", count, bytes, ok)
	}
	if count, bytes, ok := usageRow(t, s, owner.ID, "archive", 0, "VIDEO"); !ok || count != 1 || bytes != 4096 {
		t.Fatalf("backfilled video bucket = %d/%d (ok=%v), want 1/4096", count, bytes, ok)
	}
	assertUsageMatchesAssets(t, s, "after reopen")

	// And the recreated triggers keep working on the backfilled table.
	mustAsset(t, s, owner.ID, "usage-legacy-c.jpg", base.Add(2*time.Hour), "c-usage-legacy-c")
	if count, _, ok := usageRow(t, s, owner.ID, "timeline", 0, "IMAGE"); !ok || count != 2 {
		t.Fatalf("bucket after post-backfill insert = %d (ok=%v), want 2", count, ok)
	}
	assertUsageMatchesAssets(t, s, "after post-backfill insert")
}

// TestGetUserUsageAndStatsReadTheAggregate compares both readers with a scan of
// assets, scoped and unscoped, with a trashed asset and a second owner in the mix.
func TestGetUserUsageAndStatsReadTheAggregate(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "usage-read@example.com")
	other := mustUser(t, s, "usage-read-other@example.com")
	base := time.Date(2024, time.October, 1, 12, 0, 0, 0, time.UTC)

	image := mustAsset(t, s, owner.ID, "usage-read-a.jpg", base, "c-usage-read-a")
	video := &Asset{
		OwnerID:       owner.ID,
		Type:          "VIDEO",
		OriginalPath:  "immich/library/usage-read-b.mp4",
		Checksum:      "c-usage-read-b",
		SizeBytes:     2048,
		FileCreatedAt: base.Add(time.Hour),
	}
	if err := s.UpsertAsset(video); err != nil {
		t.Fatalf("upsert video: %v", err)
	}
	trashed := mustAsset(t, s, owner.ID, "usage-read-c.jpg", base.Add(2*time.Hour), "c-usage-read-c")
	if err := s.TrashAssets(owner.ID, []string{trashed.ID}); err != nil {
		t.Fatalf("trash: %v", err)
	}
	mustAsset(t, s, other.ID, "usage-read-d.jpg", base, "c-usage-read-d")

	photos, videos, photoBytes, videoBytes, err := s.GetUserUsage(owner.ID)
	if err != nil {
		t.Fatalf("GetUserUsage: %v", err)
	}
	if photos != 1 || videos != 1 || photoBytes != image.SizeBytes || videoBytes != 2048 {
		t.Fatalf("usage = %d/%d/%d/%d, want 1/1/%d/2048", photos, videos, photoBytes, videoBytes, image.SizeBytes)
	}

	scoped, err := s.GetStats(owner.ID)
	if err != nil {
		t.Fatalf("GetStats(owner): %v", err)
	}
	if scoped.Photos != 1 || scoped.Videos != 1 || scoped.PhotoBytes != image.SizeBytes ||
		scoped.VideoBytes != 2048 || scoped.UsageBytes != image.SizeBytes+2048 {
		t.Fatalf("scoped stats = %+v", scoped)
	}

	global, err := s.GetStats("")
	if err != nil {
		t.Fatalf("GetStats(all): %v", err)
	}
	if global.Photos != 2 || global.Videos != 1 ||
		global.PhotoBytes != 2*image.SizeBytes || global.VideoBytes != 2048 {
		t.Fatalf("global stats = %+v", global)
	}
	if global.Users != 2 {
		t.Fatalf("global stats users = %d, want 2", global.Users)
	}
}

// countAssetsOracle runs the count the long way — the WHERE clause assetWhere
// builds, against the assets table — so the aggregate has something independent
// to be compared with.
func countAssetsOracle(t *testing.T, s *Store, f AssetFilter) int {
	t.Helper()
	whereSQL, args := assetWhere(f)
	var total int
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM assets a`+whereSQL, args...).Scan(&total); err != nil {
		t.Fatalf("count oracle: %v", err)
	}
	return total
}

// TestCountAssetsUsesTheAggregate drives the fast path across every filter
// combination it claims to answer and checks each answer against a count taken
// straight from the assets table, so it cannot drift from assetWhere.
func TestCountAssetsUsesTheAggregate(t *testing.T) {
	s := newTestStore(t)
	owner, _ := countFixture(t, s)
	notTrashed, trashed := false, true

	cases := []struct {
		name string
		f    AssetFilter
	}{
		{"owner", AssetFilter{OwnerID: owner.ID}},
		{"owner live", AssetFilter{OwnerID: owner.ID, IsTrashed: &notTrashed}},
		{"owner trashed", AssetFilter{OwnerID: owner.ID, IsTrashed: &trashed}},
		{"owner image", AssetFilter{OwnerID: owner.ID, Type: "IMAGE"}},
		{"owner video", AssetFilter{OwnerID: owner.ID, Type: "VIDEO"}},
		{"owner timeline", AssetFilter{OwnerID: owner.ID, Visibility: "timeline"}},
		{"owner archive", AssetFilter{OwnerID: owner.ID, Visibility: "archive"}},
		{"owner locked", AssetFilter{OwnerID: owner.ID, Visibility: "locked"}},
		{"owner image live", AssetFilter{OwnerID: owner.ID, Type: "IMAGE", IsTrashed: &notTrashed}},
		{"owner video live", AssetFilter{OwnerID: owner.ID, Type: "VIDEO", IsTrashed: &notTrashed}},
		{"owner archive live", AssetFilter{OwnerID: owner.ID, Visibility: "archive", IsTrashed: &notTrashed}},
		{"every owner", AssetFilter{}},
		{"every owner live", AssetFilter{IsTrashed: &notTrashed}},
		{"every owner image", AssetFilter{Type: "IMAGE"}},
		{"every owner timeline", AssetFilter{Visibility: "timeline"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !usageCountable(tc.f) {
				t.Fatalf("%s: filter is not on the aggregate fast path", tc.name)
			}
			got, err := s.CountAssets(tc.f)
			if err != nil {
				t.Fatalf("CountAssets: %v", err)
			}
			if want := countAssetsOracle(t, s, tc.f); got != want {
				t.Fatalf("CountAssets = %d, the assets table says %d", got, want)
			}
		})
	}
}

// TestCountAssetsFallsBackForFiltersTheAggregateCannotAnswer keeps the fast path
// honest in the other direction: a filter with a clause the table does not carry
// must not be answered from it.
func TestCountAssetsFallsBackForFiltersTheAggregateCannotAnswer(t *testing.T) {
	s := newTestStore(t)
	owner, person := countFixture(t, s)
	favourite := true
	from := time.Date(2024, time.May, 1, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name string
		f    AssetFilter
	}{
		{"album", AssetFilter{OwnerID: owner.ID, AlbumID: "album-1"}},
		{"person", AssetFilter{OwnerID: owner.ID, PersonID: person.ID}},
		{"people", AssetFilter{OwnerID: owner.ID, PersonIDs: []string{person.ID}}},
		{"favourite", AssetFilter{OwnerID: owner.ID, IsFavorite: &favourite}},
		{"city", AssetFilter{OwnerID: owner.ID, City: "Berlin"}},
		{"country", AssetFilter{OwnerID: owner.ID, Country: "Germany"}},
		{"make", AssetFilter{OwnerID: owner.ID, Make: "Canon"}},
		{"model", AssetFilter{OwnerID: owner.ID, Model: "R6"}},
		{"taken after", AssetFilter{OwnerID: owner.ID, TakenAfter: &from}},
		{"taken before", AssetFilter{OwnerID: owner.ID, TakenBefore: &from}},
		{"query", AssetFilter{OwnerID: owner.ID, Query: "count-img"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if usageCountable(tc.f) {
				t.Fatalf("%s: filter wrongly reported as answerable from the aggregate", tc.name)
			}
			got, err := s.CountAssets(tc.f)
			if err != nil {
				t.Fatalf("CountAssets: %v", err)
			}
			if want := countAssetsOracle(t, s, tc.f); got != want {
				t.Fatalf("CountAssets = %d, the assets table says %d", got, want)
			}
		})
	}
}

// TestCountAssetsFastPathIssuesOneStatement is the point of the aggregate: a
// filtered total is a single statement against a handful of rows, and it never
// opens the assets table. The counter has to be installed before the store opens,
// which is why this is its own test.
func TestCountAssetsFastPathIssuesOneStatement(t *testing.T) {
	log := installQueryCounter(t)
	s := newTestStore(t)
	owner := mustUser(t, s, "usage-fastpath@example.com")
	base := time.Date(2024, time.November, 1, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		mustAsset(t, s, owner.ID, "usage-fastpath-"+strconv.Itoa(i)+".jpg", base.Add(time.Duration(i)*time.Hour),
			"c-usage-fastpath-"+strconv.Itoa(i))
	}
	notTrashed := false
	log.reset()
	total, err := s.CountAssets(AssetFilter{OwnerID: owner.ID, IsTrashed: &notTrashed})
	if err != nil {
		t.Fatalf("CountAssets: %v", err)
	}
	if total != 5 {
		t.Fatalf("CountAssets = %d, want 5", total)
	}
	statements := log.statements()
	if len(statements) != 1 {
		t.Fatalf("fast path issued %d statements, want 1: %v", len(statements), statements)
	}
	if !strings.Contains(statements[0], "asset_usage_counts") {
		t.Fatalf("fast path did not read the aggregate: %s", statements[0])
	}
}

// TestUsageCountsPlanIsPrimaryKeyLookup pins the query shape that makes the whole
// thing O(1): a search of asset_usage_counts by its primary key, with no scan of
// the assets table behind it.
func TestUsageCountsPlanIsPrimaryKeyLookup(t *testing.T) {
	s := newTestStore(t)
	query := `SELECT COALESCE(SUM(count), 0) FROM asset_usage_counts
		WHERE owner_id = ? AND trashed = ? AND visibility <> ?`
	plan := strings.Join(explainPlan(t, s, query, "owner", 0, "locked"), "\n")
	if !strings.Contains(plan, "SEARCH asset_usage_counts USING PRIMARY KEY") {
		t.Fatalf("count plan is not a primary-key search of asset_usage_counts:\n%s", plan)
	}
	if strings.Contains(plan, "SCAN assets") {
		t.Fatalf("count plan scans the assets table:\n%s", plan)
	}
}
