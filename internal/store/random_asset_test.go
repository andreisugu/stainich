package store

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// TestRandomAssetHonoursFilters draws repeatedly from a small library and checks
// that every draw matches the filter, carries its EXIF, and that a filter with no
// rows reports ErrNotFound instead of a random row from the rest of the library.
func TestRandomAssetHonoursFilters(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "random@example.com")
	other := mustUser(t, s, "random-other@example.com")
	person := &Person{OwnerID: u.ID, Name: "Ada"}
	if err := s.UpsertPerson(person); err != nil {
		t.Fatalf("upsert person: %v", err)
	}
	base := time.Date(2024, time.February, 1, 12, 0, 0, 0, time.UTC)

	imageA := newPersonQueryAsset(t, s, u.ID, "r-a.jpg", "IMAGE", false, "timeline", base.Add(-4*time.Hour))
	imageB := newPersonQueryAsset(t, s, u.ID, "r-b.jpg", "IMAGE", false, "timeline", base.Add(-3*time.Hour))
	video := newPersonQueryAsset(t, s, u.ID, "r-v.mp4", "VIDEO", false, "timeline", base.Add(-2*time.Hour))
	fav := newPersonQueryAsset(t, s, u.ID, "r-fav.jpg", "IMAGE", true, "timeline", base.Add(-time.Hour))
	newPersonQueryAsset(t, s, u.ID, "r-locked.jpg", "IMAGE", false, "locked", base)
	trashed := newPersonQueryAsset(t, s, u.ID, "r-trashed.jpg", "IMAGE", false, "timeline", base)
	if err := s.TrashAssets(u.ID, []string{trashed.ID}); err != nil {
		t.Fatalf("trash asset: %v", err)
	}
	newPersonQueryAsset(t, s, other.ID, "r-foreign.jpg", "IMAGE", false, "timeline", base)
	portugal := newPersonQueryAsset(t, s, u.ID, "r-portugal.jpg", "IMAGE", false, "timeline", base.Add(-5*time.Hour))
	portugalExif := *portugal.Exif
	portugalExif.Country = "Portugal"
	portugalExif.AssetID = portugal.ID
	if err := s.UpsertAssetExif(&portugalExif); err != nil {
		t.Fatalf("upsert exif: %v", err)
	}
	face := &AssetFace{
		AssetID: imageA.ID, PersonID: &person.ID, OwnerID: u.ID,
		ImageWidth: 800, ImageHeight: 600,
		BoundingBoxX1: 10, BoundingBoxY1: 10, BoundingBoxX2: 90, BoundingBoxY2: 90,
		SourceType: "machine-learning", IsVisible: true,
	}
	if err := s.UpsertAssetFace(face); err != nil {
		t.Fatalf("upsert face: %v", err)
	}

	notTrashed := false
	cases := []struct {
		name   string
		filter AssetFilter
		allow  map[string]bool
	}{
		{
			name:   "type",
			filter: AssetFilter{OwnerID: u.ID, Type: "VIDEO", IsTrashed: &notTrashed},
			allow:  map[string]bool{video.ID: true},
		},
		{
			name:   "favourite",
			filter: AssetFilter{OwnerID: u.ID, IsFavorite: ptrBool(true), IsTrashed: &notTrashed},
			allow:  map[string]bool{fav.ID: true},
		},
		{
			name:   "city",
			filter: AssetFilter{OwnerID: u.ID, Country: "Portugal", IsTrashed: &notTrashed},
			allow:  map[string]bool{portugal.ID: true},
		},
		{
			name:   "person",
			filter: AssetFilter{OwnerID: u.ID, PersonID: person.ID},
			allow:  map[string]bool{imageA.ID: true},
		},
		{
			name:   "default trashed filter",
			filter: AssetFilter{OwnerID: u.ID, Type: "IMAGE"},
			allow: map[string]bool{imageA.ID: true, imageB.ID: true, fav.ID: true,
				portugal.ID: true},
		},
	}
	for _, tc := range cases {
		for draw := 0; draw < 20; draw++ {
			asset, err := s.RandomAsset(tc.filter)
			if err != nil {
				t.Fatalf("RandomAsset(%s): %v", tc.name, err)
			}
			if asset == nil || !tc.allow[asset.ID] {
				t.Fatalf("RandomAsset(%s) drew %v, want one of %v", tc.name, asset, keysOf(tc.allow))
			}
			if asset.Exif == nil {
				t.Fatalf("RandomAsset(%s) dropped the exif row", tc.name)
			}
		}
	}

	// The default filter excludes the trash, so asking for trashed rows is the
	// only way to reach that asset back.
	trashedOnly, err := s.RandomAsset(AssetFilter{OwnerID: u.ID, IsTrashed: ptrBool(true)})
	if err != nil || trashedOnly == nil || trashedOnly.ID != trashed.ID {
		t.Fatalf("RandomAsset(trashed) = %v, %v; want %s", trashedOnly, err, trashed.ID)
	}

	// No rows at all: an owner with an empty library, and a type filter that
	// matches nothing, both report ErrNotFound and not a stray row.
	empty := mustUser(t, s, "random-empty@example.com")
	if asset, err := s.RandomAsset(AssetFilter{OwnerID: empty.ID}); !errors.Is(err, ErrNotFound) || asset != nil {
		t.Fatalf("RandomAsset(empty owner) = %v, %v; want ErrNotFound", asset, err)
	}
	if asset, err := s.RandomAsset(AssetFilter{OwnerID: u.ID, City: "Atlantis"}); !errors.Is(err, ErrNotFound) || asset != nil {
		t.Fatalf("RandomAsset(missing city) = %v, %v; want ErrNotFound", asset, err)
	}
}

// TestRandomAssetPlanHasNoRandomSort pins the fix: ORDER BY RANDOM() built a
// temporary b-tree over the whole filtered set for every shuffle. The offset
// fetch must walk an index instead.
func TestRandomAssetPlanHasNoRandomSort(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "random-plan@example.com")
	notTrashed := false
	q, args := randomAssetQuery(AssetFilter{OwnerID: u.ID, Type: "IMAGE", IsTrashed: &notTrashed}, 3)
	joined := strings.Join(explainPlan(t, s, q, args...), "\n")
	if strings.Contains(joined, "RANDOM") {
		t.Fatalf("random asset query still sorts with RANDOM():\n%s", joined)
	}
	if strings.Contains(joined, "TEMP B-TREE") {
		t.Fatalf("random asset query builds a temporary sort:\n%s", joined)
	}
	if !strings.Contains(joined, "idx_assets_owner_type_del_date_vis") {
		t.Fatalf("random asset query does not use the owner/type/date index:\n%s", joined)
	}
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
