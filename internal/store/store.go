// Package store implements PicLite's SQLite persistence layer.
//
// The store runs SQLite in WAL mode on a single pooled connection
// (db.SetMaxOpenConns(1)) to keep the resident footprint tiny on the small
// always-on VM that hosts it. Because there is exactly one connection, a
// *sql.Rows
// still open holds the only connection: any follow-up query issued before
// rows.Close() deadlocks the whole process. Every list function in this
// package therefore collects its rows into a slice, closes the rows
// explicitly, and only then runs follow-up queries.
package store

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var (
	// ErrNotFound is returned when a requested record does not exist.
	ErrNotFound = errors.New("not found")
	// ErrAuthFailed is returned when credentials cannot be verified.
	ErrAuthFailed = errors.New("invalid credentials")
)

// timeLayout is fixed width UTC so stored timestamps compare lexicographically.
const timeLayout = "2006-01-02T15:04:05.000000000Z"

// Store is a SQLite-backed PicLite database handle.
type Store struct {
	db         *sql.DB
	path       string
	bulkImport bool
}

// SetForeignKeys toggles SQLite foreign-key enforcement and bulk-import mode.
// Used by the streaming PostgreSQL importer where pg_dump exports tables in
// alphabetical order (album/asset/asset_face before user/person).
func (s *Store) SetForeignKeys(enabled bool) error {
	s.bulkImport = !enabled
	if enabled {
		if _, err := s.db.Exec("PRAGMA synchronous = NORMAL"); err != nil {
			return fmt.Errorf("store: synchronous NORMAL: %w", err)
		}
		if _, err := s.db.Exec("PRAGMA foreign_keys = ON"); err != nil {
			return fmt.Errorf("store: foreign_keys ON: %w", err)
		}
		return nil
	}
	if _, err := s.db.Exec("PRAGMA foreign_keys = OFF"); err != nil {
		return fmt.Errorf("store: foreign_keys OFF: %w", err)
	}
	if _, err := s.db.Exec("PRAGMA synchronous = OFF"); err != nil {
		return fmt.Errorf("store: synchronous OFF: %w", err)
	}
	return nil
}

