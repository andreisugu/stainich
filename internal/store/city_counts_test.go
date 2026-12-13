package store

// asset_city_counts is the place aggregate behind /api/search/explore,
// /api/search/cities, /api/search/places and /api/search/suggestions. Each of
// those used to group a CROSS JOIN of asset_exif and the 221k-row assets table.
// These tests pin every way the table can change — the five triggers, the
// one-time backfill and the rebuild that finishes an import — against a live
// GROUP BY of the rows it claims to aggregate.

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func cityKey(ownerID, visibility string, trashed int, city, state, country string) string {
	return ownerID + "|" + visibility + "|" + strconv.Itoa(trashed) + "|" +
		city + "|" + state + "|" + country
}

// cityRow reads one aggregate cell. ok=false means no row exists, which is what
// an emptied bucket must look like: a leftover count 0 row would keep every
// primary-key sum right and every place row wrong.
func cityRow(t *testing.T, s *Store, ownerID, visibility string, trashed int, city, state, country string) (int64, bool) {
	t.Helper()
	var count int64
	err := s.reader().QueryRow(`SELECT count FROM asset_city_counts
		WHERE owner_id = ? AND visibility = ? AND trashed = ?
		  AND city = ? AND state = ? AND country = ?`,
		ownerID, visibility, trashed, city, state, country).Scan(&count)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false
	}
	if err != nil {
		t.Fatalf("read city row %s/%s/%d/%s/%s/%s: %v", ownerID, visibility, trashed, city, state, country, err)
	}
	return count, true
}

// assertCityCountsMatchExif compares the whole aggregate with a fresh GROUP BY of
// the two tables it aggregates. Anything the triggers missed, double counted or
// left behind as an empty bucket shows up here.
func assertCityCountsMatchExif(t *testing.T, s *Store, context string) {
	t.Helper()
	read := func(query, source string) map[string]int64 {
		rows, err := s.reader().Query(query)
		if err != nil {
			t.Fatalf("%s: %s query: %v", context, source, err)
		}
		out := map[string]int64{}
		for rows.Next() {
			var owner, visibility, city, state, country string
			var trashed int
			var count int64
			if err := rows.Scan(&owner, &visibility, &trashed, &city, &state, &country, &count); err != nil {
				rows.Close()
				t.Fatalf("%s: %s scan: %v", context, source, err)
			}
			out[cityKey(owner, visibility, trashed, city, state, country)] = count
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatalf("%s: %s rows: %v", context, source, err)
		}
		if err := rows.Close(); err != nil {
			t.Fatalf("%s: %s close: %v", context, source, err)
		}
		return out
	}

	want := read(`SELECT a.owner_id, a.visibility,
			CASE WHEN a.deleted_at IS NULL THEN 0 ELSE 1 END, e.city, e.state, e.country, COUNT(*)
		FROM asset_exif e CROSS JOIN assets a ON a.id = e.asset_id
		WHERE e.city <> ''
		GROUP BY 1, 2, 3, 4, 5, 6`, "exif oracle")
	got := read(`SELECT owner_id, visibility, trashed, city, state, country, count
		FROM asset_city_counts`, "aggregate")

	if len(got) != len(want) {
		t.Fatalf("%s: %d aggregate rows, %d in asset_exif: got %v, want %v", context, len(got), len(want), got, want)
	}
	for key, wantCount := range want {
		gotCount, ok := got[key]
		if !ok {
			t.Fatalf("%s: aggregate is missing %s (want %d)", context, key, wantCount)
		}
		if gotCount != wantCount {
			t.Fatalf("%s: aggregate row %s = %d, want %d", context, key, gotCount, wantCount)
		}
	}
}

func putCity(t *testing.T, s *Store, assetID, city, state, country string) {
	t.Helper()
	if err := s.UpsertAssetExif(&AssetExif{
		AssetID: assetID, City: city, State: state, Country: country,
	}); err != nil {
		t.Fatalf("UpsertAssetExif(%s/%q): %v", assetID, city, err)
	}
}

func setCityVisibility(t *testing.T, s *Store, ownerID, assetID, visibility string) {
	t.Helper()
	v := visibility
	if _, err := s.UpdateAssetFields(ownerID, assetID, nil, &v, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("set visibility %q: %v", visibility, err)
	}
}

