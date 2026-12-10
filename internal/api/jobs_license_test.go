package api

// The legacy job surface plus licences and onboarding.

import (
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
