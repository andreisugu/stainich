package main

// The geodata commands, driven as the operator drives them. `geodata-update`
// needs the public dump and is covered by the geodata package's own build tests;
// `geodata-backfill` is pure local work, so it runs here against a data directory
// built by hand: one city in a geodata file, one geotagged asset with no city.

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/geodata"
	"github.com/andreisugu/stainich/internal/store"
)

// geoCmdDump is the one-city dump the fixture geodata file is built from.
const geoCmdDump = "" +
	"3041903\tTromso\tTromso\tTromso\t69.64961\t18.95694\tP\tPPL\tNO\tNO.20\t20\t\t52436\t\t114\tNO\tEurope/Oslo\t2024-01-01\n"

// geoCmdFixture lays out a data directory with geodata.db and stainich.db, the
// second holding one geotagged asset whose city is still empty.
func geoCmdFixture(t *testing.T) (dir, assetID string) {
	t.Helper()
	dir = t.TempDir()
	if _, err := geodata.BuildFromGeoNames(
		strings.NewReader(geoCmdDump),
		strings.NewReader("NO.20\tTroms\tTroms\t1\n"),
		strings.NewReader("#ISO\tISO3\tISO-Numeric\tfips\tCountry\tCapital\nNO\tNOR\t578\tNO\tNorway\tOslo\n"),
		filepath.Join(dir, geodataFileName),
	); err != nil {
		t.Fatalf("build geodata: %v", err)
	}

	st, err := store.Open(filepath.Join(dir, config.DBName))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	user, err := st.CreateUser("geo@example.com", "Geo", "correct horse battery", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	created := time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)
	lat, lon := 69.64961, 18.95694
	asset := &store.Asset{
		OwnerID:          user.ID,
		DeviceAssetID:    "dev-tromso",
		DeviceID:         "device-1",
		Type:             "IMAGE",
		OriginalPath:     "immich/library/tromso.jpg",
		OriginalFileName: "tromso.jpg",
		OriginalMimeType: "image/jpeg",
		Checksum:         "checksum-tromso",
		FileCreatedAt:    created,
		FileModifiedAt:   created,
		LocalDateTime:    created,
		SizeBytes:        1024,
		Visibility:       "timeline",
		Exif:             &store.AssetExif{Latitude: &lat, Longitude: &lon},
	}
	if err := st.UpsertAsset(asset); err != nil {
		t.Fatalf("upsert asset: %v", err)
	}
	return dir, asset.ID
}

// TestGeoBackfillCommandNamesGeotaggedAssets runs the command as written and then
// reads the row back: the place name is stored, and a second run has nothing left
// to do because the row is no longer a candidate.
func TestGeoBackfillCommandNamesGeotaggedAssets(t *testing.T) {
	dir, assetID := geoCmdFixture(t)

	if err := runGeodataBackfill([]string{"--data-dir", dir}); err != nil {
		t.Fatalf("geodata-backfill: %v", err)
	}

	st, err := store.Open(filepath.Join(dir, config.DBName))
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st.Close()
	asset, err := st.GetAsset(assetID)
	if err != nil {
		t.Fatalf("get asset: %v", err)
	}
	if asset.Exif.City != "Tromso" || asset.Exif.State != "Troms" || asset.Exif.Country != "Norway" {
		t.Fatalf("place = %q/%q/%q, want Tromso/Troms/Norway",
			asset.Exif.City, asset.Exif.State, asset.Exif.Country)
	}

	candidates, err := st.ListGeocodeCandidates("", 10)
	if err != nil {
		t.Fatalf("list candidates: %v", err)
	}
	if len(candidates) != 0 {
		t.Fatalf("candidates after backfill = %+v, want none", candidates)
	}
}

// TestGeoBackfillDryRunLeavesRowsAlone keeps the reporting mode honest: the run
// says what it would write and writes nothing.
func TestGeoBackfillDryRunLeavesRowsAlone(t *testing.T) {
	dir, assetID := geoCmdFixture(t)
	if err := runGeodataBackfill([]string{"--data-dir", dir, "--dry-run"}); err != nil {
		t.Fatalf("geodata-backfill --dry-run: %v", err)
	}
	st, err := store.Open(filepath.Join(dir, config.DBName))
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st.Close()
	asset, err := st.GetAsset(assetID)
	if err != nil {
		t.Fatalf("get asset: %v", err)
	}
	if asset.Exif.City != "" {
		t.Fatalf("dry run wrote city %q", asset.Exif.City)
	}
}

// TestGeoBackfillRequiresDataset refuses with a message naming the missing file
// and the command that builds it, rather than reporting zero rows.
func TestGeoBackfillRequiresDataset(t *testing.T) {
	dir := t.TempDir()
	err := runGeodataBackfill([]string{"--data-dir", dir})
	if err == nil {
		t.Fatal("geodata-backfill without a dataset returned no error")
	}
	if !strings.Contains(err.Error(), "geodata-update") {
		t.Fatalf("error = %v, want a hint to run geodata-update", err)
	}
}