// citySuggestions returns the suggestion list as a set, so a test can ask
// whether one name is offered without pinning the camera names beside it.
func citySuggestions(t *testing.T, s *Store, ownerID string) map[string]bool {
	t.Helper()
	got, err := s.SearchSuggestions(ownerID, "", 0)
	if err != nil {
		t.Fatalf("SearchSuggestions: %v", err)
	}
	out := make(map[string]bool, len(got))
	for _, v := range got {
		out[v] = true
	}
	return out
}

func distinctCityCounts(t *testing.T, s *Store, ownerID string) map[string]int64 {
	t.Helper()
	cities, err := s.GetDistinctCities(ownerID)
	if err != nil {
		t.Fatalf("GetDistinctCities: %v", err)
	}
	out := make(map[string]int64, len(cities))
	for _, city := range cities {
		if city.Exif == nil {
			t.Fatalf("city row without exif: %+v", city)
		}
		out[city.Exif.City] = city.SizeBytes
	}
	return out
}

// TestCityCountsTrackExifInsert covers the insert trigger: an exif row with no
// city contributes nothing, a city contributes one, and the asset's owner,
// visibility and trash state decide the bucket.
func TestCityCountsTrackExifInsert(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "citycounts-insert@example.com")
	other := mustUser(t, s, "citycounts-insert-other@example.com")
	base := time.Date(2024, time.March, 2, 12, 0, 0, 0, time.UTC)

	// mustAsset writes a Berlin exif row of its own, so every count below is
	// stated against what the helper already put there.
	lisbon := mustAsset(t, s, owner.ID, "cc-lisbon.jpg", base, "c-cc-lisbon")
	empty := mustAsset(t, s, owner.ID, "cc-empty.jpg", base.Add(time.Minute), "c-cc-empty")
	foreign := mustAsset(t, s, other.ID, "cc-foreign.jpg", base.Add(2*time.Minute), "c-cc-foreign")

	putCity(t, s, lisbon.ID, "Lisbon", "Lisboa", "Portugal")
	putCity(t, s, empty.ID, "", "", "")
	putCity(t, s, foreign.ID, "Lisbon", "Lisboa", "Portugal")

	if count, ok := cityRow(t, s, owner.ID, "timeline", 0, "Lisbon", "Lisboa", "Portugal"); !ok || count != 1 {
		t.Fatalf("Lisbon bucket = %d (ok=%v), want 1", count, ok)
	}
	if _, ok := cityRow(t, s, owner.ID, "timeline", 0, "", "", ""); ok {
		t.Fatal("an empty city was counted")
	}
	if count, ok := cityRow(t, s, other.ID, "timeline", 0, "Lisbon", "Lisboa", "Portugal"); !ok || count != 1 {
		t.Fatalf("second owner's Lisbon bucket = %d (ok=%v), want 1", count, ok)
	}
	// The helper's Berlin bucket left with the exif rows that carried it, so no
	// Berlin row may remain: a row with count 0 would answer a place query with a
	// city holding nothing.
	if _, ok := cityRow(t, s, owner.ID, "timeline", 0, "Berlin", "Berlin", "Germany"); ok {
		t.Fatal("an emptied Berlin bucket was left behind")
	}
	assertCityCountsMatchExif(t, s, "after exif inserts")
}

