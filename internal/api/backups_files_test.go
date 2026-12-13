package api

// Backup files and an asset's files on storage. Both only read what is already
// there; the destructive doors (restore, upload, file delete) stay closed.

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andreisugu/stainich/internal/config"
)

// TestBackupDirIgnoresNASPath guards the bug this endpoint shipped with: the
// config's backup_nas_path points at the offsite copy, and following it made the
// listing answer from a directory that never holds the nightly dump.
func TestBackupDirIgnoresNASPath(t *testing.T) {
	h := &Handler{cfg: &config.Config{
		DataDir:       "/data",
		BackupNASPath: "offsite/backups/stainich.db.gz",
	}}
	if got, want := h.backupDir(), filepath.Join("/data", "backups"); got != want {
		t.Fatalf("backupDir() = %q, want %q", got, want)
	}
	h.cfg = nil
	if got, want := h.backupDir(), filepath.Join(".", "backups"); got != want {
		t.Fatalf("backupDir() without config = %q, want %q", got, want)
	}
}

func TestBackupNameSafety(t *testing.T) {
	bad := []string{"", ".", "..", "../evil.gz", "dir/evil.gz", `dir\\evil.gz`}
	for _, name := range bad {
		if _, ok := w5BackupName(name); ok {
			t.Fatalf("w5BackupName(%q) accepted a name it must reject", name)
		}
	}
	if got, ok := w5BackupName("stainich-db-backup-20261210T133932.sql.gz"); !ok ||
		got != "stainich-db-backup-20261210T133932.sql.gz" {
		t.Fatalf("w5BackupName rejected a normal name: %q %v", got, ok)
	}
}

func TestDatabaseBackupEndpoints(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	// The handler resolves <dataDir>/backups, which sits beside the database.
	dir := filepath.Join(filepath.Dir(st.Path()), "backups")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("create backup dir: %v", err)
	}
	name := "stainich-db-backup-20261210T133932-test.sql.gz"
	payload := []byte("not really a database")
	if err := os.WriteFile(filepath.Join(dir, name), payload, 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/admin/database-backups", token, nil, nil)
	w5RequireStatus(t, "list backups", resp, http.StatusOK)
	entries := w5DecodeArray(t, body)
	if len(entries) != 1 {
		t.Fatalf("backups = %d, want 1: %s", len(entries), body)
	}
	entry, _ := entries[0].(map[string]any)
	if entry["filename"] != name {
		t.Fatalf("filename = %#v, want %q", entry["filename"], name)
	}
	if size, _ := entry["filesize"].(float64); int(size) != len(payload) {
		t.Fatalf("filesize = %v, want %d", entry["filesize"], len(payload))
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/admin/database-backups/"+name, token, nil, nil)
	w5RequireStatus(t, "download backup", resp, http.StatusOK)
	if string(body) != string(payload) {
		t.Fatalf("downloaded %q, want the fixture", string(body))
	}

	resp, _ = w5DoJSON(t, http.MethodGet,
		srv.URL+"/api/admin/database-backups/missing.sql.gz", token, nil, nil)
	w5RequireStatus(t, "download unknown backup", resp, http.StatusNotFound)

	resp, body = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/admin/database-backups", token,
		map[string]any{"backups": []string{name}}, nil)
	w5RequireStatus(t, "delete backup", resp, http.StatusOK)
	if deleted, _ := w5DecodeMap(t, body)["deleted"].([]any); len(deleted) != 1 {
		t.Fatalf("deleted = %#v, want the fixture name", w5DecodeMap(t, body)["deleted"])
	}
	if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
		t.Fatalf("fixture still on disk after delete")
	}

	// Traversal is refused before touching the filesystem.
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/admin/database-backups", token,
		map[string]any{"backups": []string{"../stainich.db"}}, nil)
	w5RequireStatus(t, "delete with traversal", resp, http.StatusBadRequest)
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/admin/database-backups", token,
		map[string]any{"backups": []string{}}, nil)
	w5RequireStatus(t, "delete with no names", resp, http.StatusBadRequest)
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/admin/database-backups", "", nil, nil)
	w5RequireStatus(t, "unauthenticated backups", resp, http.StatusUnauthorized)
}

func TestAssetFileEndpoints(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	assetID := w5UploadAsset(t, srv.URL, token, "files.jpg", 29)

	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/asset-files?assetId="+assetID, token, nil, nil)
	w5RequireStatus(t, "list asset files", resp, http.StatusOK)
	entries := w5DecodeArray(t, body)
	if len(entries) != 1 {
		t.Fatalf("asset files = %d, want the original only: %s", len(entries), body)
	}
	entry, _ := entries[0].(map[string]any)
	if entry["type"] != "original" || entry["isEdited"] != false {
		t.Fatalf("entry = %#v", entry)
	}
	fileID := w5StringField(t, entry, "id")

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/asset-files/"+fileID, token, nil, nil)
	w5RequireStatus(t, "get asset file", resp, http.StatusOK)
	if got := w5StringField(t, w5DecodeMap(t, body), "id"); got != fileID {
		t.Fatalf("file id = %q, want %q", got, fileID)
	}

	// Download answers a redirect to storage, exactly like the original route.
	// The redirect target is a media host this test cannot resolve, so follow
	// nothing and assert the redirect itself.
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, err := http.NewRequest(http.MethodGet, srv.URL+"/api/asset-files/"+fileID+"/download", nil)
	if err != nil {
		t.Fatalf("build download request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	redirect, err := client.Do(req)
	if err != nil {
		t.Fatalf("download asset file: %v", err)
	}
	defer redirect.Body.Close()
	if redirect.StatusCode != http.StatusFound {
		t.Fatalf("download status = %d, want 302", redirect.StatusCode)
	}
	if loc := redirect.Header.Get("Location"); !strings.Contains(loc, "files.jpg") {
		t.Fatalf("download location = %q, want the stored object", loc)
	}

	// Filters and guards.
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/asset-files?assetId="+assetID+"&isEdited=true", token, nil, nil)
	w5RequireStatus(t, "list edited files", resp, http.StatusOK)
	if len(w5DecodeArray(t, body)) != 0 {
		t.Fatalf("un-edited asset reported an edited file")
	}
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/asset-files", token, nil, nil)
	w5RequireStatus(t, "asset files without assetId", resp, http.StatusBadRequest)
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/asset-files/nope", token, nil, nil)
	w5RequireStatus(t, "unknown asset file", resp, http.StatusNotFound)
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/asset-files?assetId="+assetID, "", nil, nil)
	w5RequireStatus(t, "unauthenticated asset files", resp, http.StatusUnauthorized)
}
