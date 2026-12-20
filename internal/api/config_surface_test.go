package api

// The config surface: shapes generated from the spec, values overlaid from the
// running server, and a write path that refuses rather than pretending.

import (
	"net/http"
	"testing"
)

func TestConfigSurface(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	// ---- user config -----------------------------------------------------
	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/config", token, nil, nil)
	w5RequireStatus(t, "get config", resp, http.StatusOK)
	userCfg := w5DecodeMap(t, body)
	if len(userCfg) == 0 {
		t.Fatalf("user config empty")
	}
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/config/defaults", token, nil, nil)
	w5RequireStatus(t, "config defaults", resp, http.StatusOK)

	// ---- admin config: every section the app deserialises ----------------
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/system-config", token, nil, nil)
	w5RequireStatus(t, "get system config", resp, http.StatusOK)
	adminCfg := w5DecodeMap(t, body)
	sections := []string{
		"backup", "ffmpeg", "image", "integrityChecks", "job", "library", "logging",
		"machineLearning", "map", "metadata", "newVersionCheck", "nightlyTasks",
		"notifications", "oauth", "passkey", "passwordLogin", "reverseGeocoding",
		"server", "storageTemplate", "templates", "theme", "trash", "upload", "user",
	}
	for _, section := range sections {
		if _, ok := adminCfg[section]; !ok {
			t.Fatalf("system config missing section %q", section)
		}
	}
	ffmpeg, _ := adminCfg["ffmpeg"].(map[string]any)
	if ffmpeg == nil {
		t.Fatalf("ffmpeg section is not an object: %#v", adminCfg["ffmpeg"])
	}
	for _, key := range []string{"crf", "preset", "targetVideoCodec", "acceptedVideoCodecs"} {
		if _, ok := ffmpeg[key]; !ok {
			t.Fatalf("ffmpeg missing %q (nested shape incomplete)", key)
		}
	}
	server, _ := adminCfg["server"].(map[string]any)
	if server == nil {
		t.Fatalf("server section is not an object")
	}
	for _, key := range []string{"externalDomain", "loginPageMessage", "publicUsers"} {
		if _, ok := server[key]; !ok {
			t.Fatalf("server missing %q", key)
		}
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/system-config/defaults", token, nil, nil)
	w5RequireStatus(t, "system config defaults", resp, http.StatusOK)
	if len(w5DecodeMap(t, body)) != len(sections) {
		t.Fatalf("defaults sections = %d, want %d", len(w5DecodeMap(t, body)), len(sections))
	}

	// Writes are refused: the configuration is a file, not API state.
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/system-config", token,
		map[string]any{"server": map[string]any{"externalDomain": "example.com"}}, nil)
	w5RequireStatus(t, "put system config", resp, http.StatusBadRequest)

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/system-config/storage-template-options", token, nil, nil)
	w5RequireStatus(t, "storage template options", resp, http.StatusOK)
	if len(body) == 0 {
		t.Fatalf("storage template options answered nothing")
	}

	// ---- public config needs no auth -------------------------------------
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/public/config", "", nil, nil)
	w5RequireStatus(t, "public config", resp, http.StatusOK)
	publicCfg := w5DecodeMap(t, body)
	login, _ := publicCfg["passwordLogin"].(map[string]any)
	if login == nil || login["enabled"] != true {
		t.Fatalf("public config passwordLogin = %#v", publicCfg["passwordLogin"])
	}

	// ---- non-admins cannot read the admin config -------------------------
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/users", token,
		map[string]any{"email": "cfg@example.com", "password": "password123", "name": "Cfg"}, nil)
	w5RequireStatus(t, "create plain user", resp, http.StatusCreated, http.StatusOK)
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/auth/login", "",
		map[string]any{"email": "cfg@example.com", "password": "password123"}, nil)
	w5RequireStatus(t, "plain login", resp, http.StatusOK, http.StatusCreated)
	plainToken, _ := w5DecodeMap(t, body)["accessToken"].(string)
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/system-config", plainToken, nil, nil)
	w5RequireStatus(t, "non-admin system config", resp, http.StatusForbidden)
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/config", "", nil, nil)
	w5RequireStatus(t, "unauthenticated config", resp, http.StatusUnauthorized)
}
