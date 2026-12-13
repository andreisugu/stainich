package restore

import (
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// makeDB writes a small but realistic stainich-shaped database at path, tagged
// with value so a test can tell which database is currently live.
func makeDB(t *testing.T, path, value string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	stmts := []string{
		`PRAGMA journal_mode=WAL`,
		`CREATE TABLE assets (id TEXT PRIMARY KEY)`,
		`CREATE TABLE users (id TEXT PRIMARY KEY)`,
		`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
		`INSERT INTO meta(key, value) VALUES ('server.maintenance', '1')`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			t.Fatalf("exec %q: %v", stmt, err)
		}
	}
	if _, err := db.Exec(`INSERT INTO meta(key, value) VALUES ('test.tag', ?)`, value); err != nil {
		db.Close()
		t.Fatalf("tag: %v", err)
	}
	db.Close()
}

func readMeta(t *testing.T, path, key string) string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer db.Close()
	var value string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&value); err != nil {
		t.Fatalf("select %s: %v", key, err)
	}
	return value
}

func writeMarker(t *testing.T, dataDir string, marker Marker) {
	t.Helper()
	raw, err := json.Marshal(marker)
	if err != nil {
		t.Fatalf("marshal marker: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, MarkerName), raw, 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
}

// TestApplyStagedSwapsDBAndKeepsPrevious: the happy path must replace the live
// database, keep a rollback copy of the outgoing one, clear maintenance in the
// restored copy and consume the marker.
func TestApplyStagedSwapsDBAndKeepsPrevious(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, DBName)
	staged := filepath.Join(dir, StagedName)
	makeDB(t, live, "current")
	makeDB(t, staged, "from-backup")

	now := time.Now().UTC()
	writeMarker(t, dir, Marker{
		Backup:    "backup-2026.db.gz",
		Staged:    staged,
		ExpiresAt: now.Add(30 * time.Minute).Format(time.RFC3339),
	})

	applied, err := ApplyStaged(dir, now, nil, Options{})
	if err != nil {
		t.Fatalf("ApplyStaged: %v", err)
	}
	if !applied {
		t.Fatalf("applied = false, want true")
	}
	if got := readMeta(t, live, "test.tag"); got != "from-backup" {
		t.Fatalf("live database tag = %q, want the restored one", got)
	}
	if got := readMeta(t, live, "server.maintenance"); got != "0" {
		t.Fatalf("maintenance = %q, want it cleared after restore", got)
	}
	if _, err := os.Stat(filepath.Join(dir, MarkerName)); !os.IsNotExist(err) {
		t.Fatalf("marker still present after a successful restore")
	}
	backups, err := filepath.Glob(filepath.Join(dir, "restore-backup-*.db"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("rollback copies = %v (err %v), want exactly one", backups, err)
	}
	if got := readMeta(t, backups[0], "test.tag"); got != "current" {
		t.Fatalf("rollback copy tag = %q, want the replaced database", got)
	}
}

// TestApplyStagedWithoutMarkerIsNormalStart: most starts have nothing armed.
func TestApplyStagedWithoutMarkerIsNormalStart(t *testing.T) {
	dir := t.TempDir()
	makeDB(t, filepath.Join(dir, DBName), "current")

	applied, err := ApplyStaged(dir, time.Now().UTC(), nil, Options{})
	if err != nil {
		t.Fatalf("ApplyStaged: %v", err)
	}
	if applied {
		t.Fatalf("applied = true with no marker, want false")
	}
}

// TestApplyStagedDiscardsExpiredMarker: a staged restore that waited past its
// window must be dropped, never applied at some unrelated later restart.
func TestApplyStagedDiscardsExpiredMarker(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, DBName)
	staged := filepath.Join(dir, StagedName)
	makeDB(t, live, "current")
	makeDB(t, staged, "from-backup")

	now := time.Now().UTC()
	writeMarker(t, dir, Marker{
		Backup:    "old.db.gz",
		Staged:    staged,
		ExpiresAt: now.Add(-time.Minute).Format(time.RFC3339),
	})

	applied, err := ApplyStaged(dir, now, nil, Options{})
	if err != nil {
		t.Fatalf("ApplyStaged: %v", err)
	}
	if applied {
		t.Fatalf("applied = true for an expired marker, want false")
	}
	if got := readMeta(t, live, "test.tag"); got != "current" {
		t.Fatalf("live database was replaced by an expired marker")
	}
	if _, err := os.Stat(filepath.Join(dir, MarkerName)); !os.IsNotExist(err) {
		t.Fatalf("expired marker was not discarded")
	}
	if _, err := os.Stat(staged); !os.IsNotExist(err) {
		t.Fatalf("expired staged database was not discarded")
	}
}

// TestApplyStagedRefusesGarbage: a staged file that is not a stainich database
// must leave the live one untouched, marker included, and report failure.
func TestApplyStagedRefusesGarbage(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, DBName)
	makeDB(t, live, "current")
	staged := filepath.Join(dir, StagedName)
	if err := os.WriteFile(staged, []byte("this is not sqlite"), 0o600); err != nil {
		t.Fatalf("write staged: %v", err)
	}
	writeMarker(t, dir, Marker{Backup: "bad", Staged: staged})

	if _, err := ApplyStaged(dir, time.Now().UTC(), nil, Options{}); err == nil {
		t.Fatalf("ApplyStaged accepted a non-database staged file")
	}
	if got := readMeta(t, live, "test.tag"); got != "current" {
		t.Fatalf("live database was damaged by a failed restore")
	}
}

// TestApplyFileAcceptsGzippedBackup covers the operator path: the dumps stainich
// writes are gzipped, so restoring one must not need a manual gunzip.
func TestApplyFileAcceptsGzippedBackup(t *testing.T) {
	dir := t.TempDir()
	makeDB(t, filepath.Join(dir, DBName), "current")

	plain := filepath.Join(t.TempDir(), "backup.db")
	makeDB(t, plain, "from-gzip")
	gzPath := plain + ".gz"
	raw, err := os.ReadFile(plain)
	if err != nil {
		t.Fatalf("read plain: %v", err)
	}
	out, err := os.Create(gzPath)
	if err != nil {
		t.Fatalf("create gz: %v", err)
	}
	gz := gzip.NewWriter(out)
	if _, err := gz.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	if err := out.Close(); err != nil {
		t.Fatalf("close gz: %v", err)
	}

	if err := ApplyFile(dir, gzPath, time.Now().UTC(), nil, Options{}); err != nil {
		t.Fatalf("ApplyFile: %v", err)
	}
	if got := readMeta(t, filepath.Join(dir, DBName), "test.tag"); got != "from-gzip" {
		t.Fatalf("restored tag = %q, want from-gzip", got)
	}
	if _, err := os.Stat(filepath.Join(dir, StagedName)); !os.IsNotExist(err) {
		t.Fatalf("staged file left behind after an operator restore")
	}
}

// TestValidateRejectsForeignDatabase: a plain SQLite file that is not stainich
// must not be restorable.
func TestValidateRejectsForeignDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "foreign.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE notes (body TEXT)`); err != nil {
		t.Fatalf("create: %v", err)
	}
	db.Close()

	if err := Validate(path); err == nil || !strings.Contains(err.Error(), "does not look like") {
		t.Fatalf("Validate(foreign) = %v, want a shape rejection", err)
	}
}

// TestApplyFileRefusesForeignBackup: a file that is not a stainich database must
// be rejected before the live one is touched, however the operator got it.
func TestApplyFileRefusesForeignBackup(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, DBName)
	makeDB(t, live, "current")

	foreign := filepath.Join(t.TempDir(), "notes.db")
	db, err := sql.Open("sqlite", "file:"+foreign)
	if err != nil {
		t.Fatalf("open foreign: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE notes (body TEXT)`); err != nil {
		t.Fatalf("create foreign: %v", err)
	}
	db.Close()

	if err := ApplyFile(dir, foreign, time.Now().UTC(), nil, Options{}); err == nil {
		t.Fatalf("ApplyFile accepted a foreign database")
	}
	if got := readMeta(t, live, "test.tag"); got != "current" {
		t.Fatalf("live database changed despite the refusal")
	}
}

// TestValidateRejectsTruncatedFile: a half-written or truncated dump must be
// refused by the cheap check, without a full page scan.
func TestValidateRejectsTruncatedFile(t *testing.T) {
	dir := t.TempDir()
	full := filepath.Join(dir, "full.db")
	makeDB(t, full, "current")
	raw, err := os.ReadFile(full)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	cut := filepath.Join(dir, "cut.db")
	if err := os.WriteFile(cut, raw[:len(raw)/2], 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := Validate(cut); err == nil {
		t.Fatalf("Validate accepted a truncated database")
	}

	empty := filepath.Join(dir, "empty.db")
	if err := os.WriteFile(empty, []byte("SQL"), 0o600); err != nil {
		t.Fatalf("write empty: %v", err)
	}
	if err := Validate(empty); err == nil {
		t.Fatalf("Validate accepted a file shorter than a header")
	}
}

// TestApplyStagedSwapsTheLegacyDatabase: a deployment that has not started
// under the new name yet still holds the pre-rename database. The restore must
// swap that file, not create a second database beside the one the service
// actually opens.
func TestApplyStagedSwapsTheLegacyDatabase(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, legacyDBName)
	staged := filepath.Join(dir, StagedName)
	makeDB(t, live, "current")
	makeDB(t, staged, "from-backup")

	now := time.Now().UTC()
	writeMarker(t, dir, Marker{
		Backup:    "backup-2026.db.gz",
		Staged:    staged,
		ExpiresAt: now.Add(30 * time.Minute).Format(time.RFC3339),
	})

	applied, err := ApplyStaged(dir, now, nil, Options{})
	if err != nil {
		t.Fatalf("ApplyStaged: %v", err)
	}
	if !applied {
		t.Fatalf("applied = false, want true")
	}
	if got := readMeta(t, live, "test.tag"); got != "from-backup" {
		t.Fatalf("legacy database tag = %q, want the restored one", got)
	}
	if _, err := os.Stat(filepath.Join(dir, DBName)); !os.IsNotExist(err) {
		t.Fatalf("%s was created beside the legacy database", DBName)
	}
}
