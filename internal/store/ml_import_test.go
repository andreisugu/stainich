package store

import (
	"testing"
	"time"
)

func importTestStore(t *testing.T) (*Store, *Asset) {
	t.Helper()
	s := newTestStore(t)
	u, err := s.CreateUser("clip@example.com", "CLIP", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	a := newMLTestAsset(t, s, u.ID, "beach.jpg")
	return s, a
}

func storedVector(t *testing.T, s *Store, assetID string) []float32 {
	t.Helper()
	var blob []byte
	if err := s.db.QueryRow(`SELECT embedding FROM asset_embeddings WHERE asset_id = ?`, assetID).
		Scan(&blob); err != nil {
		t.Fatalf("read embedding: %v", err)
	}
	vec, err := decodeVector(blob)
	if err != nil {
		t.Fatalf("decode embedding: %v", err)
	}
	return vec
}

// TestImportCLIPBatchResolvesByChecksum is the importer's contract: a CSV row
// carries a checksum, never an asset id, and only a live asset of this database
// may receive the vector.
func TestImportCLIPBatchResolvesByChecksum(t *testing.T) {
	s, a := importTestStore(t)
	defer s.Close()

	res, err := s.ImportCLIPBatch([]CLIPImportRow{{Checksum: a.Checksum, Vector: []float32{3, 4}}}, false)
	if err != nil {
		t.Fatalf("import batch: %v", err)
	}
	if res.Imported != 1 || res.SkippedUnknown != 0 {
		t.Fatalf("result = %+v, want one import", res)
	}
	// Stored normalised and little-endian, the format SmartSearch ranks.
	if vec := storedVector(t, s, a.ID); len(vec) != 2 || vec[0] < 0.5999 || vec[0] > 0.6001 {
		t.Fatalf("stored vector = %v, want unit [0.6 0.8]", vec)
	}

	// Unknown checksum: Immich holds an asset this database does not.
	res, err = s.ImportCLIPBatch([]CLIPImportRow{{Checksum: "not-here", Vector: []float32{1, 0}}}, false)
	if err != nil {
		t.Fatalf("import unknown: %v", err)
	}
	if res.SkippedUnknown != 1 || res.Imported != 0 {
		t.Fatalf("unknown checksum = %+v", res)
	}

	// Deleted asset: the row is skipped, not resurrected.
	b := newMLTestAsset(t, s, a.OwnerID, "gone.jpg")
	ts := ts(time.Now().UTC())
	if _, err := s.db.Exec(`UPDATE assets SET deleted_at = ? WHERE id = ?`, ts, b.ID); err != nil {
		t.Fatalf("soft delete: %v", err)
	}
	res, err = s.ImportCLIPBatch([]CLIPImportRow{{Checksum: b.Checksum, Vector: []float32{1, 0}}}, false)
	if err != nil {
		t.Fatalf("import deleted: %v", err)
	}
	if res.SkippedUnknown != 1 {
		t.Fatalf("deleted asset = %+v, want one skipped-unknown", res)
	}
}

// TestImportCLIPBatchIsNoOpUnlessReplace pins the frugal default: importing
// twice must not change a stored vector, and --replace must.
func TestImportCLIPBatchIsNoOpUnlessReplace(t *testing.T) {
	s, a := importTestStore(t)
	defer s.Close()

	if _, err := s.ImportCLIPBatch([]CLIPImportRow{{Checksum: a.Checksum, Vector: []float32{1, 0}}}, false); err != nil {
		t.Fatalf("first import: %v", err)
	}
	res, err := s.ImportCLIPBatch([]CLIPImportRow{{Checksum: a.Checksum, Vector: []float32{0, 1}}}, false)
	if err != nil {
		t.Fatalf("second import: %v", err)
	}
	if res.SkippedExisting != 1 || res.Imported != 0 || res.Replaced != 0 {
		t.Fatalf("second import = %+v, want one skipped-existing", res)
	}
	if vec := storedVector(t, s, a.ID); vec[0] != 1 {
		t.Fatalf("vector replaced without --replace: %v", vec)
	}

	res, err = s.ImportCLIPBatch([]CLIPImportRow{{Checksum: a.Checksum, Vector: []float32{0, 1}}}, true)
	if err != nil {
		t.Fatalf("replace import: %v", err)
	}
	if res.Replaced != 1 || res.Imported != 0 {
		t.Fatalf("replace import = %+v, want one replaced", res)
	}
	if vec := storedVector(t, s, a.ID); vec[0] != 0 || vec[1] != 1 {
		t.Fatalf("vector not replaced: %v", vec)
	}
}

// TestImportCLIPBatchSkipsEmptyVector keeps a zero-length blob out of the table:
// SmartSearch skips it, and a bad row must not cost the batch.
func TestImportCLIPBatchSkipsEmptyVector(t *testing.T) {
	s, a := importTestStore(t)
	defer s.Close()
	res, err := s.ImportCLIPBatch([]CLIPImportRow{
		{Checksum: a.Checksum, Vector: nil},
		{Checksum: a.Checksum, Vector: []float32{1, 0}},
	}, false)
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if res.Imported != 1 || res.SkippedUnknown != 0 {
		t.Fatalf("result = %+v, want the empty vector ignored, not counted", res)
	}
}
