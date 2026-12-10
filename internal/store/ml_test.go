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
