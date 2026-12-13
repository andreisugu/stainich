package store

import (
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// newJobTestAsset creates a user and a 1000x1000 asset owned by it.
func newJobTestAsset(t *testing.T, s *Store) (*User, *Asset) {
	t.Helper()
	u, err := s.CreateUser("worker@example.com", "Worker", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	w, h := 1000, 1000
	a := &Asset{
		ID: NewUUIDv4(), OwnerID: u.ID, Type: "IMAGE",
		OriginalPath: "immich/library/face.jpg", OriginalFileName: "face.jpg",
		OriginalMimeType: "image/jpeg", Checksum: "sum", SizeBytes: 10,
		FileCreatedAt: time.Now(), LocalDateTime: time.Now(),
		CreatedAt: time.Now(), UpdatedAt: time.Now(), UpdateID: NewUpdateID(),
		Width: &w, Height: &h, Visibility: "timeline",
	}
	if err := s.UpsertAsset(a); err != nil {
		t.Fatalf("upsert asset: %v", err)
	}
	return u, a
}

func faceResultJSON(t *testing.T, withLandmarks bool) string {
	t.Helper()
	box := faceBox{X1: 0.10, Y1: 0.10, X2: 0.40, Y2: 0.45, Score: 0.93}
	if withLandmarks {
		box.Landmarks = [][2]float64{
			{0.20, 0.20}, {0.30, 0.20}, {0.25, 0.28}, {0.21, 0.35}, {0.29, 0.35},
		}
	}
	raw, err := json.Marshal([]faceBox{box})
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	return string(raw)
}

// TestJobClaimExpiryAndConform is the contract the fleet needs: leases expire,
// another worker may take the job over, and the original worker's late result
// is rejected so only the new owner's outcome is applied.
func TestJobClaimExpiryAndConform(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	_, asset := newJobTestAsset(t, s)

	if err := s.EnqueueJob("face", asset.ID); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	first, err := s.ClaimJobs("worker-a", []string{"face"}, 10, 30)
	if err != nil || len(first) != 1 {
		t.Fatalf("claim a: %v (%d jobs)", err, len(first))
	}
	job := first[0]
	if job.ClaimToken == "" || job.Status != "claimed" || job.Attempts != 1 {
		t.Fatalf("claim shape = %+v", job)
	}

	// No second worker can claim an unexpired lease.
	if got, _ := s.ClaimJobs("worker-b", []string{"face"}, 10, 30); len(got) != 0 {
		t.Fatalf("second claim inside the lease returned %d jobs, want 0", len(got))
	}

	// Expire the lease, as if worker-a had gone offline.
	if _, err := s.db.Exec(`UPDATE jobs SET lease_until = ? WHERE id = ?`,
		ts(time.Now().UTC().Add(-time.Minute)), job.ID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}

	taken, err := s.ClaimJobs("worker-b", []string{"face"}, 10, 30)
	if err != nil || len(taken) != 1 {
		t.Fatalf("claim b after expiry: %v (%d jobs)", err, len(taken))
	}
	if taken[0].ID != job.ID {
		t.Fatalf("worker-b claimed %s, want the expired job %s", taken[0].ID, job.ID)
	}
	if taken[0].ClaimToken == job.ClaimToken {
		t.Fatalf("takeover reused the old claim token")
	}

	// The stale owner must be told the claim is lost, and nothing is applied.
	if err := s.CompleteJob(job.ID, "worker-a", job.ClaimToken, faceResultJSON(t, true)); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("stale CompleteJob error = %v, want ErrClaimLost", err)
	}
	faces, err := s.ListFacesForAsset(asset.ID)
	if err != nil || len(faces) != 0 {
		t.Fatalf("faces after stale result = %d (%v), want 0", len(faces), err)
	}
	if err := s.FailJob(job.ID, "worker-a", job.ClaimToken, "offline"); !errors.Is(err, ErrClaimLost) {
		t.Fatalf("stale FailJob error = %v, want ErrClaimLost", err)
	}

	// The new owner's result is applied once, and a retry of the same claim is
	// idempotent (no double application).
	result := faceResultJSON(t, true)
	if err := s.CompleteJob(job.ID, "worker-b", taken[0].ClaimToken, result); err != nil {
		t.Fatalf("complete by worker-b: %v", err)
	}
	if err := s.CompleteJob(job.ID, "worker-b", taken[0].ClaimToken, result); err != nil {
		t.Fatalf("idempotent retry: %v", err)
	}
	faces, err = s.ListFacesForAsset(asset.ID)
	if err != nil {
		t.Fatalf("list faces: %v", err)
	}
	if len(faces) != 1 {
		t.Fatalf("faces after completion = %d, want 1 (retry must not duplicate)", len(faces))
	}
	if len(faces[0].Landmarks) != 5 {
		t.Fatalf("landmarks = %d, want 5", len(faces[0].Landmarks))
	}
}

// TestFaceResultEnqueuesEmbeddingJob pins the detection -> recognition handoff.
func TestFaceResultEnqueuesEmbeddingJob(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	_, asset := newJobTestAsset(t, s)

	if err := s.EnqueueJob("face", asset.ID); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	jobs, err := s.ClaimJobs("worker-a", []string{"face"}, 1, 120)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claim: %v", err)
	}
	if err := s.CompleteJob(jobs[0].ID, "worker-a", jobs[0].ClaimToken, faceResultJSON(t, true)); err != nil {
		t.Fatalf("complete: %v", err)
	}
	embed, err := s.ClaimJobs("worker-b", []string{"face-embed"}, 10, 120)
	if err != nil || len(embed) != 1 {
		t.Fatalf("face-embed claim = %d (%v), want 1", len(embed), err)
	}
	if embed[0].AssetID != asset.ID {
		t.Fatalf("embed job asset = %s, want %s", embed[0].AssetID, asset.ID)
	}
}

