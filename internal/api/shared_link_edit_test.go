package api

// The shared-link operations the app still called: editing a link, adding and
// removing its assets, and the password exchange for a protected link.

import (
	"net/http"
	"testing"
)

func TestSharedLinkEdits(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	first := w5UploadAsset(t, srv.URL, token, "share-a.jpg", 10)
	second := w5UploadAsset(t, srv.URL, token, "share-b.jpg", 40)
	third := w5UploadAsset(t, srv.URL, token, "share-c.jpg", 70)

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/shared-links", token,
		map[string]any{"type": "INDIVIDUAL", "assetIds": []string{first, second}}, nil)
	w5RequireStatus(t, "create link", resp, http.StatusCreated, http.StatusOK)
	linkID := w5StringField(t, w5DecodeMap(t, body), "id")
	linkKey := w5StringField(t, w5DecodeMap(t, body), "key")

	// ---- edit the link ---------------------------------------------------
	resp, body = w5DoJSON(t, http.MethodPatch, srv.URL+"/api/shared-links/"+linkID, token,
		map[string]any{"description": "Holiday photos", "allowDownload": false}, nil)
	w5RequireStatus(t, "patch link", resp, http.StatusOK)
	patched := w5DecodeMap(t, body)
	if got := w5StringField(t, patched, "description"); got != "Holiday photos" {
		t.Fatalf("description = %q, want Holiday photos", got)
	}
	if patched["allowDownload"] != false {
		t.Fatalf("allowDownload = %#v, want false", patched["allowDownload"])
	}

	// Editing leaves untouched fields alone: allowUpload still reads as before.
	if patched["allowUpload"] != false {
		t.Fatalf("allowUpload = %#v, want the untouched value", patched["allowUpload"])
	}

	// ---- password, then the login exchange -------------------------------
	resp, body = w5DoJSON(t, http.MethodPatch, srv.URL+"/api/shared-links/"+linkID, token,
		map[string]any{"password": "sekret"}, nil)
	w5RequireStatus(t, "set password", resp, http.StatusOK)
	if got := w5StringField(t, w5DecodeMap(t, body), "password"); got != "sekret" {
		t.Fatalf("password field = %q, want the stored password echoed", got)
	}

	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/shared-links/login", "",
		map[string]any{"password": "sekret"}, map[string]string{"x-immich-share-key": linkKey})
	w5RequireStatus(t, "login with the right password", resp, http.StatusOK)

	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/shared-links/login", "",
		map[string]any{"password": "wrong"}, map[string]string{"x-immich-share-key": linkKey})
	w5RequireStatus(t, "login with the wrong password", resp, http.StatusUnauthorized)

	// A link without a password cannot be logged into.
	resp, body = w5DoJSON(t, http.MethodPatch, srv.URL+"/api/shared-links/"+linkID, token,
		map[string]any{"password": nil}, nil)
	w5RequireStatus(t, "clear password", resp, http.StatusOK)
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/shared-links/login", "",
		map[string]any{"password": "anything"}, map[string]string{"x-immich-share-key": linkKey})
	w5RequireStatus(t, "login without a password set", resp, http.StatusBadRequest)

	// ---- add and remove assets ------------------------------------------
	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/shared-links/"+linkID+"/assets", token,
		map[string]any{"assetIds": []string{third}}, nil)
	w5RequireStatus(t, "add assets", resp, http.StatusOK)
	if got := len(w5DecodeMap(t, body)["assets"].([]any)); got != 3 {
		t.Fatalf("link has %d assets after adding, want 3", got)
	}

	// Adding the same asset twice does not duplicate it.
	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/shared-links/"+linkID+"/assets", token,
		map[string]any{"assetIds": []string{third}}, nil)
	w5RequireStatus(t, "add the same asset again", resp, http.StatusOK)
	if got := len(w5DecodeMap(t, body)["assets"].([]any)); got != 3 {
		t.Fatalf("link has %d assets after re-adding, want 3", got)
	}

	resp, body = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/shared-links/"+linkID+"/assets", token,
		map[string]any{"assetIds": []string{first}}, nil)
	w5RequireStatus(t, "remove assets", resp, http.StatusOK)
	remaining := w5DecodeMap(t, body)["assets"].([]any)
	if len(remaining) != 2 {
		t.Fatalf("link has %d assets after removing one, want 2", len(remaining))
	}
	for _, row := range remaining {
		if entry, _ := row.(map[string]any); entry["id"] == first {
			t.Fatalf("removed asset %s is still listed", first)
		}
	}

	// ---- ownership and authentication -----------------------------------
	unknown := "00000000-0000-4000-8000-000000000000"
	resp, _ = w5DoJSON(t, http.MethodPatch, srv.URL+"/api/shared-links/"+unknown, token,
		map[string]any{"description": "nope"}, nil)
	w5RequireStatus(t, "patch unknown link", resp, http.StatusNotFound)
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/shared-links/"+unknown+"/assets", token,
		map[string]any{"assetIds": []string{first}}, nil)
	w5RequireStatus(t, "add assets to unknown link", resp, http.StatusNotFound)
	resp, _ = w5DoJSON(t, http.MethodPatch, srv.URL+"/api/shared-links/"+linkID, "",
		map[string]any{"description": "nope"}, nil)
	w5RequireStatus(t, "unauthenticated patch", resp, http.StatusUnauthorized)
}
