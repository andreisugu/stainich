package store

import (
	"testing"
	"time"
)

// TestGetDistinctCitiesGroupsByOwner pins the place browser's source query: it
// counts live assets per (city, state, country) for one owner, skips rows with
// no city, and never blends another user's library into the counts.
func TestGetDistinctCitiesGroupsByOwner(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	owner := mustUser(t, s, "cities@example.com")
	other := mustUser(t, s, "cities-other@example.com")
	now := time.Now().UTC()

	lisbonA := mustAsset(t, s, owner.ID, "lisbon-a.jpg", now, "sum-lisbon-a")
	lisbonB := mustAsset(t, s, owner.ID, "lisbon-b.jpg", now.Add(time.Minute), "sum-lisbon-b")
	porto := mustAsset(t, s, owner.ID, "porto.jpg", now.Add(2*time.Minute), "sum-porto")
	noCity := mustAsset(t, s, owner.ID, "nowhere.jpg", now.Add(3*time.Minute), "sum-nowhere")
	trashed := mustAsset(t, s, owner.ID, "lisbon-trashed.jpg", now.Add(4*time.Minute), "sum-lisbon-tr")
	foreign := mustAsset(t, s, other.ID, "lisbon-foreign.jpg", now.Add(5*time.Minute), "sum-lisbon-fo")

	putExif := func(assetID, city, state, country string) {
		t.Helper()
		if err := s.UpsertAssetExif(&AssetExif{
			AssetID: assetID, City: city, State: state, Country: country,
		}); err != nil {
			t.Fatalf("UpsertAssetExif(%q): %v", city, err)
		}
	}
	putExif(lisbonA.ID, "Lisbon", "Lisboa", "Portugal")
	putExif(lisbonB.ID, "Lisbon", "Lisboa", "Portugal")
	putExif(porto.ID, "Porto", "Porto", "Portugal")
	putExif(noCity.ID, "", "", "")
	putExif(trashed.ID, "Lisbon", "Lisboa", "Portugal")
	putExif(foreign.ID, "Lisbon", "Lisboa", "Portugal")
	if err := s.TrashAssets(owner.ID, []string{trashed.ID}); err != nil {
		t.Fatalf("TrashAssets: %v", err)
	}

	cities, err := s.GetDistinctCities(owner.ID)
	if err != nil {
		t.Fatalf("GetDistinctCities: %v", err)
	}
	counts := map[string]int64{}
	for _, city := range cities {
		if city.Exif == nil {
			t.Fatalf("city row without exif: %+v", city)
		}
		if city.Exif.City == "" {
			t.Fatalf("empty city was reported: %+v", city)
		}
		counts[city.Exif.City] = city.SizeBytes
	}
	if len(counts) != 2 {
		t.Fatalf("cities = %+v, want Lisbon and Porto only", counts)
	}
	if counts["Lisbon"] != 2 {
		t.Fatalf("Lisbon count = %d, want 2 (trashed and foreign excluded)", counts["Lisbon"])
	}
	if counts["Porto"] != 1 {
		t.Fatalf("Porto count = %d, want 1", counts["Porto"])
	}
}

// TestQueryAssetsFiltersByCityExif guards the city/country/make/model filter
// shape: it is set membership over asset_exif, so it must still match exactly
// the assets carrying that value and drop trashed ones.
func TestQueryAssetsFiltersByCityExif(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	owner := mustUser(t, s, "cityfilter@example.com")
	now := time.Now().UTC()

	lisbon := mustAsset(t, s, owner.ID, "lisbon.jpg", now, "sum-cf-lisbon")
	porto := mustAsset(t, s, owner.ID, "porto.jpg", now.Add(time.Minute), "sum-cf-porto")
	gone := mustAsset(t, s, owner.ID, "lisbon-gone.jpg", now.Add(2*time.Minute), "sum-cf-gone")
	for assetID, city := range map[string]string{
		lisbon.ID: "Lisbon", porto.ID: "Porto", gone.ID: "Lisbon",
	} {
		if err := s.UpsertAssetExif(&AssetExif{AssetID: assetID, City: city}); err != nil {
			t.Fatalf("UpsertAssetExif: %v", err)
		}
	}
	if err := s.TrashAssets(owner.ID, []string{gone.ID}); err != nil {
		t.Fatalf("TrashAssets: %v", err)
	}

	notTrashed := false
	assets, _, err := s.QueryAssets(AssetFilter{OwnerID: owner.ID, City: "Lisbon", IsTrashed: &notTrashed})
	if err != nil {
		t.Fatalf("QueryAssets: %v", err)
	}
	if len(assets) != 1 || assets[0].ID != lisbon.ID {
		t.Fatalf("city filter returned %d assets, want only the live Lisbon one", len(assets))
	}
}

// TestQueryAssetsSkipCount: callers that ignore the total must be able to skip
// the COUNT(*) entirely, which is what keeps /api/search/explore's per-city
// lookups from paying for a count of the whole country.
func TestQueryAssetsSkipCount(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	owner := mustUser(t, s, "skipcount@example.com")
	now := time.Now().UTC()
	mustAsset(t, s, owner.ID, "a.jpg", now, "sum-sc-a")
	mustAsset(t, s, owner.ID, "b.jpg", now.Add(time.Minute), "sum-sc-b")

	assets, total, err := s.QueryAssets(AssetFilter{OwnerID: owner.ID, SkipCount: true})
	if err != nil {
		t.Fatalf("QueryAssets(SkipCount): %v", err)
	}
	if total != 0 {
		t.Fatalf("total = %d, want 0 when the count is skipped", total)
	}
	if len(assets) != 2 {
		t.Fatalf("assets = %d, want 2", len(assets))
	}

	_, counted, err := s.QueryAssets(AssetFilter{OwnerID: owner.ID})
	if err != nil {
		t.Fatalf("QueryAssets: %v", err)
	}
	if counted != 2 {
		t.Fatalf("counted total = %d, want 2", counted)
	}
}
