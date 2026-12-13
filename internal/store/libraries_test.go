package store

import (
	"testing"
	"time"
)

// libraryAsset persists a minimal scanner-shaped asset at originalPath.
func libraryAsset(t *testing.T, s *Store, ownerID, originalPath string) *Asset {
	t.Helper()
	now := time.Now().UTC()
	a := &Asset{
		OwnerID:          ownerID,
		DeviceAssetID:    originalPath,
		DeviceID:         "stainich-scanner",
		Type:             "IMAGE",
		OriginalPath:     originalPath,
		OriginalFileName: "photo.jpg",
		OriginalMimeType: "image/jpeg",
		Checksum:         "checksum:" + originalPath,
		FileCreatedAt:    now,
		FileModifiedAt:   now,
	}
	if err := s.UpsertAsset(a); err != nil {
		t.Fatalf("UpsertAsset(%q): %v", originalPath, err)
	}
	return a
}

func countFor(counts map[string]int, id string) int { return counts[id] }

// TestCountAssetsByLibrary pins the ownership rule: an asset belongs to the
// configured library with the longest matching path prefix, counted once,
// excluding trashed assets. Imported assets carry an upstream library id that
// is unrelated to Stainich's configured libraries, so their path decides.
func TestCountAssetsByLibrary(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "libraries@example.com")

	libraries := []LibraryPrefix{
		{ID: "lib-immich", Prefix: "immich/library"},
		{ID: "lib-gallery", Prefix: "external"},
		{ID: "lib-immich-root", Prefix: "immich"}, // nested parent
		{ID: "lib-empty", Prefix: "  /  "},        // ignored
	}

	a1 := libraryAsset(t, s, owner.ID, "immich/library/u1/2026/a.jpg")
	b := libraryAsset(t, s, owner.ID, "immich/library/u1/2026/b.jpg")
	libraryAsset(t, s, owner.ID, "immich/library/deep/c.jpg")
	libraryAsset(t, s, owner.ID, "external/2020/d.jpg")
	libraryAsset(t, s, owner.ID, "externalOther/e.jpg") // prefix boundary
	libraryAsset(t, s, owner.ID, "immich/other/f.jpg")  // parent library only
	imported := libraryAsset(t, s, owner.ID, "immich/library/imported/g.jpg")
	upstream := "3f2b8c9e-upstream-immich-library"
	imported.LibraryID = &upstream
	if err := s.UpsertAsset(imported); err != nil {
		t.Fatalf("UpsertAsset(imported): %v", err)
	}
	libraryAsset(t, s, owner.ID, "other/h.jpg") // unconfigured prefix

	counts, err := s.CountAssetsByLibrary(libraries)
	if err != nil {
		t.Fatalf("CountAssetsByLibrary: %v", err)
	}
	t.Logf("initial counts: %v", counts)
	want := map[string]int{
		"lib-immich":      4, // a, b, deep/c, imported/g
		"lib-gallery":     1, // d
		"lib-immich-root": 1, // other/f
		"lib-empty":       0,
	}
	for id, n := range want {
		if got := countFor(counts, id); got != n {
			t.Fatalf("count[%s] = %d, want %d (all: %v)", id, got, n, counts)
		}
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	if total != 6 {
		t.Fatalf("summed counts = %d, want 6 (no asset counted twice, none outside libraries)", total)
	}

	// An incremental re-scan that sees a moved path updates ownership in place.
	b.OriginalPath = "external/2020/b-moved.jpg"
	if err := s.UpsertAsset(b); err != nil {
		t.Fatalf("move asset: %v", err)
	}
	counts, err = s.CountAssetsByLibrary(libraries)
	if err != nil {
		t.Fatalf("CountAssetsByLibrary after move: %v", err)
	}
	t.Logf("after move: %v", counts)
	if got, n := countFor(counts, "lib-immich"), 3; got != n {
		t.Fatalf("after move count[lib-immich] = %d, want %d (%v)", got, n, counts)
	}
	if got, n := countFor(counts, "lib-gallery"), 2; got != n {
		t.Fatalf("after move count[lib-gallery] = %d, want %d (%v)", got, n, counts)
	}

	// Trashing removes an asset from library accounting without deleting it.
	if err := s.TrashAssets(owner.ID, []string{a1.ID}); err != nil {
		t.Fatalf("TrashAssets: %v", err)
	}
	counts, err = s.CountAssetsByLibrary(libraries)
	if err != nil {
		t.Fatalf("CountAssetsByLibrary after trash: %v", err)
	}
	t.Logf("after trash: %v", counts)
	if got, n := countFor(counts, "lib-immich"), 2; got != n {
		t.Fatalf("after trash count[lib-immich] = %d, want %d (%v)", got, n, counts)
	}
}

// TestCountAssetsByLibraryByteExactPrefixBounds pins the range bound itself: a
// prefix owns only its "/"-separated descendants. Paths that merely share the
// prefix string must fall to the enclosing library or to no library at all.
func TestCountAssetsByLibraryByteExactPrefixBounds(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "bounds@example.com")
	libraries := []LibraryPrefix{
		{ID: "lib-immich", Prefix: "immich/library"},
		{ID: "lib-immich-root", Prefix: "immich"},
		{ID: "lib-gallery", Prefix: "external"},
	}

	libraryAsset(t, s, owner.ID, "immich/library/u/one.jpg")
	libraryAsset(t, s, owner.ID, "immich/libraryX/two.jpg")     // name suffix, parent only
	libraryAsset(t, s, owner.ID, "immich/library-backup/x.jpg") // dash suffix, parent only
	libraryAsset(t, s, owner.ID, "external/three.jpg")
	libraryAsset(t, s, owner.ID, "external2/four.jpg")    // digit sibling
	libraryAsset(t, s, owner.ID, "external-old/five.jpg") // dash sibling
	libraryAsset(t, s, owner.ID, "external")              // the prefix itself is not inside it
	libraryAsset(t, s, owner.ID, "External/2020/six.jpg") // different bytes, different path

	counts, err := s.CountAssetsByLibrary(libraries)
	if err != nil {
		t.Fatalf("CountAssetsByLibrary: %v", err)
	}
	t.Logf("counts: %v", counts)
	want := map[string]int{
		"lib-immich":      1,
		"lib-immich-root": 2,
		"lib-gallery":     1,
	}
	for id, n := range want {
		if got := countFor(counts, id); got != n {
			t.Fatalf("count[%s] = %d, want %d (all: %v)", id, got, n, counts)
		}
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	if total != 4 {
		t.Fatalf("summed counts = %d, want 4 (all: %v)", total, counts)
	}
}
