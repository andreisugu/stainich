package store

import (
	"testing"
	"time"
)

// countFixture builds a library where every branch of CountAssets has a row that
// must be counted and a row that must not: an image and a video for one owner (the
// person's two photos), a favourite, an archived asset, a locked asset, a trashed
// asset, and another owner's asset.
func countFixture(t *testing.T, s *Store) (owner *User, person *Person) {
	t.Helper()
	owner = mustUser(t, s, "count-owner@example.com")
	other := mustUser(t, s, "count-other@example.com")
	base := time.Date(2024, time.May, 1, 12, 0, 0, 0, time.UTC)

	person = &Person{OwnerID: owner.ID, Name: "Ada"}
	if err := s.UpsertPerson(person); err != nil {
		t.Fatalf("upsert person: %v", err)
	}
	addFace := func(assetID string) {
		t.Helper()
		f := &AssetFace{
			AssetID: assetID, PersonID: &person.ID, OwnerID: owner.ID,
			ImageWidth: 800, ImageHeight: 600,
			BoundingBoxX1: 10, BoundingBoxY1: 10, BoundingBoxX2: 90, BoundingBoxY2: 90,
			SourceType: "machine-learning", IsVisible: true,
		}
		if err := s.UpsertAssetFace(f); err != nil {
			t.Fatalf("upsert face: %v", err)
		}
	}

	image := newPersonQueryAsset(t, s, owner.ID, "count-img.jpg", "IMAGE", false, "timeline", base.Add(-5*time.Hour))
	addFace(image.ID)
	video := newPersonQueryAsset(t, s, owner.ID, "count-vid.mp4", "VIDEO", false, "timeline", base.Add(-4*time.Hour))
	addFace(video.ID)
	newPersonQueryAsset(t, s, owner.ID, "count-fav.jpg", "IMAGE", true, "timeline", base.Add(-3*time.Hour))
	newPersonQueryAsset(t, s, owner.ID, "count-archive.jpg", "IMAGE", false, "archive", base.Add(-2*time.Hour))
	newPersonQueryAsset(t, s, owner.ID, "count-locked.jpg", "IMAGE", false, "locked", base.Add(-time.Hour))
	trashed := newPersonQueryAsset(t, s, owner.ID, "count-trashed.jpg", "IMAGE", false, "timeline", base)
	if err := s.TrashAssets(owner.ID, []string{trashed.ID}); err != nil {
		t.Fatalf("trash asset: %v", err)
	}
	newPersonQueryAsset(t, s, other.ID, "count-foreign.jpg", "IMAGE", false, "timeline", base)
	return owner, person
}

// TestCountAssetsCoversEveryFilter checks the count against the totals QueryAssets
// reports for the same filter, so the two cannot drift apart: five of the six own
// rows are live and unlocked, and one of those is a video.
func TestCountAssetsCoversEveryFilter(t *testing.T) {
	s := newTestStore(t)
	owner, person := countFixture(t, s)
	notTrashed, trashed, fav := false, true, true

	cases := []struct {
		name string
		want int
	}{
		{"unfiltered", 4},
		{"type", 1},
		{"person", 2},
		{"visibility archive", 1},
		{"visibility locked", 1},
		{"trash", 1},
		{"text", 1},
	}
	filters := []AssetFilter{
		{OwnerID: owner.ID, IsTrashed: &notTrashed},
		{OwnerID: owner.ID, IsTrashed: &notTrashed, Type: "VIDEO"},
		{OwnerID: owner.ID, PersonID: person.ID},
		{OwnerID: owner.ID, Visibility: "archive"},
		{OwnerID: owner.ID, Visibility: "locked"},
		{OwnerID: owner.ID, IsTrashed: &trashed},
		{OwnerID: owner.ID, Query: "count-img.jpg"},
	}
	for i, tc := range cases {
		got, err := s.CountAssets(filters[i])
		if err != nil {
			t.Fatalf("CountAssets(%s): %v", tc.name, err)
		}
		if got != tc.want {
			t.Fatalf("CountAssets(%s) = %d, want %d", tc.name, got, tc.want)
		}
		_, total, err := s.QueryAssets(filters[i])
		if err != nil {
			t.Fatalf("QueryAssets(%s): %v", tc.name, err)
		}
		if total != got {
			t.Fatalf("QueryAssets(%s) total = %d, CountAssets = %d", tc.name, total, got)
		}
	}

	// The favourite filter and the other owner's library go through the same
	// plain count; they are here to pin the numbers the case table implies.
	if got, err := s.CountAssets(AssetFilter{OwnerID: owner.ID, IsFavorite: &fav}); err != nil || got != 1 {
		t.Fatalf("CountAssets(favourite) = %d, %v; want 1", got, err)
	}
	// Three live, unlocked images carry the city: the plain image, the favourite
	// and the archived one. Only the locked image and the trashed one drop out.
	if got, err := s.CountAssets(AssetFilter{OwnerID: owner.ID, City: "Berlin", Type: "IMAGE",
		IsTrashed: &notTrashed}); err != nil || got != 3 {
		t.Fatalf("CountAssets(city, image) = %d, %v; want 3", got, err)
	}
}

// TestCountAssetsIssuesOneStatement is the point of the change: the search
// statistics endpoint used to pass Size 0 to QueryAssets, which then ran LIMIT -1
// and materialised the whole library plus a chunked EXIF load to discard it. A
// count must be one statement and must never read asset_exif.
func TestCountAssetsIssuesOneStatement(t *testing.T) {
	log := installQueryCounter(t)
	s := newTestStore(t)
	owner, person := countFixture(t, s)
	notTrashed := false

	for _, f := range []AssetFilter{
		{OwnerID: owner.ID, IsTrashed: &notTrashed},
		{OwnerID: owner.ID, PersonID: person.ID},
	} {
		log.reset()
		if _, err := s.CountAssets(f); err != nil {
			t.Fatalf("CountAssets: %v", err)
		}
		statements := log.statements()
		if len(statements) != 1 {
			t.Fatalf("CountAssets issued %d statements, want 1: %v", len(statements), statements)
		}
		if n := log.count("asset_exif"); n != 0 {
			t.Fatalf("CountAssets read asset_exif %d times: %v", n, statements)
		}
	}
}