// TestCityCountsTrackExifUpdate covers the exif update trigger: a moved photo
// leaves its old place and a cleared city leaves no bucket behind.
func TestCityCountsTrackExifUpdate(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "citycounts-update@example.com")
	base := time.Date(2024, time.April, 2, 12, 0, 0, 0, time.UTC)
	asset := mustAsset(t, s, owner.ID, "cc-move.jpg", base, "c-cc-move")
	putCity(t, s, asset.ID, "Lisbon", "Lisboa", "Portugal")

	// Same city, new state and country: the old triple must go and the new one
	// must appear, not be added beside it.
	putCity(t, s, asset.ID, "Lisbon", "Distrito de Lisboa", "PT")
	if _, ok := cityRow(t, s, owner.ID, "timeline", 0, "Lisbon", "Lisboa", "Portugal"); ok {
		t.Fatal("the old (city, state, country) triple survived the exif update")
	}
	if count, ok := cityRow(t, s, owner.ID, "timeline", 0, "Lisbon", "Distrito de Lisboa", "PT"); !ok || count != 1 {
		t.Fatalf("new triple = %d (ok=%v), want 1", count, ok)
	}
	assertCityCountsMatchExif(t, s, "after exif place update")

	putCity(t, s, asset.ID, "Porto", "Porto", "Portugal")
	if _, ok := cityRow(t, s, owner.ID, "timeline", 0, "Lisbon", "Distrito de Lisboa", "PT"); ok {
		t.Fatal("Lisbon survived the move to Porto")
	}
	assertCityCountsMatchExif(t, s, "after city change")

	// Clearing the city empties the bucket: a count-0 row would answer every
	// per-place query with a place that holds no pictures.
	putCity(t, s, asset.ID, "", "", "")
	if _, ok := cityRow(t, s, owner.ID, "timeline", 0, "Porto", "Porto", "Portugal"); ok {
		t.Fatal("the emptied bucket was left behind instead of deleted")
	}
	assertCityCountsMatchExif(t, s, "after city cleared")
}

// TestCityCountsFollowVisibilityAndTrash walks the asset through the states that
// move it between buckets, and checks the two readers see the same thing: locked
// places stay out of the place browser and the search box, archived ones stay in.
func TestCityCountsFollowVisibilityAndTrash(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "citycounts-visibility@example.com")
	base := time.Date(2024, time.May, 2, 12, 0, 0, 0, time.UTC)

	archived := mustAsset(t, s, owner.ID, "cc-archive.jpg", base, "c-cc-archive")
	locked := mustAsset(t, s, owner.ID, "cc-locked.jpg", base.Add(time.Minute), "c-cc-locked")
	putCity(t, s, archived.ID, "Porto", "Porto", "Portugal")
	putCity(t, s, locked.ID, "Zurich", "Zurich", "Switzerland")

	setCityVisibility(t, s, owner.ID, archived.ID, "archive")
	if count, ok := cityRow(t, s, owner.ID, "archive", 0, "Porto", "Porto", "Portugal"); !ok || count != 1 {
		t.Fatalf("archive bucket = %d (ok=%v), want 1", count, ok)
	}
	if _, ok := cityRow(t, s, owner.ID, "timeline", 0, "Porto", "Porto", "Portugal"); ok {
		t.Fatal("the timeline bucket survived the move to the archive")
	}
	assertCityCountsMatchExif(t, s, "after archive")

	setCityVisibility(t, s, owner.ID, locked.ID, "locked")
	if _, ok := distinctCityCounts(t, s, owner.ID)["Zurich"]; ok {
		t.Fatal("a locked city was offered by GetDistinctCities")
	}
	if citySuggestions(t, s, owner.ID)["Zurich"] {
		t.Fatal("a locked city was offered by SearchSuggestions")
	}
	if count, ok := cityRow(t, s, owner.ID, "locked", 0, "Zurich", "Zurich", "Switzerland"); !ok || count != 1 {
		t.Fatalf("locked bucket = %d (ok=%v), want 1 (the aggregate still counts it)", count, ok)
	}
	assertCityCountsMatchExif(t, s, "after locked")

	if cities := distinctCityCounts(t, s, owner.ID); cities["Porto"] != 1 {
		t.Fatalf("archived Porto = %d, want 1 (archive is browsable)", cities["Porto"])
	}

	setCityVisibility(t, s, owner.ID, locked.ID, "timeline")
	if cities := distinctCityCounts(t, s, owner.ID); cities["Zurich"] != 1 {
		t.Fatalf("Zurich = %d after leaving the locked folder, want 1", cities["Zurich"])
	}
	assertCityCountsMatchExif(t, s, "after unlocking")

	if err := s.TrashAssets(owner.ID, []string{archived.ID}); err != nil {
		t.Fatalf("TrashAssets: %v", err)
	}
	if _, ok := cityRow(t, s, owner.ID, "archive", 0, "Porto", "Porto", "Portugal"); ok {
		t.Fatal("the live bucket survived the trash")
	}
	if count, ok := cityRow(t, s, owner.ID, "archive", 1, "Porto", "Porto", "Portugal"); !ok || count != 1 {
		t.Fatalf("trashed bucket = %d (ok=%v), want 1", count, ok)
	}
	if _, ok := distinctCityCounts(t, s, owner.ID)["Porto"]; ok {
		t.Fatal("a trashed city was offered by GetDistinctCities")
	}
	assertCityCountsMatchExif(t, s, "after trash")

	if err := s.RestoreAssets(owner.ID, []string{archived.ID}); err != nil {
		t.Fatalf("RestoreAssets: %v", err)
	}
	if _, ok := cityRow(t, s, owner.ID, "archive", 1, "Porto", "Porto", "Portugal"); ok {
		t.Fatal("the trashed bucket survived the restore")
	}
	if cities := distinctCityCounts(t, s, owner.ID); cities["Porto"] != 1 {
		t.Fatalf("Porto = %d after restore, want 1", cities["Porto"])
	}
	assertCityCountsMatchExif(t, s, "after restore")

	// A re-sync upserts the whole asset row rather than updating one column, so
	// the trigger has to fire from an ON CONFLICT DO UPDATE as well. The EXIF
	// struct travels with it, as it does when the scanner re-reads a file.
	locked.Visibility = "locked"
	locked.DeletedAt = ptrTime(time.Now().UTC())
	locked.Exif = &AssetExif{City: "Zurich", State: "Zurich", Country: "Switzerland"}
	if err := s.UpsertAsset(locked); err != nil {
		t.Fatalf("re-upsert locked asset: %v", err)
	}
	if _, ok := cityRow(t, s, owner.ID, "locked", 0, "Zurich", "Zurich", "Switzerland"); ok {
		t.Fatal("the live bucket survived an upsert that moved the asset to the trash")
	}
	if count, ok := cityRow(t, s, owner.ID, "locked", 1, "Zurich", "Zurich", "Switzerland"); !ok || count != 1 {
		t.Fatalf("re-upserted trashed bucket = %d (ok=%v), want 1", count, ok)
	}
	assertCityCountsMatchExif(t, s, "after re-upsert")
}

