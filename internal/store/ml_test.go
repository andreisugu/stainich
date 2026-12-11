package store

import (
	"encoding/json"
	"testing"
	"time"
)

func newMLTestAsset(t *testing.T, s *Store, owner string, name string) *Asset {
	t.Helper()
	w, h := 1000, 1000
	a := &Asset{
		ID: NewUUIDv4(), OwnerID: owner, Type: "IMAGE",
		OriginalPath: "immich/library/" + name, OriginalFileName: name,
		OriginalMimeType: "image/jpeg", Checksum: "sum-" + name, SizeBytes: 10,
		FileCreatedAt: time.Now(), LocalDateTime: time.Now(),
		CreatedAt: time.Now(), UpdatedAt: time.Now(), UpdateID: NewUpdateID(),
		Width: &w, Height: &h, Visibility: "timeline",
	}
	if err := s.UpsertAsset(a); err != nil {
		t.Fatalf("upsert asset: %v", err)
	}
	return a
}

// TestOCRResultBecomesSearchable is Immich's OCR promise: text inside a photo
// can be found with metadata search.
func TestOCRResultBecomesSearchable(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, _ := s.CreateUser("ocr@example.com", "OCR", "password123", false, "")
	a := newMLTestAsset(t, s, u.ID, "receipt.jpg")

	result := `{"text":"FARMACIA PARACETAMOL 500mg","lines":[{"text":"FARMACIA","x1":0.1,"y1":0.1,"x2":0.4,"y2":0.2}]}`
	if err := s.ApplyOCRResult(a.ID, result); err != nil {
		t.Fatalf("apply ocr: %v", err)
	}

	lines, text, err := s.AssetOCR(a.ID)
	if err != nil || len(lines) != 1 || text == "" {
		t.Fatalf("stored ocr = %d lines, text %q, err %v", len(lines), text, err)
	}

	found, total, err := s.QueryAssets(AssetFilter{OwnerID: u.ID, Query: "paracetamol"})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if total != 1 || len(found) != 1 || found[0].ID != a.ID {
		t.Fatalf("search for OCR text returned %d/%d, want the receipt", len(found), total)
	}

	// Re-running OCR replaces the text (no duplicate rows).
	if err := s.ApplyOCRResult(a.ID, `{"text":"FARMACIA IBUPROFEN","lines":[]}`); err != nil {
		t.Fatalf("re-apply ocr: %v", err)
	}
	if found, _, _ := s.QueryAssets(AssetFilter{OwnerID: u.ID, Query: "paracetamol"}); len(found) != 0 {
		t.Fatalf("old OCR text still searchable after re-run: %d hits", len(found))
	}
	if found, _, _ := s.QueryAssets(AssetFilter{OwnerID: u.ID, Query: "ibuprofen"}); len(found) != 1 {
		t.Fatalf("new OCR text not searchable: %d hits", len(found))
	}
}

// TestSmartSearchRanksByCLIPEmbedding covers the cosine ranking and the text
// embedding cache that makes repeat searches instant.
func TestSmartSearchRanksByCLIPEmbedding(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, _ := s.CreateUser("clip@example.com", "CLIP", "password123", false, "")
	cat := newMLTestAsset(t, s, u.ID, "cat.jpg")
	car := newMLTestAsset(t, s, u.ID, "car.jpg")

	vecCat := make([]float32, 512)
	vecCat[0] = 1
	vecCar := make([]float32, 512)
	vecCar[1] = 1
	if err := s.ApplyCLIPEmbedding(cat.ID, vecCat); err != nil {
		t.Fatalf("clip cat: %v", err)
	}
	if err := s.ApplyCLIPEmbedding(car.ID, vecCar); err != nil {
		t.Fatalf("clip car: %v", err)
	}

	if _, ok := s.CachedTextEmbedding("a cat"); ok {
		t.Fatalf("text embedding cached before it was computed")
	}
	if err := s.CacheTextEmbedding("a cat", vecCat); err != nil {
		t.Fatalf("cache text: %v", err)
	}
	if vec, ok := s.CachedTextEmbedding("A Cat"); !ok || len(vec) != 512 {
		t.Fatalf("text embedding cache miss for case-insensitive query: %v", ok)
	}

	ids, err := s.SmartSearch(u.ID, vecCat, 10)
	if err != nil {
		t.Fatalf("smart search: %v", err)
	}
	if len(ids) != 2 || ids[0] != cat.ID {
		t.Fatalf("ranking = %v, want cat first", ids)
	}
	assets, err := s.AssetsByIDs(u.ID, ids)
	if err != nil || len(assets) != 2 || assets[0].ID != cat.ID {
		t.Fatalf("AssetsByIDs order = %v (%v)", ids, err)
	}
}

