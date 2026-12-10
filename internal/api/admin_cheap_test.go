package api

// Admin reads, maintenance mode, and the asset copy.

import (
	"net/http"
	"testing"
)

func TestAdminReadEndpoints(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, ownerID := signUpAdmin(t, srv.URL)
	w5UploadAsset(t, srv.URL, token, "admin-lib.jpg", 23)

	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/admin/users/"+ownerID, token, nil, nil)
	w5RequireStatus(t, "admin get user", resp, http.StatusOK)
	if got := w5StringField(t, w5DecodeMap(t, body), "id"); got != ownerID {
		t.Fatalf("user id = %q, want %q", got, ownerID)
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/admin/users/"+ownerID+"/statistics", token, nil, nil)
	w5RequireStatus(t, "admin statistics", resp, http.StatusOK)
	stats := w5DecodeMap(t, body)
	if assets, _ := stats["assets"].(float64); assets < 1 {
		t.Fatalf("statistics assets = %v, want at least 1", stats["assets"])
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/admin/users/"+ownerID+"/sessions", token, nil, nil)
	w5RequireStatus(t, "admin sessions", resp, http.StatusOK)
	if got := len(w5DecodeArray(t, body)); got == 0 {
		t.Fatalf("admin sessions = 0, want the signed-in session")
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/admin/users/"+ownerID+"/calendar-heatmap", token, nil, nil)
	w5RequireStatus(t, "admin heatmap", resp, http.StatusOK)
	if series, _ := w5DecodeMap(t, body)["series"].([]any); len(series) < 300 {
		t.Fatalf("admin heatmap series = %d days", len(series))
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/admin/users/"+ownerID+"/preferences", token, nil, nil)
	w5RequireStatus(t, "admin preferences", resp, http.StatusOK)
	if len(w5DecodeMap(t, body)) == 0 {
		t.Fatalf("admin preferences empty")
	}

	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/admin/users/"+ownerID+"/preferences", token,
		map[string]any{"folders": map[string]any{"enabled": true}}, nil)
	w5RequireStatus(t, "admin set preferences", resp, http.StatusOK)

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/admin/config", token, nil, nil)
	w5RequireStatus(t, "admin config", resp, http.StatusOK)
	cfg := w5DecodeMap(t, body)
	if _, ok := cfg["server"]; !ok {
		t.Fatalf("admin config missing the server section: %s", body)
	}
	if _, ok := cfg["ffmpeg"]; !ok {
		t.Fatalf("admin config missing the ffmpeg section")
	}
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/admin/config/defaults", token, nil, nil)
	w5RequireStatus(t, "admin config defaults", resp, http.StatusOK)

	// ---- maintenance mode ------------------------------------------------
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/admin/maintenance/status", token, nil, nil)
	w5RequireStatus(t, "maintenance status", resp, http.StatusOK)
	if w5DecodeMap(t, body)["active"] != false {
		t.Fatalf("maintenance started active")
	}
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/maintenance", token,
		map[string]any{"action": "enable"}, nil)
	w5RequireStatus(t, "enable maintenance", resp, http.StatusOK)
	if w5DecodeMap(t, body)["active"] != true {
		t.Fatalf("maintenance did not turn on")
	}
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/maintenance", token,
		map[string]any{"action": "disable"}, nil)
	w5RequireStatus(t, "disable maintenance", resp, http.StatusOK)
	if w5DecodeMap(t, body)["active"] != false {
		t.Fatalf("maintenance did not turn off")
	}

	// ---- non-admins are refused -----------------------------------------
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/users", token,
		map[string]any{"email": "plain@example.com", "password": "password123", "name": "Plain"}, nil)
	w5RequireStatus(t, "create plain user", resp, http.StatusCreated, http.StatusOK)
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/auth/login", "",
		map[string]any{"email": "plain@example.com", "password": "password123"}, nil)
	w5RequireStatus(t, "plain login", resp, http.StatusOK, http.StatusCreated)
	plainToken, _ := w5DecodeMap(t, body)["accessToken"].(string)
	if plainToken == "" {
		t.Fatalf("plain login gave no token")
	}
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/admin/config", plainToken, nil, nil)
	w5RequireStatus(t, "non-admin config", resp, http.StatusForbidden)
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/admin/users/"+ownerID, plainToken, nil, nil)
	w5RequireStatus(t, "non-admin user read", resp, http.StatusForbidden)
}

func TestCopyAssetEndpoint(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	source := w5UploadAsset(t, srv.URL, token, "copy-source.jpg", 31)
	target := w5UploadAsset(t, srv.URL, token, "copy-target.jpg", 61)

	resp, _ := w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/"+source+"/metadata", token,
		map[string]any{"items": []any{
			map[string]any{"key": "album", "value": map[string]any{"name": "Copied"}},
		}}, nil)
	w5RequireStatus(t, "seed source metadata", resp, http.StatusOK)

	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/copy", token,
		map[string]any{"sourceId": source, "targetId": target}, nil)
	w5RequireStatus(t, "copy asset", resp, http.StatusNoContent)

	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+target+"/metadata", token, nil, nil)
	w5RequireStatus(t, "target metadata", resp, http.StatusOK)
	rows := w5DecodeArray(t, body)
	if len(rows) != 1 {
		t.Fatalf("target metadata = %d rows, want the copied one", len(rows))
	}
	entry, _ := rows[0].(map[string]any)
	if entry["key"] != "album" {
		t.Fatalf("copied key = %#v", entry["key"])
	}

	// Unknown ids are refused rather than silently copied.
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/copy", token,
		map[string]any{"sourceId": source, "targetId": "00000000-0000-4000-8000-000000000000"}, nil)
	w5RequireStatus(t, "copy to unknown", resp, http.StatusNotFound)
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/copy", token,
		map[string]any{"sourceId": source}, nil)
	w5RequireStatus(t, "copy without target", resp, http.StatusBadRequest)
}

func TestAdminNotificationAndUnlinkAll(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, ownerID := signUpAdmin(t, srv.URL)

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/notifications", token,
		map[string]any{"userId": ownerID, "level": "info", "type": "Custom", "title": "Hello", "message": "World"}, nil)
	w5RequireStatus(t, "admin notification", resp, http.StatusOK)
	if got := w5StringField(t, w5DecodeMap(t, body), "id"); got == "" {
		t.Fatalf("notification has no id: %s", body)
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/notifications", token, nil, nil)
	w5RequireStatus(t, "list notifications", resp, http.StatusOK)
	if got := len(w5DecodeArray(t, body)); got == 0 {
		t.Fatalf("notifications list is empty after creating one")
	}

	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/notifications", token,
		map[string]any{"userId": ownerID}, nil)
	w5RequireStatus(t, "notification without a title", resp, http.StatusBadRequest)

	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/auth/unlink-all", token, nil, nil)
	w5RequireStatus(t, "unlink all oauth", resp, http.StatusNoContent)
}
