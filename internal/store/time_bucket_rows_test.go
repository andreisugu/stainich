package store

import (
	"strconv"
	"testing"
	"time"
)

// TestGetTimeBucketRowsMatchesGetTimeBucketAssets checks field-for-field parity
// against the heavy loader it replaces: same rows, same order, same values,
// including the assets that have no EXIF row at all.
func TestGetTimeBucketRowsMatchesGetTimeBucketAssets(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "bucket-rows@example.com")
	other := mustUser(t, s, "bucket-rows-other@example.com")
	may := func(day int, hour int) time.Time {
		return time.Date(2024, time.May, day, hour, 0, 0, 0, time.UTC)
	}

	plain := newPersonQueryAsset(t, s, u.ID, "b-plain.jpg", "IMAGE", false, "timeline", may(3, 10))
	video := newPersonQueryAsset(t, s, u.ID, "b-video.mp4", "VIDEO", false, "timeline", may(9, 9))
	newPersonQueryAsset(t, s, u.ID, "b-fav.jpg", "IMAGE", true, "timeline", may(12, 8))
	// An asset with no EXIF row at all: the LEFT JOIN has to yield empty strings
	// for it instead of dropping the row or failing the scan.
	noExif := &Asset{
		OwnerID:          u.ID,
		DeviceAssetID:    "dev-b-noexif.jpg",
		DeviceID:         "device-1",
		Type:             "IMAGE",
		OriginalPath:     "immich/library/b-noexif.jpg",
		OriginalFileName: "b-noexif.jpg",
		OriginalMimeType: "image/jpeg",
		Checksum:         "sum-b-noexif.jpg",
		SizeBytes:        2048,
		FileCreatedAt:    may(20, 7),
		FileModifiedAt:   may(20, 7),
	}
	if err := s.UpsertAsset(noExif); err != nil {
		t.Fatalf("upsert no-exif asset: %v", err)
	}
	trashed := newPersonQueryAsset(t, s, u.ID, "b-trashed.jpg", "IMAGE", false, "timeline", may(22, 6))
	if err := s.TrashAssets(u.ID, []string{trashed.ID}); err != nil {
		t.Fatalf("trash asset: %v", err)
	}
	// Out of the bucket, in another owner's library, and locked: none may appear.
	newPersonQueryAsset(t, s, u.ID, "b-june.jpg", "IMAGE", false, "timeline", time.Date(2024, time.June, 2, 5, 0, 0, 0, time.UTC))
	newPersonQueryAsset(t, s, other.ID, "b-foreign.jpg", "IMAGE", false, "timeline", may(15, 5))
	newPersonQueryAsset(t, s, u.ID, "b-locked.jpg", "IMAGE", false, "locked", may(16, 4))
	if _, err := s.db.Exec(`UPDATE assets SET duration_ms = 4200, live_photo_video_id = ?
		WHERE id = ?`, "live-uuid", video.ID); err != nil {
		t.Fatalf("set video fields: %v", err)
	}
	_ = plain

	album, err := s.CreateAlbum(u.ID, "May album", "", []string{video.ID})
	if err != nil {
		t.Fatalf("create album: %v", err)
	}

	notTrashed, trashedFlag := false, true
	cases := []struct {
		name       string
		albumID    string
		isFav      *bool
		isTrashed  *bool
		visibility string
		order      string
	}{
		{name: "all", order: "desc"},
		{name: "asc", order: "asc"},
		{name: "not trashed", isTrashed: &notTrashed},
		{name: "trashed", isTrashed: &trashedFlag},
		{name: "timeline only", visibility: "timeline"},
		{name: "album", albumID: album.ID},
		{name: "favourite", isFav: ptrBool(true)},
		{name: "not favourite", isFav: ptrBool(false)},
	}
	for _, tc := range cases {
		want, err := s.GetTimeBucketAssets(u.ID, "2024-05", tc.albumID, tc.isFav, tc.isTrashed, tc.visibility, tc.order)
		if err != nil {
			t.Fatalf("GetTimeBucketAssets(%s): %v", tc.name, err)
		}
		got, err := s.GetTimeBucketRows(u.ID, "2024-05", tc.albumID, tc.isFav, tc.isTrashed, tc.visibility, tc.order)
		if err != nil {
			t.Fatalf("GetTimeBucketRows(%s): %v", tc.name, err)
		}
		if len(got) != len(want) {
			t.Fatalf("%s: rows = %d, want %d", tc.name, len(got), len(want))
		}
		for i := range want {
			w := want[i]
			g := got[i]
			if g.ID != w.ID || g.OwnerID != w.OwnerID || g.Type != w.Type ||
				g.Thumbhash != w.Thumbhash || !g.FileCreatedAt.Equal(w.FileCreatedAt) ||
				g.IsFavorite != w.IsFavorite || g.Visibility != w.Visibility ||
				g.IsTrashed != (w.DeletedAt != nil) {
				t.Fatalf("%s: row %d = %+v, want %+v", tc.name, i, g, w)
			}
			if !equalInt64Ptr(g.DurationMs, w.DurationMs) || !equalIntPtr(g.Width, w.Width) ||
				!equalIntPtr(g.Height, w.Height) || !equalStrPtr(g.LivePhotoVideoID, w.LivePhotoVideoID) {
				t.Fatalf("%s: row %d optional fields = %+v, want %+v", tc.name, i, g, w)
			}
			var city, country, projection string
			if w.Exif != nil {
				city, country, projection = w.Exif.City, w.Exif.Country, w.Exif.ProjectionType
			}
			if g.City != city || g.Country != country || g.ProjectionType != projection {
				t.Fatalf("%s: row %d place = %q/%q/%q, want %q/%q/%q", tc.name, i,
					g.City, g.Country, g.ProjectionType, city, country, projection)
			}
		}
	}
}

