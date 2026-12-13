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
