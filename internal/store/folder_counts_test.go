package store

// The folder browser: assets.folder_path, the asset_folder_counts aggregate kept
// exact by triggers, and the two queries that read them.

import (
	"strings"
	"testing"
	"time"
)

// folderAsset inserts one asset whose original path is the given path.
func folderAsset(t *testing.T, s *Store, ownerID, storedPath string) *Asset {
	t.Helper()
	now := time.Now().UTC()
	a := &Asset{
		OwnerID:          ownerID,
		DeviceAssetID:    "dev-" + storedPath,
		DeviceID:         "device-1",
		Type:             "IMAGE",
		OriginalPath:     storedPath,
		OriginalFileName: storedPath[strings.LastIndexByte(storedPath, '/')+1:],
		OriginalMimeType: "image/jpeg",
		Checksum:         "checksum-" + storedPath,
		SizeBytes:        1024,
		FileCreatedAt:    now,
		FileModifiedAt:   now,
	}
	if err := s.UpsertAsset(a); err != nil {
		t.Fatalf("upsert %q: %v", storedPath, err)
	}
	return a
}

func requireFolders(t *testing.T, s *Store, ownerID string, want ...string) {
	t.Helper()
	got, err := s.UniqueFolderPaths(ownerID)
	if err != nil {
		t.Fatalf("unique folder paths: %v", err)
	}
	if len(got) != len(want) {
		t.Fatalf("folders = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("folders = %v, want %v", got, want)
		}
	}
}

// TestAssetFolderPathNormalizes covers the helper the whole feature rests on:
// separators are trimmed, a file at the root has no folder, and nothing is
// invented for a path that has no directory at all.
func TestAssetFolderPathNormalizes(t *testing.T) {
	cases := map[string]string{
		"":                            "",
		"/":                           "",
		"img.jpg":                     "",
		"/img.jpg":                    "",
		"photos/img.jpg":              "photos",
		"photos/2025/summer/img.jpg":  "photos/2025/summer",
		"/photos/2025/summer/img.jpg": "photos/2025/summer",
		"photos/2025/summer/":         "photos/2025",
		"photos//2025/img.jpg":        "photos/2025",
	}
	for input, want := range cases {
		if got := assetFolderPath(input); got != want {
			t.Fatalf("assetFolderPath(%q) = %q, want %q", input, got, want)
		}
	}
}

// TestUniqueFolderPathsTracksLifecycle: the sidebar answer follows every way an
// asset can enter or leave a folder — insert, move, trash, restore, hide behind
// the locked folder, and hard delete.
func TestUniqueFolderPathsTracksLifecycle(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "folders-life@example.com")

	a := folderAsset(t, s, u.ID, "photos/2025/summer/img.jpg")
	folderAsset(t, s, u.ID, "photos/2025/winter/img.jpg")
	// A file at the root has no folder and must not add an empty entry.
	folderAsset(t, s, u.ID, "img.jpg")
	requireFolders(t, s, u.ID, "photos/2025/summer", "photos/2025/winter")

	// ---- move -------------------------------------------------------------
	moved, err := s.GetAsset(a.ID)
	if err != nil {
		t.Fatalf("get asset: %v", err)
	}
	moved.OriginalPath = "other/place/img.jpg"
	if err := s.UpsertAsset(moved); err != nil {
		t.Fatalf("move asset: %v", err)
	}
	requireFolders(t, s, u.ID, "other/place", "photos/2025/winter")

	// ---- trash and restore ------------------------------------------------
	if err := s.TrashAssets(u.ID, []string{a.ID}); err != nil {
		t.Fatalf("trash: %v", err)
	}
	requireFolders(t, s, u.ID, "photos/2025/winter")
	if err := s.RestoreAssets(u.ID, []string{a.ID}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	requireFolders(t, s, u.ID, "other/place", "photos/2025/winter")

	// ---- locked visibility is not browsable -------------------------------
	locked := "locked"
	if _, err := s.UpdateAssetFields(u.ID, a.ID, nil, &locked, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("lock asset: %v", err)
	}
	requireFolders(t, s, u.ID, "photos/2025/winter")
	back := "timeline"
	if _, err := s.UpdateAssetFields(u.ID, a.ID, nil, &back, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("unlock asset: %v", err)
	}
	requireFolders(t, s, u.ID, "other/place", "photos/2025/winter")

	// ---- hard delete ------------------------------------------------------
	if _, err := s.HardDeleteAssets(u.ID, []string{a.ID}); err != nil {
		t.Fatalf("hard delete: %v", err)
	}
	requireFolders(t, s, u.ID, "photos/2025/winter")

	// ---- and the empty answer is an empty list, not an error --------------
	empty := mustUser(t, s, "folders-empty@example.com")
	requireFolders(t, s, empty.ID)
}

