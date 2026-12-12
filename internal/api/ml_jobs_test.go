package api

import (
	"net/http"
	"testing"
	"time"
)

// A new upload must reach the same state as an imported asset without waiting
// for a backfill: face detection, OCR and the CLIP embedding are all queued at
// upload time. This is what Immich does, and without it smart search silently
// covers only the library that existed when the importer ran.
func TestUploadQueuesEveryMachineLearningJob(t *testing.T) {
	f := newSidecarFixture(t)
	resp, _ := w5UploadSidecar(t, f.server.URL+"/api/assets", f.token, "ML_JOBS_0001.jpg",
		time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), w5JPEG(t, 10, 20, 30), nil)
	w5RequireStatus(t, "upload", resp, http.StatusCreated)

	for _, jobType := range []string{"face", "ocr", "clip"} {
		stats, err := f.st.QueueStatistics(jobType)
		if err != nil {
			t.Fatalf("queue statistics for %s: %v", jobType, err)
		}
		if stats.Waiting != 1 {
			t.Fatalf("%s queued %d jobs after one upload, want 1", jobType, stats.Waiting)
		}
	}
}