// TestTextQueryEmbeddingRoundTrip proves the search-side worker round trip: a
// queued clip-text job that a worker completes is parsed and cached.
func TestTextQueryEmbeddingRoundTrip(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, _ := s.CreateUser("q@example.com", "Q", "password123", false, "")
	_ = u

	jobID, err := s.EnqueueTextQuery("bright beach")
	if err != nil || jobID == "" {
		t.Fatalf("enqueue text query: %v", err)
	}
	// Same query while queued reuses the job.
	again, err := s.EnqueueTextQuery("bright beach")
	if err != nil || again != jobID {
		t.Fatalf("duplicate text query job: %q vs %q (%v)", again, jobID, err)
	}

	// Simulate the worker: claim, complete with an embedding.
	jobs, err := s.ClaimJobs("clip-worker", []string{"clip-text"}, 1, 60)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claim clip-text: %v (%d)", err, len(jobs))
	}
	var payload map[string]string
	if err := json.Unmarshal([]byte(jobs[0].Payload), &payload); err != nil || payload["query"] != "bright beach" {
		t.Fatalf("clip-text payload = %q (%v)", jobs[0].Payload, err)
	}
	vec := make([]float32, 512)
	vec[7] = 1
	body, _ := json.Marshal(map[string]any{"embedding": vec})
	if err := s.CompleteJob(jobs[0].ID, "clip-worker", jobs[0].ClaimToken, string(body)); err != nil {
		t.Fatalf("complete clip-text: %v", err)
	}

	got, ok := s.TextQueryEmbedding("bright beach", time.Second)
	if !ok || len(got) != 512 || got[7] == 0 {
		t.Fatalf("TextQueryEmbedding = %v (%d dims)", ok, len(got))
	}
}

// TestBackfillJobsSkipsFinishedWork pins the batching contract used to backfill
// the existing library.
func TestBackfillJobsSkipsFinishedWork(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, _ := s.CreateUser("bf@example.com", "BF", "password123", false, "")
	newMLTestAsset(t, s, u.ID, "one.jpg")
	newMLTestAsset(t, s, u.ID, "two.jpg")

	queued, remaining, err := s.BackfillJobs("ocr", 10)
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}
	if queued != 2 || remaining != 0 {
		t.Fatalf("backfill = queued %d remaining %d, want 2/0", queued, remaining)
	}
	// Queued jobs are not re-enqueued.
	if queued, _, _ := s.BackfillJobs("ocr", 10); queued != 0 {
		t.Fatalf("second backfill queued %d, want 0", queued)
	}
	if _, _, err := s.BackfillJobs("nonsense", 10); err == nil {
		t.Fatalf("unknown backfill type accepted")
	}
}

// TestCompleteClipJobStoresEmbedding: a clip job whose result carries an
// embedding must land in asset_embeddings. Without this, a worker can report
// "done" and smart search still has nothing to rank (seen on a live GPU run:
// the job said done, applied=1, and asset_embeddings stayed empty).
func TestCompleteClipJobStoresEmbedding(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "clip-embed@example.com")
	a := mustAsset(t, s, u.ID, "dog.jpg", time.Now().UTC(), "checksum-clip-embed")

	if err := s.EnqueueJob("clip", a.ID); err != nil {
		t.Fatalf("enqueue clip: %v", err)
	}
	jobs, err := s.ClaimJobs("clip-worker", []string{"clip"}, 1, 60)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claim clip: %v (%d jobs)", err, len(jobs))
	}

	vec := make([]float32, 512)
	vec[3] = 1
	body, _ := json.Marshal(map[string]any{"embedding": vec})
	if err := s.CompleteJob(jobs[0].ID, "clip-worker", jobs[0].ClaimToken, string(body)); err != nil {
		t.Fatalf("complete clip: %v", err)
	}

	var blob []byte
	if err := s.reader().QueryRow(
		`SELECT embedding FROM asset_embeddings WHERE asset_id = ?`, a.ID).Scan(&blob); err != nil {
		t.Fatalf("clip embedding not stored: %v", err)
	}
	got, err := decodeVector(blob)
	if err != nil || len(got) != 512 || got[3] == 0 {
		t.Fatalf("stored embedding = %d dims (%v), want 512 with the seeded axis", len(got), err)
	}
}

