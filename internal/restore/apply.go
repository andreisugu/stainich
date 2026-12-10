// Package restore swaps a backup into place while the service is stopped.
//
// SQLite cannot replace its own file while a process holds it open, so the API
// stages a validated copy and writes a marker; this package applies that marker
// before the service opens the database. It lives outside the API because the
// same steps are needed by an operator restoring by hand, and because a failed
// restore must exit non-zero without half-applying anything.
package restore

import (
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	// MarkerName is the file the API writes when a restore is staged.
	MarkerName = "restore-pending.json"
	// StagedName is where the API unpacks the dump it intends to apply.
	StagedName = "restore-staging.db"
	// DBName is the database file this package swaps.
	DBName = "piclite.db"
)

// Marker is the staged-restore record. It is JSON because the API writes it and
// an operator may need to read it by hand.
type Marker struct {
	Backup      string `json:"backup"`
	Staged      string `json:"staged"`
	RequestedAt string `json:"requestedAt"`
	RequestedBy string `json:"requestedBy"`
	// ExpiresAt bounds how long the marker may sit armed, so a staged restore
	// cannot silently swap a database days after somebody asked for it.
	ExpiresAt string `json:"expiresAt"`
}

// Logger receives progress lines; nil discards them.
type Logger func(format string, args ...any)

func logf(logger Logger, format string, args ...any) {
	if logger != nil {
		logger(format, args...)
	}
}

// ApplyStaged applies the staged restore in dataDir, if one is armed. It reports
// whether it swapped a database; no marker is a normal start, not an error.
func ApplyStaged(dataDir string, now time.Time, logger Logger) (bool, error) {
	markerPath := filepath.Join(dataDir, MarkerName)
	raw, err := os.ReadFile(markerPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %s: %w", markerPath, err)
	}
	var marker Marker
	if err := json.Unmarshal(raw, &marker); err != nil {
		return false, fmt.Errorf("parse %s: %w", markerPath, err)
	}
	staged := marker.Staged
	if staged == "" {
		staged = filepath.Join(dataDir, StagedName)
	}

	if expired(marker.ExpiresAt, now) {
		discard(markerPath, staged)
		logf(logger, "piclite-restore: pending restore expired at %s; starting on the current database", marker.ExpiresAt)
		return false, nil
	}
	if _, err := os.Stat(staged); err != nil {
		return false, fmt.Errorf("staged database %s is missing: %w", staged, err)
	}
	if err := swapIn(dataDir, staged, now, logger); err != nil {
		return false, err
	}
	if err := os.Remove(markerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return true, fmt.Errorf("remove %s: %w", markerPath, err)
	}
	logf(logger, "piclite-restore: restored from %s", marker.Backup)
	return true, nil
}

// ApplyFile restores an explicit backup file, gzipped or plain. The caller is
// expected to have stopped the service first: this replaces the database file.
func ApplyFile(dataDir, src string, now time.Time, logger Logger) error {
	if strings.TrimSpace(src) == "" {
		return errors.New("restore: no backup file given")
	}
	staged, err := stage(src, dataDir)
	if err != nil {
		return err
	}
	if err := swapIn(dataDir, staged, now, logger); err != nil {
		return err
	}
	logf(logger, "piclite-restore: restored from %s", src)
	return nil
}

// stage copies src into dataDir, decompressing when it is gzipped. Streaming
// keeps a large dump off the heap.
func stage(src, dataDir string) (string, error) {
	source, err := os.Open(src)
	if err != nil {
		return "", fmt.Errorf("open %s: %w", src, err)
	}
	defer source.Close()

	head := make([]byte, 2)
	n, _ := io.ReadFull(source, head)
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	var reader io.Reader = source
	if n == 2 && head[0] == 0x1f && head[1] == 0x8b {
		gz, err := gzip.NewReader(source)
		if err != nil {
			return "", fmt.Errorf("read gzip %s: %w", src, err)
		}
		defer gz.Close()
		reader = gz
	}

	staged := filepath.Join(dataDir, StagedName)
	target, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", fmt.Errorf("create %s: %w", staged, err)
	}
	if _, err := io.Copy(target, reader); err != nil {
		target.Close()
		_ = os.Remove(staged)
		return "", fmt.Errorf("unpack %s: %w", src, err)
	}
	if err := target.Sync(); err != nil {
		target.Close()
		_ = os.Remove(staged)
		return "", err
	}
	if err := target.Close(); err != nil {
		_ = os.Remove(staged)
		return "", err
	}
	if err := Validate(staged); err != nil {
		_ = os.Remove(staged)
		return "", err
	}
	return staged, nil
}

