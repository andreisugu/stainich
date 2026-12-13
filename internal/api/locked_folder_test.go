package api

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// TestLockedFolderFlow covers the Immich v3.4.2 locked-folder contract:
// pin-code CRUD, session unlock/lock, isElevated in /api/auth/status, and
// enforcement that locked assets and locked timeline queries are invisible
// until the session is elevated.
func TestLockedFolderFlow(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		DataDir:          dir,
		UploadPrefix:     "immich/library",
		StreamBaseURL:    "https://media.example.com/stream",
		StreamTTLSeconds: 21600,
	}
	secrets := config.Secrets{WebDAVUser: "stainich", WebDAVPass: "secret"}
	if err := cfg.SaveSecrets(secrets); err != nil {
		t.Fatalf("save secrets: %v", err)
	}
	mock := w5NewMockDAV()
	defer mock.close()
	dav, err := storage.NewClient(mock.srv.URL, secrets.WebDAVUser, secrets.WebDAVPass,
		cfg.StreamBaseURL, "test-stream-secret", 6*3600)
	if err != nil {
		t.Fatalf("new webdav client: %v", err)
	}
	handler := New(Deps{
		Config:  cfg,
		Secrets: &secrets,
		Store:   st,
		Storage: dav,
		Thumbs:  media.NewThumbCache(filepath.Join(dir, "thumbs")),
	})
	server := httptest.NewServer(handler)
	defer server.Close()

	resp, body := w5DoJSON(t, http.MethodPost, server.URL+"/api/auth/admin-sign-up", "",
		map[string]any{"email": "admin@example.com", "password": "password123", "name": "Admin"}, nil)
	w5RequireStatus(t, "admin sign up", resp, http.StatusCreated, http.StatusOK)
	resp, body = w5DoJSON(t, http.MethodPost, server.URL+"/api/auth/login", "",
		map[string]any{"email": "admin@example.com", "password": "password123"}, nil)
	w5RequireStatus(t, "login", resp, http.StatusCreated, http.StatusOK)
	token := w5StringField(t, w5DecodeMap(t, body), "accessToken")
	userID := w5StringField(t, w5DecodeMap(t, body), "userId")

	// One locked asset owned by the admin.
	locked := &store.Asset{
		ID: store.NewUUIDv4(), OwnerID: userID, Type: "IMAGE",
		OriginalPath: "immich/library/locked.jpg", OriginalFileName: "locked.jpg",
		OriginalMimeType: "image/jpeg", Checksum: "abc", SizeBytes: 10,
		FileCreatedAt: time.Now(), LocalDateTime: time.Now(), CreatedAt: time.Now(), UpdatedAt: time.Now(),
		UpdateID: store.NewUpdateID(), Visibility: "locked",
	}
	if err := st.UpsertAsset(locked); err != nil {
		t.Fatalf("upsert locked asset: %v", err)
	}

	getStatus := func() map[string]any {
		resp, body := w5Do(t, http.MethodGet, server.URL+"/api/auth/status", token, nil, nil)
		w5RequireStatus(t, "auth status", resp, http.StatusOK)
		return w5DecodeMap(t, body)
	}

	// Before any PIN: status reports pinCode=false, isElevated=false.
	if s := getStatus(); s["pinCode"] != false || s["isElevated"] != false {
		t.Fatalf("initial status = %#v", s)
	}

	// Locked asset is invisible to a normal session.
	resp, _ = w5Do(t, http.MethodGet, server.URL+"/api/assets/"+locked.ID, token, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("locked asset visible without elevation: status %d, want 404", resp.StatusCode)
	}

	// Locked timeline requires elevation.
	resp, _ = w5Do(t, http.MethodGet, server.URL+"/api/timeline/buckets?visibility=locked", token, nil, nil)
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("locked timeline buckets allowed without elevation: status %d", resp.StatusCode)
	}

	// Setup PIN.
	resp, _ = w5DoJSON(t, http.MethodPost, server.URL+"/api/auth/pin-code", token,
		map[string]any{"pinCode": "123456"}, nil)
	w5RequireStatus(t, "pin setup", resp, http.StatusNoContent, http.StatusOK, http.StatusCreated)
	if s := getStatus(); s["pinCode"] != true {
		t.Fatalf("status after pin setup = %#v, want pinCode=true", s)
	}

	// Wrong PIN is rejected.
	resp, _ = w5DoJSON(t, http.MethodPost, server.URL+"/api/auth/session/unlock", token,
		map[string]any{"pinCode": "000000"}, nil)
	if resp.StatusCode == http.StatusNoContent {
		t.Fatalf("unlock with wrong PIN accepted")
	}

	// Correct PIN elevates the session.
	resp, _ = w5DoJSON(t, http.MethodPost, server.URL+"/api/auth/session/unlock", token,
		map[string]any{"pinCode": "123456"}, nil)
	w5RequireStatus(t, "session unlock", resp, http.StatusNoContent, http.StatusOK)
	if s := getStatus(); s["isElevated"] != true {
		t.Fatalf("status after unlock = %#v, want isElevated=true", s)
	}

	// Now the locked asset and locked timeline are visible.
	resp, _ = w5Do(t, http.MethodGet, server.URL+"/api/assets/"+locked.ID, token, nil, nil)
	w5RequireStatus(t, "locked asset while elevated", resp, http.StatusOK)
	resp, body = w5Do(t, http.MethodGet, server.URL+"/api/timeline/buckets?visibility=locked", token, nil, nil)
	w5RequireStatus(t, "locked buckets while elevated", resp, http.StatusOK)

	// Lock again: access is revoked.
	resp, _ = w5Do(t, http.MethodPost, server.URL+"/api/auth/session/lock", token, nil, nil)
	w5RequireStatus(t, "session lock", resp, http.StatusNoContent, http.StatusOK)
	if s := getStatus(); s["isElevated"] != false {
		t.Fatalf("status after lock = %#v, want isElevated=false", s)
	}
	resp, _ = w5Do(t, http.MethodGet, server.URL+"/api/assets/"+locked.ID, token, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("locked asset still visible after lock: status %d, want 404", resp.StatusCode)
	}

	// Change PIN (requires current PIN or password), then unlock with the new one.
	resp, _ = w5DoJSON(t, http.MethodPut, server.URL+"/api/auth/pin-code", token,
		map[string]any{"pinCode": "123456", "newPinCode": "654321"}, nil)
	w5RequireStatus(t, "pin change", resp, http.StatusNoContent, http.StatusOK)
	resp, _ = w5DoJSON(t, http.MethodPost, server.URL+"/api/auth/session/unlock", token,
		map[string]any{"pinCode": "654321"}, nil)
	w5RequireStatus(t, "unlock with new PIN", resp, http.StatusNoContent, http.StatusOK)
	resp, _ = w5Do(t, http.MethodPost, server.URL+"/api/auth/session/lock", token, nil, nil)
	w5RequireStatus(t, "lock again", resp, http.StatusNoContent, http.StatusOK)

	// Reset PIN with the account password, then unlock with the reset PIN.
	resp, _ = w5DoJSON(t, http.MethodDelete, server.URL+"/api/auth/pin-code", token,
		map[string]any{"password": "password123", "pinCode": "111222"}, nil)
	w5RequireStatus(t, "pin reset", resp, http.StatusNoContent, http.StatusOK)
	resp, _ = w5DoJSON(t, http.MethodPost, server.URL+"/api/auth/session/unlock", token,
		map[string]any{"pinCode": "111222"}, nil)
	w5RequireStatus(t, "unlock after reset", resp, http.StatusNoContent, http.StatusOK)
}
