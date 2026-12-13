package store

import (
	"strings"
	"testing"
	"time"
)

// TestDuplicateGroupsAreStructurallyEmpty: Stainich enforces one live asset per
// (owner, checksum) with a partial unique index, so the dedupe screen has nothing
// to show by design — duplicates are rejected at ingestion, not cleaned up later.
// The endpoint still exists because the app calls it, and it must answer honestly.
func TestDuplicateGroupsAreStructurallyEmpty(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "dupes@example.com")
	now := time.Now().UTC()

	first := mustAsset(t, s, u.ID, "twin.jpg", now, "checksum-dup")
	if _, err := s.GetAsset(first.ID); err != nil {
		t.Fatalf("first asset: %v", err)
	}
	// The second live asset with the same checksum cannot even be stored.
	err := s.UpsertAsset(&Asset{
		OwnerID: u.ID, DeviceAssetID: "dev-copy", DeviceID: "device-1", Type: "IMAGE",
		OriginalPath: "immich/library/twin-copy.jpg", OriginalFileName: "twin-copy.jpg",
		OriginalMimeType: "image/jpeg", Checksum: "checksum-dup",
		FileCreatedAt: now.Add(time.Minute), FileModifiedAt: now.Add(time.Minute), SizeBytes: 1024,
	})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "unique") {
		t.Fatalf("duplicate checksum was accepted (err = %v)", err)
	}

	groups, err := s.DuplicateGroups(u.ID, 10)
	if err != nil {
		t.Fatalf("duplicate groups: %v", err)
	}
	if len(groups) != 0 {
		t.Fatalf("groups = %d, want none while the unique index holds", len(groups))
	}

	// A trashed asset drops out of the index, so re-uploading the same bytes is
	// allowed; the live set still has no duplicate.
	if err := s.TrashAssets(u.ID, []string{first.ID}); err != nil {
		t.Fatalf("trash: %v", err)
	}
	if groups, _ := s.DuplicateGroups(u.ID, 10); len(groups) != 0 {
		t.Fatalf("trashed asset still reported as a duplicate group")
	}
}

// TestDuplicateGroupsNeverScansTheLibrary pins the shape that keeps the dedupe
// screen cheap. It used to also run a GROUP BY checksum HAVING COUNT(*) > 1 over
// the assets table, which walked all 221,315 entries of idx_assets_checksum_unique
// on every request and measured 11-38 s to return nothing: the partial unique
// index makes a second live copy per (owner, checksum) unstorable. The read must
// now start and end in asset_duplicates, the small table the perceptual run fills.
//
// A wall clock cannot guard this — the same query is milliseconds on an empty test
// database either way — so the plan is the test.
func TestDuplicateGroupsNeverScansTheLibrary(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "dupes-plan@example.com")
	now := time.Now().UTC()

	first := mustAsset(t, s, u.ID, "plan-a.jpg", now, "sum-plan-a")
	second := mustAsset(t, s, u.ID, "plan-b.jpg", now.Add(time.Minute), "sum-plan-b")
	if _, err := s.db.Exec(`INSERT INTO asset_duplicates(duplicate_id, owner_id, asset_id, is_suggested, dismissed, created_at)
		VALUES('group-1', ?, ?, 1, 0, ?), ('group-1', ?, ?, 0, 0, ?)`,
		u.ID, first.ID, ts(now), u.ID, second.ID, ts(now)); err != nil {
		t.Fatalf("seed duplicate group: %v", err)
	}
	groups, err := s.DuplicateGroups(u.ID, 10)
	if err != nil {
		t.Fatalf("duplicate groups: %v", err)
	}
	if len(groups) != 1 || len(groups[0].AssetIDs) != 2 {
		t.Fatalf("groups = %+v, want the seeded pair", groups)
	}

	plan := explainPlan(t, s, storedDuplicateGroupsSQL, u.ID)
	joined := strings.Join(plan, "\n")
	if !strings.Contains(joined, "asset_duplicates") {
		t.Fatalf("duplicate groups do not read asset_duplicates:\n%s", joined)
	}
	if strings.Contains(joined, "idx_assets_checksum") {
		t.Fatalf("duplicate groups walk the checksum index:\n%s", joined)
	}
	if strings.Contains(joined, "SCAN") {
		t.Fatalf("duplicate groups scan a table instead of seeking:\n%s", joined)
	}
	if !strings.HasPrefix(plan[0], "SEARCH d USING INDEX idx_asset_duplicates_owner") {
		t.Fatalf("duplicate groups do not drive from asset_duplicates:\n%s", joined)
	}
}

// TestAssetsInFolderListsOnlyDirectChildren: the folder browser lists files that
// sit directly in a folder, not everything below it, which is what keeps it cheap
// on a deep tree.
func TestAssetsInFolderListsOnlyDirectChildren(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "folders@example.com")
	now := time.Now().UTC()

	// A raw path rewrite has to carry folder_path with it: the folder browser
	// reads the derived column, and nothing else in the codebase moves an asset.
	setPath := func(a *Asset, p string) {
		t.Helper()
		if _, err := s.db.Exec(`UPDATE assets SET original_path = ?, folder_path = ? WHERE id = ?`,
			p, assetFolderPath(p), a.ID); err != nil {
			t.Fatalf("set path: %v", err)
		}
	}
	direct := mustAsset(t, s, u.ID, "a.jpg", now, "checksum-folder-a")
	nested := mustAsset(t, s, u.ID, "b.jpg", now, "checksum-folder-b")
	setPath(direct, "lib/album/a.jpg")
	setPath(nested, "lib/album/nested/b.jpg")

	assets, err := s.AssetsInFolder(u.ID, "lib/album", 10)
	if err != nil {
		t.Fatalf("folder: %v", err)
	}
	if len(assets) != 1 || assets[0].ID != direct.ID {
		t.Fatalf("folder listed %d assets, want only the direct child", len(assets))
	}
	assets, err = s.AssetsInFolder(u.ID, "lib/album/nested", 10)
	if err != nil || len(assets) != 1 || assets[0].ID != nested.ID {
		t.Fatalf("nested folder = %v (%v)", assets, err)
	}
	if _, err := s.AssetsInFolder(u.ID, "", 10); err == nil {
		t.Fatal("empty path was accepted")
	}
	// Trailing slash must behave the same as without one.
	if assets, err := s.AssetsInFolder(u.ID, "lib/album/", 10); err != nil || len(assets) != 1 {
		t.Fatalf("trailing-slash folder = %v (%v)", assets, err)
	}
}
