package store

import (
	"testing"
	"time"
)

// TestAlbumContainsAsset pins the point question a "may this caller see this
// asset through this album" check needs: it must answer from the link table
// alone, and it must not claim a link that is not there.
func TestAlbumContainsAsset(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "album-contains@example.com")
	base := time.Date(2024, time.August, 1, 12, 0, 0, 0, time.UTC)

	inside := mustAsset(t, s, u.ID, "contains-in.jpg", base.Add(-time.Hour), "sum-contains-in")
	outside := mustAsset(t, s, u.ID, "contains-out.jpg", base, "sum-contains-out")
	album, err := s.CreateAlbum(u.ID, "Membership", "", []string{inside.ID})
	if err != nil {
		t.Fatalf("CreateAlbum: %v", err)
	}

	for _, tc := range []struct {
		name    string
		albumID string
		assetID string
		want    bool
	}{
		{"member", album.ID, inside.ID, true},
		{"not a member", album.ID, outside.ID, false},
		{"unknown album", NewUUIDv4(), inside.ID, false},
		{"empty ids", "", "", false},
	} {
		got, err := s.AlbumContainsAsset(tc.albumID, tc.assetID)
		if err != nil {
			t.Fatalf("%s: AlbumContainsAsset: %v", tc.name, err)
		}
		if got != tc.want {
			t.Fatalf("%s: AlbumContainsAsset = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestSharedLinkContainsAsset: a public request for one asset must be answered by
// the link's primary key, without loading the link's whole asset list.
func TestSharedLinkContainsAsset(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "link-contains@example.com")
	base := time.Date(2024, time.September, 1, 12, 0, 0, 0, time.UTC)

	first := mustAsset(t, s, u.ID, "link-a.jpg", base.Add(-2*time.Hour), "sum-link-a")
	second := mustAsset(t, s, u.ID, "link-b.jpg", base.Add(-time.Hour), "sum-link-b")
	unshared := mustAsset(t, s, u.ID, "link-c.jpg", base, "sum-link-c")

	link := &SharedLink{UserID: u.ID, Type: "INDIVIDUAL", AssetIDs: []string{first.ID, second.ID}}
	if err := s.CreateSharedLink(link); err != nil {
		t.Fatalf("CreateSharedLink: %v", err)
	}

	for _, tc := range []struct {
		name    string
		linkID  string
		assetID string
		want    bool
	}{
		{"member", link.ID, first.ID, true},
		{"second member", link.ID, second.ID, true},
		{"not shared", link.ID, unshared.ID, false},
		{"unknown link", NewUUIDv4(), first.ID, false},
		{"empty ids", "", "", false},
	} {
		got, err := s.SharedLinkContainsAsset(tc.linkID, tc.assetID)
		if err != nil {
			t.Fatalf("%s: SharedLinkContainsAsset: %v", tc.name, err)
		}
		if got != tc.want {
			t.Fatalf("%s: SharedLinkContainsAsset = %v, want %v", tc.name, got, tc.want)
		}
	}

	// The metadata read must not fill AssetIDs, and the explicit list must.
	meta, err := s.GetSharedLinkByKeyMeta(link.Key)
	if err != nil {
		t.Fatalf("GetSharedLinkByKeyMeta: %v", err)
	}
	if meta.ID != link.ID || meta.Type != "INDIVIDUAL" || meta.UserID != u.ID {
		t.Fatalf("GetSharedLinkByKeyMeta = %+v, want the stored link", meta)
	}
	if len(meta.AssetIDs) != 0 {
		t.Fatalf("GetSharedLinkByKeyMeta loaded %d asset ids, want none", len(meta.AssetIDs))
	}
	ids, err := s.ListSharedLinkAssetIDs(link.ID)
	if err != nil {
		t.Fatalf("ListSharedLinkAssetIDs: %v", err)
	}
	// Ordered by id, like loadSharedLinkAssets: the list is a set, not a log.
	if len(ids) != 2 {
		t.Fatalf("ListSharedLinkAssetIDs = %v, want both shared assets", ids)
	}
	seen := map[string]bool{ids[0]: true, ids[1]: true}
	if !seen[first.ID] || !seen[second.ID] {
		t.Fatalf("ListSharedLinkAssetIDs = %v, want [%s %s]", ids, first.ID, second.ID)
	}
	// ...and the list still comes with GetSharedLinkByKey, for callers that need
	// the whole set.
	full, err := s.GetSharedLinkByKey(link.Key)
	if err != nil {
		t.Fatalf("GetSharedLinkByKey: %v", err)
	}
	if len(full.AssetIDs) != 2 {
		t.Fatalf("GetSharedLinkByKey loaded %d asset ids, want 2", len(full.AssetIDs))
	}
	if _, err := s.GetSharedLinkByKeyMeta("no-such-key"); err != ErrNotFound {
		t.Fatalf("GetSharedLinkByKeyMeta(unknown) error = %v, want ErrNotFound", err)
	}
}

// TestAlbumsWithActiveSharedLinks: albumToDTO reports hasSharedLink from this
// map, so a link that exists but has expired must not count as one.
func TestAlbumsWithActiveSharedLinks(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "album-links@example.com")
	base := time.Date(2024, time.October, 1, 12, 0, 0, 0, time.UTC)

	sharedAlbum, err := s.CreateAlbum(u.ID, "Shared", "", nil)
	if err != nil {
		t.Fatalf("CreateAlbum(shared): %v", err)
	}
	expiredAlbum, err := s.CreateAlbum(u.ID, "Expired", "", nil)
	if err != nil {
		t.Fatalf("CreateAlbum(expired): %v", err)
	}
	plainAlbum, err := s.CreateAlbum(u.ID, "Plain", "", nil)
	if err != nil {
		t.Fatalf("CreateAlbum(plain): %v", err)
	}

	albumID := sharedAlbum.ID
	if err := s.CreateSharedLink(&SharedLink{UserID: u.ID, Type: "ALBUM", AlbumID: &albumID}); err != nil {
		t.Fatalf("CreateSharedLink(shared): %v", err)
	}
	expiredID := expiredAlbum.ID
	past := base.Add(-time.Hour)
	if err := s.CreateSharedLink(&SharedLink{
		UserID: u.ID, Type: "ALBUM", AlbumID: &expiredID, ExpiresAt: &past,
	}); err != nil {
		t.Fatalf("CreateSharedLink(expired): %v", err)
	}
	// An INDIVIDUAL link is not an album share.
	if err := s.CreateSharedLink(&SharedLink{UserID: u.ID, Type: "INDIVIDUAL", AssetIDs: []string{NewUUIDv4()}}); err != nil {
		t.Fatalf("CreateSharedLink(individual): %v", err)
	}

	got, err := s.AlbumsWithActiveSharedLinks([]string{sharedAlbum.ID, expiredAlbum.ID, plainAlbum.ID})
	if err != nil {
		t.Fatalf("AlbumsWithActiveSharedLinks: %v", err)
	}
	if !got[sharedAlbum.ID] {
		t.Fatalf("albums with active links = %v, want %s", got, sharedAlbum.ID)
	}
	if got[expiredAlbum.ID] {
		t.Fatalf("an expired link still marks album %s as shared", expiredAlbum.ID)
	}
	if got[plainAlbum.ID] {
		t.Fatalf("an album with no link is marked shared: %v", got)
	}
	if empty, err := s.AlbumsWithActiveSharedLinks(nil); err != nil || len(empty) != 0 {
		t.Fatalf("AlbumsWithActiveSharedLinks(nil) = %v, %v; want an empty map", empty, err)
	}
}
