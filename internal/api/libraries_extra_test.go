package api

// Library records, the two system-metadata state answers, and the admin refusals.

import (
	"net/http"
	"testing"
)

func TestLibraryEndpoints(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/libraries", token,
		map[string]any{"name": "Router import", "importPaths": []string{"/immich/library"}}, nil)
	w5RequireStatus(t, "create library", resp, http.StatusCreated)
	lib := w5DecodeMap(t, body)
	libID := w5StringField(t, lib, "id")
	if lib["assetCount"] != float64(0) {
		t.Fatalf("new library assetCount = %#v, want 0", lib["assetCount"])
	}
	if paths, _ := lib["importPaths"].([]any); len(paths) != 1 {
		t.Fatalf("importPaths = %#v", lib["importPaths"])
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/libraries/"+libID, token, nil, nil)
	w5RequireStatus(t, "get library", resp, http.StatusOK)
	if got := w5StringField(t, w5DecodeMap(t, body), "name"); got != "Router import" {
		t.Fatalf("name = %q", got)
	}

	// A library with no import paths cannot be created.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/libraries", token,
		map[string]any{"name": "Empty"}, nil)
	w5RequireStatus(t, "create library without paths", resp, http.StatusBadRequest)

	// ---- update, scan, statistics, validate ------------------------------
	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/libraries/"+libID, token,
		map[string]any{"name": "Renamed", "exclusionPatterns": []string{"**/tmp/**"}}, nil)
	w5RequireStatus(t, "update library", resp, http.StatusOK)
	if got := w5StringField(t, w5DecodeMap(t, body), "name"); got != "Renamed" {
		t.Fatalf("renamed to %q", got)
	}

	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/libraries/"+libID+"/scan", token, nil, nil)
	w5RequireStatus(t, "scan library", resp, http.StatusNoContent)
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/libraries/"+libID, token, nil, nil)
	w5RequireStatus(t, "library after scan", resp, http.StatusOK)
	if refreshed, _ := w5DecodeMap(t, body)["refreshedAt"].(string); refreshed == "" {
		t.Fatalf("refreshedAt was not recorded by the scan")
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/libraries/"+libID+"/statistics", token, nil, nil)
	w5RequireStatus(t, "library statistics", resp, http.StatusOK)
	stats := w5DecodeMap(t, body)
	for _, key := range []string{"total", "photos", "videos", "usage"} {
		if _, ok := stats[key]; !ok {
			t.Fatalf("statistics missing %q: %#v", key, stats)
		}
	}

	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/libraries/"+libID+"/validate", token,
		map[string]any{"importPaths": []string{"/good/path", "relative/bad"}}, nil)
	w5RequireStatus(t, "validate library", resp, http.StatusOK)
	invalid, _ := w5DecodeMap(t, body)["importPaths"].([]any)
	if len(invalid) != 1 || invalid[0] != "relative/bad" {
		t.Fatalf("invalid paths = %#v, want the relative one", invalid)
	}

	// ---- delete and guards ----------------------------------------------
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/libraries/"+libID, token, nil, nil)
	w5RequireStatus(t, "delete library", resp, http.StatusNoContent)
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/libraries/"+libID, token, nil, nil)
	w5RequireStatus(t, "deleted library", resp, http.StatusNotFound)
	resp, _ = w5DoJSON(t, http.MethodGet,
		srv.URL+"/api/libraries/00000000-0000-4000-8000-000000000000", token, nil, nil)
	w5RequireStatus(t, "unknown library", resp, http.StatusNotFound)
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/libraries/"+libID, "", nil, nil)
	w5RequireStatus(t, "unauthenticated library", resp, http.StatusUnauthorized)
}

func TestStateAndAdminRefusals(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, ownerID := signUpAdmin(t, srv.URL)

	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/system-metadata/reverse-geocoding-state", token, nil, nil)
	w5RequireStatus(t, "reverse geocoding state", resp, http.StatusOK)
	if _, ok := w5DecodeMap(t, body)["lastUpdate"]; !ok {
		t.Fatalf("reverse geocoding state = %#v", body)
	}
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/system-metadata/version-check-state", token, nil, nil)
	w5RequireStatus(t, "version check state", resp, http.StatusOK)
	if _, ok := w5DecodeMap(t, body)["releaseVersion"]; !ok {
		t.Fatalf("version check state = %#v", body)
	}

	// No geocoder is configured, and the answer says so rather than inventing one.
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/map/reverse-geocode?lat=1&lon=2", token, nil, nil)
	w5RequireStatus(t, "reverse geocode", resp, http.StatusBadRequest)

	// ---- admin refusals --------------------------------------------------
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/admin/maintenance/detect-install", token, nil, nil)
	w5RequireStatus(t, "detect install", resp, http.StatusOK)
	if _, ok := w5DecodeMap(t, body)["storage"]; !ok {
		t.Fatalf("detect install = %#v", body)
	}
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/maintenance/login", token,
		map[string]any{"token": "x"}, nil)
	w5RequireStatus(t, "maintenance login", resp, http.StatusBadRequest)
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/admin/config", token, map[string]any{}, nil)
	w5RequireStatus(t, "admin put config", resp, http.StatusBadRequest)
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/notifications/templates/welcome", token,
		map[string]any{"template": "hi"}, nil)
	w5RequireStatus(t, "notification template", resp, http.StatusBadRequest)

	// ---- restore ---------------------------------------------------------
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/users/"+ownerID+"/restore", token, nil, nil)
	w5RequireStatus(t, "restore user", resp, http.StatusOK)
	if got := w5StringField(t, w5DecodeMap(t, body), "id"); got != ownerID {
		t.Fatalf("restored user id = %q", got)
	}
	resp, _ = w5DoJSON(t, http.MethodPost,
		srv.URL+"/api/admin/users/00000000-0000-4000-8000-000000000000/restore", token, nil, nil)
	w5RequireStatus(t, "restore unknown user", resp, http.StatusNotFound)
}
