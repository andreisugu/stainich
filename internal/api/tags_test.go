package api

// Tag endpoints: the app's tag screen creates, renames, applies and removes tags.
// Before this every one of those calls hit a hardcoded empty array.

import (
	"net/http"
	"testing"
	"time"
)

func TestTagEndpoints(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	// An asset to tag.
	resp, body := w5MultipartUpload(t, srv.URL+"/api/assets", token, "tag-me.jpg",
		time.Now().UTC(), w5JPEG(t, 55, 66, 77), nil)
	w5RequireStatus(t, "upload", resp, http.StatusCreated)
	assetID := w5StringField(t, w5DecodeMap(t, body), "id")

	// Empty list before anything exists.
	resp, body = w5Do(t, http.MethodGet, srv.URL+"/api/tags", token, nil, nil)
	w5RequireStatus(t, "list tags", resp, http.StatusOK)
	if rows := w5DecodeArray(t, body); len(rows) != 0 {
		t.Fatalf("fresh library already has tags: %s", body)
	}

	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/tags", token,
		map[string]any{"name": "Holidays", "color": "#ff0000"}, nil)
	w5RequireStatus(t, "create tag", resp, http.StatusCreated)
	created := w5DecodeMap(t, body)
	tagID := w5StringField(t, created, "id")
	if created["value"] != "holidays" {
		t.Fatalf("tag value = %#v, want the lowercased name", created["value"])
	}
	for _, field := range []string{"id", "name", "value", "color", "createdAt", "updatedAt", "parentId"} {
		if _, ok := created[field]; !ok {
			t.Fatalf("tag payload missing %q: %#v", field, created)
		}
	}

	// A duplicate name is refused rather than silently duplicated.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/tags", token,
		map[string]any{"name": "holidays"}, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("duplicate tag = %d, want 400", resp.StatusCode)
	}

	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/tags/"+tagID, token,
		map[string]any{"name": "Trips"}, nil)
	w5RequireStatus(t, "rename tag", resp, http.StatusOK)
	if name, _ := w5DecodeMap(t, body)["name"].(string); name != "Trips" {
		t.Fatalf("renamed tag = %#v", w5DecodeMap(t, body))
	}

	// Apply the tag to the asset.
	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/tags/"+tagID+"/assets", token,
		map[string]any{"assetIds": []string{assetID}}, nil)
	w5RequireStatus(t, "tag asset", resp, http.StatusOK)
	entries := w5DecodeArray(t, body)
	if len(entries) != 1 || entries[0].(map[string]any)["success"] != true {
		t.Fatalf("tag asset response = %s", body)
	}

	// Bulk tagging reports how many links were new; a repeat reports zero.
	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/tags/assets", token,
		map[string]any{"tagIds": []string{tagID}, "assetIds": []string{assetID}}, nil)
	w5RequireStatus(t, "bulk tag", resp, http.StatusOK)
	if n, _ := w5DecodeMap(t, body)["count"].(float64); n != 0 {
		t.Fatalf("re-tagging reported %v new links, want 0", n)
	}

	// Untagging is a 204 and the tag itself survives.
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/tags/"+tagID+"/assets", token,
		map[string]any{"assetIds": []string{assetID}}, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("untag = %d, want 204", resp.StatusCode)
	}
	resp, _ = w5Do(t, http.MethodGet, srv.URL+"/api/tags/"+tagID, token, nil, nil)
	w5RequireStatus(t, "get tag after untag", resp, http.StatusOK)

	resp, _ = w5Do(t, http.MethodDelete, srv.URL+"/api/tags/"+tagID, token, nil, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete tag = %d, want 204", resp.StatusCode)
	}
	resp, _ = w5Do(t, http.MethodGet, srv.URL+"/api/tags/"+tagID, token, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("tag readable after delete: %d", resp.StatusCode)
	}
}