// FinalizeImport backfills missing owners/dimensions from imported tables,
// removes any orphan links from skipped rows, rebuilds the FTS5 index once,
// and re-enables foreign keys and NORMAL sync.
func (s *Store) FinalizeImport() error {
	var defaultOwner string
	_ = s.db.QueryRow(`SELECT id FROM users WHERE deleted_at IS NULL ORDER BY is_admin DESC, created_at ASC LIMIT 1`).Scan(&defaultOwner)
	if defaultOwner != "" {
		_, _ = s.db.Exec(`UPDATE assets SET owner_id = ? WHERE owner_id = '' OR owner_id NOT IN (SELECT id FROM users)`, defaultOwner)
		_, _ = s.db.Exec(`UPDATE albums SET owner_id = ? WHERE owner_id = '' OR owner_id NOT IN (SELECT id FROM users)`, defaultOwner)
		_, _ = s.db.Exec(`UPDATE people SET owner_id = ? WHERE owner_id = '' OR owner_id NOT IN (SELECT id FROM users)`, defaultOwner)
		_, _ = s.db.Exec(`UPDATE asset_faces SET owner_id = ? WHERE owner_id = '' OR owner_id NOT IN (SELECT id FROM users)`, defaultOwner)
	}
	// Backfill asset dimensions and file sizes from asset_exif where missing.
	_, _ = s.db.Exec(`UPDATE assets SET
		width = COALESCE(width, (SELECT exif_image_width FROM asset_exif e WHERE e.asset_id = assets.id)),
		height = COALESCE(height, (SELECT exif_image_height FROM asset_exif e WHERE e.asset_id = assets.id)),
		size_bytes = CASE WHEN size_bytes <= 0 THEN COALESCE((SELECT file_size_in_byte FROM asset_exif e WHERE e.asset_id = assets.id), 0) ELSE size_bytes END`)
	// Ensure every album has an album_users owner row for Immich v3.4.2 sync.
	_, _ = s.db.Exec(`INSERT OR IGNORE INTO album_users (album_id, user_id, role, created_at, updated_at, update_id)
		SELECT id, owner_id, 'owner', created_at, updated_at, update_id FROM albums WHERE owner_id != ''`)
	// Drop dangling join rows that could fail FK constraints after re-enabling.
	_, _ = s.db.Exec(`DELETE FROM asset_exif WHERE asset_id NOT IN (SELECT id FROM assets)`)
	_, _ = s.db.Exec(`DELETE FROM album_assets WHERE album_id NOT IN (SELECT id FROM albums) OR asset_id NOT IN (SELECT id FROM assets)`)
	_, _ = s.db.Exec(`DELETE FROM album_users WHERE album_id NOT IN (SELECT id FROM albums) OR user_id NOT IN (SELECT id FROM users)`)
	_, _ = s.db.Exec(`DELETE FROM asset_faces WHERE asset_id NOT IN (SELECT id FROM assets)`)
	_, _ = s.db.Exec(`UPDATE asset_faces SET person_id = NULL WHERE person_id IS NOT NULL AND person_id NOT IN (SELECT id FROM people)`)
	_, _ = s.db.Exec(`UPDATE albums SET thumbnail_asset_id = NULL WHERE thumbnail_asset_id IS NOT NULL AND thumbnail_asset_id NOT IN (SELECT id FROM assets)`)
	// Rebuild FTS5 index in one pass.
	tx, err := s.db.Begin()
	if err == nil {
		_, _ = tx.Exec(`DELETE FROM assets_fts`)
		_, _ = tx.Exec(`INSERT INTO assets_fts (asset_id, text)
			SELECT a.id, trim(
				COALESCE(a.original_file_name,'') || ' ' ||
				COALESCE(a.original_mime_type,'') || ' ' ||
				COALESCE(a.type,'') || ' ' ||
				COALESCE(e.description,'') || ' ' ||
				COALESCE(e.city,'') || ' ' ||
				COALESCE(e.state,'') || ' ' ||
				COALESCE(e.country,'') || ' ' ||
				COALESCE(e.make,'') || ' ' ||
				COALESCE(e.model,'') || ' ' ||
				COALESCE(e.lens_model,'')
			)
			FROM assets a LEFT JOIN asset_exif e ON e.asset_id = a.id`)
		_ = tx.Commit()
	}
	return s.SetForeignKeys(true)
}