// TestApplyFaceEmbeddingsClustersFaces checks that a near embedding joins the
// existing person, a far embedding creates a new one, and re-applying an
// embedding refreshes the centroid instead of duplicating faces.
func TestApplyFaceEmbeddingsClustersFaces(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, assetA := newJobTestAsset(t, s)

	detectAndClaimJSON := func(a *Asset) []FaceData {
		t.Helper()
		if err := s.EnqueueJob("face", a.ID); err != nil {
			t.Fatalf("enqueue face: %v", err)
		}
		jobs, err := s.ClaimJobs("w", []string{"face"}, 1, 120)
		if err != nil || len(jobs) != 1 {
			t.Fatalf("claim face: %v (%d)", err, len(jobs))
		}
		if err := s.CompleteJob(jobs[0].ID, "w", jobs[0].ClaimToken, faceResultJSON(t, true)); err != nil {
			t.Fatalf("complete face: %v", err)
		}
		faces, err := s.ListFacesForAsset(a.ID)
		if err != nil || len(faces) == 0 {
			t.Fatalf("faces for %s: %d (%v)", a.ID, len(faces), err)
		}
		return faces
	}

	facesA := detectAndClaimJSON(assetA)

	base := make([]float32, 512)
	base[0] = 1
	near := make([]float32, 512)
	near[0], near[1] = 1, 0.2
	far := make([]float32, 512)
	far[511] = 1

	stats, err := s.ApplyFaceEmbeddings(u.ID, []FaceEmbedResult{{FaceID: facesA[0].FaceID, Embedding: base}})
	if err != nil {
		t.Fatalf("apply base: %v", err)
	}
	if stats.Stored != 1 || stats.NewPeople != 1 || stats.Assigned != 0 {
		t.Fatalf("base stats = %+v, want stored=1 newPeople=1 assigned=0", stats)
	}

	// A second asset with a near embedding joins the same person.
	w2, h2 := 800, 800
	assetB := &Asset{
		ID: NewUUIDv4(), OwnerID: u.ID, Type: "IMAGE",
		OriginalPath: "immich/library/face-b.jpg", OriginalFileName: "face-b.jpg",
		OriginalMimeType: "image/jpeg", Checksum: "sum-b", SizeBytes: 10,
		FileCreatedAt: time.Now(), LocalDateTime: time.Now(),
		CreatedAt: time.Now(), UpdatedAt: time.Now(), UpdateID: NewUpdateID(),
		Width: &w2, Height: &h2, Visibility: "timeline",
	}
	if err := s.UpsertAsset(assetB); err != nil {
		t.Fatalf("upsert asset B: %v", err)
	}
	facesB := detectAndClaimJSON(assetB)
	stats, err = s.ApplyFaceEmbeddings(u.ID, []FaceEmbedResult{{FaceID: facesB[0].FaceID, Embedding: near}})
	if err != nil {
		t.Fatalf("apply near: %v", err)
	}
	if stats.Stored != 1 || stats.Assigned != 1 || stats.NewPeople != 0 {
		t.Fatalf("near stats = %+v, want stored=1 assigned=1 newPeople=0", stats)
	}

	// A third asset with an orthogonal embedding starts a new person.
	assetC := &Asset{
		ID: NewUUIDv4(), OwnerID: u.ID, Type: "IMAGE",
		OriginalPath: "immich/library/face-c.jpg", OriginalFileName: "face-c.jpg",
		OriginalMimeType: "image/jpeg", Checksum: "sum-c", SizeBytes: 10,
		FileCreatedAt: time.Now(), LocalDateTime: time.Now(),
		CreatedAt: time.Now(), UpdatedAt: time.Now(), UpdateID: NewUpdateID(),
		Width: &w2, Height: &h2, Visibility: "timeline",
	}
	if err := s.UpsertAsset(assetC); err != nil {
		t.Fatalf("upsert asset C: %v", err)
	}
	facesC := detectAndClaimJSON(assetC)
	stats, err = s.ApplyFaceEmbeddings(u.ID, []FaceEmbedResult{{FaceID: facesC[0].FaceID, Embedding: far}})
	if err != nil {
		t.Fatalf("apply far: %v", err)
	}
	if stats.NewPeople != 1 {
		t.Fatalf("far stats = %+v, want newPeople=1", stats)
	}
	persons, err := s.ListPeople(u.ID, false)
	if err != nil {
		t.Fatalf("list people: %v", err)
	}
	if len(persons) != 2 {
		t.Fatalf("people = %d, want 2", len(persons))
	}

	// Re-applying an already-assigned face only refreshes its centroid.
	stats, err = s.ApplyFaceEmbeddings(u.ID, []FaceEmbedResult{{FaceID: facesA[0].FaceID, Embedding: base}})
	if err != nil {
		t.Fatalf("re-apply: %v", err)
	}
	if stats.Updated != 1 || stats.NewPeople != 0 || stats.Assigned != 0 {
		t.Fatalf("re-apply stats = %+v, want updated=1 only", stats)
	}
	if persons, _ := s.ListPeople(u.ID, false); len(persons) != 2 {
		t.Fatalf("people after re-apply = %d, want 2", len(persons))
	}
}

