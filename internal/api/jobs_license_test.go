package api

// The legacy job surface plus licences and onboarding.

import (
	"fmt"
	"net/http"
	"testing"
)

func TestLegacyJobEndpoints(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	w5UploadAsset(t, srv.URL, token, "legacy-job.jpg", 19)

	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/jobs", token, nil, nil)
	w5RequireStatus(t, "legacy jobs", resp, http.StatusOK)
	queues := w5DecodeMap(t, body)
	if _, ok := queues["faceDetection"]; !ok {
		t.Fatalf("legacy jobs missing faceDetection: %s", body)
	}

	// pause through the legacy command, and prove the queue stops handing work out
	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/jobs/faceDetection", token,
		map[string]any{"command": "pause"}, nil)
	w5RequireStatus(t, "pause job queue", resp, http.StatusOK)
	if got := w5DecodeMap(t, body)["queueStatus"]; got != "paused" {
		t.Fatalf("queueStatus = %#v, want paused", got)
	}
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/jobs/faceDetection", token,
		map[string]any{"command": "resume"}, nil)
	w5RequireStatus(t, "resume job queue", resp, http.StatusOK)

	// a bounded cleanup job runs and answers 204
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/jobs", token,
		map[string]any{"name": "PersonCleanup"}, nil)
	w5RequireStatus(t, "run cleanup job", resp, http.StatusNoContent)

	// queue-all names are refused instead of enqueuing work for the library
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/jobs", token,
		map[string]any{"name": "AssetDetectFacesQueueAll"}, nil)
	w5RequireStatus(t, "queue-all job", resp, http.StatusBadRequest)

	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/jobs/faceDetection", token,
		map[string]any{"command": "nonsense"}, nil)
	w5RequireStatus(t, "unknown command", resp, http.StatusBadRequest)
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/jobs/nonsense", token,
		map[string]any{"command": "pause"}, nil)
	w5RequireStatus(t, "unknown queue", resp, http.StatusNotFound)
}

func TestLicenseAndOnboardingEndpoints(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	// ---- licence: 404 until one is set, echoed after, 404 again once cleared
	for _, base := range []string{"/api/server/license", "/api/users/me/license"} {
		resp, _ := w5DoJSON(t, http.MethodGet, srv.URL+base, token, nil, nil)
		w5RequireStatus(t, "licence before set "+base, resp, http.StatusNotFound)

		resp, body := w5DoJSON(t, http.MethodPut, srv.URL+base, token,
			map[string]any{"licenseKey": "KEY-123", "activationKey": "KEY-123"}, nil)
		w5RequireStatus(t, "set licence "+base, resp, http.StatusOK)
		if key := w5DecodeMap(t, body)["licenseKey"]; key != "KEY-123" {
			t.Fatalf("licence key = %#v, want the stored key", key)
		}

		resp, body = w5DoJSON(t, http.MethodGet, srv.URL+base, token, nil, nil)
		w5RequireStatus(t, "licence after set "+base, resp, http.StatusOK)
		if key := w5DecodeMap(t, body)["licenseKey"]; key != "KEY-123" {
			t.Fatalf("licence key read back = %#v", key)
		}

		resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+base, token, nil, nil)
		w5RequireStatus(t, "delete licence "+base, resp, http.StatusNoContent)
		resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+base, token, nil, nil)
		w5RequireStatus(t, "licence after delete "+base, resp, http.StatusNotFound)
	}

	// An empty key is refused rather than stored as nothing.
	resp, _ := w5DoJSON(t, http.MethodPut, srv.URL+"/api/server/license", token,
		map[string]any{"licenseKey": ""}, nil)
	w5RequireStatus(t, "empty licence key", resp, http.StatusBadRequest)

	// ---- onboarding ------------------------------------------------------
	// The server starts un-onboarded in the app's terms only once it is told, so
	// the first read reflects the stored default rather than an invented one.
	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/users/me/onboarding", token, nil, nil)
	w5RequireStatus(t, "get onboarding", resp, http.StatusOK)
	initial, _ := w5DecodeMap(t, body)["isOnboarded"].(bool)

	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/users/me/onboarding", token,
		map[string]any{"isOnboarded": false}, nil)
	w5RequireStatus(t, "set onboarding", resp, http.StatusOK)
	if got := w5DecodeMap(t, body)["isOnboarded"]; got != false {
		t.Fatalf("onboarding = %#v, want false", got)
	}

	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/users/me/onboarding", token, nil, nil)
	w5RequireStatus(t, "dismiss onboarding", resp, http.StatusNoContent)
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/users/me/onboarding", token, nil, nil)
	w5RequireStatus(t, "onboarding after dismiss", resp, http.StatusOK)
	if got := w5DecodeMap(t, body)["isOnboarded"]; got != true {
		t.Fatalf("onboarding after dismiss = %#v, want true", got)
	}
	_ = initial

	// ---- authentication --------------------------------------------------
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/users/me/license", "", nil, nil)
	w5RequireStatus(t, "unauthenticated licence", resp, http.StatusUnauthorized)
}