// Open opens (creating if needed) the SQLite database at dbPath, applies the
// connection budget and PRAGMAs, and runs the idempotent schema migration.
func Open(dbPath string) (*Store, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("store: empty database path")
	}
	if dbPath != ":memory:" && !strings.HasPrefix(dbPath, "file:") {
		if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("store: create data dir: %w", err)
			}
		}
	}
	dsn, err := dsnFor(dbPath)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: ping sqlite: %w", err)
	}
	s := &Store{db: db, path: dbPath}
	if err := s.applyPragmas(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// dsnFor builds a file: URI carrying the PRAGMAs so every new connection gets
// them, not just the first one. The pragma text is deliberately left literal:
// modernc.org/sqlite splits the query string itself.
func dsnFor(dbPath string) (string, error) {
	if dbPath == ":memory:" || strings.HasPrefix(dbPath, "file:") {
		return dbPath, nil
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return "", fmt.Errorf("store: resolve db path: %w", err)
	}
	escaped := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23", " ", "%20").Replace(abs)
	pragmas := []string{
		"_pragma=busy_timeout(5000)",
		"_pragma=journal_mode(WAL)",
		"_pragma=synchronous(NORMAL)",
		"_pragma=foreign_keys(1)",
		"_pragma=cache_size(-4000)",
	}
	return "file:" + escaped + "?" + strings.Join(pragmas, "&"), nil
}

func (s *Store) applyPragmas() error {
	for _, p := range []string{
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = NORMAL",
		"PRAGMA foreign_keys = ON",
		"PRAGMA busy_timeout = 5000",
		"PRAGMA cache_size = -4000",
	} {
		rows, err := s.db.Query(p)
		if err != nil {
			return fmt.Errorf("store: %s: %w", p, err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("store: %s: %w", p, err)
		}
	}
	return nil
}

// schemaStatements is executed in order on every Open. Each statement is
// idempotent so older databases are widened in place.
var schemaStatements = []string{
	`CREATE TABLE IF NOT EXISTS meta (
		"key"   TEXT PRIMARY KEY,
		value   TEXT NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS users (
		id                   TEXT PRIMARY KEY,
		email                TEXT NOT NULL,
		name                 TEXT NOT NULL DEFAULT '',
		password_hash        TEXT NOT NULL DEFAULT '',
		is_admin             INTEGER NOT NULL DEFAULT 0,
		storage_label        TEXT NOT NULL DEFAULT '',
		avatar_color         TEXT NOT NULL DEFAULT '',
		has_profile_image    INTEGER NOT NULL DEFAULT 0,
		profile_image_path   TEXT NOT NULL DEFAULT '',
		profile_changed_at   TEXT NOT NULL DEFAULT '',
		quota_size_in_bytes  INTEGER,
		should_change_password INTEGER NOT NULL DEFAULT 0,
		deleted_at           TEXT,
		created_at           TEXT NOT NULL,
		updated_at           TEXT NOT NULL,
		update_id            TEXT NOT NULL
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_email ON users(email)`,
	`CREATE INDEX IF NOT EXISTS idx_users_update_id ON users(update_id)`,
	`CREATE TABLE IF NOT EXISTS sessions (
		id              TEXT PRIMARY KEY,
		user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		token_hash      TEXT NOT NULL,
		device_type     TEXT NOT NULL DEFAULT '',
		device_os       TEXT NOT NULL DEFAULT '',
		app_version     TEXT NOT NULL DEFAULT '',
		is_pending_sync INTEGER NOT NULL DEFAULT 0,
		created_at      TEXT NOT NULL,
		updated_at      TEXT NOT NULL
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_sessions_token_hash ON sessions(token_hash)`,
	`CREATE INDEX IF NOT EXISTS idx_sessions_user ON sessions(user_id)`,
	`CREATE TABLE IF NOT EXISTS api_keys (
		id          TEXT PRIMARY KEY,
		user_id     TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name        TEXT NOT NULL DEFAULT '',
		key_hash    TEXT NOT NULL,
		permissions TEXT NOT NULL DEFAULT '[]',
		created_at  TEXT NOT NULL,
		updated_at  TEXT NOT NULL
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_api_keys_hash ON api_keys(key_hash)`,
	`CREATE INDEX IF NOT EXISTS idx_api_keys_user ON api_keys(user_id)`,
	`CREATE TABLE IF NOT EXISTS assets (
		id                  TEXT PRIMARY KEY,
		owner_id            TEXT NOT NULL,
		device_asset_id     TEXT NOT NULL DEFAULT '',
		device_id           TEXT NOT NULL DEFAULT '',
		type                TEXT NOT NULL DEFAULT 'IMAGE',
		original_path       TEXT NOT NULL DEFAULT '',
		encoded_video_path  TEXT NOT NULL DEFAULT '',
		original_file_name  TEXT NOT NULL DEFAULT '',
		original_mime_type  TEXT NOT NULL DEFAULT '',
		checksum            TEXT NOT NULL DEFAULT '',
		thumbhash           TEXT NOT NULL DEFAULT '',
		file_created_at     TEXT NOT NULL DEFAULT '',
		file_modified_at    TEXT NOT NULL DEFAULT '',
		local_date_time     TEXT NOT NULL DEFAULT '',
		duration_ms         INTEGER,
		width               INTEGER,
		height              INTEGER,
		size_bytes          INTEGER NOT NULL DEFAULT 0,
		is_favorite         INTEGER NOT NULL DEFAULT 0,
		is_external         INTEGER NOT NULL DEFAULT 0,
		is_offline          INTEGER NOT NULL DEFAULT 0,
		is_edited           INTEGER NOT NULL DEFAULT 0,
		visibility          TEXT NOT NULL DEFAULT 'timeline',
		live_photo_video_id TEXT,
		stack_id            TEXT,
		library_id          TEXT,
		deleted_at          TEXT,
		created_at          TEXT NOT NULL,
		updated_at          TEXT NOT NULL,
		update_id           TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_owner ON assets(owner_id, file_created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_owner_update ON assets(owner_id, update_id)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_checksum ON assets(owner_id, checksum)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_device ON assets(owner_id, device_id)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_assets_original_path ON assets(original_path) WHERE original_path <> ''`,
	`CREATE TABLE IF NOT EXISTS asset_exif (
		asset_id            TEXT PRIMARY KEY REFERENCES assets(id) ON DELETE CASCADE,
		description         TEXT NOT NULL DEFAULT '',
		exif_image_width    INTEGER,
		exif_image_height   INTEGER,
		file_size_in_byte   INTEGER,
		orientation         TEXT NOT NULL DEFAULT '',
		date_time_original  TEXT,
		modify_date         TEXT,
		time_zone           TEXT NOT NULL DEFAULT '',
		latitude            REAL,
		longitude           REAL,
		projection_type     TEXT NOT NULL DEFAULT '',
		city                TEXT NOT NULL DEFAULT '',
		state               TEXT NOT NULL DEFAULT '',
		country             TEXT NOT NULL DEFAULT '',
		make                TEXT NOT NULL DEFAULT '',
		model               TEXT NOT NULL DEFAULT '',
		lens_model          TEXT NOT NULL DEFAULT '',
		f_number            REAL,
		focal_length        REAL,
		iso                 INTEGER,
		exposure_time       TEXT NOT NULL DEFAULT '',
		profile_description TEXT NOT NULL DEFAULT '',
		rating              INTEGER,
		fps                 REAL,
		updated_at          TEXT NOT NULL,
		update_id           TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_asset_exif_update ON asset_exif(update_id)`,
	`CREATE INDEX IF NOT EXISTS idx_asset_exif_city ON asset_exif(city)`,
	`CREATE INDEX IF NOT EXISTS idx_asset_exif_country ON asset_exif(country)`,
	`CREATE TABLE IF NOT EXISTS albums (
		id                  TEXT PRIMARY KEY,
		owner_id            TEXT NOT NULL,
		name                TEXT NOT NULL DEFAULT '',
		description         TEXT NOT NULL DEFAULT '',
		thumbnail_asset_id  TEXT,
		is_activity_enabled INTEGER NOT NULL DEFAULT 1,
		sort_order          TEXT NOT NULL DEFAULT 'desc',
		deleted_at          TEXT,
		created_at          TEXT NOT NULL,
		updated_at          TEXT NOT NULL,
		update_id           TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_albums_owner ON albums(owner_id, created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_albums_update ON albums(update_id)`,
	`CREATE TABLE IF NOT EXISTS album_users (
		album_id   TEXT NOT NULL REFERENCES albums(id) ON DELETE CASCADE,
		user_id    TEXT NOT NULL,
		role       TEXT NOT NULL DEFAULT 'viewer',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		update_id  TEXT NOT NULL,
		PRIMARY KEY (album_id, user_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_album_users_user ON album_users(user_id)`,
	`CREATE INDEX IF NOT EXISTS idx_album_users_update ON album_users(update_id)`,
	`CREATE TABLE IF NOT EXISTS album_assets (
		album_id   TEXT NOT NULL REFERENCES albums(id) ON DELETE CASCADE,
		asset_id   TEXT NOT NULL REFERENCES assets(id) ON DELETE CASCADE,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		update_id  TEXT NOT NULL,
		PRIMARY KEY (album_id, asset_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_album_assets_asset ON album_assets(asset_id)`,
	`CREATE INDEX IF NOT EXISTS idx_album_assets_update ON album_assets(update_id)`,
	`CREATE TABLE IF NOT EXISTS people (
		id            TEXT PRIMARY KEY,
		owner_id      TEXT NOT NULL,
		name          TEXT NOT NULL DEFAULT '',
		birth_date    TEXT,
		is_hidden     INTEGER NOT NULL DEFAULT 0,
		is_favorite   INTEGER NOT NULL DEFAULT 0,
		color         TEXT NOT NULL DEFAULT '',
		face_asset_id TEXT,
		created_at    TEXT NOT NULL,
		updated_at    TEXT NOT NULL,
		update_id     TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_people_owner ON people(owner_id)`,
	`CREATE INDEX IF NOT EXISTS idx_people_update ON people(update_id)`,
	`CREATE TABLE IF NOT EXISTS asset_faces (
		id              TEXT PRIMARY KEY,
		asset_id        TEXT NOT NULL REFERENCES assets(id) ON DELETE CASCADE,
		person_id       TEXT,
		owner_id        TEXT NOT NULL,
		image_width     INTEGER NOT NULL DEFAULT 0,
		image_height    INTEGER NOT NULL DEFAULT 0,
		bounding_box_x1 INTEGER NOT NULL DEFAULT 0,
		bounding_box_y1 INTEGER NOT NULL DEFAULT 0,
		bounding_box_x2 INTEGER NOT NULL DEFAULT 0,
		bounding_box_y2 INTEGER NOT NULL DEFAULT 0,
		source_type     TEXT NOT NULL DEFAULT '',
		is_visible      INTEGER NOT NULL DEFAULT 1,
		deleted_at      TEXT,
		updated_at      TEXT NOT NULL,
		update_id       TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_asset_faces_asset ON asset_faces(asset_id)`,
	`CREATE INDEX IF NOT EXISTS idx_asset_faces_person ON asset_faces(person_id)`,
	`CREATE INDEX IF NOT EXISTS idx_asset_faces_update ON asset_faces(update_id)`,
	`CREATE TABLE IF NOT EXISTS shared_links (
		id             TEXT PRIMARY KEY,
		"key"          TEXT NOT NULL,
		user_id        TEXT NOT NULL,
		type           TEXT NOT NULL DEFAULT 'INDIVIDUAL',
		album_id       TEXT,
		description    TEXT NOT NULL DEFAULT '',
		password       TEXT NOT NULL DEFAULT '',
		expires_at     TEXT,
		allow_upload   INTEGER NOT NULL DEFAULT 0,
		allow_download INTEGER NOT NULL DEFAULT 1,
		show_metadata  INTEGER NOT NULL DEFAULT 1,
		created_at     TEXT NOT NULL
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_shared_links_key ON shared_links("key")`,
	`CREATE INDEX IF NOT EXISTS idx_shared_links_user ON shared_links(user_id)`,
	`CREATE TABLE IF NOT EXISTS shared_link_assets (
		shared_link_id TEXT NOT NULL REFERENCES shared_links(id) ON DELETE CASCADE,
		asset_id       TEXT NOT NULL,
		PRIMARY KEY (shared_link_id, asset_id)
	)`,
	`CREATE TABLE IF NOT EXISTS sync_checkpoints (
		session_id TEXT NOT NULL,
		type       TEXT NOT NULL,
		ack        TEXT NOT NULL DEFAULT '',
		updated_at TEXT NOT NULL,
		PRIMARY KEY (session_id, type)
	)`,
	`CREATE TABLE IF NOT EXISTS sync_deletes (
		entity_type TEXT NOT NULL,
		entity_id   TEXT NOT NULL,
		parent_id   TEXT NOT NULL DEFAULT '',
		owner_id    TEXT NOT NULL DEFAULT '',
		deleted_at  TEXT NOT NULL,
		update_id   TEXT NOT NULL,
		PRIMARY KEY (entity_type, entity_id, parent_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_sync_deletes_owner ON sync_deletes(owner_id, entity_type, update_id)`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS assets_fts USING fts5(asset_id UNINDEXED, text, tokenize='unicode61 remove_diacritics 2')`,
}

func (s *Store) migrate() error {
	for _, stmt := range schemaStatements {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("store: migrate: %w", err)
		}
	}
	return nil
}

// Close releases the database connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// GetMeta returns a metadata value, or ErrNotFound.
func (s *Store) GetMeta(key string) (string, error) {
	var v string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE "key" = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: get meta %q: %w", key, err)
	}
	return v, nil
}

// SetMeta inserts or replaces a metadata value.
func (s *Store) SetMeta(key, val string) error {
	if key == "" {
		return errors.New("store: empty meta key")
	}
	_, err := s.db.Exec(`INSERT INTO meta("key", value) VALUES(?, ?)
		ON CONFLICT("key") DO UPDATE SET value = excluded.value`, key, val)
	if err != nil {
		return fmt.Errorf("store: set meta %q: %w", key, err)
	}
	return nil
}

// SnapshotGzipBytes produces a consistent gzip-compressed SQLite snapshot via
// VACUUM INTO, suitable for streaming to WebDAV backup storage.
func (s *Store) SnapshotGzipBytes() ([]byte, error) {
	dir := filepath.Dir(s.path)
	if s.path == ":memory:" || strings.HasPrefix(s.path, "file:") || dir == "" || dir == "." {
		dir = os.TempDir()
	}
	f, err := os.CreateTemp(dir, ".piclite-snapshot-*.db")
	if err != nil {
		return nil, fmt.Errorf("store: snapshot temp file: %w", err)
	}
	tmp := f.Name()
	if cerr := f.Close(); cerr != nil {
		os.Remove(tmp)
		return nil, fmt.Errorf("store: snapshot temp file: %w", cerr)
	}
	// VACUUM INTO requires that the destination does not exist yet.
	if err := os.Remove(tmp); err != nil {
		return nil, fmt.Errorf("store: snapshot temp file: %w", err)
	}
	defer os.Remove(tmp)

	quoted := "'" + strings.ReplaceAll(tmp, "'", "''") + "'"
	if _, err := s.db.Exec(`VACUUM INTO ` + quoted); err != nil {
		return nil, fmt.Errorf("store: vacuum into: %w", err)
	}
	snap, err := os.Open(tmp)
	if err != nil {
		return nil, fmt.Errorf("store: open snapshot: %w", err)
	}
	defer snap.Close()

	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return nil, fmt.Errorf("store: gzip snapshot: %w", err)
	}
	if _, err := io.Copy(zw, snap); err != nil {
		zw.Close()
		return nil, fmt.Errorf("store: gzip snapshot: %w", err)
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("store: gzip snapshot: %w", err)
	}
	return buf.Bytes(), nil
}

// GetStats summarises the library. An empty ownerID covers every user.
func (s *Store) GetStats(ownerID string) (Stats, error) {
	var st Stats
	assetFilter := ""
	args := []any{}
	if ownerID != "" {
		assetFilter = " AND owner_id = ?"
		args = append(args, ownerID)
	}
	err := s.db.QueryRow(`SELECT
			COALESCE(SUM(CASE WHEN type = 'IMAGE' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type = 'VIDEO' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type = 'IMAGE' THEN size_bytes ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type = 'VIDEO' THEN size_bytes ELSE 0 END), 0)
		FROM assets WHERE deleted_at IS NULL`+assetFilter, args...).
		Scan(&st.Photos, &st.Videos, &st.PhotoBytes, &st.VideoBytes)
	if err != nil {
		return Stats{}, fmt.Errorf("store: stats assets: %w", err)
	}
	st.UsageBytes = st.PhotoBytes + st.VideoBytes

	albumFilter := ""
	albumArgs := []any{}
	if ownerID != "" {
		albumFilter = " AND owner_id = ?"
		albumArgs = append(albumArgs, ownerID)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM albums WHERE deleted_at IS NULL`+albumFilter, albumArgs...).
		Scan(&st.Albums); err != nil {
		return Stats{}, fmt.Errorf("store: stats albums: %w", err)
	}
	peopleFilter := ""
	peopleArgs := []any{}
	if ownerID != "" {
		peopleFilter = " AND owner_id = ?"
		peopleArgs = append(peopleArgs, ownerID)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM people WHERE 1 = 1`+peopleFilter, peopleArgs...).
		Scan(&st.People); err != nil {
		return Stats{}, fmt.Errorf("store: stats people: %w", err)
	}
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM users WHERE deleted_at IS NULL`).
		Scan(&st.Users); err != nil {
		return Stats{}, fmt.Errorf("store: stats users: %w", err)
	}
	return st, nil
}

// GetUserUsage returns the non-trashed photo/video counts and byte totals of a
// single user.
func (s *Store) GetUserUsage(userID string) (photos, videos, photoBytes, videoBytes int64, err error) {
	err = s.db.QueryRow(`SELECT
			COALESCE(SUM(CASE WHEN type = 'IMAGE' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type = 'VIDEO' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type = 'IMAGE' THEN size_bytes ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type = 'VIDEO' THEN size_bytes ELSE 0 END), 0)
		FROM assets WHERE owner_id = ? AND deleted_at IS NULL`, userID).
		Scan(&photos, &videos, &photoBytes, &videoBytes)
	if err != nil {
		return 0, 0, 0, 0, fmt.Errorf("store: user usage: %w", err)
	}
	return photos, videos, photoBytes, videoBytes, nil
}

// ---------------------------------------------------------------------------
// shared helpers
// ---------------------------------------------------------------------------

func ts(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(timeLayout)
}

func tsPtr(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return t.UTC().Format(timeLayout)
}

func parseTime(v string) (time.Time, error) {
	if v == "" {
		return time.Time{}, nil
	}
	if t, err := time.Parse(timeLayout, v); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("store: parse time %q: %w", v, err)
	}
	return t.UTC(), nil
}

func nullTime(ns sql.NullString) (*time.Time, error) {
	if !ns.Valid || ns.String == "" {
		return nil, nil
	}
	t, err := parseTime(ns.String)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func strPtr(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func nullStr(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullIntPtr(p *int) any {
	if p == nil {
		return nil
	}
	return int64(*p)
}

func nullInt64Ptr(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nullFloatPtr(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func i2b(i int) bool { return i != 0 }

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func stringArgs(vals []string) []any {
	out := make([]any, len(vals))
	for i, v := range vals {
		out[i] = v
	}
	return out
}

func withPrefix(prefix string, cols []string) string {
	parts := make([]string, len(cols))
	for i, c := range cols {
		parts[i] = prefix + c
	}
	return strings.Join(parts, ", ")
}

func orderDirection(order string) string {
	if strings.EqualFold(order, "asc") {
		return "ASC"
	}
	return "DESC"
}

// randomToken returns n random bytes encoded as unpadded base64url.
func randomToken(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("store: random token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// sha256Hex hashes bearer tokens before they touch disk. Raw tokens are never
// stored.
func sha256Hex(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}