// TestJobDepthCountsExpiredLeaseAsAvailable: a worker that dies mid-batch leaves
// jobs claimed until the lease expires. Those jobs are claimable, so the depth an
// on-demand trigger polls must report them as available instead of hiding them
// behind "claimed" — otherwise the queue looks empty and nothing wakes up.
func TestJobDepthCountsExpiredLeaseAsAvailable(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "depth@example.com")
	a := mustAsset(t, s, u.ID, "depth.jpg", time.Now().UTC(), "checksum-depth")

	if err := s.EnqueueJob("clip", a.ID); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	jobs, err := s.ClaimJobs("dying-worker", []string{"clip"}, 1, 60)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("claim: %v (%d jobs)", err, len(jobs))
	}

	depths, err := s.JobDepths("clip")
	if err != nil || len(depths) != 1 {
		t.Fatalf("depths: %v (%d rows)", err, len(depths))
	}
	if depths[0].Queued != 0 || depths[0].Claimed != 1 {
		t.Fatalf("live lease: queued=%d claimed=%d, want 0/1", depths[0].Queued, depths[0].Claimed)
	}

	// The worker dies; its lease lapses.
	if _, err := s.db.Exec(`UPDATE jobs SET lease_until = '2000-01-01T00:00:00Z'
		WHERE type = 'clip' AND asset_id = ?`, a.ID); err != nil {
		t.Fatalf("expire lease: %v", err)
	}
	depths, err = s.JobDepths("clip")
	if err != nil || len(depths) != 1 {
		t.Fatalf("depths after expiry: %v (%d rows)", err, len(depths))
	}
	if depths[0].Queued != 1 || depths[0].Claimed != 0 {
		t.Fatalf("expired lease: queued=%d claimed=%d, want 1/0", depths[0].Queued, depths[0].Claimed)
	}
}