// TestGetTimeBucketRowsIssuesOneStatement is the whole point: a 500-asset month
// used to cost one asset query plus three chunked EXIF queries, and built 27-field
// EXIF structs for fifteen columns of output.
func TestGetTimeBucketRowsIssuesOneStatement(t *testing.T) {
	log := installQueryCounter(t)
	s := newTestStore(t)
	u := mustUser(t, s, "bucket-count@example.com")
	base := time.Date(2024, time.October, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 250; i++ {
		created := base.Add(time.Duration(i) * time.Hour)
		a := &Asset{
			OwnerID:          u.ID,
			DeviceAssetID:    "dev-bulk",
			DeviceID:         "device-1",
			Type:             "IMAGE",
			OriginalPath:     "immich/library/bulk/bulk-" + strconv.Itoa(i) + ".jpg",
			OriginalFileName: "bulk-" + strconv.Itoa(i) + ".jpg",
			OriginalMimeType: "image/jpeg",
			Checksum:         "sum-bulk-" + strconv.Itoa(i),
			SizeBytes:        1024,
			FileCreatedAt:    created,
			FileModifiedAt:   created,
			Exif:             &AssetExif{City: "Lisbon", Country: "Portugal"},
		}
		if err := s.UpsertAsset(a); err != nil {
			t.Fatalf("upsert bulk asset %d: %v", i, err)
		}
	}

	log.reset()
	rows, err := s.GetTimeBucketRows(u.ID, "2024-10", "", nil, ptrBool(false), "timeline", "desc")
	if err != nil {
		t.Fatalf("GetTimeBucketRows: %v", err)
	}
	if len(rows) != 250 {
		t.Fatalf("rows = %d, want 250", len(rows))
	}
	if statements := log.statements(); len(statements) != 1 {
		t.Fatalf("GetTimeBucketRows issued %d statements, want 1: %v", len(statements), statements)
	}
	if rows[0].City != "Lisbon" || rows[0].Country != "Portugal" {
		t.Fatalf("EXIF columns missing from the single query: %+v", rows[0])
	}
}

func equalInt64Ptr(a, b *int64) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func equalIntPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func equalStrPtr(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}
