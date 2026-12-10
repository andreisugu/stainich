package api

// Maintenance mode has to be a wall, not a sign: while it is on, ordinary calls
// answer 503 and only the probe, auth and admin routes still work.

import (
	"net/http"
	"testing"
)

func TestMaintenanceModeBlocksWrites(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	assetID := w5UploadAsset(t, srv.URL, token, "maint.jpg", 43)

	// Turn it on through the admin route.
	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/maintenance", token,
		map[string]any{"action": "enable"}, nil)
	w5RequireStatus(t, "enable maintenance", resp, http.StatusOK)
	if w5DecodeMap(t, body)["active"] != true {
		t.Fatalf("maintenance did not report itself active")
	}

	// Ordinary traffic is refused, reads included.
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+assetID, token, nil, nil)
	w5RequireStatus(t, "read during maintenance", resp, http.StatusServiceUnavailable)
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/"+assetID, token,
		map[string]any{"isFavorite": true}, nil)
	w5RequireStatus(t, "write during maintenance", resp, http.StatusServiceUnavailable)
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/albums", token, nil, nil)
	w5RequireStatus(t, "album list during maintenance", resp, http.StatusServiceUnavailable)

	// The probe and the admin surface stay reachable, or nobody could turn it off.
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/server/version", "", nil, nil)
	w5RequireStatus(t, "version during maintenance", resp, http.StatusOK)
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/admin/maintenance/status", token, nil, nil)
	w5RequireStatus(t, "admin status during maintenance", resp, http.StatusOK)
	if w5DecodeMap(t, body)["active"] != true {
		t.Fatalf("admin status does not see the flag")
	}

	// Off again, and traffic flows.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/maintenance", token,
		map[string]any{"action": "disable"}, nil)
	w5RequireStatus(t, "disable maintenance", resp, http.StatusOK)
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+assetID, token, nil, nil)
	w5RequireStatus(t, "read after maintenance", resp, http.StatusOK)
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/"+assetID, token,
		map[string]any{"isFavorite": true}, nil)
	w5RequireStatus(t, "write after maintenance", resp, http.StatusOK)

}

// The gate caches the flag, so the reload path needs its own test: a fresh
// handler must pick the value up from meta rather than defaulting to off.
func TestMaintenanceCacheReload(t *testing.T) {
	_, st := newSearchTestServer(t)
	h := New(Deps{Store: st})

	if h.maintenanceActive() {
		t.Fatalf("fresh handler reported maintenance before it was set")
	}
	if err := st.SetMeta("server.maintenance", "1"); err != nil {
		t.Fatalf("set meta: %v", err)
	}
	h.reloadMaintenance()
	if !h.maintenanceActive() {
		t.Fatalf("reload did not pick up the flag")
	}
	if err := st.SetMeta("server.maintenance", "0"); err != nil {
		t.Fatalf("clear meta: %v", err)
	}
	h.reloadMaintenance()
	if h.maintenanceActive() {
		t.Fatalf("reload did not clear the flag")
	}
}
