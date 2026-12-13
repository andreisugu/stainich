package store

import (
	"testing"
	"time"
)

// newPersonQueryAsset inserts an asset the person searches below can tell apart:
// its own type, favourite flag, visibility and date.
func newPersonQueryAsset(t *testing.T, s *Store, ownerID, name, typ string, favourite bool, visibility string, created time.Time) *Asset {
	t.Helper()
	w, h := 800, 600
	a := &Asset{
		OwnerID:          ownerID,
		DeviceAssetID:    "dev-" + name,
		DeviceID:         "device-1",
		Type:             typ,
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
		Exif:             &AssetExif{City: "Berlin", Country: "Germany"},
	}
	if err := s.UpsertAsset(a); err != nil {
		t.Fatalf("upsert asset %q: %v", name, err)
	}
	return a
}

// TestQueryAssetsPersonFilterKeepsEveryFilterAndDeduplicates covers the three
// faults of the person branch of QueryAssets at once: its count carried an
// unterminated string literal (a syntax error on every person search), the person
// page ignored the rest of the AssetFilter, and an asset whose faces matched twice
// came back once per face.
func TestQueryAssetsPersonFilterKeepsEveryFilterAndDeduplicates(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "person-query@example.com")
	person := &Person{OwnerID: u.ID, Name: "Ada"}
	if err := s.UpsertPerson(person); err != nil {
		t.Fatalf("upsert person: %v", err)
	}
	addFace := func(assetID string, x int) {
		t.Helper()
		f := &AssetFace{
			AssetID: assetID, PersonID: &person.ID, OwnerID: u.ID,
			ImageWidth: 800, ImageHeight: 600,
			BoundingBoxX1: x, BoundingBoxY1: 10, BoundingBoxX2: x + 20, BoundingBoxY2: 60,
			SourceType: "machine-learning", IsVisible: true,
		}
		if err := s.UpsertAssetFace(f); err != nil {
			t.Fatalf("upsert face: %v", err)
		}
	}

	base := time.Now().UTC()
	// Two faces of this person on one photo: the case DISTINCT has to collapse.
	twoFaces := newPersonQueryAsset(t, s, u.ID, "two-faces.jpg", "IMAGE", false, "timeline", base.Add(-4*time.Hour))
	addFace(twoFaces.ID, 10)
	addFace(twoFaces.ID, 120)
	single := newPersonQueryAsset(t, s, u.ID, "single.jpg", "IMAGE", false, "timeline", base.Add(-3*time.Hour))
	addFace(single.ID, 10)
	video := newPersonQueryAsset(t, s, u.ID, "holiday.mp4", "VIDEO", false, "timeline", base.Add(-2*time.Hour))
	addFace(video.ID, 10)
	favourite := newPersonQueryAsset(t, s, u.ID, "best.jpg", "IMAGE", true, "timeline", base.Add(-1*time.Hour))
	addFace(favourite.ID, 10)
	addFace(favourite.ID, 60)
	locked := newPersonQueryAsset(t, s, u.ID, "locked.jpg", "IMAGE", false, "locked", base)
	addFace(locked.ID, 10)
	unrelated := newPersonQueryAsset(t, s, u.ID, "nobody.jpg", "IMAGE", true, "timeline", base)
	_ = unrelated

	ids := func(assets []Asset) []string {
		out := make([]string, 0, len(assets))
		for _, a := range assets {
			out = append(out, a.ID)
		}
		return out
	}
	equal := func(got, want []string) bool {
		if len(got) != len(want) {
			return false
		}
		for i := range got {
			if got[i] != want[i] {
				return false
			}
		}
		return true
	}

	// The unfiltered person page: newest first, once each, locked rows excluded.
	assets, total, err := s.QueryAssets(AssetFilter{OwnerID: u.ID, PersonID: person.ID, Size: 100})
	if err != nil {
		t.Fatalf("QueryAssets(person): %v", err)
	}
	want := []string{favourite.ID, video.ID, single.ID, twoFaces.ID}
	if got := ids(assets); !equal(got, want) {
		t.Fatalf("person page = %v, want %v", got, want)
	}
	if total != len(want) {
		t.Fatalf("person page total = %d, want %d", total, len(want))
	}
	if assets[0].Exif == nil {
		t.Fatal("person page lost the exif rows")
	}

	// Favourites only: the flag has to reach the query, and the favourite's two
	// faces must still yield one row.
	yes := true
	assets, total, err = s.QueryAssets(AssetFilter{OwnerID: u.ID, PersonID: person.ID, IsFavorite: &yes, Size: 100})
	if err != nil {
		t.Fatalf("QueryAssets(person, favourite): %v", err)
	}
	if got := ids(assets); !equal(got, []string{favourite.ID}) || total != 1 {
		t.Fatalf("favourite person page = %v (total %d), want [%s] (total 1)", got, total, favourite.ID)
	}

	// Type, dates and place filters all have to survive the face-driven join too.
	assets, total, err = s.QueryAssets(AssetFilter{OwnerID: u.ID, PersonID: person.ID, Type: "VIDEO", Size: 100})
	if err != nil {
		t.Fatalf("QueryAssets(person, video): %v", err)
	}
	if got := ids(assets); !equal(got, []string{video.ID}) || total != 1 {
		t.Fatalf("video person page = %v (total %d), want [%s]", got, total, video.ID)
	}

	after := base.Add(-90 * time.Minute)
	assets, _, err = s.QueryAssets(AssetFilter{OwnerID: u.ID, PersonID: person.ID, TakenAfter: &after, Size: 100})
	if err != nil {
		t.Fatalf("QueryAssets(person, after): %v", err)
	}
	if got := ids(assets); !equal(got, []string{favourite.ID}) {
		t.Fatalf("date-filtered person page = %v, want [%s]", got, favourite.ID)
	}

	assets, total, err = s.QueryAssets(AssetFilter{OwnerID: u.ID, PersonID: person.ID, Country: "Portugal", Size: 100})
	if err != nil {
		t.Fatalf("QueryAssets(person, country): %v", err)
	}
	if len(assets) != 0 || total != 0 {
		t.Fatalf("country-filtered person page = %d rows (total %d), want 0", len(assets), total)
	}

	// The trash flag reaches the person page as well: this asset is not trashed,
	// so asking for trashed rows must not return it.
	trashed := true
	assets, total, err = s.QueryAssets(AssetFilter{OwnerID: u.ID, PersonID: person.ID, IsTrashed: &trashed, Size: 100})
	if err != nil {
		t.Fatalf("QueryAssets(person, trashed): %v", err)
	}
	if len(assets) != 0 || total != 0 {
		t.Fatalf("trashed person page = %d rows (total %d), want 0", len(assets), total)
	}
}

