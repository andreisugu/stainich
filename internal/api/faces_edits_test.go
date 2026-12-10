package api

// Faces the app can draw and reassign, and the non-destructive edit list kept
// per asset.

import (
	"net/http"
	"testing"
)

func TestFaceEndpoints(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)
	assetID := w5UploadAsset(t, srv.URL, token, "face.jpg", 17)

	// ---- empty, then created by hand -------------------------------------
	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/faces?assetId="+assetID, token, nil, nil)
	w5RequireStatus(t, "faces before", resp, http.StatusOK)
	if got := len(w5DecodeArray(t, body)); got != 0 {
		t.Fatalf("faces before = %d, want 0", got)
	}

	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/faces", token, map[string]any{
		"assetId": assetID, "x": 10, "y": 20, "width": 30, "height": 40,
		"imageWidth": 800, "imageHeight": 600,
	}, nil)
	w5RequireStatus(t, "create face", resp, http.StatusCreated)
	face := w5DecodeMap(t, body)
	faceID := w5StringField(t, face, "id")
	if face["boundingBoxX1"] != float64(10) || face["boundingBoxX2"] != float64(40) {
		t.Fatalf("box = %v..%v, want 10..40", face["boundingBoxX1"], face["boundingBoxX2"])
	}
	if face["sourceType"] != "manual" {
		t.Fatalf("sourceType = %#v, want manual", face["sourceType"])
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/faces?assetId="+assetID, token, nil, nil)
	w5RequireStatus(t, "faces after", resp, http.StatusOK)
	if got := len(w5DecodeArray(t, body)); got != 1 {
		t.Fatalf("faces after = %d, want 1", got)
	}

	// ---- attach it to a person -------------------------------------------
	person := makePerson(t, st, srv.URL, token, userID, "Someone", "someone.jpg", 27)
	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/faces/"+faceID, token,
		map[string]any{"id": person}, nil)
	w5RequireStatus(t, "reassign face", resp, http.StatusOK)
	if got := w5StringField(t, w5DecodeMap(t, body), "id"); got != person {
		t.Fatalf("reassigned to %q, want %q", got, person)
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/faces?assetId="+assetID, token, nil, nil)
	w5RequireStatus(t, "faces after reassign", resp, http.StatusOK)
	entries := w5DecodeArray(t, body)
	entry, _ := entries[0].(map[string]any)
	linked, _ := entry["person"].(map[string]any)
	if linked == nil || linked["id"] != person {
		t.Fatalf("face person = %#v, want %q", entry["person"], person)
	}

	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/faces/"+faceID, token, map[string]any{}, nil)
	w5RequireStatus(t, "reassign without id", resp, http.StatusBadRequest)

	// ---- delete ----------------------------------------------------------
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/faces/"+faceID, token, nil, nil)
	w5RequireStatus(t, "delete face", resp, http.StatusNoContent)
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/faces?assetId="+assetID, token, nil, nil)
	w5RequireStatus(t, "faces after delete", resp, http.StatusOK)
	if got := len(w5DecodeArray(t, body)); got != 0 {
		t.Fatalf("faces after delete = %d, want 0", got)
	}

	// ---- guards ----------------------------------------------------------
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/faces", token, nil, nil)
	w5RequireStatus(t, "faces without assetId", resp, http.StatusBadRequest)
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/faces?assetId="+assetID, "", nil, nil)
	w5RequireStatus(t, "unauthenticated faces", resp, http.StatusUnauthorized)
}

func TestAssetEditsEndpoints(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	assetID := w5UploadAsset(t, srv.URL, token, "edit.jpg", 37)

	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+assetID+"/edits", token, nil, nil)
	w5RequireStatus(t, "edits before", resp, http.StatusOK)
	before := w5DecodeMap(t, body)
	if before["assetId"] != assetID {
		t.Fatalf("edits assetId = %#v", before["assetId"])
	}
	if edits, _ := before["edits"].([]any); len(edits) != 0 {
		t.Fatalf("edits before = %#v, want an empty list", before["edits"])
	}

	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/"+assetID+"/edits", token,
		map[string]any{"edits": []any{
			map[string]any{"action": "crop", "parameters": map[string]any{"x": 1, "y": 2, "width": 3, "height": 4}},
			map[string]any{"action": "rotate", "parameters": map[string]any{"angle": 90}},
		}}, nil)
	w5RequireStatus(t, "set edits", resp, http.StatusOK)
	saved := w5DecodeMap(t, body)
	if edits, _ := saved["edits"].([]any); len(edits) != 2 {
		t.Fatalf("saved edits = %#v, want 2 actions", saved["edits"])
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+assetID+"/edits", token, nil, nil)
	w5RequireStatus(t, "edits after save", resp, http.StatusOK)
	readBack, _ := w5DecodeMap(t, body)["edits"].([]any)
	if len(readBack) != 2 {
		t.Fatalf("read back %d edits, want 2", len(readBack))
	}
	first, _ := readBack[0].(map[string]any)
	if first["action"] != "crop" {
		t.Fatalf("first edit action = %#v", first["action"])
	}

	// A body that is not an array of actions is refused.
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/"+assetID+"/edits", token,
		map[string]any{"edits": "nope"}, nil)
	w5RequireStatus(t, "edits not an array", resp, http.StatusBadRequest)

	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/assets/"+assetID+"/edits", token, nil, nil)
	w5RequireStatus(t, "delete edits", resp, http.StatusNoContent)
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+assetID+"/edits", token, nil, nil)
	w5RequireStatus(t, "edits after delete", resp, http.StatusOK)
	if edits, _ := w5DecodeMap(t, body)["edits"].([]any); len(edits) != 0 {
		t.Fatalf("edits after delete = %#v, want empty", edits)
	}

	unknown := "00000000-0000-4000-8000-000000000000"
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+unknown+"/edits", token, nil, nil)
	w5RequireStatus(t, "edits on unknown asset", resp, http.StatusNotFound)
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+assetID+"/edits", "", nil, nil)
	w5RequireStatus(t, "unauthenticated edits", resp, http.StatusUnauthorized)
}