// TestCityCountsHardDelete covers HardDeleteAssets, which removes asset_exif
// first and the asset row second: the exif trigger decrements, and the BEFORE
// DELETE trigger on assets then finds no exif row left to decrement again.
func TestCityCountsHardDelete(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "citycounts-harddelete@example.com")
	base := time.Date(2024, time.June, 2, 12, 0, 0, 0, time.UTC)

	keep := mustAsset(t, s, owner.ID, "cc-keep.jpg", base, "c-cc-keep")
	gone := mustAsset(t, s, owner.ID, "cc-gone.jpg", base.Add(time.Minute), "c-cc-gone")
	putCity(t, s, keep.ID, "Porto", "Porto", "Portugal")
	putCity(t, s, gone.ID, "Porto", "Porto", "Portugal")
	if count, ok := cityRow(t, s, owner.ID, "timeline", 0, "Porto", "Porto", "Portugal"); !ok || count != 2 {
		t.Fatalf("Porto bucket = %d (ok=%v), want 2", count, ok)
	}

	if _, err := s.HardDeleteAssets(owner.ID, []string{gone.ID}); err != nil {
		t.Fatalf("HardDeleteAssets: %v", err)
	}
	if count, ok := cityRow(t, s, owner.ID, "timeline", 0, "Porto", "Porto", "Portugal"); !ok || count != 1 {
		t.Fatalf("Porto bucket = %d (ok=%v), want 1 (one decrement, not two)", count, ok)
	}
	assertCityCountsMatchExif(t, s, "after hard delete")

	if _, err := s.HardDeleteAssets(owner.ID, []string{keep.ID}); err != nil {
		t.Fatalf("HardDeleteAssets: %v", err)
	}
	if _, ok := cityRow(t, s, owner.ID, "timeline", 0, "Porto", "Porto", "Portugal"); ok {
		t.Fatal("the last asset's bucket was not removed")
	}
	assertCityCountsMatchExif(t, s, "after deleting the last asset")
}

