package store

import (
	"errors"
	"testing"
	"time"
)

// lockAsset moves one asset into the locked folder. The album_assets row stays
// in place — that is what makes the leak possible in the first place — so every
// surface that counts, maps or aggregates has to exclude it itself.
func lockAsset(t *testing.T, s *Store, ownerID, assetID string) {
	t.Helper()
	if _, err := s.UpdateAssetFields(ownerID, assetID, nil, ptrString("locked"), nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("lock asset: %v", err)
	}
}

// TestAlbumMapMarkersSkipLocked: the album map used to carry no locked clause,
// so the coordinates of a locked photo were pinned on the map through the album
// that holds it, even though the album's own asset list hides the photo.
func TestAlbumMapMarkersSkipLocked(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "album-map@example.com")
	stranger := mustUser(t, s, "album-map-stranger@example.com")
	base := time.Date(2024, time.May, 1, 12, 0, 0, 0, time.UTC)

	live := mapAsset(t, s, u.ID, "album-live.jpg", "timeline", false, base.Add(-3*time.Hour), 38.72, -9.14)
	locked := mapAsset(t, s, u.ID, "album-locked.jpg", "timeline", false, base.Add(-2*time.Hour), 41.15, -8.61)
	trashed := mapAsset(t, s, u.ID, "album-trashed.jpg", "timeline", false, base.Add(-time.Hour), 40.20, -8.42)

	album, err := s.CreateAlbum(u.ID, "Lisbon", "", []string{live.ID, locked.ID, trashed.ID})
	if err != nil {
		t.Fatalf("CreateAlbum: %v", err)
	}
	lockAsset(t, s, u.ID, locked.ID)
	if err := s.TrashAssets(u.ID, []string{trashed.ID}); err != nil {
		t.Fatalf("TrashAssets: %v", err)
	}

	markers, err := s.ListAlbumMapMarkers(u.ID, album.ID)
	if err != nil {
		t.Fatalf("ListAlbumMapMarkers: %v", err)
	}
	if got := markerIDs(markers); len(got) != 1 || got[0] != live.ID {
		t.Fatalf("album map markers = %v, want [%s]: a locked photo's GPS must not appear", got, live.ID)
	}
	if markers[0].Lat != 38.72 || markers[0].Lon != -9.14 {
		t.Fatalf("marker = %+v, want the live asset's coordinates", markers[0])
	}

	// Somebody else's album is still not theirs to read, locked or not.
	if _, err := s.ListAlbumMapMarkers(stranger.ID, album.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign ListAlbumMapMarkers error = %v, want ErrNotFound", err)
	}
}

// TestAlbumAssetCountSkipsLocked: assetCount has to agree with the asset list an
// album page renders, and that list excludes locked photos.
func TestAlbumAssetCountSkipsLocked(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "album-count@example.com")
	other := mustUser(t, s, "album-count-other@example.com")
	base := time.Date(2024, time.July, 1, 12, 0, 0, 0, time.UTC)

	a := mustAsset(t, s, u.ID, "count-a.jpg", base.Add(-3*time.Hour), "sum-count-a")
	b := mustAsset(t, s, u.ID, "count-b.jpg", base.Add(-2*time.Hour), "sum-count-b")
	c := mustAsset(t, s, u.ID, "count-c.jpg", base.Add(-time.Hour), "sum-count-c")
	trashedAsset := mustAsset(t, s, u.ID, "count-trashed.jpg", base, "sum-count-trashed")

	album, err := s.CreateAlbum(u.ID, "Counts", "", []string{a.ID, b.ID, c.ID, trashedAsset.ID})
	if err != nil {
		t.Fatalf("CreateAlbum: %v", err)
	}
	lockAsset(t, s, u.ID, b.ID)
	if err := s.TrashAssets(u.ID, []string{trashedAsset.ID}); err != nil {
		t.Fatalf("TrashAssets: %v", err)
	}
	// Another user's album holds links of its own; they must not reach this
	// user's counts either.
	otherAsset := mustAsset(t, s, other.ID, "count-other.jpg", base.Add(-time.Hour), "sum-count-other")
	if _, err := s.CreateAlbum(other.ID, "Theirs", "", []string{otherAsset.ID}); err != nil {
		t.Fatalf("CreateAlbum(other): %v", err)
	}

	albums, err := s.ListAlbums(u.ID)
	if err != nil {
		t.Fatalf("ListAlbums: %v", err)
	}
	var listed *Album
	for i := range albums {
		if albums[i].ID == album.ID {
			listed = &albums[i]
		}
		if albums[i].Name == "Theirs" {
			t.Fatalf("ListAlbums leaked another user's album %q", albums[i].Name)
		}
	}
	if listed == nil {
		t.Fatalf("ListAlbums did not return album %q", album.ID)
	}
	if listed.AssetCount != 2 {
		t.Fatalf("ListAlbums assetCount = %d, want 2 (live and unlocked only)", listed.AssetCount)
	}

	meta, _, _, err := s.GetAlbum(album.ID, false)
	if err != nil {
		t.Fatalf("GetAlbum: %v", err)
	}
	if meta.AssetCount != 2 {
		t.Fatalf("GetAlbum assetCount = %d, want 2", meta.AssetCount)
	}

	withAssets, assets, _, err := s.GetAlbum(album.ID, true)
	if err != nil {
		t.Fatalf("GetAlbum(assets): %v", err)
	}
	if len(assets) != 2 {
		t.Fatalf("GetAlbum assets = %d, want 2", len(assets))
	}
	if withAssets.AssetCount != len(assets) {
		t.Fatalf("assetCount = %d but the album lists %d assets", withAssets.AssetCount, len(assets))
	}
	for _, asset := range assets {
		if asset.Visibility == "locked" {
			t.Fatalf("album asset list leaked the locked asset %q", asset.ID)
		}
	}
}

// TestCalendarHeatmapSkipsLocked: the year grid counts what the library shows,
// and a locked photo must not add a day to it.
func TestCalendarHeatmapSkipsLocked(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "heatmap@example.com")
	day := time.Date(2024, time.June, 1, 9, 0, 0, 0, time.UTC)
	lockedDay := day.AddDate(0, 0, 1)
	trashedDay := day.AddDate(0, 0, 2)

	mustAsset(t, s, u.ID, "heat-live.jpg", day, "sum-heat-live")
	locked := mustAsset(t, s, u.ID, "heat-locked.jpg", lockedDay, "sum-heat-locked")
	trashed := mustAsset(t, s, u.ID, "heat-trashed.jpg", trashedDay, "sum-heat-trashed")
	lockAsset(t, s, u.ID, locked.ID)
	if err := s.TrashAssets(u.ID, []string{trashed.ID}); err != nil {
		t.Fatalf("TrashAssets: %v", err)
	}

	counts, err := s.CalendarHeatmap(u.ID, day.AddDate(0, 0, -1), day.AddDate(0, 0, 4))
	if err != nil {
		t.Fatalf("CalendarHeatmap: %v", err)
	}
	if len(counts) != 1 || counts["2024-06-01"] != 1 {
		t.Fatalf("heatmap = %v, want only the live day 2024-06-01 with 1", counts)
	}
}