// TestHardDeleteAssetsRemovesEveryDerivedRow: a hard delete used to leave the
// worker tables behind (face landmarks, embeddings, OCR, CLIP index, jobs) plus
// tag, memory, edit, metadata and activity rows pointing at an asset that no
// longer existed. Nothing could ever reach those rows again.
func TestHardDeleteAssetsRemovesEveryDerivedRow(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "hard-delete@example.com")
	person, asset, face := personWithFace(t, s, u.ID, "Ada", "hard-delete.jpg")
	keep := mustAsset(t, s, u.ID, "keep.jpg", time.Now().UTC().Add(-time.Hour), "sum-keep")
	tag, err := s.CreateTag(u.ID, "Trip", "", nil)
	if err != nil {
		t.Fatalf("create tag: %v", err)
	}
	if err := s.EnqueueJob("clip", asset.ID); err != nil {
		t.Fatalf("enqueue job: %v", err)
	}

	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := s.db.Exec(query, args...); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	now := ts(time.Now().UTC())
	vec := encodeEmbedding(make([]float32, centroidDims))
	exec(`INSERT INTO face_landmarks(face_id, points) VALUES(?, '[]')`, face.ID)
	exec(`INSERT INTO face_embeddings(face_id, owner_id, embedding, created_at) VALUES(?, ?, ?, ?)`,
		face.ID, u.ID, vec, now)
	exec(`INSERT INTO asset_ocr(asset_id, text, lines, updated_at) VALUES(?, 'session 1492', '[]', ?)`,
		asset.ID, now)
	exec(`INSERT INTO asset_embeddings(asset_id, owner_id, embedding, updated_at) VALUES(?, ?, ?, ?)`,
		asset.ID, u.ID, vec, now)
	exec(`INSERT INTO clip_index(owner_id, bucket, asset_id, vector) VALUES(?, 7, ?, ?)`,
		u.ID, asset.ID, make([]byte, 32))
	exec(`INSERT INTO asset_hashes(asset_id, owner_id, dhash, updated_at) VALUES(?, ?, 12345, ?)`,
		asset.ID, u.ID, now)
	exec(`INSERT INTO asset_duplicates(duplicate_id, owner_id, asset_id, is_suggested, dismissed, created_at)
		VALUES('dup-hard-delete', ?, ?, 1, 0, ?)`, u.ID, asset.ID, now)
	exec(`INSERT INTO clip_graph(owner_id, level, node, asset_id, links, vector) VALUES(?, 0, 3, ?, ?, ?)`,
		u.ID, asset.ID, []byte{}, make([]byte, 32))
	exec(`INSERT INTO tag_asset(tag_id, asset_id) VALUES(?, ?)`, tag.ID, asset.ID)
	exec(`INSERT INTO memory_assets(memory_id, asset_id) VALUES('memory-1', ?)`, asset.ID)
	exec(`INSERT INTO asset_edits(asset_id, edits, updated_at) VALUES(?, '{}', ?)`, asset.ID, now)
	exec(`INSERT INTO asset_metadata(asset_id, key, value, update_id, updated_at) VALUES(?, 'k', 'v', ?, ?)`,
		asset.ID, NewUpdateID(), now)
	exec(`INSERT INTO activities(id, album_id, asset_id, user_id, type, comment, created_at, updated_at)
		VALUES(?, NULL, ?, ?, 'comment', '', ?, ?)`, NewUUIDv4(), asset.ID, u.ID, now, now)

	deleted, err := s.HardDeleteAssets(u.ID, []string{asset.ID})
	if err != nil {
		t.Fatalf("HardDeleteAssets: %v", err)
	}
	if len(deleted) != 1 || deleted[0] != asset.OriginalPath {
		t.Fatalf("deleted paths = %v, want [%s]", deleted, asset.OriginalPath)
	}

	for _, check := range []struct {
		table string
		query string
		args  []any
	}{
		{"assets", `SELECT COUNT(*) FROM assets WHERE id = ?`, []any{asset.ID}},
		{"asset_exif", `SELECT COUNT(*) FROM asset_exif WHERE asset_id = ?`, []any{asset.ID}},
		{"asset_faces", `SELECT COUNT(*) FROM asset_faces WHERE asset_id = ?`, []any{asset.ID}},
		{"face_landmarks", `SELECT COUNT(*) FROM face_landmarks WHERE face_id = ?`, []any{face.ID}},
		{"face_embeddings", `SELECT COUNT(*) FROM face_embeddings WHERE face_id = ?`, []any{face.ID}},
		{"asset_ocr", `SELECT COUNT(*) FROM asset_ocr WHERE asset_id = ?`, []any{asset.ID}},
		{"asset_embeddings", `SELECT COUNT(*) FROM asset_embeddings WHERE asset_id = ?`, []any{asset.ID}},
		{"clip_index", `SELECT COUNT(*) FROM clip_index WHERE asset_id = ?`, []any{asset.ID}},
		{"clip_graph", `SELECT COUNT(*) FROM clip_graph WHERE asset_id = ?`, []any{asset.ID}},
		{"asset_hashes", `SELECT COUNT(*) FROM asset_hashes WHERE asset_id = ?`, []any{asset.ID}},
		{"asset_duplicates", `SELECT COUNT(*) FROM asset_duplicates WHERE asset_id = ?`, []any{asset.ID}},
		{"jobs", `SELECT COUNT(*) FROM jobs WHERE asset_id = ?`, []any{asset.ID}},
		{"tag_asset", `SELECT COUNT(*) FROM tag_asset WHERE asset_id = ?`, []any{asset.ID}},
		{"memory_assets", `SELECT COUNT(*) FROM memory_assets WHERE asset_id = ?`, []any{asset.ID}},
		{"asset_edits", `SELECT COUNT(*) FROM asset_edits WHERE asset_id = ?`, []any{asset.ID}},
		{"asset_metadata", `SELECT COUNT(*) FROM asset_metadata WHERE asset_id = ?`, []any{asset.ID}},
		{"activities", `SELECT COUNT(*) FROM activities WHERE asset_id = ?`, []any{asset.ID}},
	} {
		var n int
		if err := s.reader().QueryRow(check.query, check.args...).Scan(&n); err != nil {
			t.Fatalf("count %s: %v", check.table, err)
		}
		if n != 0 {
			t.Errorf("%s still holds %d orphan rows for the deleted asset", check.table, n)
		}
	}

	// The delete is targeted: a neighbour asset, its face and the tag survive.
	if _, err := s.GetAsset(keep.ID); err != nil {
		t.Fatalf("neighbour asset was deleted: %v", err)
	}
	var survivors int
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM asset_faces WHERE person_id = ?`, person.ID).
		Scan(&survivors); err != nil {
		t.Fatalf("count surviving faces: %v", err)
	}
	if survivors != 0 {
		t.Fatalf("faces = %d, want 0 (the only face belonged to the deleted asset)", survivors)
	}
	if tags, err := s.ListTags(u.ID); err != nil || len(tags) != 1 {
		t.Fatalf("tags = %d (%v), want the tag kept", len(tags), err)
	}
	// A tombstone is what tells sync clients the asset is gone.
	var tombstones int
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM sync_deletes WHERE entity_id = ?`, asset.ID).
		Scan(&tombstones); err != nil {
		t.Fatalf("count tombstones: %v", err)
	}
	if tombstones != 1 {
		t.Fatalf("tombstones = %d, want 1", tombstones)
	}
}

