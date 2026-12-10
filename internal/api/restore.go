package api

import (
	"compress/gzip"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Restore is the one operation that cannot finish inside the process: SQLite
// cannot swap its own file, and the service cannot replace itself. So this stages
// a validated copy, writes a marker, and lets the unit's ExecStartPre hook swap it
// on the next start. The endpoint says exactly that instead of pretending.

const restoreMarkerName = "restore-pending.json"
const restoreStagedName = "restore-staging.db"

type restoreMarker struct {
	Backup      string `json:"backup"`
	Staged      string `json:"staged"`
	RequestedAt string `json:"requestedAt"`
	RequestedBy string `json:"requestedBy"`
	// ExpiresAt bounds how long the marker may sit armed. Without it a staged
	// restore would apply at whatever unrelated restart came next, days later.
	ExpiresAt string `json:"expiresAt"`
}

// w5RestoreWindow is how long a staged restore stays armed.
const w5RestoreWindow = 30 * time.Minute

func (h *Handler) restoreMarkerPath() string {
	return filepath.Join(h.backupDataDir(), restoreMarkerName)
}

func (h *Handler) backupDataDir() string {
	if h.cfg != nil && strings.TrimSpace(h.cfg.DataDir) != "" {
		return h.cfg.DataDir
	}
	return "."
}

// w5NewestBackup returns the most recent dump in the backup directory.
func (h *Handler) w5NewestBackup() (string, os.FileInfo, error) {
	entries, err := os.ReadDir(h.backupDir())
	if err != nil {
		return "", nil, err
	}
	type candidate struct {
		info os.FileInfo
		name string
	}
	found := make([]candidate, 0, 8)
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".gz") && !strings.HasSuffix(name, ".sqlite") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		found = append(found, candidate{info: info, name: name})
	}
	if len(found) == 0 {
		return "", nil, os.ErrNotExist
	}
	sort.Slice(found, func(i, j int) bool { return found[i].info.ModTime().After(found[j].info.ModTime()) })
	return found[0].name, found[0].info, nil
}

// w5StageBackup decompresses one dump into the staging path and proves it is a
// SQLite database with the tables a restore is expected to bring. Streaming keeps
// a 128 MiB dump off the heap.
func (h *Handler) w5StageBackup(name string) (string, error) {
	source, err := os.Open(filepath.Join(h.backupDir(), name))
	if err != nil {
		return "", err
	}
	defer source.Close()
	staged := filepath.Join(h.backupDataDir(), restoreStagedName)
	target, err := os.OpenFile(staged, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	var reader io.Reader = source
	if strings.HasSuffix(name, ".gz") {
		gz, err := gzip.NewReader(source)
		if err != nil {
			target.Close()
			_ = os.Remove(staged)
			return "", fmt.Errorf("not a gzip file: %w", err)
		}
		defer gz.Close()
		reader = gz
	}
	if _, err := io.Copy(target, reader); err != nil {
		target.Close()
		_ = os.Remove(staged)
		return "", fmt.Errorf("could not decompress the backup: %w", err)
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

	db, err := sql.Open("sqlite", "file:"+staged+"?mode=ro")
	if err != nil {
		_ = os.Remove(staged)
		return "", fmt.Errorf("could not open the staged database: %w", err)
	}
	defer db.Close()
	var check string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&check); err != nil || !strings.EqualFold(check, "ok") {
		_ = os.Remove(staged)
		return "", fmt.Errorf("backup failed its integrity check: %s", check)
	}
	var tables int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master
		WHERE type = 'table' AND name IN ('assets', 'users')`).Scan(&tables); err != nil || tables != 2 {
		_ = os.Remove(staged)
		return "", errors.New("backup does not look like a piclite database")
	}
	return staged, nil
}

func (h *Handler) handleStartRestore(w http.ResponseWriter, r *http.Request) {
	auth := h.requireAdmin(w, r)
	if auth == nil {
		return
	}
	// Immich requires maintenance mode, and so do we: a restore while the app is
	// syncing is how a half-written database happens.
	active := false
	if raw, err := h.st.GetMeta(maintenanceMetaKey); err == nil {
		active = strings.TrimSpace(raw) == "1"
	}
	if !active {
		writeError(w, http.StatusConflict, "maintenance mode must be enabled before a restore")
		return
	}
	if _, err := os.Stat(h.restoreMarkerPath()); err == nil {
		writeError(w, http.StatusConflict, "a restore is already staged; restart the service to apply it")
		return
	}
	name, _, err := h.w5NewestBackup()
	if err != nil {
		writeError(w, http.StatusNotFound, "no backup to restore")
		return
	}
	staged, err := h.w5StageBackup(name)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	now := time.Now().UTC()
	marker := restoreMarker{
		Backup:      name,
		Staged:      staged,
		RequestedAt: now.Format(time.RFC3339),
		RequestedBy: auth.User.ID,
		ExpiresAt:   now.Add(w5RestoreWindow).Format("2006-01-02T15:04:05Z"),
	}
	encoded, err := json.Marshal(marker)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not record the restore")
		return
	}
	if err := os.WriteFile(h.restoreMarkerPath(), encoded, 0o600); err != nil {
		writeError(w, http.StatusInternalServerError, "could not record the restore")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"backup":          name,
		"staged":          staged,
		"restartRequired": true,
		"expiresAt":       marker.ExpiresAt,
		"message":         "restart piclite to swap in the staged database; the previous one is kept as restore-backup-<timestamp>.db",
	})
}