// Validate proves path is an intact SQLite database of the shape a restore is
// expected to bring. It runs at the last moment, because the file sat on disk
// between staging and applying and a truncated copy must never replace a good
// database.
func Validate(path string) error {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer db.Close()
	var check string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&check); err != nil {
		return fmt.Errorf("integrity check %s: %w", path, err)
	}
	if !strings.EqualFold(strings.TrimSpace(check), "ok") {
		return fmt.Errorf("%s failed its integrity check: %s", path, check)
	}
	var tables int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master
		WHERE type = 'table' AND name IN ('assets', 'users')`).Scan(&tables); err != nil {
		return fmt.Errorf("inspect %s: %w", path, err)
	}
	if tables != 2 {
		return fmt.Errorf("%s does not look like a piclite database", path)
	}
	return nil
}

// swapIn replaces the live database with staged, keeping the outgoing one.
func swapIn(dataDir, staged string, now time.Time, logger Logger) error {
	if err := Validate(staged); err != nil {
		return err
	}
	db := filepath.Join(dataDir, DBName)
	if _, err := os.Stat(db); err == nil {
		// Keep the database being replaced. VACUUM INTO writes one consistent
		// file from a live read of the database *and its WAL*; a byte copy would
		// silently drop whatever was still in the log.
		backup := filepath.Join(dataDir, "restore-backup-"+now.UTC().Format("20060102T150405Z")+".db")
		if err := vacuumInto(db, backup); err != nil {
			return fmt.Errorf("snapshot the current database: %w", err)
		}
		logf(logger, "piclite-restore: previous database kept as %s", backup)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(db + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove %s: %w", db+suffix, err)
		}
	}
	if err := os.Rename(staged, db); err != nil {
		return fmt.Errorf("move %s into place: %w", staged, err)
	}
	if err := os.Chmod(db, 0o600); err != nil {
		return fmt.Errorf("chmod %s: %w", db, err)
	}
	// The flag lives inside the database, so a restored dump brings its own copy.
	// Leaving maintenance on would come back to a server that refuses everything.
	if err := clearMaintenance(db); err != nil {
		logf(logger, "piclite-restore: could not clear maintenance mode: %v", err)
	} else {
		logf(logger, "piclite-restore: maintenance mode cleared in the restored database")
	}
	return nil
}

func vacuumInto(from, to string) error {
	source, err := sql.Open("sqlite", "file:"+from)
	if err != nil {
		return err
	}
	defer source.Close()
	// VACUUM cannot run inside a transaction, and its argument must be a literal:
	// SQLite does not accept a bound parameter for the target path.
	escaped := strings.ReplaceAll(to, "'", "''")
	_, err = source.Exec(`VACUUM INTO '` + escaped + `'`)
	return err
}

func clearMaintenance(dbPath string) error {
	db, err := sql.Open("sqlite", "file:"+dbPath)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = db.Exec(`UPDATE meta SET value = '0' WHERE key = 'server.maintenance'`)
	return err
}

func expired(stamp string, now time.Time) bool {
	if strings.TrimSpace(stamp) == "" {
		return false
	}
	deadline, err := time.Parse(time.RFC3339, stamp)
	if err != nil {
		return false
	}
	return now.After(deadline)
}

func discard(paths ...string) {
	for _, path := range paths {
		_ = os.Remove(path)
	}
}

// NewestBackup returns the most recent dump in dir, so an operator restore can
// default to the one the nightly timer wrote last.
func NewestBackup(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	newest := ""
	var newestTime time.Time
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		switch {
		case strings.HasSuffix(name, ".gz"),
			strings.HasSuffix(name, ".sqlite"),
			strings.HasSuffix(name, ".db"):
		default:
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if newest == "" || info.ModTime().After(newestTime) {
			newest, newestTime = name, info.ModTime()
		}
	}
	if newest == "" {
		return "", fmt.Errorf("no backup in %s", dir)
	}
	return filepath.Join(dir, newest), nil
}
