package store

// The work list behind `stainich geodata-backfill`: it must find exactly the
// geotagged rows without a city, walk them in a stable order, and leave the place
// browser's summary table correct after the write.

import (
	"testing"
	"time"
)

// geoTestAsset inserts one asset whose EXIF carries the given place.
func geoTestAsset(t *testing.T, s *Store, ownerID, name string, lat, lon *float64, city string) *Asset {
	t.Helper()
	created := time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)
	a := &Asset{
		OwnerID:          ownerID,
		DeviceAssetID:    "dev-" + name,
		DeviceID:         "device-1",
		Type:             "IMAGE",
		OriginalPath:     "immich/library/" + name,
		OriginalFileName: name,
		OriginalMimeType: "image/jpeg",
		Checksum:         "checksum-" + name,
		FileCreatedAt:    created,
		FileModifiedAt:   created,
		LocalDateTime:    created,
		SizeBytes:        1024,
		Visibility:       "timeline",
		Exif: &AssetExif{
			Latitude:  lat,
			Longitude: lon,
			City:      city,
		},
	}
	if err := s.UpsertAsset(a); err != nil {
		t.Fatalf("UpsertAsset(%q): %v", name, err)
	}
	return a
}

func TestGeoBackfillWalksCandidatesAndFillsCityCounts(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "geo@example.com")

	lat, lon := 69.64961, 18.95694
	wanted := geoTestAsset(t, s, owner.ID, "tromso.jpg", &lat, &lon, "")
	// Already named: not a candidate.
	geoTestAsset(t, s, owner.ID, "named.jpg", &lat, &lon, "Tromso")
	// No coordinates: not a candidate either.
	geoTestAsset(t, s, owner.ID, "plain.jpg", nil, nil, "")

	batch, err := s.ListGeocodeCandidates("", 10)
	if err != nil {
		t.Fatalf("ListGeocodeCandidates: %v", err)
	}
	if len(batch) != 1 || batch[0].AssetID != wanted.ID {
		t.Fatalf("candidates = %+v, want exactly %s", batch, wanted.ID)
	}
	if batch[0].Latitude != lat || batch[0].Longitude != lon {
		t.Fatalf("candidate coordinates = %v/%v, want %v/%v",
			batch[0].Latitude, batch[0].Longitude, lat, lon)
	}

	// The keyset cursor must not hand back the row it was given.
	if next, err := s.ListGeocodeCandidates(wanted.ID, 10); err != nil || len(next) != 0 {
		t.Fatalf("after cursor: %+v, %v; want none", next, err)
	}

	if err := s.SetAssetPlace(wanted.ID, "Tromso", "Troms", "Norway"); err != nil {
		t.Fatalf("SetAssetPlace: %v", err)
	}
	asset, err := s.GetAsset(wanted.ID)
	if err != nil {
		t.Fatalf("get asset: %v", err)
	}
	if asset.Exif.City != "Tromso" || asset.Exif.State != "Troms" || asset.Exif.Country != "Norway" {
		t.Fatalf("place = %q/%q/%q, want Tromso/Troms/Norway",
			asset.Exif.City, asset.Exif.State, asset.Exif.Country)
	}
	// The row is finished as far as the backfill is concerned.
	if again, err := s.ListGeocodeCandidates("", 10); err != nil || len(again) != 0 {
		t.Fatalf("candidates after backfill: %+v, %v; want none", again, err)
	}

	// asset_city_counts is maintained by the trigger on the same statement, so
	// the place browser sees the name without a rebuild: the backfilled row is a
	// cell of its own, next to the one that was already named.
	if count, ok := cityRow(t, s, owner.ID, "timeline", 0, "Tromso", "Troms", "Norway"); !ok || count != 1 {
		t.Fatalf("backfilled city cell = %d (found %t), want 1", count, ok)
	}
	cities, err := s.GetDistinctCities(owner.ID)
	if err != nil {
		t.Fatalf("GetDistinctCities: %v", err)
	}
	found := false
	for _, city := range cities {
		if city.Exif != nil && city.Exif.City == "Tromso" && city.Exif.State == "Troms" {
			found = true
			if city.SizeBytes != 1 {
				t.Fatalf("backfilled city count = %d, want 1", city.SizeBytes)
			}
		}
	}
	if !found {
		t.Fatalf("cities = %+v, want the backfilled Tromso/Troms entry", cities)
	}
}
