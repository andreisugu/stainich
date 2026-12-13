package store

import (
	"testing"
	"time"
)

// TestEnqueueJobsQueuesOneRowPerType: the types an upload needs arrive together,
// and one call has to queue all of them without duplicating a row that is already
// there for the same asset.
func TestEnqueueJobsQueuesOneRowPerType(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "enqueue-batch@example.com")
	a := mustAsset(t, s, u.ID, "enqueue-batch.jpg", time.Now().UTC(), "sum-enqueue-batch")

	if err := s.EnqueueJobs(a.ID, []string{"media-thumb", "ocr", "clip"}); err != nil {
		t.Fatalf("EnqueueJobs: %v", err)
	}
	if queued := s.JobStatus()["queued"]; queued != 3 {
		t.Fatalf("queued jobs = %d, want 3", queued)
	}
	// A queued job stays queued and does not gain a second row.
	if err := s.EnqueueJobs(a.ID, []string{"ocr"}); err != nil {
		t.Fatalf("EnqueueJobs(existing): %v", err)
	}
	if queued := s.JobStatus()["queued"]; queued != 3 {
		t.Fatalf("queued jobs after a repeat = %d, want 3", queued)
	}
	if err := s.EnqueueJobs("", []string{"ocr"}); err != nil {
		t.Fatalf("EnqueueJobs(no asset): %v", err)
	}
	if err := s.EnqueueJobs(a.ID, nil); err != nil {
		t.Fatalf("EnqueueJobs(no types): %v", err)
	}
	depths, err := s.JobDepths("")
	if err != nil {
		t.Fatalf("JobDepths: %v", err)
	}
	for _, d := range depths {
		if d.Queued != 1 {
			t.Fatalf("depth for %q = %+v, want one queued job", d.Type, d)
		}
	}
}

// TestEnqueueJobsForExistingAssetsSkipsMissing: a batch replayed from a client
// carries ids that may be gone, and one deleted asset must not cost the batch.
func TestEnqueueJobsForExistingAssetsSkipsMissing(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "enqueue-existing@example.com")
	other := mustUser(t, s, "enqueue-existing-other@example.com")
	base := time.Date(2024, time.November, 1, 12, 0, 0, 0, time.UTC)

	first := mustAsset(t, s, u.ID, "existing-a.jpg", base.Add(-time.Hour), "sum-existing-a")
	second := mustAsset(t, s, u.ID, "existing-b.jpg", base, "sum-existing-b")
	stranger := mustAsset(t, s, other.ID, "existing-other.jpg", base, "sum-existing-other")
	gone := mustAsset(t, s, u.ID, "existing-gone.jpg", base, "sum-existing-gone")
	if _, err := s.HardDeleteAssets(u.ID, []string{gone.ID}); err != nil {
		t.Fatalf("HardDeleteAssets: %v", err)
	}

	queued, err := s.EnqueueJobsForExistingAssets(u.ID, "ocr",
		[]string{first.ID, second.ID, gone.ID, stranger.ID, first.ID})
	if err != nil {
		t.Fatalf("EnqueueJobsForExistingAssets: %v", err)
	}
	if queued != 2 {
		t.Fatalf("queued = %d, want 2 (only this owner's live assets)", queued)
	}
	if total := s.JobStatus()["queued"]; total != 2 {
		t.Fatalf("queued jobs = %d, want 2", total)
	}
	if _, err := s.EnqueueJobsForExistingAssets(u.ID, "ocr", nil); err != nil {
		t.Fatalf("EnqueueJobsForExistingAssets(nil): %v", err)
	}
	if queued, err := s.EnqueueJobsForExistingAssets(u.ID, "", []string{first.ID}); err != nil || queued != 0 {
		t.Fatalf("EnqueueJobsForExistingAssets(no type) = %d, %v; want 0, nil", queued, err)
	}
}