// TestRequeuedClipJobReappliesEmbedding: re-queueing a job that already applied
// once must clear the `applied` marker, otherwise a second run reports done and
// writes nothing. That silently breaks any backfill re-run (re-scan, restored
// DB, lost embedding): the queue drains and smart search still has no vectors.
func TestRequeuedClipJobReappliesEmbedding(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "clip-requeue@example.com")
	a := mustAsset(t, s, u.ID, "bus.jpg", time.Now().UTC(), "checksum-clip-requeue")

	complete := func(axis int) {
		t.Helper()
		jobs, err := s.ClaimJobs("w", []string{"clip"}, 1, 60)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("claim: %v (%d jobs)", err, len(jobs))
		}
		vec := make([]float32, 512)
		vec[axis] = 1
		body, _ := json.Marshal(map[string]any{"embedding": vec})
		if err := s.CompleteJob(jobs[0].ID, "w", jobs[0].ClaimToken, string(body)); err != nil {
			t.Fatalf("complete: %v", err)
		}
	}

	if err := s.EnqueueJob("clip", a.ID); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	complete(3)

	// The embedding is lost (restore, migration, manual repair) and the operator
	// re-runs the backfill.
	if _, err := s.db.Exec(`DELETE FROM asset_embeddings WHERE asset_id = ?`, a.ID); err != nil {
		t.Fatalf("drop embedding: %v", err)
	}
	if err := s.EnqueueJob("clip", a.ID); err != nil {
		t.Fatalf("re-enqueue: %v", err)
	}
	complete(5)

	var blob []byte
	if err := s.reader().QueryRow(
		`SELECT embedding FROM asset_embeddings WHERE asset_id = ?`, a.ID).Scan(&blob); err != nil {
		t.Fatalf("re-run did not restore the embedding: %v", err)
	}
	got, err := decodeVector(blob)
	if err != nil || len(got) != 512 || got[5] == 0 {
		t.Fatalf("restored embedding = %d dims (%v), want the second run's vector", len(got), err)
	}

	// A job stranded as claimed by a dead worker can also carry a stale applied
	// marker; re-queueing must still force a recompute once the lease is reclaimed.
	if _, err := s.db.Exec(`UPDATE jobs SET status = 'claimed', claimed_by = 'dead',
		lease_until = '2000-01-01T00:00:00Z' WHERE type = 'clip' AND asset_id = ?`, a.ID); err != nil {
		t.Fatalf("strand job: %v", err)
	}
	if _, err := s.db.Exec(`UPDATE jobs SET applied = 1, result = '{}' WHERE type = 'clip' AND asset_id = ?`, a.ID); err != nil {
		t.Fatalf("stale marker: %v", err)
	}
	if _, err := s.db.Exec(`DELETE FROM asset_embeddings WHERE asset_id = ?`, a.ID); err != nil {
		t.Fatalf("drop embedding: %v", err)
	}
	if err := s.EnqueueJob("clip", a.ID); err != nil {
		t.Fatalf("re-enqueue stranded: %v", err)
	}
	complete(7)
	if err := s.reader().QueryRow(
		`SELECT embedding FROM asset_embeddings WHERE asset_id = ?`, a.ID).Scan(&blob); err != nil {
		t.Fatalf("stranded re-run did not restore the embedding: %v", err)
	}
	got, err = decodeVector(blob)
	if err != nil || len(got) != 512 || got[7] == 0 {
		t.Fatalf("restored embedding = %d dims (%v), want the third run's vector", len(got), err)
	}
}

// TestFinalizeImportKeepsOCRText guards the bulk FTS rebuild: it deletes and
// re-inserts every row of assets_fts, so a column it forgets to select is a
// column silently lost from search. OCR is the one an import would drop, since
// no other rebuild covers it.
func TestFinalizeImportKeepsOCRText(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, _ := s.CreateUser("import@example.com", "Import", "password123", false, "")
	receipt := newMLTestAsset(t, s, u.ID, "invoice.jpg")
	other := newMLTestAsset(t, s, u.ID, "invoice-copy.jpg")

	if err := s.ApplyOCRResult(receipt.ID, `{"text":"TOTAL DUE 1492 RON","lines":[]}`); err != nil {
		t.Fatalf("apply ocr: %v", err)
	}
	if err := s.FinalizeImport(); err != nil {
		t.Fatalf("finalize import: %v", err)
	}

	found, total, err := s.QueryAssets(AssetFilter{OwnerID: u.ID, Query: "1492"})
	if err != nil {
		t.Fatalf("search after import: %v", err)
	}
	if total != 1 || len(found) != 1 || found[0].ID != receipt.ID {
		t.Fatalf("OCR text lost by the import rebuild: %d/%d hits", len(found), total)
	}
	if found, _, _ := s.QueryAssets(AssetFilter{OwnerID: u.ID, Query: "invoice"}); len(found) != 2 {
		t.Fatalf("filename search after import = %d, want 2 (incl. %s)", len(found), other.ID[:8])
	}
}