// TestQueueEndpointsScanJobsOnce guards the fix for the 62 s /api/jobs and 69 s
// /api/queues answers: each queue in those responses used to cost its own
// grouped COUNT over jobs, so the answer scaled with the number of queues and
// with how much of the table each type's index slice covered. The guard is the
// statement count, not the clock: it is identical on a laptop and on the box
// where the same scan takes seconds.
func TestQueueEndpointsScanJobsOnce(t *testing.T) {
	log := installQueryCounter(t)
	srv, st := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	// Warm the credential cache. The first authenticated request on a fresh
	// handler also carries the session lookup, and this guard measures the queue
	// endpoints, not the auth path: without the warm-up the small-library
	// measurement would include that one statement and the larger one would not.
	w5Do(t, http.MethodGet, srv.URL+"/api/auth/status", token, nil, nil)

	seedJobs := func(perType int) {
		t.Helper()
		for _, jobType := range []string{"face", "ocr", "clip"} {
			for i := 0; i < perType; i++ {
				if err := st.EnqueueJob(jobType, fmt.Sprintf("qc-%s-%03d", jobType, i)); err != nil {
					t.Fatalf("enqueue %s %d: %v", jobType, i, err)
				}
			}
		}
	}
	seedJobs(2)

	// The six keys are the Immich job-count contract the mobile app reads.
	countKeys := []string{"active", "completed", "failed", "delayed", "waiting", "paused"}

	statementsForJobs := func(label string) int {
		t.Helper()
		log.reset()
		resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/jobs", token, nil, nil)
		w5RequireStatus(t, label+" jobs", resp, http.StatusOK)
		queues := w5DecodeMap(t, body)
		if len(queues) != 3 {
			t.Fatalf("%s: /api/jobs returned %d queues, want 3: %s", label, len(queues), body)
		}
		for _, name := range []string{"faceDetection", "ocr", "smartSearch"} {
			entry, ok := queues[name].(map[string]any)
			if !ok {
				t.Fatalf("%s: /api/jobs has no %s object: %s", label, name, body)
			}
			if _, ok := entry["queueStatus"]; !ok {
				t.Fatalf("%s: /api/jobs %s has no queueStatus: %s", label, name, body)
			}
			counts, ok := entry["jobCounts"].(map[string]any)
			if !ok {
				t.Fatalf("%s: /api/jobs %s has no jobCounts: %s", label, name, body)
			}
			if len(counts) != len(countKeys) {
				t.Fatalf("%s: /api/jobs %s jobCounts has %d keys, want %d: %v",
					label, name, len(counts), len(countKeys), counts)
			}
			for _, key := range countKeys {
				if _, ok := counts[key]; !ok {
					t.Fatalf("%s: /api/jobs %s jobCounts missing %q: %v", label, name, key, counts)
				}
			}
		}
		if scans := log.jobsScans(); scans != 1 {
			t.Fatalf("%s: /api/jobs read jobs in %d statements, want 1: %v", label, scans, log.statements())
		}
		return len(log.statements())
	}

	statementsForQueues := func(label string) int {
		t.Helper()
		log.reset()
		resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/queues", token, nil, nil)
		w5RequireStatus(t, label+" queues", resp, http.StatusOK)
		queues := w5DecodeArray(t, body)
		if len(queues) != 3 {
			t.Fatalf("%s: /api/queues returned %d queues, want 3: %s", label, len(queues), body)
		}
		for _, raw := range queues {
			entry, ok := raw.(map[string]any)
			if !ok {
				t.Fatalf("%s: /api/queues row is not an object: %s", label, body)
			}
			if _, ok := entry["isPaused"]; !ok {
				t.Fatalf("%s: /api/queues row has no isPaused: %v", label, entry)
			}
			stats, ok := entry["statistics"].(map[string]any)
			if !ok {
				t.Fatalf("%s: /api/queues row has no statistics: %v", label, entry)
			}
			for _, key := range countKeys {
				if _, ok := stats[key]; !ok {
					t.Fatalf("%s: /api/queues statistics missing %q: %v", label, key, stats)
				}
			}
		}
		if scans := log.jobsScans(); scans != 1 {
			t.Fatalf("%s: /api/queues read jobs in %d statements, want 1: %v", label, scans, log.statements())
		}
		return len(log.statements())
	}

	smallJobs := statementsForJobs("small library")
	smallQueues := statementsForQueues("small library")

	// Growing the table must not grow the statement count: that is the property
	// the per-type loop broke.
	seedJobs(20)
	largeJobs := statementsForJobs("larger library")
	largeQueues := statementsForQueues("larger library")

	if largeJobs != smallJobs {
		t.Fatalf("/api/jobs used %d statements on a larger library, want the %d it used on a small one",
			largeJobs, smallJobs)
	}
	if largeQueues != smallQueues {
		t.Fatalf("/api/queues used %d statements on a larger library, want the %d it used on a small one",
			largeQueues, smallQueues)
	}
	t.Logf("/api/jobs %d statements, /api/queues %d statements, one jobs scan each",
		largeJobs, largeQueues)
}