// TestEnqueueTextQueryRequeuesCompletedButUncached: the clip-text job is keyed by
// the query text, so a query whose job finished without its embedding ever being
// cached used to trip the unique index and return no embedding for good.
func TestEnqueueTextQueryRequeuesCompletedButUncached(t *testing.T) {
	s := newTestStore(t)

	first, err := s.EnqueueTextQuery("  Scarlet Ibis ")
	if err != nil {
		t.Fatalf("EnqueueTextQuery: %v", err)
	}
	// A second search while the worker is still running reuses the job.
	again, err := s.EnqueueTextQuery("scarlet ibis")
	if err != nil {
		t.Fatalf("EnqueueTextQuery(running): %v", err)
	}
	if again != first {
		t.Fatalf("queued query id = %q, want the running job %q", again, first)
	}
	// A worker that finished the query without caching its embedding: done,
	// applied, and nothing in clip_text_embeddings.
	if _, err := s.db.Exec(`UPDATE jobs SET status = 'done', applied = 1, updated_at = ? WHERE id = ?`,
		ts(time.Now().UTC()), first); err != nil {
		t.Fatalf("complete the job: %v", err)
	}
	if _, ok := s.CachedTextEmbedding("scarlet ibis"); ok {
		t.Fatal("the embedding is cached; this fixture no longer models the bug")
	}

	rekindled, err := s.EnqueueTextQuery("Scarlet Ibis")
	if err != nil {
		t.Fatalf("re-enqueue a completed query: %v", err)
	}
	if rekindled != first {
		t.Fatalf("re-enqueued id = %q, want the keyed row %q", rekindled, first)
	}
	job, err := s.GetJob(rekindled)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if job.Status != "queued" || job.Applied {
		t.Fatalf("job = status %q applied %v, want a fresh queued job", job.Status, job.Applied)
	}
	if job.Type != "clip-text" {
		t.Fatalf("job type = %q, want clip-text", job.Type)
	}
}

// TestQueuePauseCacheFollowsWrites: ClaimJobs reads the paused set from memory,
// so a toggle has to be visible to the very next claim instead of after a
// restart.
func TestQueuePauseCacheFollowsWrites(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "pause-cache@example.com")
	base := time.Date(2024, time.December, 1, 12, 0, 0, 0, time.UTC)
	first := mustAsset(t, s, u.ID, "pause-a.jpg", base.Add(-time.Hour), "sum-pause-a")
	second := mustAsset(t, s, u.ID, "pause-b.jpg", base, "sum-pause-b")

	if err := s.EnqueueJob("ocr", first.ID); err != nil {
		t.Fatalf("EnqueueJob: %v", err)
	}
	claimed, err := s.ClaimJobs("worker", []string{"ocr"}, 5, 60)
	if err != nil {
		t.Fatalf("ClaimJobs: %v", err)
	}
	if len(claimed) != 1 {
		t.Fatalf("claimed %d jobs, want 1", len(claimed))
	}

	if err := s.EnqueueJob("ocr", second.ID); err != nil {
		t.Fatalf("EnqueueJob(second): %v", err)
	}
	if err := s.SetQueuePaused("ocr", true); err != nil {
		t.Fatalf("SetQueuePaused: %v", err)
	}
	if !s.IsQueuePaused("ocr") {
		t.Fatal("IsQueuePaused = false right after pausing")
	}
	if names := s.QueuePausedNames(); len(names) != 1 || names[0] != "ocr" {
		t.Fatalf("QueuePausedNames = %v, want [ocr]", names)
	}
	if got, err := s.ClaimJobs("worker", []string{"ocr"}, 5, 60); err != nil {
		t.Fatalf("ClaimJobs(paused): %v", err)
	} else if len(got) != 0 {
		t.Fatalf("a paused queue handed out %d jobs", len(got))
	}
	// "Anything queued" honours the pause as well.
	if got, err := s.ClaimJobs("worker", nil, 5, 60); err != nil {
		t.Fatalf("ClaimJobs(paused, any type): %v", err)
	} else if len(got) != 0 {
		t.Fatalf("a paused queue handed out %d jobs with no type filter", len(got))
	}

	if err := s.SetQueuePaused("ocr", false); err != nil {
		t.Fatalf("SetQueuePaused(false): %v", err)
	}
	if s.IsQueuePaused("ocr") {
		t.Fatal("IsQueuePaused = true right after unpausing")
	}
	if names := s.QueuePausedNames(); len(names) != 0 {
		t.Fatalf("QueuePausedNames = %v, want none", names)
	}
	if got, err := s.ClaimJobs("worker", []string{"ocr"}, 5, 60); err != nil {
		t.Fatalf("ClaimJobs(unpaused): %v", err)
	} else if len(got) != 1 || got[0].AssetID != second.ID {
		t.Fatalf("claimed %v, want the second asset's job", got)
	}
}