// An empty result used to be accepted and the job marked done, which lost the
// work silently: no row written, nothing retried, and the asset stayed without
// an embedding while the queue looked drained.
func TestCompleteJobRefusesAnEmptyResult(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	_, asset := newJobTestAsset(t, s)

	if err := s.EnqueueJob("clip", asset.ID); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	claimed, err := s.ClaimJobs("worker-a", []string{"clip"}, 10, 30)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim: %v (%d jobs)", err, len(claimed))
	}
	job := claimed[0]

	if err := s.CompleteJob(job.ID, "worker-a", job.ClaimToken, ""); err == nil {
		t.Fatal("completing a clip job with an empty result was accepted")
	}
	stored, err := s.GetJob(job.ID)
	if err != nil || stored == nil {
		t.Fatalf("read job: %v", err)
	}
	if stored.Status != "claimed" {
		t.Fatalf("job status = %q after a refused empty result, want claimed so the lease retries it", stored.Status)
	}
}

// TestCompleteJobStoresOnlyResultsNobodyElseHas: clip, face, face-embed and ocr
// write their output into their own tables inside the completing transaction, so
// the copy kept in jobs.result was dead weight — a live 221k-asset library held
// 458.5 MiB of it. clip-text keeps its result, because that JSON is the cached
// embedding a waiting search reads back through WaitJobResult.
func TestCompleteJobStoresOnlyResultsNobodyElseHas(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	_, asset := newJobTestAsset(t, s)

	storedResult := func(jobID string) string {
		t.Helper()
		var result string
		if err := s.reader().QueryRow(`SELECT result FROM jobs WHERE id = ?`, jobID).Scan(&result); err != nil {
			t.Fatalf("read job result: %v", err)
		}
		return result
	}

	// clip: the embedding lands in asset_embeddings, so nothing reads the JSON.
	if err := s.EnqueueJob("clip", asset.ID); err != nil {
		t.Fatalf("enqueue clip: %v", err)
	}
	claimed, err := s.ClaimJobs("worker-a", []string{"clip"}, 1, 60)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim clip: %v (%d jobs)", err, len(claimed))
	}
	vec := make([]float32, centroidDims)
	vec[3] = 1
	clipBody, _ := json.Marshal(map[string]any{"embedding": vec})
	if err := s.CompleteJob(claimed[0].ID, "worker-a", claimed[0].ClaimToken, string(clipBody)); err != nil {
		t.Fatalf("complete clip: %v", err)
	}
	if got := storedResult(claimed[0].ID); got != "" {
		t.Fatalf("clip job kept a %d-byte result, want none", len(got))
	}
	var blob []byte
	if err := s.reader().QueryRow(`SELECT embedding FROM asset_embeddings WHERE asset_id = ?`,
		asset.ID).Scan(&blob); err != nil {
		t.Fatalf("dropping the result lost the embedding: %v", err)
	}

	// face: the bounding boxes land in asset_faces.
	if err := s.EnqueueJob("face", asset.ID); err != nil {
		t.Fatalf("enqueue face: %v", err)
	}
	claimed, err = s.ClaimJobs("worker-a", []string{"face"}, 1, 60)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim face: %v (%d jobs)", err, len(claimed))
	}
	if err := s.CompleteJob(claimed[0].ID, "worker-a", claimed[0].ClaimToken, faceResultJSON(t, true)); err != nil {
		t.Fatalf("complete face: %v", err)
	}
	if got := storedResult(claimed[0].ID); got != "" {
		t.Fatalf("face job kept a %d-byte result, want none", len(got))
	}
	if faces, err := s.ListFacesForAsset(asset.ID); err != nil || len(faces) != 1 {
		t.Fatalf("faces = %d (%v), want the detected face", len(faces), err)
	}

	// clip-text: the result IS the answer, so it stays and WaitJobResult sees it.
	jobID, err := s.EnqueueTextQuery("red bicycle")
	if err != nil {
		t.Fatalf("enqueue text query: %v", err)
	}
	claimed, err = s.ClaimJobs("worker-a", []string{"clip-text"}, 1, 60)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim clip-text: %v (%d jobs)", err, len(claimed))
	}
	if claimed[0].ID != jobID {
		t.Fatalf("claimed job %q, want %q", claimed[0].ID, jobID)
	}
	if err := s.CompleteJob(jobID, "worker-a", claimed[0].ClaimToken, string(clipBody)); err != nil {
		t.Fatalf("complete clip-text: %v", err)
	}
	if got := storedResult(jobID); got != string(clipBody) {
		t.Fatalf("clip-text result = %q, want the embedding payload", got)
	}
	got, ok := s.WaitJobResult(jobID, 2*time.Second)
	if !ok || got != string(clipBody) {
		t.Fatalf("WaitJobResult = %q, %v; want the stored embedding", got, ok)
	}
}
