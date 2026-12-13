package store

import (
	"strings"
	"testing"
	"time"
)

// mapAsset inserts an asset with GPS coordinates and the place name around them.
func mapAsset(t *testing.T, s *Store, ownerID, name string, visibility string, favourite bool, created time.Time, lat, lon float64) *Asset {
	t.Helper()
	w, h := 800, 600
	a := &Asset{
		OwnerID:          ownerID,
		DeviceAssetID:    "dev-" + name,
		DeviceID:         "device-1",
		Type:             "IMAGE",
		OriginalPath:     "immich/library/" + name,
		OriginalFileName: name,
		OriginalMimeType: "image/jpeg",
		Checksum:         "sum-" + name,
		SizeBytes:        1024,
		FileCreatedAt:    created,
		FileModifiedAt:   created,
		IsFavorite:       favourite,
		Visibility:       visibility,
		Width:            &w,
		Height:           &h,
		Exif: &AssetExif{
			Latitude:  &lat,
			Longitude: &lon,
			City:      "Lisbon",
			State:     "Lisboa",
			Country:   "Portugal",
		},
	}
	if err := s.UpsertAsset(a); err != nil {
		t.Fatalf("upsert asset %q: %v", name, err)
	}
	return a
}

// TestGetMapMarkersSkipsLockedAndTrashed: the map used to omit the locked-clause
// every other browse query carries, so the locked folder's GPS positions were
// pinned on the map.
func TestGetMapMarkersSkipsLockedAndTrashed(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "map@example.com")
	other := mustUser(t, s, "map-other@example.com")
	base := time.Date(2024, time.April, 1, 12, 0, 0, 0, time.UTC)

	live := mapAsset(t, s, u.ID, "map-live.jpg", "timeline", false, base.Add(-4*time.Hour), 38.72, -9.14)
	fav := mapAsset(t, s, u.ID, "map-fav.jpg", "timeline", true, base.Add(-3*time.Hour), 41.15, -8.61)
	mapAsset(t, s, u.ID, "map-locked.jpg", "locked", false, base.Add(-2*time.Hour), 40.20, -8.42)
	trashed := mapAsset(t, s, u.ID, "map-trashed.jpg", "timeline", false, base.Add(-time.Hour), 37.02, -7.93)
	if err := s.TrashAssets(u.ID, []string{trashed.ID}); err != nil {
		t.Fatalf("trash asset: %v", err)
	}
	foreign := mapAsset(t, s, other.ID, "map-foreign.jpg", "timeline", false, base, 48.85, 2.35)

	markers, err := s.GetMapMarkers(u.ID, nil)
	if err != nil {
		t.Fatalf("GetMapMarkers: %v", err)
	}
	if got := markerIDs(markers); len(got) != 2 || got[0] != fav.ID || got[1] != live.ID {
		t.Fatalf("map markers = %v, want [%s %s]", got, fav.ID, live.ID)
	}
	if markers[0].Lat != 41.15 || markers[0].Lon != -8.61 || markers[0].City != "Lisbon" {
		t.Fatalf("marker fields = %+v, want Lisbon at 41.15/-8.61", markers[0])
	}

	// The favourite filter selects the other way round, from a tiny id set, and
	// must still honour the locked and trash rules.
	for _, tc := range []struct {
		name string
		fav  bool
		want []string
	}{
		{"favourite", true, []string{fav.ID}},
		{"not favourite", false, []string{live.ID}},
	} {
		isFav := tc.fav
		markers, err = s.GetMapMarkers(u.ID, &isFav)
		if err != nil {
			t.Fatalf("GetMapMarkers(%s): %v", tc.name, err)
		}
		if got := markerIDs(markers); len(got) != len(tc.want) || got[0] != tc.want[0] {
			t.Fatalf("map markers (%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	// An empty owner means "every owner the caller may see": both libraries.
	markers, err = s.GetMapMarkers("", nil)
	if err != nil {
		t.Fatalf("GetMapMarkers(all owners): %v", err)
	}
	if got := markerIDs(markers); len(got) != 3 || got[0] != foreign.ID {
		t.Fatalf("map markers (all owners) = %v, want the foreign asset first plus the two live ones", got)
	}
}

// TestGetMapMarkersPlanIsCovered pins the shape that makes the map cheap: the walk
// starts at idx_asset_exif_geo and probes assets through the covering index, so
// neither table page is opened for the standard map load.
func TestGetMapMarkersPlanIsCovered(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "map-plan@example.com")
	mapAsset(t, s, u.ID, "map-plan.jpg", "timeline", false, time.Now().UTC(), 38.72, -9.14)

	q, args := mapMarkersQuery(u.ID, nil)
	joined := strings.Join(explainPlan(t, s, q, args...), "\n")
	if !strings.Contains(joined, "idx_asset_exif_geo") {
		t.Fatalf("map query does not walk idx_asset_exif_geo:\n%s", joined)
	}
	if !strings.Contains(joined, "COVERING INDEX") {
		t.Fatalf("map query does not probe assets through a covering index:\n%s", joined)
	}
	if strings.Contains(joined, "SCAN a") || strings.Contains(joined, "SCAN assets") {
		t.Fatalf("map query scans the assets table:\n%s", joined)
	}
	// The exif side is a scan of the partial geo index, never of the table.
	if strings.Contains(joined, "SCAN asset_exif") {
		t.Fatalf("map query scans the asset_exif table:\n%s", joined)
	}
	if strings.Contains(joined, "SCAN e USING INDEX") || strings.Contains(joined, "SCAN e") &&
		!strings.Contains(joined, "SCAN e USING COVERING INDEX idx_asset_exif_geo") {
		t.Fatalf("map query walks asset_exif without the covering geo index:\n%s", joined)
	}
}

func markerIDs(markers []MapMarker) []string {
	out := make([]string, 0, len(markers))
	for _, m := range markers {
		out = append(out, m.AssetID)
	}
	return out
}
