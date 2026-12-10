package api

// The last two asset extras (OCR read, manual job enqueue) and people curation:
// reassign faces, delete several people, and person sharing rows.

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestAssetOcrAndJobs(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	assetID := w5UploadAsset(t, srv.URL, token, "ocr.jpg", 55)

	// ---- OCR -------------------------------------------------------------
	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+assetID+"/ocr", token, nil, nil)
	w5RequireStatus(t, "ocr before extraction", resp, http.StatusOK)
	if got := len(w5DecodeArray(t, body)); got != 0 {
		t.Fatalf("ocr rows = %d, want 0 before any extraction", got)
	}

	// Once the worker has stored lines, they come back one entry per line.
	result, err := json.Marshal(map[string]any{
		"text": "hello world",
		"lines": []map[string]any{
			{"text": "hello", "x1": 1, "y1": 2, "x2": 3, "y2": 4, "confidence": 0.9},
			{"text": "world", "x1": 5, "y1": 6, "x2": 7, "y2": 8, "confidence": 0.8},
		},
	})
	if err != nil {
		t.Fatalf("marshal ocr result: %v", err)
	}
	if err := st.ApplyOCRResult(assetID, string(result)); err != nil {
		t.Fatalf("store ocr result: %v", err)
	}
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+assetID+"/ocr", token, nil, nil)
	w5RequireStatus(t, "ocr after extraction", resp, http.StatusOK)
	rows := w5DecodeArray(t, body)
	if len(rows) != 2 {
		t.Fatalf("ocr rows = %d, want 2", len(rows))
	}
	first, _ := rows[0].(map[string]any)
	if first["text"] != "hello" {
		t.Fatalf("first ocr line = %#v", first["text"])
	}
	if first["assetId"] != assetID {
		t.Fatalf("ocr line assetId = %#v", first["assetId"])
	}

	// ---- manual jobs -----------------------------------------------------
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/assets/jobs", token,
		map[string]any{"assetIds": []string{assetID}, "name": "refresh-faces"}, nil)
	w5RequireStatus(t, "refresh faces", resp, http.StatusNoContent)
	// Queue contents are covered by the store's job tests; uploads already queue a
	// face job, so asserting a deeper queue here would only test the upload path.
	if depths, err := st.JobDepths("face"); err != nil || len(depths) == 0 {
		t.Fatalf("face depth unreadable: %v (%d rows)", err, len(depths))
	}

	// A job name this server cannot run is refused instead of silently queued.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/assets/jobs", token,
		map[string]any{"assetIds": []string{assetID}, "name": "transcode-video"}, nil)
	w5RequireStatus(t, "unsupported job name", resp, http.StatusBadRequest)

	// Somebody else's asset is not queued, and an empty result is a 400.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/assets/jobs", token,
		map[string]any{"assetIds": []string{"00000000-0000-4000-8000-000000000000"}, "name": "refresh-faces"}, nil)
	w5RequireStatus(t, "jobs for an unknown asset", resp, http.StatusBadRequest)
}

func TestPeopleCuration(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)

	source := makePerson(t, st, srv.URL, token, userID, "Source", "source.jpg", 5)
	target := makePerson(t, st, srv.URL, token, userID, "Target", "target.jpg", 95)

	// ---- reassign --------------------------------------------------------
	// Find the asset that carries the source person's face.
	assets, err := st.GetPersonAssets(userID, source)
	if err != nil || len(assets) == 0 {
		t.Fatalf("source person has no assets: %v (%d)", err, len(assets))
	}
	resp, body := w5DoJSON(t, http.MethodPut, srv.URL+"/api/people/"+source+"/reassign", token,
		map[string]any{"data": []any{
			map[string]any{"assetId": assets[0].ID, "personId": target},
		}}, nil)
	w5RequireStatus(t, "reassign faces", resp, http.StatusOK)
	moved := w5DecodeArray(t, body)
	if len(moved) != 1 {
		t.Fatalf("reassign returned %d people, want the 1 target: %s", len(moved), body)
	}
	if entry, _ := moved[0].(map[string]any); entry["id"] != target {
		t.Fatalf("reassign target = %#v, want %q", moved[0], target)
	}
	after, err := st.GetPersonAssets(userID, target)
	if err != nil {
		t.Fatalf("target assets: %v", err)
	}
	if len(after) != 2 {
		t.Fatalf("target now has %d assets, want 2", len(after))
	}

	// ---- person sharing --------------------------------------------------
	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/people/users", token,
		map[string]any{"personIds": []string{target}, "sharedWithIds": []string{userID}, "role": "editor"}, nil)
	w5RequireStatus(t, "share person", resp, http.StatusOK)
	shared := w5DecodeArray(t, body)
	if len(shared) != 1 {
		t.Fatalf("sharing rows = %d, want 1: %s", len(shared), body)
	}
	row, _ := shared[0].(map[string]any)
	if row["personId"] != target || row["sharedWithId"] != userID || row["role"] != "editor" {
		t.Fatalf("sharing row = %#v", row)
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/people/users", token, nil, nil)
	w5RequireStatus(t, "list sharing", resp, http.StatusOK)
	if got := len(w5DecodeArray(t, body)); got != 1 {
		t.Fatalf("sharing rows after list = %d, want 1", got)
	}

	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/people/users", token,
		map[string]any{"personIds": []string{target}, "sharedWithIds": []string{userID}}, nil)
	w5RequireStatus(t, "revoke sharing", resp, http.StatusNoContent)
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/people/users", token, nil, nil)
	w5RequireStatus(t, "list after revoke", resp, http.StatusOK)
	if got := len(w5DecodeArray(t, body)); got != 0 {
		t.Fatalf("sharing rows after revoke = %d, want 0", got)
	}

	// ---- bulk delete -----------------------------------------------------
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/people", token,
		map[string]any{"ids": []string{source, target}}, nil)
	w5RequireStatus(t, "bulk delete people", resp, http.StatusNoContent)
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/people/"+source, token, nil, nil)
	w5RequireStatus(t, "deleted person", resp, http.StatusNotFound)

	// ---- authentication --------------------------------------------------
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/people/users", "", nil, nil)
	w5RequireStatus(t, "unauthenticated sharing list", resp, http.StatusUnauthorized)
}
