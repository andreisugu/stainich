package api

import (
	"net/http"
	"testing"
	"time"
)

func TestStackEndpoints(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	upload := func(name string, seed uint8) string {
		t.Helper()
		resp, body := w5MultipartUpload(t, srv.URL+"/api/assets", token, name,
			time.Now().UTC(), w5JPEG(t, seed, seed+5, seed+9), nil)
		w5RequireStatus(t, "upload "+name, resp, http.StatusCreated)
		return w5StringField(t, w5DecodeMap(t, body), "id")
	}
	first := upload("stack-a.jpg", 11)
	second := upload("stack-b.jpg", 77)

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/stacks", token,
		map[string]any{"assetIds": []string{first, second}}, nil)
	w5RequireStatus(t, "create stack", resp, http.StatusCreated)
	created := w5DecodeMap(t, body)
	stackID := w5StringField(t, created, "id")
	if created["primaryAssetId"] != first {
		t.Fatalf("primary = %#v, want the first asset", created["primaryAssetId"])
	}
	assets, _ := created["assets"].([]any)
	if len(assets) != 2 {
		t.Fatalf("stack carries %d assets, want 2: %s", len(assets), body)
	}

	resp, body = w5Do(t, http.MethodGet, srv.URL+"/api/stacks", token, nil, nil)
	w5RequireStatus(t, "list stacks", resp, http.StatusOK)
	if rows := w5DecodeArray(t, body); len(rows) != 1 {
		t.Fatalf("list stacks = %d rows, want 1", len(rows))
	}

	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/stacks/"+stackID, token,
		map[string]any{"primaryAssetId": second}, nil)
	w5RequireStatus(t, "set primary", resp, http.StatusOK)
	if got := w5DecodeMap(t, body)["primaryAssetId"]; got != second {
		t.Fatalf("primary after PUT = %#v, want %q", got, second)
	}

	resp, _ = w5Do(t, http.MethodDelete, srv.URL+"/api/stacks/"+stackID, token, nil, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete stack = %d, want 204", resp.StatusCode)
	}
	resp, _ = w5Do(t, http.MethodGet, srv.URL+"/api/stacks/"+stackID, token, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("stack readable after delete: %d", resp.StatusCode)
	}
}
