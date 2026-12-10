package api

// Asset metadata: the key-value pairs the app attaches to an asset and reads
// back in its info panel. Values are JSON objects on the wire and stay objects
// in the answer, not strings.

import (
	"net/http"
	"testing"
	"time"
)

// w5UploadAsset uploads one distinct JPEG and returns its id.
func w5UploadAsset(t *testing.T, srvURL, token, name string, seed uint8) string {
	t.Helper()
	resp, body := w5MultipartUpload(t, srvURL+"/api/assets", token, name,
		time.Now().UTC(), w5JPEG(t, seed, seed+10, seed+20), nil)
	w5RequireStatus(t, "upload "+name, resp, http.StatusCreated)
	return w5StringField(t, w5DecodeMap(t, body), "id")
}

func TestAssetMetadataEndpoints(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	first := w5UploadAsset(t, srv.URL, token, "meta-first.jpg", 30)
	second := w5UploadAsset(t, srv.URL, token, "meta-second.jpg", 60)

	// ---- upsert on one asset ---------------------------------------------
	resp, body := w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/"+first+"/metadata", token,
		map[string]any{"items": []any{
			map[string]any{"key": "album", "value": map[string]any{"name": "Summer"}},
		}}, nil)
	w5RequireStatus(t, "upsert metadata", resp, http.StatusOK)
	rows := w5DecodeArray(t, body)
	if len(rows) != 1 {
		t.Fatalf("upsert returned %d rows, want 1: %s", len(rows), body)
	}
	entry, _ := rows[0].(map[string]any)
	if entry["key"] != "album" {
		t.Fatalf("upsert key = %#v", entry["key"])
	}
	value, _ := entry["value"].(map[string]any)
	if value["name"] != "Summer" {
		t.Fatalf("upsert value = %#v, want the object it was sent", entry["value"])
	}
	if _, ok := entry["updatedAt"].(string); !ok {
		t.Fatalf("upsert row has no updatedAt: %#v", entry)
	}
	if _, ok := entry["assetId"]; ok {
		t.Fatalf("per-asset response must not carry assetId: %#v", entry)
	}

	// ---- read back -------------------------------------------------------
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+first+"/metadata", token, nil, nil)
	w5RequireStatus(t, "get metadata", resp, http.StatusOK)
	if got := len(w5DecodeArray(t, body)); got != 1 {
		t.Fatalf("metadata list has %d rows, want 1: %s", got, body)
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+first+"/metadata/album", token, nil, nil)
	w5RequireStatus(t, "get metadata by key", resp, http.StatusOK)
	byKey := w5DecodeMap(t, body)
	if byKey["key"] != "album" {
		t.Fatalf("by-key response key = %#v", byKey["key"])
	}
	if got, _ := byKey["value"].(map[string]any); got["name"] != "Summer" {
		t.Fatalf("by-key value = %#v", byKey["value"])
	}

	// A missing key is a 400 with the key named, which is what Immich answers.
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+first+"/metadata/missing", token, nil, nil)
	w5RequireStatus(t, "missing metadata key", resp, http.StatusBadRequest)

	// ---- duplicates in one request are refused ---------------------------
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/"+first+"/metadata", token,
		map[string]any{"items": []any{
			map[string]any{"key": "dup", "value": map[string]any{"n": 1}},
			map[string]any{"key": "dup", "value": map[string]any{"n": 2}},
		}}, nil)
	w5RequireStatus(t, "duplicate keys", resp, http.StatusBadRequest)

	// A value that is not an object is refused too.
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/"+first+"/metadata", token,
		map[string]any{"items": []any{map[string]any{"key": "scalar", "value": "text"}}}, nil)
	w5RequireStatus(t, "non-object value", resp, http.StatusBadRequest)

	// ---- bulk upsert across two assets -----------------------------------
	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/metadata", token,
		map[string]any{"items": []any{
			map[string]any{"assetId": first, "key": "album", "value": map[string]any{"name": "Winter"}},
			map[string]any{"assetId": second, "key": "album", "value": map[string]any{"name": "Winter"}},
		}}, nil)
	w5RequireStatus(t, "bulk upsert", resp, http.StatusOK)
	bulkRows := w5DecodeArray(t, body)
	if len(bulkRows) != 2 {
		t.Fatalf("bulk upsert returned %d rows, want 2: %s", len(bulkRows), body)
	}
	for _, row := range bulkRows {
		item, _ := row.(map[string]any)
		if item["assetId"] != first && item["assetId"] != second {
			t.Fatalf("bulk row has unexpected assetId %#v", item["assetId"])
		}
	}

	// The upsert replaced the earlier value rather than adding a second copy.
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+first+"/metadata", token, nil, nil)
	w5RequireStatus(t, "metadata after bulk", resp, http.StatusOK)
	after := w5DecodeArray(t, body)
	if len(after) != 1 {
		t.Fatalf("metadata after bulk has %d rows, want 1: %s", len(after), body)
	}
	if got, _ := after[0].(map[string]any)["value"].(map[string]any); got["name"] != "Winter" {
		t.Fatalf("metadata value after bulk = %#v, want Winter", after[0])
	}

	// ---- delete one key --------------------------------------------------
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/assets/"+first+"/metadata/album", token, nil, nil)
	w5RequireStatus(t, "delete metadata key", resp, http.StatusNoContent)
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+first+"/metadata", token, nil, nil)
	w5RequireStatus(t, "metadata after delete", resp, http.StatusOK)
	if got := len(w5DecodeArray(t, body)); got != 0 {
		t.Fatalf("metadata after delete has %d rows, want 0: %s", got, body)
	}

	// ---- bulk delete -----------------------------------------------------
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/assets/metadata", token,
		map[string]any{"items": []any{map[string]any{"assetId": second, "key": "album"}}}, nil)
	w5RequireStatus(t, "bulk delete", resp, http.StatusNoContent)
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+second+"/metadata", token, nil, nil)
	w5RequireStatus(t, "metadata after bulk delete", resp, http.StatusOK)
	if got := len(w5DecodeArray(t, body)); got != 0 {
		t.Fatalf("metadata after bulk delete has %d rows, want 0: %s", got, body)
	}

	// ---- unknown asset and unauthenticated -------------------------------
	unknown := "00000000-0000-4000-8000-000000000000"
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+unknown+"/metadata", token, nil, nil)
	w5RequireStatus(t, "unknown asset", resp, http.StatusNotFound)
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/"+unknown+"/metadata", token,
		map[string]any{"items": []any{map[string]any{"key": "k", "value": map[string]any{"n": 1}}}}, nil)
	w5RequireStatus(t, "upsert on unknown asset", resp, http.StatusNotFound)
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+first+"/metadata", "", nil, nil)
	w5RequireStatus(t, "unauthenticated read", resp, http.StatusUnauthorized)
}
