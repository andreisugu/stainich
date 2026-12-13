package api

// Start-restore: maintenance gate, staged and validated copy, marker for the
// ExecStartPre hook. The swap itself never happens inside the process.

import (
	"compress/gzip"
	"database/sql"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

// w5MakeBackupFixture writes a small but real gzipped SQLite database into the
// backup directory, so the endpoint validates something genuine.
func w5MakeBackupFixture(t *testing.T, dir, name string) {
	t.Helper()
	staged := filepath.Join(t.TempDir(), "fixture.db")
	db, err := sql.Open("sqlite", "file:"+staged)
	if err != nil {
		t.Fatalf("create fixture db: %v", err)
	}
	for _, stmt := range []string{
		`CREATE TABLE users (id TEXT PRIMARY KEY)`,
		`CREATE TABLE assets (id TEXT PRIMARY KEY)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("fixture schema: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close fixture db: %v", err)
	}
	raw, err := os.ReadFile(staged)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	out, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		t.Fatalf("create backup file: %v", err)
	}
	gz := gzip.NewWriter(out)
	if _, err := gz.Write(raw); err != nil {
		t.Fatalf("gzip fixture: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close backup file: %v", err)
	}
}

func TestStartRestore(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	dataDir := filepath.Dir(st.Path())
	dir := filepath.Join(dataDir, "backups")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("prepare backup dir: %v", err)
	}
	w5MakeBackupFixture(t, dir, "stainich-db-backup-fixture.sql.gz")

	// Maintenance mode is the gate, exactly as Immich requires it.
	resp, _ := w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/database-backups/start-restore", token, nil, nil)
	w5RequireStatus(t, "restore without maintenance", resp, http.StatusConflict)

	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/maintenance", token,
		map[string]any{"action": "enable"}, nil)
	w5RequireStatus(t, "enable maintenance", resp, http.StatusOK)

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/database-backups/start-restore", token, nil, nil)
	w5RequireStatus(t, "start restore", resp, http.StatusCreated)
	result := w5DecodeMap(t, body)
	if result["restartRequired"] != true {
		t.Fatalf("restore answer = %#v, want restartRequired", result)
	}
	if got := w5StringField(t, result, "backup"); got != "stainich-db-backup-fixture.sql.gz" {
		t.Fatalf("chose backup %q", got)
	}

	// The staged copy and the marker are both on disk, and the staged file is a
	// database with the expected tables.
	staged := filepath.Join(dataDir, "restore-staging.db")
	if _, err := os.Stat(staged); err != nil {
		t.Fatalf("staged database missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "restore-pending.json")); err != nil {
		t.Fatalf("restore marker missing: %v", err)
	}
	db, err := sql.Open("sqlite", "file:"+staged+"?mode=ro")
	if err != nil {
		t.Fatalf("open staged: %v", err)
	}
	var tables int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table'`).Scan(&tables); err != nil || tables != 2 {
		t.Fatalf("staged database has %d tables (%v)", tables, err)
	}
	_ = db.Close()

	// A second request is refused while one is pending.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/database-backups/start-restore", token, nil, nil)
	w5RequireStatus(t, "restore while pending", resp, http.StatusConflict)

	// A corrupt dump is caught before anything is staged.
	if err := os.Remove(filepath.Join(dataDir, "restore-pending.json")); err != nil {
		t.Fatalf("clear marker: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "zz-broken.sql.gz"), []byte("not gzip"), 0o600); err != nil {
		t.Fatalf("write broken backup: %v", err)
	}
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/database-backups/start-restore", token, nil, nil)
	w5RequireStatus(t, "restore from a broken dump", resp, http.StatusBadRequest)

	// And the door is admin-only.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/database-backups/start-restore", "", nil, nil)
	w5RequireStatus(t, "unauthenticated restore", resp, http.StatusUnauthorized)
}
