package api

// OAuth surface and the album collaborator role.

import (
	"net/http"
	"testing"
)

func TestOAuthEndpoints(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	// The two routes that would exchange a token say so plainly.
	resp, _ := w5DoJSON(t, http.MethodPost, srv.URL+"/api/oauth/callback", "",
		map[string]any{"url": "https://example.com/cb"}, nil)
	w5RequireStatus(t, "oauth callback", resp, http.StatusBadRequest)
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/oauth/link", token,
		map[string]any{"url": "https://example.com/cb"}, nil)
	w5RequireStatus(t, "oauth link", resp, http.StatusBadRequest)
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/oauth/authorize", "",
		map[string]any{"redirectUri": "app.immich:///oauth-callback"}, nil)
	w5RequireStatus(t, "oauth authorize", resp, http.StatusBadRequest)

	// Nothing is ever linked, so unlinking and back-channel logout succeed.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/oauth/unlink", token, nil, nil)
	w5RequireStatus(t, "oauth unlink", resp, http.StatusNoContent)
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/oauth/backchannel-logout", token, nil, nil)
	w5RequireStatus(t, "backchannel logout", resp, http.StatusNoContent)

	// The mobile redirect hands the deep link back without following it.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/oauth/mobile-redirect", nil)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	redirect, err := client.Do(req)
	if err != nil {
		t.Fatalf("mobile redirect: %v", err)
	}
	defer redirect.Body.Close()
	if redirect.StatusCode != http.StatusFound {
		t.Fatalf("mobile redirect status = %d, want 302", redirect.StatusCode)
	}
	if loc := redirect.Header.Get("Location"); loc != "app.immich:///oauth-callback" {
		t.Fatalf("mobile redirect location = %q", loc)
	}
}

func TestAlbumUserRoleEndpoint(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	assetID := w5UploadAsset(t, srv.URL, token, "album-role.jpg", 21)

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/albums", token,
		map[string]any{"albumName": "Shared", "assetIds": []string{assetID}}, nil)
	w5RequireStatus(t, "create album", resp, http.StatusCreated, http.StatusOK)
	albumID := w5StringField(t, w5DecodeMap(t, body), "id")

	// A second account to collaborate with.
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/users", token,
		map[string]any{"email": "helper@example.com", "password": "password123", "name": "Helper"}, nil)
	w5RequireStatus(t, "create helper user", resp, http.StatusCreated, http.StatusOK)
	helperID := w5StringField(t, w5DecodeMap(t, body), "id")

	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/albums/"+albumID+"/users", token,
		map[string]any{"albumUsers": []any{
			map[string]any{"userId": helperID, "role": "viewer"},
		}}, nil)
	w5RequireStatus(t, "add album user", resp, http.StatusOK, http.StatusCreated)

	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/albums/"+albumID+"/user/"+helperID, token,
		map[string]any{"role": "editor"}, nil)
	w5RequireStatus(t, "update album user role", resp, http.StatusOK)

	_, _, users, err := st.GetAlbum(albumID, false)
	if err != nil {
		t.Fatalf("read album: %v", err)
	}
	found := false
	for _, user := range users {
		if user.UserID == helperID {
			found = true
			if user.Role != "editor" {
				t.Fatalf("role = %q, want editor", user.Role)
			}
		}
	}
	if !found {
		t.Fatalf("helper user missing from the album")
	}

	// Invalid roles and unknown albums are refused.
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/albums/"+albumID+"/user/"+helperID, token,
		map[string]any{"role": "superuser"}, nil)
	w5RequireStatus(t, "invalid role", resp, http.StatusBadRequest)
	resp, _ = w5DoJSON(t, http.MethodPut,
		srv.URL+"/api/albums/00000000-0000-4000-8000-000000000000/user/"+helperID, token,
		map[string]any{"role": "editor"}, nil)
	w5RequireStatus(t, "unknown album", resp, http.StatusNotFound)
}