// TestAssetsByIDsIsBatchedAndKeepsRanking: smart search hands back a ranked id
// list, so the order has to survive; the load used to be one GetAsset per id,
// which is two statements per hit.
func TestAssetsByIDsIsBatchedAndKeepsRanking(t *testing.T) {
	log := installQueryCounter(t)
	s := newTestStore(t)
	u := mustUser(t, s, "by-ids@example.com")
	other := mustUser(t, s, "by-ids-other@example.com")

	first := mustAsset(t, s, u.ID, "first.jpg", time.Now().UTC().Add(-3*time.Hour), "sum-first")
	second := mustAsset(t, s, u.ID, "second.jpg", time.Now().UTC().Add(-2*time.Hour), "sum-second")
	third := mustAsset(t, s, u.ID, "third.jpg", time.Now().UTC().Add(-time.Hour), "sum-third")
	foreign := mustAsset(t, s, other.ID, "foreign.jpg", time.Now().UTC(), "sum-foreign")
	if _, err := s.db.Exec(`UPDATE assets SET deleted_at = ? WHERE id = ?`, ts(time.Now().UTC()), third.ID); err != nil {
		t.Fatalf("trash third: %v", err)
	}

	log.reset()
	assets, err := s.AssetsByIDs(u.ID, []string{second.ID, foreign.ID, third.ID, first.ID, "missing"})
	if err != nil {
		t.Fatalf("AssetsByIDs: %v", err)
	}
	if len(assets) != 2 || assets[0].ID != second.ID || assets[1].ID != first.ID {
		t.Fatalf("AssetsByIDs = %d rows, want [second first] in ranking order", len(assets))
	}
	if assets[0].Exif == nil {
		t.Fatal("AssetsByIDs dropped the exif rows")
	}
	// One chunk query for the assets and one for their exif, not two per id.
	if n := log.count("FROM assets a"); n != 1 {
		t.Fatalf("asset statements = %d, want 1 batch query", n)
	}
	if n := log.count("FROM asset_exif e"); n != 1 {
		t.Fatalf("exif statements = %d, want 1 batch query", n)
	}
}