// TestCityCountsCascadeDelete covers the other delete shape: a direct
// DELETE FROM assets. The FK cascade drops asset_exif without the exif trigger
// having a live asset row to resolve, so the BEFORE DELETE trigger on assets is
// what decrements — exactly once.
func TestCityCountsCascadeDelete(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "citycounts-cascade@example.com")
	base := time.Date(2024, time.July, 2, 12, 0, 0, 0, time.UTC)

	keep := mustAsset(t, s, owner.ID, "cc-cascade-keep.jpg", base, "c-cc-cascade-keep")
	gone := mustAsset(t, s, owner.ID, "cc-cascade-gone.jpg", base.Add(time.Minute), "c-cc-cascade-gone")
	putCity(t, s, keep.ID, "Porto", "Porto", "Portugal")
	putCity(t, s, gone.ID, "Porto", "Porto", "Portugal")

	if _, err := s.db.Exec(`DELETE FROM assets WHERE id = ?`, gone.ID); err != nil {
		t.Fatalf("direct delete: %v", err)
	}
	var orphan int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM asset_exif WHERE asset_id = ?`, gone.ID).Scan(&orphan); err != nil {
		t.Fatalf("check cascade: %v", err)
	}
	if orphan != 0 {
		t.Fatalf("%d exif rows survived the cascade; foreign keys must be on for this path", orphan)
	}
	if count, ok := cityRow(t, s, owner.ID, "timeline", 0, "Porto", "Porto", "Portugal"); !ok || count != 1 {
		t.Fatalf("Porto bucket = %d (ok=%v), want 1 (one decrement, not two)", count, ok)
	}
	assertCityCountsMatchExif(t, s, "after cascade delete")

	if _, err := s.db.Exec(`DELETE FROM assets WHERE id = ?`, keep.ID); err != nil {
		t.Fatalf("direct delete: %v", err)
	}
	if _, ok := cityRow(t, s, owner.ID, "timeline", 0, "Porto", "Porto", "Portugal"); ok {
		t.Fatal("the last asset's bucket was not removed by the cascade path")
	}
	assertCityCountsMatchExif(t, s, "after cascading the last asset")
}

// TestCityCountsRebuildAfterFinalizeImport checks the import path: whatever the
// table holds before FinalizeImport, it is exact afterwards.
func TestCityCountsRebuildAfterFinalizeImport(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "citycounts-import@example.com")
	base := time.Date(2024, time.August, 2, 12, 0, 0, 0, time.UTC)
	a := mustAsset(t, s, owner.ID, "cc-import-a.jpg", base, "c-cc-import-a")
	b := mustAsset(t, s, owner.ID, "cc-import-b.jpg", base.Add(time.Hour), "c-cc-import-b")
	putCity(t, s, a.ID, "Porto", "Porto", "Portugal")
	putCity(t, s, b.ID, "Porto", "Porto", "Portugal")

	// An import that wrote exif rows the triggers never saw leaves the aggregate
	// empty or stale; the rebuild repairs both.
	if _, err := s.db.Exec(`DELETE FROM asset_city_counts`); err != nil {
		t.Fatalf("clear aggregate: %v", err)
	}
	if err := s.SetForeignKeys(false); err != nil {
		t.Fatalf("disable foreign keys: %v", err)
	}
	if err := s.FinalizeImport(); err != nil {
		t.Fatalf("FinalizeImport: %v", err)
	}
	if count, ok := cityRow(t, s, owner.ID, "timeline", 0, "Porto", "Porto", "Portugal"); !ok || count != 2 {
		t.Fatalf("Porto bucket after FinalizeImport = %d (ok=%v), want 2", count, ok)
	}
	assertCityCountsMatchExif(t, s, "after FinalizeImport")
}

// TestCityCountsBackfillOnLegacyDatabase starts from a database that predates the
// table: the triggers are dropped, the aggregate is emptied and the marker is
// removed, then an exif row is written through raw SQL. Reopening must rebuild.
func TestCityCountsBackfillOnLegacyDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	owner := mustUser(t, s, "citycounts-legacy@example.com")
	base := time.Date(2024, time.September, 2, 12, 0, 0, 0, time.UTC)
	a := mustAsset(t, s, owner.ID, "cc-legacy-a.jpg", base, "c-cc-legacy-a")
	putCity(t, s, a.ID, "Porto", "Porto", "Portugal")

	for _, trigger := range []string{
		"asset_exif_city_insert", "asset_exif_city_delete", "asset_exif_city_update",
		"assets_city_before_delete", "assets_city_update",
	} {
		if _, err := s.db.Exec(`DROP TRIGGER ` + trigger); err != nil {
			t.Fatalf("drop trigger %s: %v", trigger, err)
		}
	}
	if _, err := s.db.Exec(`DELETE FROM asset_city_counts`); err != nil {
		t.Fatalf("clear aggregate: %v", err)
	}
	if _, err := s.db.Exec(`DELETE FROM meta WHERE "key" = ?`, cityCountsMarker); err != nil {
		t.Fatalf("clear marker: %v", err)
	}
	// The same write the old code would have made: no trigger, no bucket.
	if _, err := s.db.Exec(`INSERT INTO assets (id, owner_id, type, visibility, original_path, checksum,
			file_created_at, created_at, updated_at, update_id, size_bytes)
		VALUES ('legacy-city-2', ?, 'IMAGE', 'timeline', 'immich/library/legacy-city.jpg',
			'c-cc-legacy-b', ?, ?, ?, 'legacy-update', 1024)`,
		owner.ID, ts(base.Add(time.Hour)), ts(base), ts(base)); err != nil {
		t.Fatalf("insert legacy asset: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO asset_exif (asset_id, city, state, country, updated_at, update_id)
		VALUES ('legacy-city-2', 'Porto', 'Porto', 'Portugal', ?, 'legacy-update')`, ts(base)); err != nil {
		t.Fatalf("insert legacy exif: %v", err)
	}
	if _, ok := cityRow(t, s, owner.ID, "timeline", 0, "Porto", "Porto", "Portugal"); ok {
		t.Fatal("the aggregate already has a row for the exif written without triggers")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	s, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	if count, ok := cityRow(t, s, owner.ID, "timeline", 0, "Porto", "Porto", "Portugal"); !ok || count != 2 {
		t.Fatalf("Porto bucket after backfill = %d (ok=%v), want 2", count, ok)
	}
	assertCityCountsMatchExif(t, s, "after backfill")

	// The rebuilt triggers keep the table exact from here on.
	b := mustAsset(t, s, owner.ID, "cc-legacy-c.jpg", base.Add(2*time.Hour), "c-cc-legacy-c")
	putCity(t, s, b.ID, "Porto", "Porto", "Portugal")
	if count, ok := cityRow(t, s, owner.ID, "timeline", 0, "Porto", "Porto", "Portugal"); !ok || count != 3 {
		t.Fatalf("Porto bucket after a post-backfill insert = %d (ok=%v), want 3", count, ok)
	}
	assertCityCountsMatchExif(t, s, "after the post-backfill insert")
}

// TestGetDistinctCitiesQueryPlan keeps the four place endpoints off the 221k-row
// tables. Both statements must be a primary-key prefix search of
// asset_city_counts, with no scan of assets or asset_exif anywhere in the plan:
// that scan is the 9.5 s to 42 s cold latency these endpoints used to pay.
func TestGetDistinctCitiesQueryPlan(t *testing.T) {
	s := newTestStore(t)

	for name, query := range map[string]string{
		"GetDistinctCities": distinctCitiesSQL,
		"SearchSuggestions": suggestionCitiesSQL,
	} {
		plan := explainPlan(t, s, query, "owner")
		joined := strings.Join(plan, "\n")
		if strings.Contains(joined, "asset_exif") {
			t.Fatalf("%s still reads asset_exif:\n%s", name, joined)
		}
		if strings.Contains(joined, "SCAN assets") || strings.Contains(joined, "SEARCH assets") {
			t.Fatalf("%s still walks the assets table:\n%s", name, joined)
		}
		if !strings.Contains(joined, "SEARCH asset_city_counts") {
			t.Fatalf("%s does not search asset_city_counts:\n%s", name, joined)
		}
	}
}
