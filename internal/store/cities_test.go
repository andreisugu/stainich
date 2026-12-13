package store

import (
	"strings"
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

// TestRepresentativeCityAssetPlanIsACitySeek pins the shape that took the explore
// screen from 4.6-6.4 s to a handful of seeks. Asking QueryAssets for the same one
// thumbnail (City filter, size 1) materialised every asset id in the city from
// asset_exif, joined assets, sorted the lot by date and discarded all but one row.
// Driven from the city index instead, the walk is a seek into idx_asset_exif_city
// and a primary-key probe of the one asset, so LIMIT 1 stops immediately.
//
// The plan, not the clock: on a test database both shapes measure microseconds, so
// only EXPLAIN QUERY PLAN can tell them apart.
func TestRepresentativeCityAssetPlanIsACitySeek(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	owner := mustUser(t, s, "rep-plan@example.com")

	for _, tc := range []struct {
		name    string
		country string
	}{
		{"city only", ""},
		{"city and country", "Portugal"},
	} {
		q, args := representativeCityAssetQuery(owner.ID, "Lisbon", tc.country)
		plan := explainPlan(t, s, q, args...)
		joined := strings.Join(plan, "\n")
		if !strings.HasPrefix(plan[0], "SEARCH e USING INDEX idx_asset_exif_city (city=?)") {
			t.Fatalf("%s: query does not drive from idx_asset_exif_city:\n%s", tc.name, joined)
		}
		if !strings.Contains(joined, "SEARCH a USING INDEX") {
			t.Fatalf("%s: query does not probe assets through an index:\n%s", tc.name, joined)
		}
		if strings.Contains(joined, "SCAN") {
			t.Fatalf("%s: query scans a table:\n%s", tc.name, joined)
		}
		if strings.Contains(joined, "TEMP B-TREE") {
			t.Fatalf("%s: query sorts instead of stopping at the first row:\n%s", tc.name, joined)
		}
	}
}

// TestRepresentativeCityAssetReturnsOneLiveCopy: the explore row must show a photo
// the user can still open — the owner's, not trashed, not locked — and must say so
// with a nil rather than an error when a place has none left.
func TestRepresentativeCityAssetReturnsOneLiveCopy(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	owner := mustUser(t, s, "rep@example.com")
	other := mustUser(t, s, "rep-other@example.com")
	now := time.Now().UTC()

	lisbon := mustAsset(t, s, owner.ID, "lisbon-live.jpg", now, "sum-rep-lisbon")
	lisbonGone := mustAsset(t, s, owner.ID, "lisbon-gone.jpg", now.Add(time.Minute), "sum-rep-lisbon-gone")
	lisbonLocked := mustAsset(t, s, owner.ID, "lisbon-locked.jpg", now.Add(2*time.Minute), "sum-rep-lisbon-locked")
	lisbonForeign := mustAsset(t, s, other.ID, "lisbon-foreign.jpg", now.Add(3*time.Minute), "sum-rep-lisbon-fo")
	portoGone := mustAsset(t, s, owner.ID, "porto-gone.jpg", now.Add(4*time.Minute), "sum-rep-porto-gone")
	portoForeign := mustAsset(t, s, other.ID, "porto-foreign.jpg", now.Add(5*time.Minute), "sum-rep-porto-fo")
	springfieldUS := mustAsset(t, s, owner.ID, "springfield-us.jpg", now.Add(6*time.Minute), "sum-rep-sp-us")
	springfieldCA := mustAsset(t, s, owner.ID, "springfield-ca.jpg", now.Add(7*time.Minute), "sum-rep-sp-ca")

	for assetID, place := range map[string][2]string{
		lisbon.ID:        {"Lisbon", "Portugal"},
		lisbonGone.ID:    {"Lisbon", "Portugal"},
		lisbonLocked.ID:  {"Lisbon", "Portugal"},
		lisbonForeign.ID: {"Lisbon", "Portugal"},
		portoGone.ID:     {"Porto", "Portugal"},
		portoForeign.ID:  {"Porto", "Portugal"},
		springfieldUS.ID: {"Springfield", "United States"},
		springfieldCA.ID: {"Springfield", "Canada"},
	} {
		putCity(t, s, assetID, place[0], "", place[1])
	}
	setCityVisibility(t, s, owner.ID, lisbonLocked.ID, "locked")
	setCityVisibility(t, s, owner.ID, springfieldCA.ID, "locked")
	if err := s.TrashAssets(owner.ID, []string{lisbonGone.ID, portoGone.ID}); err != nil {
		t.Fatalf("TrashAssets: %v", err)
	}

	got, err := s.RepresentativeCityAsset(owner.ID, "Lisbon", "")
	if err != nil {
		t.Fatalf("RepresentativeCityAsset(Lisbon): %v", err)
	}
	if got == nil || got.ID != lisbon.ID {
		t.Fatalf("Lisbon representative = %+v, want the live unlocked copy", got)
	}
	if got.Exif == nil || got.Exif.City != "Lisbon" {
		t.Fatalf("representative carries no exif: %+v", got.Exif)
	}

	// Porto holds nothing of this owner's that is still visible, and the other
	// owner's copy must not stand in for it.
	if got, err := s.RepresentativeCityAsset(owner.ID, "Porto", ""); err != nil || got != nil {
		t.Fatalf("Porto representative = %+v (%v), want nil for an emptied place", got, err)
	}
	if got, err := s.RepresentativeCityAsset(other.ID, "Porto", ""); err != nil || got == nil || got.ID != portoForeign.ID {
		t.Fatalf("other owner's Porto representative = %+v (%v)", got, err)
	}

	// The same name in two countries resolves by country when the caller passes
	// one, and the locked copy never wins.
	if got, err := s.RepresentativeCityAsset(owner.ID, "Springfield", "United States"); err != nil || got == nil || got.ID != springfieldUS.ID {
		t.Fatalf("Springfield/US representative = %+v (%v)", got, err)
	}
	if got, err := s.RepresentativeCityAsset(owner.ID, "Springfield", "Canada"); err != nil || got != nil {
		t.Fatalf("Springfield/CA representative = %+v (%v), want nil where the only copy is locked", got, err)
	}

	// No place, no asset, no error.
	if got, err := s.RepresentativeCityAsset(owner.ID, "Atlantis", ""); err != nil || got != nil {
		t.Fatalf("Atlantis representative = %+v (%v), want nil", got, err)
	}
	if got, err := s.RepresentativeCityAsset(owner.ID, "  ", ""); err != nil || got != nil {
		t.Fatalf("blank city representative = %+v (%v), want nil", got, err)
	}
}