// TestAssetAndPersonReadHelpers covers the light reads Wave 2 wires into the API:
// a person's asset count, a device's external ids, and an asset row for the
// thumbnail path.
func TestAssetAndPersonReadHelpers(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "helpers@example.com")
	person := &Person{OwnerID: u.ID, Name: "Grace"}
	if err := s.UpsertPerson(person); err != nil {
		t.Fatalf("upsert person: %v", err)
	}
	shared := mustAsset(t, s, u.ID, "shared.jpg", time.Now().UTC().Add(-2*time.Hour), "sum-shared")
	solo := mustAsset(t, s, u.ID, "solo.jpg", time.Now().UTC().Add(-time.Hour), "sum-solo")
	locked := newPersonQueryAsset(t, s, u.ID, "locked-count.jpg", "IMAGE", false, "locked", time.Now().UTC())
	for i, assetID := range []string{shared.ID, shared.ID, solo.ID, locked.ID} {
		f := &AssetFace{
			AssetID: assetID, PersonID: &person.ID, OwnerID: u.ID,
			ImageWidth: 100, ImageHeight: 100,
			BoundingBoxX1: 10 * i, BoundingBoxY1: 10, BoundingBoxX2: 10*i + 20, BoundingBoxY2: 40,
			SourceType: "machine-learning", IsVisible: true,
		}
		if err := s.UpsertAssetFace(f); err != nil {
			t.Fatalf("upsert face: %v", err)
		}
	}

	n, err := s.CountPersonAssets(u.ID, person.ID)
	if err != nil {
		t.Fatalf("CountPersonAssets: %v", err)
	}
	if n != 2 {
		t.Fatalf("CountPersonAssets = %d, want 2 (one asset twice, one locked excluded)", n)
	}
	if n, err := s.CountPersonAssets(u.ID, ""); err != nil || n != 0 {
		t.Fatalf("CountPersonAssets(empty) = %d, %v; want 0", n, err)
	}

	// An upload elsewhere on the device reports the device's own id; one that
	// arrived without it falls back to the server id.
	if _, err := s.db.Exec(`UPDATE assets SET device_asset_id = '' WHERE id = ?`, solo.ID); err != nil {
		t.Fatalf("clear device asset id: %v", err)
	}
	external, err := s.GetDeviceAssetExternalIDs(u.ID, "device-1")
	if err != nil {
		t.Fatalf("GetDeviceAssetExternalIDs: %v", err)
	}
	if len(external) != 3 {
		t.Fatalf("external ids = %v, want 3 for this device", external)
	}
	found := map[string]bool{}
	for _, id := range external {
		found[id] = true
	}
	if !found["dev-shared.jpg"] || !found[solo.ID] {
		t.Fatalf("external ids = %v, want dev-shared.jpg and the solo asset id", external)
	}
	if got, err := s.GetDeviceAssetExternalIDs(u.ID, "other-device"); err != nil || len(got) != 0 {
		t.Fatalf("GetDeviceAssetExternalIDs(other device) = %v, %v; want none", got, err)
	}

	// The thumbnail path wants the row and nothing else: no exif round trip.
	thumb, err := s.GetAssetForThumb(solo.ID)
	if err != nil {
		t.Fatalf("GetAssetForThumb: %v", err)
	}
	if thumb.ID != solo.ID || thumb.Exif != nil {
		t.Fatalf("GetAssetForThumb = %+v; want the bare row", thumb)
	}
	if _, err := s.GetAssetForThumb("missing"); err != ErrNotFound {
		t.Fatalf("GetAssetForThumb(missing) err = %v, want ErrNotFound", err)
	}
}