// TestAssetsInFolderUsesFolderPath keeps the per-folder page honest: only the
// direct children, the trailing slash tolerated, and the empty folder refused.
func TestAssetsInFolderUsesFolderPath(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "folders-page@example.com")

	direct := folderAsset(t, s, u.ID, "lib/album/a.jpg")
	folderAsset(t, s, u.ID, "lib/album/nested/b.jpg")
	folderAsset(t, s, u.ID, "lib/album/c.jpg")

	for _, dir := range []string{"lib/album", "lib/album/", "/lib/album"} {
		page, err := s.AssetsInFolder(u.ID, dir, 10)
		if err != nil {
			t.Fatalf("folder %q: %v", dir, err)
		}
		if len(page) != 2 {
			t.Fatalf("folder %q listed %d assets, want the two direct children", dir, len(page))
		}
		if page[0].ID != direct.ID {
			t.Fatalf("folder %q first = %q, want %q", dir, page[0].ID, direct.ID)
		}
	}
	if _, err := s.AssetsInFolder(u.ID, "", 10); err == nil {
		t.Fatal("an empty folder path was accepted")
	}
	if page, err := s.AssetsInFolder(u.ID, "lib/album/nested", 10); err != nil || len(page) != 1 {
		t.Fatalf("nested folder = %d assets (%v)", len(page), err)
	}
}

// TestUniqueFolderPathsIndexesTheAggregate proves the sidebar never touches the
// assets table: on the live library that table is 221k rows and 590 MB, and the
// whole point of the summary is that the answer is a primary-key range.
func TestUniqueFolderPathsIndexesTheAggregate(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "folders-plan@example.com")
	folderAsset(t, s, u.ID, "photos/2025/img.jpg")

	plan := strings.Join(explainPlan(t, s, uniqueFolderPathsSQL, u.ID), "\n")
	if !strings.Contains(plan, "asset_folder_counts") {
		t.Fatalf("unique-paths does not read the aggregate:\n%s", plan)
	}
	if strings.Contains(plan, "assets") {
		t.Fatalf("unique-paths reads the assets table:\n%s", plan)
	}
	if !strings.Contains(plan, "PRIMARY KEY") {
		t.Fatalf("unique-paths is not a primary-key lookup:\n%s", plan)
	}
}

// TestAssetsInFolderIndexesTheFolder keeps the folder page on
// idx_assets_owner_folder: the LIKE-plus-instr() query it replaced decoded every
// path of the owner's library for one folder.
func TestAssetsInFolderIndexesTheFolder(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "folders-page-plan@example.com")
	folderAsset(t, s, u.ID, "lib/album/a.jpg")

	plan := strings.Join(explainPlan(t, s, assetsInFolderSQL, u.ID, "lib/album", 10), "\n")
	if !strings.Contains(plan, "idx_assets_owner_folder") {
		t.Fatalf("folder page does not use the folder index:\n%s", plan)
	}
	if strings.Contains(plan, "SCAN assets") {
		t.Fatalf("folder page scans the assets table:\n%s", plan)
	}
}

// TestBackfillFolderCounts: a database written before folder_path existed holds
// assets with an empty column and no aggregate at all. Opening it again has to
// fill both, once, without touching rows that are already correct.
func TestBackfillFolderCounts(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "folders-backfill@example.com")
	now := ts(time.Now().UTC())

	// An asset inserted the way the SQL importer does it: no folder_path.
	for _, row := range []struct{ id, path string }{
		{"asset-backfill-a", "import/2024/a.jpg"},
		{"asset-backfill-b", "import/2024/b.jpg"},
		{"asset-backfill-c", "import/2025/c.jpg"},
	} {
		if _, err := s.db.Exec(`INSERT INTO assets (id, owner_id, type, original_path,
			original_file_name, checksum, created_at, updated_at, update_id)
			VALUES(?, ?, 'IMAGE', ?, ?, ?, ?, ?, ?)`,
			row.id, u.ID, row.path, row.path, "sum-"+row.id, now, now, NewUpdateID()); err != nil {
			t.Fatalf("insert %q: %v", row.id, err)
		}
	}
	if _, err := s.db.Exec(`DELETE FROM meta WHERE "key" = ?`, folderCountsMarker); err != nil {
		t.Fatalf("clear marker: %v", err)
	}
	var populated int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM assets WHERE folder_path <> ''`).Scan(&populated); err != nil {
		t.Fatalf("count: %v", err)
	}
	if populated != 0 {
		t.Fatalf("%d assets already carry a folder before the backfill", populated)
	}

	if err := s.backfillFolderCounts(); err != nil {
		t.Fatalf("backfill: %v", err)
	}
	requireFolders(t, s, u.ID, "import/2024", "import/2025")

	var counts int
	if err := s.db.QueryRow(`SELECT SUM(count) FROM asset_folder_counts WHERE owner_id = ?`,
		u.ID).Scan(&counts); err != nil {
		t.Fatalf("count aggregate: %v", err)
	}
	if counts != 3 {
		t.Fatalf("aggregate counts %d assets, want 3", counts)
	}

	// A second backfill is a no-op: the marker stops it, and even if it ran the
	// rows are written exactly, not additively.
	if err := s.backfillFolderCounts(); err != nil {
		t.Fatalf("second backfill: %v", err)
	}
	if err := s.refreshFolderCounts(); err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	if err := s.db.QueryRow(`SELECT SUM(count) FROM asset_folder_counts WHERE owner_id = ?`,
		u.ID).Scan(&counts); err != nil {
		t.Fatalf("count aggregate after rebuild: %v", err)
	}
	if counts != 3 {
		t.Fatalf("aggregate counts %d assets after a rebuild, want 3", counts)
	}
}
