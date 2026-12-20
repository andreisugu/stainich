// Package store implements Stainich's SQLite persistence layer.
//
// Writes go through a single pooled connection (db.SetMaxOpenConns(1)) so
// SQLite keeps exactly one writer; reads use a small bounded pool
// (readPoolSize connections) opened on the same file. WAL lets those readers
// run beside the writer, so a long read such as the scanner's 220k-row path map
// load cannot starve the HTTP API and cannot delay writes.
//
// A *sql.Rows held on the writer still owns that connection: any follow-up
// write issued before rows.Close() would wait forever. Every list function in
// this package therefore collects its rows into a slice, closes the rows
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
	"strconv"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// monthCountsMarker records that asset_month_counts matches the assets table.
const monthCountsMarker = "asset_month_counts_v1"

// usageCountsMarker records that asset_usage_counts matches the assets table.
const usageCountsMarker = "asset_usage_counts_v1"

// cityCountsMarker records that asset_city_counts matches asset_exif ⋈ assets.
const cityCountsMarker = "asset_city_counts_v1"

// cityCountsRebuildSQL refills asset_city_counts from the two tables it
// aggregates in one pass.
//
// Only about 6% of a library carries a city, so the join is driven from the few
// thousand non-empty city rows rather than from the 221k assets, and the result
// is one row per place instead of one per photo.
const cityCountsRebuildSQL = `INSERT INTO asset_city_counts
		(owner_id, visibility, trashed, city, state, country, count)
	SELECT a.owner_id, a.visibility,
		CASE WHEN a.deleted_at IS NULL THEN 0 ELSE 1 END,
		e.city, e.state, e.country, COUNT(*)
	FROM asset_exif e CROSS JOIN assets a ON a.id = e.asset_id
	WHERE e.city <> ''
	GROUP BY a.owner_id, a.visibility,
		CASE WHEN a.deleted_at IS NULL THEN 0 ELSE 1 END, e.city, e.state, e.country`

// folderCountsMarker records that assets.folder_path and asset_folder_counts
// match the assets table.
const folderCountsMarker = "asset_folder_counts_v1"

// extraUpdateIDsMarker records that the tables which only gained an update_id
// for Sync Stream v2 have a non-empty value on every row that predates it.
const extraUpdateIDsMarker = "sync_extra_update_ids_v1"

// usageCountsRebuildSQL refills asset_usage_counts from assets in one pass.
//
// The table is an aggregate, not a cache with a TTL: a full rebuild is what makes
// it exact after anything that bypasses the triggers, such as the SQL importer,
// and it is cheap because the result has one row per (owner, visibility, trashed,
// type) — a handful, not the library.
const usageCountsRebuildSQL = `INSERT INTO asset_usage_counts
		(owner_id, visibility, trashed, type, count, bytes)
	SELECT owner_id, visibility,
		CASE WHEN deleted_at IS NULL THEN 0 ELSE 1 END,
		type, COUNT(*), COALESCE(SUM(size_bytes), 0)
	FROM assets
	GROUP BY owner_id, visibility,
		CASE WHEN deleted_at IS NULL THEN 0 ELSE 1 END, type`

// ftsRowidMarker records that assets_fts is keyed by assets.rowid, the layout
// every reindex and delete relies on. A database written before that is realigned
// once, on open.
const ftsRowidMarker = "assets_fts_rowid_v1"

// ftsRebuildSQL refills the search index from the asset tables in one pass.
//
// It fills the rowid explicitly: assets_fts.asset_id is UNINDEXED, so nothing can
// look a row up by asset, while FTS5 does index rowid. Every column the index is
// meant to hold is here, including the EXIF profile description and the OCR text
// — a rebuild that dropped a column lost that text from search silently.
const ftsRebuildSQL = `INSERT INTO assets_fts (rowid, asset_id, text)
	SELECT a.rowid, a.id, trim(
		COALESCE(a.original_file_name,'') || ' ' ||
		COALESCE(a.original_mime_type,'') || ' ' ||
		COALESCE(a.type,'') || ' ' ||
		COALESCE(e.description,'') || ' ' ||
		COALESCE(e.city,'') || ' ' ||
		COALESCE(e.state,'') || ' ' ||
		COALESCE(e.country,'') || ' ' ||
		COALESCE(e.make,'') || ' ' ||
		COALESCE(e.model,'') || ' ' ||
		COALESCE(e.lens_model,'') || ' ' ||
		COALESCE(e.profile_description,'') || ' ' ||
		COALESCE(oc.text,'')
	)
	FROM assets a
	LEFT JOIN asset_exif e ON e.asset_id = a.id
	LEFT JOIN asset_ocr oc ON oc.asset_id = a.id`

// readPoolSize bounds the reader connections that share the WAL with the single
// writer. The mobile client keeps a long sync stream open while it renders
// thumbnails, uploads assets, and refreshes /users/me; three connections let
// those queue behind each other (observed 8.5s /users/me on a 0.5s query), so
// keep enough headroom for the sync stream plus concurrent API reads.
//
// The pool is the idle memory of this process, not an abstraction: smaps measured
// 28 MiB of non-GC modernc.org/memory mappings across nine permanent SQLite
// connections (eight readers plus the writer), and a reader keeps its page cache
// for its whole life. Six readers with a 512 KiB cache each, all but two closing
// after two idle minutes, cut that without putting the sync stream behind a
// queue.
const readPoolSize = 6

var (
	// ErrNotFound is returned when a requested record does not exist.
	ErrNotFound = errors.New("not found")
	// ErrAuthFailed is returned when credentials cannot be verified.
	ErrAuthFailed = errors.New("invalid credentials")
)

// timeLayout is fixed width UTC so stored timestamps compare lexicographically.
const timeLayout = "2006-01-02T15:04:05.000000000Z"

// Store is a SQLite-backed Stainich database handle.
type Store struct {
	clipMat    *clipMatrixState // resident vector matrix, loaded on first search
	centroids  *centroidCache   // resident person centroids per owner, loaded on first face-embed job
	db         *sql.DB          // the single writer connection
	rdb        *sql.DB          // bounded read pool; == db for in-memory databases
	path       string
	bulkImport bool
	// jobMu guards jobWaiters, the per-job notification channels WaitJobResult
	// blocks on instead of re-reading the row every 50ms.
	jobMu      sync.Mutex
	jobWaiters map[string]map[chan struct{}]struct{}
	// pausedMu guards pausedNames, the in-memory copy of which queues are
	// paused. ClaimJobs and the queue stats ask on every call and the answer
	// only moves when an admin toggles a queue, so it is loaded once and
	// invalidated by SetQueuePaused instead of read from meta each time.
	pausedMu     sync.RWMutex
	pausedNames  []string
	pausedLoaded bool
}

// Path returns the database path this store was opened with. Tests use it to
// place fixtures beside the database; nothing else needs it.
func (s *Store) Path() string { return s.path }

// SQLiteDriver is the registered database/sql driver the store opens. It is a
// variable only so a test can install a counting wrapper and assert how many
// statements an endpoint issues, which is a stable guard where wall clock is
// not. Nothing in the server changes it at runtime.
var SQLiteDriver = "sqlite"

// reader returns the bounded read pool. Read-only queries must use it so a long
// listing cannot hold the writer and stall the API.
func (s *Store) reader() *sql.DB { return s.rdb }

// SetForeignKeys toggles SQLite foreign-key enforcement and bulk-import mode.
// Used by the streaming PostgreSQL importer where pg_dump exports tables in
// alphabetical order (album/asset/asset_face before user/person).
func (s *Store) SetForeignKeys(enabled bool) error {
	s.bulkImport = !enabled
	if enabled {
		if _, err := s.db.Exec("PRAGMA synchronous = FULL"); err != nil {
			return fmt.Errorf("store: synchronous FULL: %w", err)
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
// and re-enables foreign keys and FULL sync.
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
		_, delErr := tx.Exec(`DELETE FROM assets_fts`)
		_, insErr := tx.Exec(ftsRebuildSQL)
		// The marker is only true if the rebuild actually happened: claiming it
		// after a failed insert would leave the index keyed the old way for good.
		if delErr == nil && insErr == nil {
			_, _ = tx.Exec(`INSERT INTO meta("key", value) VALUES(?, '1')
				ON CONFLICT("key") DO UPDATE SET value = excluded.value`, ftsRowidMarker)
		}
		_ = tx.Commit()
	}
	// The import wrote assets before the triggers could account for them, so the
	// aggregate is rebuilt rather than trusted: every storage figure the app
	// shows comes from asset_usage_counts.
	if err := s.rebuildUsageCounts(); err != nil {
		return err
	}
	// Same argument for the place aggregate: the import wrote asset_exif rows
	// before the triggers accounted for them.
	if err := s.rebuildCityCounts(); err != nil {
		return err
	}
	// The importer writes assets as plain rows, without folder_path, so the
	// folder browser's aggregate is rebuilt from the paths just as the storage
	// totals were.
	if err := s.refreshFolderCounts(); err != nil {
		return err
	}
	// The import wrote a library's worth of rows with foreign keys off and
	// synchronous off, so the planner's statistics describe whatever the database
	// looked like before it. optimize re-analyses the tables that moved, which is
	// what keeps the first post-import page off a bad plan.
	_, _ = s.db.Exec("PRAGMA optimize")
	return s.SetForeignKeys(true)
}

// backfillFTSRowids realigns assets_fts with assets.rowid once, on the migration
// that follows this change.
//
// assets_fts.asset_id is UNINDEXED, so "DELETE FROM assets_fts WHERE asset_id = ?"
// has nothing to search on and FTS5 walks the whole content table — 221,314 rows
// and about half a second, held under the single writer, for one asset's reindex.
// FTS5 does index rowid, so the index is keyed by the asset's own rowid and each
// reindex and hard delete becomes a point lookup.
func (s *Store) backfillFTSRowids() error {
	var marker string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE "key" = ?`, ftsRowidMarker).Scan(&marker)
	if err == nil && marker == "1" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: fts rowid marker: %w", err)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: fts rowid backfill: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM assets_fts`); err != nil {
		return fmt.Errorf("store: fts rowid backfill: %w", err)
	}
	if _, err := tx.Exec(ftsRebuildSQL); err != nil {
		return fmt.Errorf("store: fts rowid backfill: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO meta("key", value) VALUES(?, '1')
		ON CONFLICT("key") DO UPDATE SET value = excluded.value`, ftsRowidMarker); err != nil {
		return fmt.Errorf("store: fts rowid marker: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: fts rowid backfill: %w", err)
	}
	return nil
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
	db, err := sql.Open(SQLiteDriver, dsn)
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
	s := &Store{db: db, path: dbPath, clipMat: &clipMatrixState{
		matrices: map[string]*clipMatrix{},
		disabled: map[string]string{},
	}, centroids: &centroidCache{owners: map[string]*centroidSet{}},
		jobWaiters: map[string]map[chan struct{}]struct{}{}}
	if err := s.applyPragmas(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.openReaders(dbPath); err != nil {
		db.Close()
		return nil, err
	}
	// The paused queue set is a handful of meta rows that every claim call and
	// every queue report asks about, and it does not change unless an admin
	// toggles a queue. Load it once here so the first request does not pay for
	// it; SetQueuePaused drops the cached answer and the next read reloads it.
	s.loadPausedNames()
	return s, nil
}

// openReaders creates the bounded read pool on the same database file. A
// private in-memory database cannot be shared between connections, so there the
// pool stays the writer handle and reads are serialised exactly as before.
func (s *Store) openReaders(dbPath string) error {
	if strings.Contains(dbPath, ":memory:") || strings.Contains(dbPath, "mode=memory") {
		s.rdb = s.db
		return nil
	}
	dsn, err := readDSN(dbPath)
	if err != nil {
		return err
	}
	rdb, err := sql.Open(SQLiteDriver, dsn)
	if err != nil {
		return fmt.Errorf("store: open sqlite reader: %w", err)
	}
	rdb.SetMaxOpenConns(readPoolSize)
	// Two idle readers, not six: the rest close after two idle minutes instead of
	// pinning their page cache for the life of the process. A connection that has
	// to be reopened costs one open() on a file already in the page cache.
	rdb.SetMaxIdleConns(2)
	rdb.SetConnMaxIdleTime(2 * time.Minute)
	rdb.SetConnMaxLifetime(0)
	if err := rdb.Ping(); err != nil {
		rdb.Close()
		return fmt.Errorf("store: ping sqlite reader: %w", err)
	}
	s.rdb = rdb
	return nil
}

// dsnFor builds a file: URI carrying the PRAGMAs so every new connection gets
// them, not just the first one. The pragma text is deliberately left literal:
// modernc.org/sqlite splits the query string itself.
func dsnFor(dbPath string) (string, error) {
	return fileDSN(dbPath, 4000, true)
}

// readDSN is the writer DSN minus everything a reader does not need, with a
// smaller page cache and query_only as a guard: a read method that accidentally
// writes fails loudly instead of quietly using the read pool.
//
// 512 KiB, not the writer's 4 MiB: a reader's cache only helps the rows one
// request touches twice, and whatever it keeps is multiplied by the pool size.
func readDSN(dbPath string) (string, error) {
	return fileDSN(dbPath, 512, false)
}

func fileDSN(dbPath string, cacheKiB int, writer bool) (string, error) {
	if dbPath == ":memory:" || strings.HasPrefix(dbPath, "file:") {
		return dbPath, nil
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return "", fmt.Errorf("store: resolve db path: %w", err)
	}
	escaped := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23", " ", "%20").Replace(abs)
	pragmas := []string{
		"_pragma=busy_timeout(30000)",
		"_pragma=cache_size(-" + strconv.Itoa(cacheKiB) + ")",
	}
	if writer {
		// Every transaction on the writer is a write transaction started with
		// BEGIN IMMEDIATE. A deferred one reads a snapshot first and then fails
		// the upgrade with SQLITE_BUSY_SNAPSHOT (517) the moment another worker
		// commits in between, and busy_timeout does not apply to that case: a
		// job completion was being lost that way while the queue looked healthy.
		// synchronous(FULL) makes every WAL commit and checkpoint fsync its
		// frames. The host's root filesystem is ext4 with commit=30, so a
		// NORMAL commit could sit in the page cache for 30s and vanish on a
		// power cut; journal_size_limit keeps the -wal file bounded at 64 MiB
		// instead of growing to hundreds of megabytes of stale frames.
		pragmas = append(pragmas,
			"_txlock=immediate",
			"_pragma=journal_mode(WAL)",
			"_pragma=synchronous(FULL)",
			"_pragma=journal_size_limit(67108864)",
			"_pragma=foreign_keys(1)",
		)
	} else {
		pragmas = append(pragmas, "_pragma=query_only(1)")
	}
	return "file:" + escaped + "?" + strings.Join(pragmas, "&"), nil
}

func (s *Store) applyPragmas() error {
	for _, p := range []string{
		"PRAGMA journal_mode = WAL",
		"PRAGMA synchronous = FULL",
		"PRAGMA journal_size_limit = 67108864",
		"PRAGMA foreign_keys = ON",
		"PRAGMA busy_timeout = 30000",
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
		pin_code_hash        TEXT,
		deleted_at           TEXT,
		created_at           TEXT NOT NULL,
		updated_at           TEXT NOT NULL,
		update_id            TEXT NOT NULL,
		oauth_id             TEXT NOT NULL DEFAULT ''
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
		is_elevated     INTEGER NOT NULL DEFAULT 0,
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
	// user_passkeys holds the WebAuthn credentials a user registered. public_key
	// is the COSE key exactly as the authenticator encoded it, so verification
	// re-parses the same bytes registration accepted instead of a re-encoding.
	`CREATE TABLE IF NOT EXISTS user_passkeys (
		id              TEXT PRIMARY KEY,
		user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name            TEXT NOT NULL DEFAULT '',
		credential_id   TEXT NOT NULL UNIQUE,
		public_key      BLOB NOT NULL,
		sign_count      INTEGER NOT NULL DEFAULT 0,
		transports      TEXT NOT NULL DEFAULT '[]',
		backup_eligible INTEGER NOT NULL DEFAULT 0,
		backup_state    INTEGER NOT NULL DEFAULT 0,
		created_at      TEXT NOT NULL,
		updated_at      TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_user_passkeys_user ON user_passkeys(user_id)`,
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
		update_id           TEXT NOT NULL,
		folder_path         TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_owner ON assets(owner_id, file_created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_owner_update ON assets(owner_id, update_id)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_update ON assets(update_id)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_owner_usage ON assets(owner_id, deleted_at, type, size_bytes)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_checksum ON assets(owner_id, checksum)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_assets_checksum_unique ON assets(owner_id, checksum) WHERE checksum != '' AND deleted_at IS NULL`,
	`CREATE INDEX IF NOT EXISTS idx_assets_owner_visibility_date ON assets(owner_id, visibility, deleted_at, file_created_at DESC, id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_owner_date_id ON assets(owner_id, file_created_at DESC, id DESC)`,
	// Unfiltered and type-filtered metadata search: the equality columns come
	// first, then the sort columns, then the one column the filter reads but the
	// page does not return. Both COUNT(*) and the ORDER BY ... LIMIT page then
	// run inside the index, so a cover query never opens a table row it does not
	// return and never builds a temp b-tree to sort.
	`CREATE INDEX IF NOT EXISTS idx_assets_owner_type_del_date_vis ON assets(owner_id, type, deleted_at, file_created_at DESC, id DESC, visibility)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_owner_del_date_vis ON assets(owner_id, deleted_at, file_created_at DESC, id DESC, visibility)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_owner_favorite_date ON assets(owner_id, is_favorite, deleted_at, file_created_at DESC, id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_device ON assets(owner_id, device_id)`,
	`DROP INDEX IF EXISTS idx_assets_timeline_bucket`,
	`CREATE INDEX IF NOT EXISTS idx_assets_timeline_month ON assets(owner_id, visibility, deleted_at, substr(file_created_at, 1, 7))`,
	// MemoriesV1 asks for one calendar day across every year. strftime() on all
	// 221k rows had no index to help it; the month-day substring is fixed width
	// ("MM-DD" at offset 6 of the UTC layout), so an expression index answers the
	// same question and carries the sort columns behind it.
	`CREATE INDEX IF NOT EXISTS idx_assets_owner_vis_del_mmdd ON assets(owner_id, visibility, deleted_at, substr(file_created_at, 6, 5), file_created_at DESC, id DESC)`,
	`CREATE INDEX IF NOT EXISTS idx_assets_path_size ON assets(original_path, size_bytes)`,
	// The map pins the geotagged slice of the library and probes assets by id; a
	// full-text search probes it the same way from its id set (30k ids for
	// "screenshot", 139k for "img"). Ownership, visibility and the date are in
	// the index, so a probe never opens a table page: without them the count
	// measured 35 s against 3 s covered, and a page 53 s against 2 s.
	`DROP INDEX IF EXISTS idx_assets_id_owner_live`,
	`CREATE INDEX IF NOT EXISTS idx_assets_id_owner_vis
		ON assets(id, owner_id, deleted_at, visibility, file_created_at)`,
	// Stacks are rare: a partial index keeps GET /stacks an index scan instead of a
	// 221k-row table scan, and it only carries rows that are actually stacked.
	`CREATE INDEX IF NOT EXISTS idx_assets_stack ON assets(owner_id, stack_id)
		WHERE stack_id IS NOT NULL AND stack_id <> ''`,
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
	// The map pins the geotagged slice of the library, about 6% of the rows. A
	// partial index on just those rows serves the whole marker query from the
	// index: coordinates, the three place columns and the asset id are all here,
	// so the map never opens a table page for either table. See GetMapMarkers.
	`CREATE INDEX IF NOT EXISTS idx_asset_exif_geo ON asset_exif(asset_id, latitude, longitude, city, state, country)
		WHERE latitude IS NOT NULL AND longitude IS NOT NULL`,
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
	// The people list pages in SQL now: the filter and the sort order are both
	// (owner, hidden, name, id), so one index serves the count and the page.
	`CREATE INDEX IF NOT EXISTS idx_people_owner_hidden_name ON people(owner_id, is_hidden, name, id)`,
	`CREATE INDEX IF NOT EXISTS idx_people_update ON people(update_id)`,
	// The sync stream reads an owner's people in update_id order, one page at a
	// time. idx_people_update cannot serve it: that index has no owner, so the
	// stream would re-read every other owner's rows before reaching this one.
	`CREATE INDEX IF NOT EXISTS idx_people_owner_update ON people(owner_id, update_id)`,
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
	`CREATE INDEX IF NOT EXISTS idx_asset_faces_asset_person ON asset_faces(asset_id, person_id, deleted_at)`,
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
		slug           TEXT,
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
	`CREATE INDEX IF NOT EXISTS idx_sync_deletes_update ON sync_deletes(update_id)`,
	// jobs is the lightweight offload queue. There is no Redis or background
	// daemon on the server: external workers claim with a short lease, report a
	// result, and Stainich applies it exactly once. Rows are tiny and bounded.
	`CREATE TABLE IF NOT EXISTS jobs (
		id          TEXT PRIMARY KEY,
		type        TEXT NOT NULL,
		asset_id    TEXT NOT NULL,
		status      TEXT NOT NULL DEFAULT 'queued',
		claimed_by  TEXT NOT NULL DEFAULT '',
		lease_id    TEXT NOT NULL DEFAULT '',
		lease_until TEXT NOT NULL DEFAULT '',
		attempts    INTEGER NOT NULL DEFAULT 0,
		payload     TEXT NOT NULL DEFAULT '',
		result      TEXT NOT NULL DEFAULT '',
		error       TEXT NOT NULL DEFAULT '',
		applied     INTEGER NOT NULL DEFAULT 0,
		created_at  TEXT NOT NULL,
		updated_at  TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_jobs_claim ON jobs(status, type, created_at)`,
	`CREATE INDEX IF NOT EXISTS idx_jobs_queued ON jobs(created_at) WHERE status = 'queued'`,
	`CREATE INDEX IF NOT EXISTS idx_jobs_expired ON jobs(lease_until) WHERE status = 'claimed'`,
	// Backfill asks "does this asset already have a pending job of this type"
	// once per candidate asset; without the asset column that question scanned
	// every queued job of the type.
	`CREATE INDEX IF NOT EXISTS idx_jobs_type_status_asset ON jobs(type, status, asset_id)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_jobs_asset ON jobs(type, asset_id)`,
	// JobDepths groups the queue by type and reads status, lease_until and
	// created_at for every row of it; JobStatus groups the same table by status.
	// This index carries all four columns, so both become covering scans with no
	// temp b-tree, and its leading type keeps the per-type filter a seek. The
	// table is tiny (60k rows on the live library), so it builds in well under a
	// second — unlike anything over assets at 221k rows.
	`CREATE INDEX IF NOT EXISTS idx_jobs_depth ON jobs(type, status, lease_until, created_at)`,
	// Face recognition data. Kept in side tables so the face DTO/upsert paths
	// (and the 109k imported faces) do not change shape.
	`CREATE TABLE IF NOT EXISTS face_embeddings (
		face_id TEXT PRIMARY KEY,
		owner_id TEXT NOT NULL,
		embedding BLOB NOT NULL,
		created_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_face_embeddings_owner ON face_embeddings(owner_id)`,
	`CREATE TABLE IF NOT EXISTS face_landmarks (
		face_id TEXT PRIMARY KEY,
		points BLOB NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS person_embeddings (
		person_id TEXT PRIMARY KEY,
		owner_id TEXT NOT NULL,
		embedding BLOB NOT NULL,
		face_count INTEGER NOT NULL DEFAULT 1,
		updated_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_person_embeddings_owner ON person_embeddings(owner_id)`,
	// Tags: one row per owned tag plus its asset links. value is the lowercased
	// name, which is what Immich treats as the unique key per owner.
	`CREATE TABLE IF NOT EXISTS tags (
		id         TEXT PRIMARY KEY,
		owner_id   TEXT NOT NULL,
		name       TEXT NOT NULL,
		value      TEXT NOT NULL,
		color      TEXT NOT NULL DEFAULT '',
		parent_id  TEXT,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		update_id  TEXT NOT NULL
	)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_tags_owner_value ON tags(owner_id, value)`,
	`CREATE TABLE IF NOT EXISTS tag_asset (
		tag_id   TEXT NOT NULL REFERENCES tags(id) ON DELETE CASCADE,
		asset_id TEXT NOT NULL REFERENCES assets(id) ON DELETE CASCADE,
		PRIMARY KEY (tag_id, asset_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_tag_asset_asset ON tag_asset(asset_id)`,
	// Partner sharing: a directed row per (owner, partner). in_timeline controls
	// whether the partner's photos appear in the owner's timeline. update_id and
	// created_at are the PartnersV1 sync cursor; older rows gain the column in
	// migrate().
	`CREATE TABLE IF NOT EXISTS partners (
		owner_id    TEXT NOT NULL,
		partner_id  TEXT NOT NULL,
		in_timeline INTEGER NOT NULL DEFAULT 1,
		created_at  TEXT NOT NULL,
		update_id   TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (owner_id, partner_id)
	)`,
	// A stack's identity lives in assets.stack_id; this table only records which
	// member the user chose as the primary. Created with the rest of the schema
	// rather than lazily, so a stack query never has to care which branch of the
	// code created it first.
	`CREATE TABLE IF NOT EXISTS stack_primary (
		stack_id         TEXT PRIMARY KEY,
		owner_id         TEXT NOT NULL,
		primary_asset_id TEXT NOT NULL
	)`,
	// Notifications are server-generated; the app only lists, marks read and
	// dismisses them.
	`CREATE TABLE IF NOT EXISTS notifications (
		id          TEXT PRIMARY KEY,
		owner_id    TEXT NOT NULL,
		level       TEXT NOT NULL DEFAULT 'info',
		type        TEXT NOT NULL DEFAULT 'info',
		title       TEXT NOT NULL DEFAULT '',
		description TEXT NOT NULL DEFAULT '',
		data        TEXT NOT NULL DEFAULT '{}',
		read_at     TEXT,
		created_at  TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_notifications_owner ON notifications(owner_id, created_at DESC)`,
	// Album activity: comments and likes, one row per event.
	`CREATE TABLE IF NOT EXISTS activities (
		id         TEXT PRIMARY KEY,
		album_id   TEXT,
		asset_id   TEXT,
		user_id    TEXT NOT NULL,
		type       TEXT NOT NULL,
		comment    TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_activities_album ON activities(album_id, created_at DESC)`,
	// OCR text (searchable through assets_fts) and CLIP embeddings for smart
	// search. Both are worker output; the server only stores and ranks.
	`CREATE TABLE IF NOT EXISTS asset_ocr (
		asset_id TEXT PRIMARY KEY,
		text TEXT NOT NULL DEFAULT '',
		lines TEXT NOT NULL DEFAULT '[]',
		updated_at TEXT NOT NULL,
		update_id TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE TABLE IF NOT EXISTS asset_embeddings (
		asset_id TEXT PRIMARY KEY,
		owner_id TEXT NOT NULL,
		embedding BLOB NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_asset_embeddings_owner ON asset_embeddings(owner_id)`,
	// Perceptual dedupe needs the 64-bit difference hash of a picture, which is
	// 8 bytes per asset and survives a resize or a re-encode. It is computed
	// from a cached 250px thumbnail, so filling it costs a decode and no network
	// read, and it is nullable by absence: an asset without a row has simply not
	// been hashed yet.
	`CREATE TABLE IF NOT EXISTS asset_hashes (
		asset_id   TEXT PRIMARY KEY REFERENCES assets(id) ON DELETE CASCADE,
		owner_id   TEXT NOT NULL,
		dhash      INTEGER NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_asset_hashes_owner ON asset_hashes(owner_id)`,
	// Groups the perceptual and checksum screens agreed on, so GET
	// /api/duplicates answers from a small table instead of re-scanning the
	// library per request. dismissed is the user's last word: a rerun must not
	// bring back a group they explicitly kept.
	`CREATE TABLE IF NOT EXISTS asset_duplicates (
		duplicate_id TEXT NOT NULL,
		owner_id     TEXT NOT NULL,
		asset_id     TEXT NOT NULL REFERENCES assets(id) ON DELETE CASCADE,
		is_suggested INTEGER NOT NULL DEFAULT 0,
		dismissed    INTEGER NOT NULL DEFAULT 0,
		created_at   TEXT NOT NULL,
		PRIMARY KEY (duplicate_id, asset_id)
	)`,
	`CREATE INDEX IF NOT EXISTS idx_asset_duplicates_owner ON asset_duplicates(owner_id, dismissed, duplicate_id)`,
	`CREATE TABLE IF NOT EXISTS clip_text_embeddings (
		query TEXT PRIMARY KEY,
		embedding BLOB NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	// Smart search cannot scan the float32 vectors: 221k assets at 512 dims is
	// 453 MB of blobs, which is seconds of I/O per query under a 192 MB cap. The
	// index keeps the same vectors quantised to 512 B, tagged with the centroid
	// they are nearest to, so a query reads clipProbeBuckets buckets instead of
	// the whole library. clip_centroid holds the centroids themselves.
	`CREATE TABLE IF NOT EXISTS clip_index (
		owner_id TEXT NOT NULL,
		bucket   INTEGER NOT NULL,
		asset_id TEXT NOT NULL,
		vector   BLOB NOT NULL,
		PRIMARY KEY (owner_id, bucket, asset_id)
	) WITHOUT ROWID`,
	// clip_graph is the navigable graph smart search walks when one exists: the
	// same quantised vectors as clip_index, one row per node, with its layer-0
	// links. Both indexes stay in place so either can answer; see clipgraph.go.
	`CREATE TABLE IF NOT EXISTS clip_graph (
		owner_id TEXT NOT NULL,
		level    INTEGER NOT NULL,
		node     INTEGER NOT NULL,
		asset_id TEXT NOT NULL,
		links    BLOB NOT NULL,
		vector   BLOB NOT NULL,
		PRIMARY KEY (owner_id, level, node)
	) WITHOUT ROWID`,
	`CREATE TABLE IF NOT EXISTS clip_centroid (
		bucket INTEGER PRIMARY KEY,
		vector BLOB NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS clip_index_state (
		id       INTEGER PRIMARY KEY CHECK (id = 1),
		dims     INTEGER NOT NULL,
		buckets  INTEGER NOT NULL,
		indexed  INTEGER NOT NULL,
		built_at TEXT NOT NULL
	)`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS assets_fts USING fts5(asset_id UNINDEXED, text, tokenize='unicode61 remove_diacritics 2')`,
	// asset_month_counts is the timeline's monthly aggregate. Keeping it in the
	// database turns the bucket query from a 220k-row index scan into a lookup of
	// a few hundred rows, which matters on a 1 vCPU host. The triggers below keep
	// it exact for every insert, update and delete, including bulk imports.
	`CREATE TABLE IF NOT EXISTS asset_month_counts (
		owner_id   TEXT NOT NULL,
		visibility TEXT NOT NULL,
		trashed    INTEGER NOT NULL,
		month      TEXT NOT NULL,
		count      INTEGER NOT NULL,
		PRIMARY KEY (owner_id, visibility, trashed, month)
	) WITHOUT ROWID`,
	`CREATE TRIGGER IF NOT EXISTS assets_month_insert AFTER INSERT ON assets
	BEGIN
		INSERT INTO asset_month_counts (owner_id, visibility, trashed, month, count)
		VALUES (new.owner_id, new.visibility,
			CASE WHEN new.deleted_at IS NULL THEN 0 ELSE 1 END,
			substr(new.file_created_at, 1, 7), 1)
		ON CONFLICT(owner_id, visibility, trashed, month)
		DO UPDATE SET count = count + 1;
	END`,
	`CREATE TRIGGER IF NOT EXISTS assets_month_delete AFTER DELETE ON assets
	BEGIN
		UPDATE asset_month_counts SET count = count - 1
		WHERE owner_id = old.owner_id AND visibility = old.visibility
		  AND trashed = CASE WHEN old.deleted_at IS NULL THEN 0 ELSE 1 END
		  AND month = substr(old.file_created_at, 1, 7);
		DELETE FROM asset_month_counts
		WHERE owner_id = old.owner_id AND visibility = old.visibility
		  AND trashed = CASE WHEN old.deleted_at IS NULL THEN 0 ELSE 1 END
		  AND month = substr(old.file_created_at, 1, 7) AND count <= 0;
	END`,
	`CREATE TRIGGER IF NOT EXISTS assets_month_update
	AFTER UPDATE OF owner_id, visibility, deleted_at, file_created_at ON assets
	WHEN old.owner_id IS NOT new.owner_id
	  OR old.visibility IS NOT new.visibility
	  OR (old.deleted_at IS NULL) <> (new.deleted_at IS NULL)
	  OR old.file_created_at IS NOT new.file_created_at
	BEGIN
		UPDATE asset_month_counts SET count = count - 1
		WHERE owner_id = old.owner_id AND visibility = old.visibility
		  AND trashed = CASE WHEN old.deleted_at IS NULL THEN 0 ELSE 1 END
		  AND month = substr(old.file_created_at, 1, 7);
		DELETE FROM asset_month_counts
		WHERE owner_id = old.owner_id AND visibility = old.visibility
		  AND trashed = CASE WHEN old.deleted_at IS NULL THEN 0 ELSE 1 END
		  AND month = substr(old.file_created_at, 1, 7) AND count <= 0;
		INSERT INTO asset_month_counts (owner_id, visibility, trashed, month, count)
		VALUES (new.owner_id, new.visibility,
			CASE WHEN new.deleted_at IS NULL THEN 0 ELSE 1 END,
			substr(new.file_created_at, 1, 7), 1)
		ON CONFLICT(owner_id, visibility, trashed, month)
		DO UPDATE SET count = count + 1;
	END`,
	// asset_usage_counts is the storage-totals aggregate: one row per owner,
	// visibility, trash state and asset type. /api/users/me and /api/server/stats
	// used to answer by scanning every asset row for its type and size — 221,315
	// index entries on the live library, 12.5 s for the first /users/me after a
	// cache miss and 2 s for a search-metadata page. The table turns that into a
	// primary-key lookup of at most six rows, and the triggers below keep it exact
	// for every insert, update and hard delete, bulk imports included.
	`CREATE TABLE IF NOT EXISTS asset_usage_counts (
		owner_id   TEXT NOT NULL,
		visibility TEXT NOT NULL,
		trashed    INTEGER NOT NULL,
		type       TEXT NOT NULL,
		count      INTEGER NOT NULL,
		bytes      INTEGER NOT NULL,
		PRIMARY KEY (owner_id, visibility, trashed, type)
	) WITHOUT ROWID`,
	`CREATE TRIGGER IF NOT EXISTS assets_usage_insert AFTER INSERT ON assets
	BEGIN
		INSERT INTO asset_usage_counts (owner_id, visibility, trashed, type, count, bytes)
		VALUES (new.owner_id, new.visibility,
			CASE WHEN new.deleted_at IS NULL THEN 0 ELSE 1 END,
			new.type, 1, COALESCE(new.size_bytes, 0))
		ON CONFLICT(owner_id, visibility, trashed, type)
		DO UPDATE SET count = count + 1, bytes = bytes + COALESCE(new.size_bytes, 0);
	END`,
	`CREATE TRIGGER IF NOT EXISTS assets_usage_delete AFTER DELETE ON assets
	BEGIN
		UPDATE asset_usage_counts SET count = count - 1, bytes = bytes - COALESCE(old.size_bytes, 0)
		WHERE owner_id = old.owner_id AND visibility = old.visibility
		  AND trashed = CASE WHEN old.deleted_at IS NULL THEN 0 ELSE 1 END
		  AND type = old.type;
		DELETE FROM asset_usage_counts
		WHERE owner_id = old.owner_id AND visibility = old.visibility
		  AND trashed = CASE WHEN old.deleted_at IS NULL THEN 0 ELSE 1 END
		  AND type = old.type AND count <= 0;
	END`,
	`CREATE TRIGGER IF NOT EXISTS assets_usage_update
	AFTER UPDATE OF owner_id, visibility, deleted_at, type, size_bytes ON assets
	WHEN old.owner_id IS NOT new.owner_id
	  OR old.visibility IS NOT new.visibility
	  OR (old.deleted_at IS NULL) <> (new.deleted_at IS NULL)
	  OR old.type IS NOT new.type
	  OR old.size_bytes IS NOT new.size_bytes
	BEGIN
		UPDATE asset_usage_counts SET count = count - 1, bytes = bytes - COALESCE(old.size_bytes, 0)
		WHERE owner_id = old.owner_id AND visibility = old.visibility
		  AND trashed = CASE WHEN old.deleted_at IS NULL THEN 0 ELSE 1 END
		  AND type = old.type;
		DELETE FROM asset_usage_counts
		WHERE owner_id = old.owner_id AND visibility = old.visibility
		  AND trashed = CASE WHEN old.deleted_at IS NULL THEN 0 ELSE 1 END
		  AND type = old.type AND count <= 0;
		INSERT INTO asset_usage_counts (owner_id, visibility, trashed, type, count, bytes)
		VALUES (new.owner_id, new.visibility,
			CASE WHEN new.deleted_at IS NULL THEN 0 ELSE 1 END,
			new.type, 1, COALESCE(new.size_bytes, 0))
		ON CONFLICT(owner_id, visibility, trashed, type)
		DO UPDATE SET count = count + 1, bytes = bytes + COALESCE(new.size_bytes, 0);
	END`,
	// asset_city_counts is the place browser's aggregate: one row per owner,
	// visibility, trash state and (city, state, country). /api/search/explore,
	// /api/search/cities, /api/search/places and /api/search/suggestions used to
	// answer by grouping a CROSS JOIN of the 221k asset_exif and assets rows —
	// 9.5 s to 42 s cold for a page built from a dozen place names. The table
	// turns each of them into a primary-key prefix lookup of a few dozen rows.
	//
	// The triggers keep it exact across every insert, update, trash, restore,
	// visibility change and delete, including the two delete shapes:
	//
	//   - HardDeleteAssets removes asset_exif before assets, so the exif trigger
	//     decrements while the asset row still exists, and the BEFORE DELETE
	//     trigger on assets then finds no exif row left.
	//   - A direct DELETE FROM assets is the other way round: the BEFORE DELETE
	//     trigger still sees the exif row and so does the decrement, and the FK
	//     cascade that follows fires the exif trigger after the asset row is
	//     gone, where its bucket lookup finds nothing. One decrement either way.
	`CREATE TABLE IF NOT EXISTS asset_city_counts (
		owner_id   TEXT NOT NULL,
		visibility TEXT NOT NULL,
		trashed    INTEGER NOT NULL,
		city       TEXT NOT NULL,
		state      TEXT NOT NULL,
		country    TEXT NOT NULL,
		count      INTEGER NOT NULL,
		PRIMARY KEY (owner_id, visibility, trashed, city, state, country)
	) WITHOUT ROWID`,
	`CREATE TRIGGER IF NOT EXISTS asset_exif_city_insert AFTER INSERT ON asset_exif
	WHEN new.city <> ''
	BEGIN
		INSERT INTO asset_city_counts (owner_id, visibility, trashed, city, state, country, count)
		SELECT owner_id, visibility,
			CASE WHEN deleted_at IS NULL THEN 0 ELSE 1 END,
			new.city, new.state, new.country, 1
		FROM assets WHERE id = new.asset_id
		ON CONFLICT(owner_id, visibility, trashed, city, state, country)
		DO UPDATE SET count = count + 1;
	END`,
	`CREATE TRIGGER IF NOT EXISTS asset_exif_city_delete AFTER DELETE ON asset_exif
	WHEN old.city <> ''
	BEGIN
		UPDATE asset_city_counts SET count = count - 1
		WHERE owner_id = (SELECT owner_id FROM assets WHERE id = old.asset_id)
		  AND visibility = (SELECT visibility FROM assets WHERE id = old.asset_id)
		  AND trashed = (SELECT CASE WHEN deleted_at IS NULL THEN 0 ELSE 1 END
			FROM assets WHERE id = old.asset_id)
		  AND city = old.city AND state = old.state AND country = old.country;
		DELETE FROM asset_city_counts
		WHERE owner_id = (SELECT owner_id FROM assets WHERE id = old.asset_id)
		  AND visibility = (SELECT visibility FROM assets WHERE id = old.asset_id)
		  AND trashed = (SELECT CASE WHEN deleted_at IS NULL THEN 0 ELSE 1 END
			FROM assets WHERE id = old.asset_id)
		  AND city = old.city AND state = old.state AND country = old.country
		  AND count <= 0;
	END`,
	`CREATE TRIGGER IF NOT EXISTS asset_exif_city_update
	AFTER UPDATE OF city, state, country ON asset_exif
	WHEN old.city IS NOT new.city OR old.state IS NOT new.state OR old.country IS NOT new.country
	BEGIN
		UPDATE asset_city_counts SET count = count - 1
		WHERE old.city <> ''
		  AND owner_id = (SELECT owner_id FROM assets WHERE id = old.asset_id)
		  AND visibility = (SELECT visibility FROM assets WHERE id = old.asset_id)
		  AND trashed = (SELECT CASE WHEN deleted_at IS NULL THEN 0 ELSE 1 END
			FROM assets WHERE id = old.asset_id)
		  AND city = old.city AND state = old.state AND country = old.country;
		DELETE FROM asset_city_counts
		WHERE old.city <> ''
		  AND owner_id = (SELECT owner_id FROM assets WHERE id = old.asset_id)
		  AND visibility = (SELECT visibility FROM assets WHERE id = old.asset_id)
		  AND trashed = (SELECT CASE WHEN deleted_at IS NULL THEN 0 ELSE 1 END
			FROM assets WHERE id = old.asset_id)
		  AND city = old.city AND state = old.state AND country = old.country
		  AND count <= 0;
		INSERT INTO asset_city_counts (owner_id, visibility, trashed, city, state, country, count)
		SELECT owner_id, visibility,
			CASE WHEN deleted_at IS NULL THEN 0 ELSE 1 END,
			new.city, new.state, new.country, 1
		FROM assets WHERE id = new.asset_id AND new.city <> ''
		ON CONFLICT(owner_id, visibility, trashed, city, state, country)
		DO UPDATE SET count = count + 1;
	END`,
	`CREATE TRIGGER IF NOT EXISTS assets_city_before_delete BEFORE DELETE ON assets
	BEGIN
		UPDATE asset_city_counts SET count = count - 1
		WHERE owner_id = old.owner_id AND visibility = old.visibility
		  AND trashed = CASE WHEN old.deleted_at IS NULL THEN 0 ELSE 1 END
		  AND EXISTS (SELECT 1 FROM asset_exif e WHERE e.asset_id = old.id AND e.city <> ''
			AND e.city = asset_city_counts.city
			AND e.state = asset_city_counts.state
			AND e.country = asset_city_counts.country);
		DELETE FROM asset_city_counts
		WHERE owner_id = old.owner_id AND visibility = old.visibility
		  AND trashed = CASE WHEN old.deleted_at IS NULL THEN 0 ELSE 1 END
		  AND count <= 0
		  AND EXISTS (SELECT 1 FROM asset_exif e WHERE e.asset_id = old.id AND e.city <> ''
			AND e.city = asset_city_counts.city
			AND e.state = asset_city_counts.state
			AND e.country = asset_city_counts.country);
	END`,
	`CREATE TRIGGER IF NOT EXISTS assets_city_update
	AFTER UPDATE OF owner_id, visibility, deleted_at ON assets
	WHEN old.owner_id IS NOT new.owner_id
	  OR old.visibility IS NOT new.visibility
	  OR (old.deleted_at IS NULL) <> (new.deleted_at IS NULL)
	BEGIN
		UPDATE asset_city_counts SET count = count - 1
		WHERE owner_id = old.owner_id AND visibility = old.visibility
		  AND trashed = CASE WHEN old.deleted_at IS NULL THEN 0 ELSE 1 END
		  AND EXISTS (SELECT 1 FROM asset_exif e WHERE e.asset_id = new.id AND e.city <> ''
			AND e.city = asset_city_counts.city
			AND e.state = asset_city_counts.state
			AND e.country = asset_city_counts.country);
		DELETE FROM asset_city_counts
		WHERE owner_id = old.owner_id AND visibility = old.visibility
		  AND trashed = CASE WHEN old.deleted_at IS NULL THEN 0 ELSE 1 END
		  AND count <= 0
		  AND EXISTS (SELECT 1 FROM asset_exif e WHERE e.asset_id = new.id AND e.city <> ''
			AND e.city = asset_city_counts.city
			AND e.state = asset_city_counts.state
			AND e.country = asset_city_counts.country);
		INSERT INTO asset_city_counts (owner_id, visibility, trashed, city, state, country, count)
		SELECT new.owner_id, new.visibility,
			CASE WHEN new.deleted_at IS NULL THEN 0 ELSE 1 END,
			e.city, e.state, e.country, 1
		FROM asset_exif e WHERE e.asset_id = new.id AND e.city <> ''
		ON CONFLICT(owner_id, visibility, trashed, city, state, country)
		DO UPDATE SET count = count + 1;
	END`,
	// Key-value pairs the app attaches to an asset.
	`CREATE TABLE IF NOT EXISTS asset_metadata (
		asset_id   TEXT NOT NULL REFERENCES assets(id) ON DELETE CASCADE,
		key        TEXT NOT NULL,
		value      TEXT NOT NULL,
		update_id  TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		PRIMARY KEY (asset_id, key)
	)`,
	// Memories the app creates or saves. The list endpoint also synthesises
	// on-this-day groups from assets, which is why an empty table still answers.
	`CREATE TABLE IF NOT EXISTS memories (
		id         TEXT PRIMARY KEY,
		owner_id   TEXT NOT NULL,
		type       TEXT NOT NULL,
		data       TEXT NOT NULL,
		memory_at  TEXT NOT NULL,
		seen_at    TEXT,
		show_at    TEXT,
		hide_at    TEXT,
		is_saved   INTEGER NOT NULL DEFAULT 0,
		update_id  TEXT NOT NULL DEFAULT '',
		deleted_at TEXT,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_memories_owner_date ON memories(owner_id, memory_at)`,
	`CREATE TABLE IF NOT EXISTS memory_assets (
		memory_id TEXT NOT NULL,
		asset_id  TEXT NOT NULL,
		PRIMARY KEY (memory_id, asset_id)
	)`,
	// External library records. Assets join through assets.library_id, which the
	// importer fills; deleting a record never deletes pictures.
	`CREATE TABLE IF NOT EXISTS libraries (
		id                 TEXT PRIMARY KEY,
		owner_id           TEXT NOT NULL,
		name               TEXT NOT NULL DEFAULT '',
		import_paths       TEXT NOT NULL DEFAULT '[]',
		exclusion_patterns TEXT NOT NULL DEFAULT '[]',
		refreshed_at       TEXT,
		created_at         TEXT NOT NULL,
		updated_at         TEXT NOT NULL
	)`,
	// Non-destructive edits: the parameter list the app renders from, not a
	// re-encoded image. One row per edited asset, JSON kept verbatim.
	`CREATE TABLE IF NOT EXISTS asset_edits (
		asset_id   TEXT PRIMARY KEY REFERENCES assets(id) ON DELETE CASCADE,
		edits      TEXT NOT NULL,
		updated_at TEXT NOT NULL,
		update_id  TEXT NOT NULL DEFAULT ''
	)`,
	// Sharing rows: a person the owner let another user see. The role is
	// recorded, not enforced; this deployment is one user.
	`CREATE TABLE IF NOT EXISTS person_users (
		person_id  TEXT NOT NULL REFERENCES people(id) ON DELETE CASCADE,
		user_id    TEXT NOT NULL,
		role       TEXT NOT NULL DEFAULT '',
		created_at TEXT NOT NULL,
		PRIMARY KEY (person_id, user_id)
	)`,
}

func (s *Store) migrate() error {
	for _, stmt := range schemaStatements {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("store: migrate: %w", err)
		}
	}
	// Columns added after the initial schema: CREATE TABLE IF NOT EXISTS does not
	// alter existing tables, so add them idempotently for older databases.
	if err := s.ensureColumn("users", "pin_code_hash", "TEXT"); err != nil {
		return err
	}
	if err := s.ensureColumn("users", "oauth_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	// The index reads the column the ALTER above may have just added, so it
	// cannot live in schemaStatements: on an older database that would create
	// the index before the column exists and kill the service on start. Partial,
	// because every unlinked account holds the same empty string.
	if _, err := s.db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_users_oauth_id
		ON users(oauth_id) WHERE oauth_id <> ''`); err != nil {
		return fmt.Errorf("store: migrate index: %w", err)
	}
	if err := s.ensureColumn("shared_links", "slug", "TEXT"); err != nil {
		return err
	}
	if err := s.ensureColumn("memories", "update_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	// The v4 album pin. albums holds a hundred-odd rows, so the ALTER rewrites
	// nothing worth measuring; the assets table is the one that cannot take a
	// column rewrite at 221k rows.
	if err := s.ensureColumn("albums", "is_pinned", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	// These indexes read columns the ALTER above may have just added, so they
	// cannot live in schemaStatements: on an older database that would create the
	// index before the column exists and kill the service on start.
	for _, stmt := range []string{
		`CREATE INDEX IF NOT EXISTS idx_asset_metadata_update ON asset_metadata(update_id)`,
		`CREATE INDEX IF NOT EXISTS idx_memories_update ON memories(owner_id, update_id)`,
	} {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("store: migrate index: %w", err)
		}
	}
	if err := s.ensureColumn("sessions", "is_elevated", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	if err := s.ensureColumn("jobs", "lease_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	// The folder browser and the sync-only entity types below add columns the
	// tables above may not have yet.
	if err := s.ensureColumn("assets", "folder_path", "TEXT NOT NULL DEFAULT ''"); err != nil {
		return err
	}
	for _, table := range []string{"partners", "asset_ocr", "asset_edits"} {
		if err := s.ensureColumn(table, "update_id", "TEXT NOT NULL DEFAULT ''"); err != nil {
			return err
		}
	}
	// Same rule as above: these read the columns the ALTERs just added.
	for _, stmt := range append([]string{
		`CREATE INDEX IF NOT EXISTS idx_assets_owner_folder
			ON assets(owner_id, folder_path, deleted_at, visibility, original_file_name, id)`,
		`CREATE INDEX IF NOT EXISTS idx_partners_update ON partners(update_id)`,
		`CREATE INDEX IF NOT EXISTS idx_asset_ocr_update ON asset_ocr(update_id)`,
		`CREATE INDEX IF NOT EXISTS idx_asset_edits_update ON asset_edits(update_id)`,
	}, folderCountsSchema...) {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("store: migrate index: %w", err)
		}
	}
	if err := s.backfillMonthCounts(); err != nil {
		return err
	}
	if err := s.backfillUsageCounts(); err != nil {
		return err
	}
	if err := s.backfillCityCounts(); err != nil {
		return err
	}
	if err := s.backfillExtraUpdateIDs(); err != nil {
		return err
	}
	if err := s.backfillFolderCounts(); err != nil {
		return err
	}
	if err := s.backfillFTSRowids(); err != nil {
		return err
	}
	// Migrations create indexes and rewrite aggregates, so the planner's
	// statistics are stale by the time the server answers its first request.
	// optimize re-checks the tables the schema statements just touched and is a
	// no-op on a database that is already analysed.
	_, _ = s.db.Exec("PRAGMA optimize")
	return nil
}

// ensureColumn adds column to table when it is missing (SQLite has no
// ADD COLUMN IF NOT EXISTS).
func (s *Store) ensureColumn(table, column, decl string) error {
	rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return fmt.Errorf("store: pragma table_info(%s): %w", table, err)
	}
	found := false
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return fmt.Errorf("store: pragma scan: %w", err)
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if found {
		return nil
	}
	if _, err := s.db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + decl); err != nil {
		return fmt.Errorf("store: add column %s.%s: %w", table, column, err)
	}
	return nil
}

// backfillMonthCounts rebuilds the monthly aggregate once for databases that
// predate it (and trivially for a fresh one). It walks one (owner, visibility)
// pair at a time so every count is an index range over
// idx_assets_timeline_month that streams in month order; a single GROUP BY over
// the whole table instead builds a 220k-row sorter, which takes tens of seconds
// and hundreds of MiB on the 1 vCPU host. Rows are written exactly (not
// additively), so re-running it cannot double count.
func (s *Store) backfillMonthCounts() error {
	var marker string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE "key" = ?`, monthCountsMarker).Scan(&marker)
	if err == nil && marker == "1" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: month counts marker: %w", err)
	}

	type key struct{ owner, visibility string }
	var keys []key
	rows, err := s.db.Query(`SELECT owner_id, visibility FROM assets GROUP BY owner_id, visibility`)
	if err != nil {
		return fmt.Errorf("store: month count owners: %w", err)
	}
	for rows.Next() {
		var k key
		if err := rows.Scan(&k.owner, &k.visibility); err != nil {
			rows.Close()
			return fmt.Errorf("store: month count owners: %w", err)
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("store: month count owners: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("store: month count owners: %w", err)
	}

	type bucket struct {
		owner, visibility string
		trashed           int
		month             string
		count             int64
	}
	var buckets []bucket
	for _, k := range keys {
		for _, trashed := range []int{0, 1} {
			clause := "deleted_at IS NULL"
			if trashed == 1 {
				clause = "deleted_at IS NOT NULL"
			}
			rows, err := s.db.Query(`SELECT substr(file_created_at, 1, 7), COUNT(*) FROM assets
				WHERE owner_id = ? AND visibility = ? AND `+clause+` GROUP BY 1`, k.owner, k.visibility)
			if err != nil {
				return fmt.Errorf("store: month count scan: %w", err)
			}
			for rows.Next() {
				b := bucket{owner: k.owner, visibility: k.visibility, trashed: trashed}
				if err := rows.Scan(&b.month, &b.count); err != nil {
					rows.Close()
					return fmt.Errorf("store: month count scan: %w", err)
				}
				buckets = append(buckets, b)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return fmt.Errorf("store: month count scan: %w", err)
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf("store: month count scan: %w", err)
			}
		}
	}

	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: month count backfill: %w", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO asset_month_counts (owner_id, visibility, trashed, month, count)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(owner_id, visibility, trashed, month) DO UPDATE SET count = excluded.count`)
	if err != nil {
		tx.Rollback()
		return fmt.Errorf("store: month count backfill: %w", err)
	}
	for _, b := range buckets {
		if _, err := stmt.Exec(b.owner, b.visibility, b.trashed, b.month, b.count); err != nil {
			stmt.Close()
			tx.Rollback()
			return fmt.Errorf("store: month count backfill: %w", err)
		}
	}
	if err := stmt.Close(); err != nil {
		tx.Rollback()
		return fmt.Errorf("store: month count backfill: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: month count backfill: %w", err)
	}
	if _, err := s.db.Exec(`INSERT INTO meta("key", value) VALUES(?, '1')
		ON CONFLICT("key") DO UPDATE SET value = excluded.value`, monthCountsMarker); err != nil {
		return fmt.Errorf("store: month counts marker: %w", err)
	}
	return nil
}

// backfillUsageCounts rebuilds asset_usage_counts once for a database that
// predates it (and trivially for a fresh one).
//
// The marker is what makes this a one-time cost: every later change reaches the
// table through the assets triggers, so the only paths that need a rebuild are
// the ones that write assets without them — an older database, or an importer
// that filled the table before the triggers existed.
func (s *Store) backfillUsageCounts() error {
	var marker string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE "key" = ?`, usageCountsMarker).Scan(&marker)
	if err == nil && marker == "1" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: usage counts marker: %w", err)
	}
	return s.rebuildUsageCounts()
}

// rebuildUsageCounts replaces asset_usage_counts with an exact aggregate over
// assets in one transaction, then records the backfill marker.
//
// FinalizeImport calls it too: a bulk import can insert assets while foreign keys
// and the triggers are off, and an aggregate that is merely plausible is worse
// than no aggregate at all — every storage figure the app shows comes from here.
func (s *Store) rebuildUsageCounts() error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: usage counts rebuild: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM asset_usage_counts`); err != nil {
		return fmt.Errorf("store: usage counts rebuild: %w", err)
	}
	if _, err := tx.Exec(usageCountsRebuildSQL); err != nil {
		return fmt.Errorf("store: usage counts rebuild: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO meta("key", value) VALUES(?, '1')
		ON CONFLICT("key") DO UPDATE SET value = excluded.value`, usageCountsMarker); err != nil {
		return fmt.Errorf("store: usage counts marker: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: usage counts rebuild: %w", err)
	}
	return nil
}

// backfillCityCounts rebuilds asset_city_counts once for a database that
// predates it (and trivially for a fresh one).
//
// Same marker as the other two aggregates: every later change reaches the table
// through the triggers, so the only paths that need a rebuild are the ones that
// write assets or exif without them — an older database, or an importer that
// filled the tables before the triggers existed.
func (s *Store) backfillCityCounts() error {
	var marker string
	err := s.db.QueryRow(`SELECT value FROM meta WHERE "key" = ?`, cityCountsMarker).Scan(&marker)
	if err == nil && marker == "1" {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: city counts marker: %w", err)
	}
	return s.rebuildCityCounts()
}

// rebuildCityCounts replaces asset_city_counts with an exact aggregate over
// asset_exif and assets in one transaction, then records the backfill marker.
//
// FinalizeImport calls it too: a bulk import can insert assets while foreign
// keys and the triggers are off, and the place browser shows whatever this table
// says — a count that is merely plausible is worse than one that is missing.
func (s *Store) rebuildCityCounts() error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: city counts rebuild: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM asset_city_counts`); err != nil {
		return fmt.Errorf("store: city counts rebuild: %w", err)
	}
	if _, err := tx.Exec(cityCountsRebuildSQL); err != nil {
		return fmt.Errorf("store: city counts rebuild: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO meta("key", value) VALUES(?, '1')
		ON CONFLICT("key") DO UPDATE SET value = excluded.value`, cityCountsMarker); err != nil {
		return fmt.Errorf("store: city counts marker: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: city counts rebuild: %w", err)
	}
	return nil
}

// Close releases the reader pool and the writer connection.
//
// It truncates the WAL between the two: once the read pool is gone no local
// reader holds a read mark, so a truncating checkpoint can fold every committed
// frame onto the main database file and shrink the -wal file to zero. Without
// it a shutdown left a WAL full of already-checkpointed frames, and the next
// process had to replay or grow past them. Best effort — an in-memory store or
// a read-only handle simply refuses the pragma and Close carries on.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	// Nothing this store handed out may outlive it: the cache mappings go back to
	// the kernel and every goroutine blocked in WaitJobResult is woken before the
	// connections close under them.
	s.closeClipMatrices()
	s.closeJobWaiters()
	if s.rdb != nil && s.rdb != s.db {
		_ = s.rdb.Close()
	}
	// Best effort: an in-memory store or a peer connection holding a read mark
	// refuses the truncate without blocking the close.
	_, _ = s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	return s.db.Close()
}

// GetMeta returns a metadata value, or ErrNotFound.
func (s *Store) GetMeta(key string) (string, error) {
	var v string
	err := s.reader().QueryRow(`SELECT value FROM meta WHERE "key" = ?`, key).Scan(&v)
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

// snapshotCopyBuffer is the copy chunk a snapshot streams through: eight pages,
// enough to amortise the syscalls and irrelevant next to the file it reads.
const snapshotCopyBuffer = 64 << 10

// SnapshotGzipTo streams a consistent gzip-compressed SQLite snapshot into w.
//
// VACUUM INTO writes a private copy of the database, and that file is gzipped
// straight through w: the live library is 590 MB, so materialising it in memory
// (or even holding the compressed bytes) was the whole cost of a backup on a
// 1 GiB host. BestSpeed, not BestCompression, because the bottleneck is the
// modem-link upload, not this CPU.
func (s *Store) SnapshotGzipTo(w io.Writer) error {
	dir := filepath.Dir(s.path)
	if s.path == ":memory:" || strings.HasPrefix(s.path, "file:") || dir == "" || dir == "." {
		dir = os.TempDir()
	}
	f, err := os.CreateTemp(dir, ".stainich-snapshot-*.db")
	if err != nil {
		return fmt.Errorf("store: snapshot temp file: %w", err)
	}
	tmp := f.Name()
	if cerr := f.Close(); cerr != nil {
		os.Remove(tmp)
		return fmt.Errorf("store: snapshot temp file: %w", cerr)
	}
	// VACUUM INTO requires that the destination does not exist yet.
	if err := os.Remove(tmp); err != nil {
		return fmt.Errorf("store: snapshot temp file: %w", err)
	}
	defer os.Remove(tmp)

	quoted := "'" + strings.ReplaceAll(tmp, "'", "''") + "'"
	if _, err := s.db.Exec(`VACUUM INTO ` + quoted); err != nil {
		return fmt.Errorf("store: vacuum into: %w", err)
	}
	snap, err := os.Open(tmp)
	if err != nil {
		return fmt.Errorf("store: open snapshot: %w", err)
	}
	defer snap.Close()

	zw, err := gzip.NewWriterLevel(w, gzip.BestSpeed)
	if err != nil {
		return fmt.Errorf("store: gzip snapshot: %w", err)
	}
	if _, err := io.CopyBuffer(zw, snap, make([]byte, snapshotCopyBuffer)); err != nil {
		zw.Close()
		return fmt.Errorf("store: gzip snapshot: %w", err)
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("store: gzip snapshot: %w", err)
	}
	return nil
}

// SnapshotGzipBytes is SnapshotGzipTo into memory, for callers that need the
// bytes in hand (tests, and the restore path when the archive is small).
func (s *Store) SnapshotGzipBytes() ([]byte, error) {
	var buf bytes.Buffer
	if err := s.SnapshotGzipTo(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// GetStats summarises the library. An empty ownerID covers every user.
func (s *Store) GetStats(ownerID string) (Stats, error) {
	var st Stats
	// A read of asset_usage_counts, not of assets: the aggregate is one row per
	// (owner, visibility, trashed, type), so a library of any size answers in
	// microseconds. The old owner-scoped index scan fetched 221,315 rows per call.
	usageFilter := " WHERE trashed = 0"
	args := []any{}
	if ownerID != "" {
		usageFilter += " AND owner_id = ?"
		args = append(args, ownerID)
	}
	err := s.reader().QueryRow(`SELECT
			COALESCE(SUM(CASE WHEN type = 'IMAGE' THEN count ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type = 'VIDEO' THEN count ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type = 'IMAGE' THEN bytes ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type = 'VIDEO' THEN bytes ELSE 0 END), 0)
		FROM asset_usage_counts`+usageFilter, args...).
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
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM albums WHERE deleted_at IS NULL`+albumFilter, albumArgs...).
		Scan(&st.Albums); err != nil {
		return Stats{}, fmt.Errorf("store: stats albums: %w", err)
	}
	peopleFilter := ""
	peopleArgs := []any{}
	if ownerID != "" {
		peopleFilter = " AND owner_id = ?"
		peopleArgs = append(peopleArgs, ownerID)
	}
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM people WHERE 1 = 1`+peopleFilter, peopleArgs...).
		Scan(&st.People); err != nil {
		return Stats{}, fmt.Errorf("store: stats people: %w", err)
	}
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM users WHERE deleted_at IS NULL`).
		Scan(&st.Users); err != nil {
		return Stats{}, fmt.Errorf("store: stats users: %w", err)
	}
	return st, nil
}

// userUsageSQL feeds the storage widgets and the auth-user sync entity. It reads
// the asset_usage_counts aggregate — at most a few rows for one owner — instead
// of the asset rows themselves, so it stays a primary-key lookup at any library
// size. It is a package variable so the plan test can pin the table.
var userUsageSQL = `SELECT
			COALESCE(SUM(CASE WHEN type = 'IMAGE' THEN count ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type = 'VIDEO' THEN count ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type = 'IMAGE' THEN bytes ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN type = 'VIDEO' THEN bytes ELSE 0 END), 0)
		FROM asset_usage_counts WHERE owner_id = ? AND trashed = 0`

// GetUserUsage returns the non-trashed photo/video counts and byte totals of a
// single user.
func (s *Store) GetUserUsage(userID string) (photos, videos, photoBytes, videoBytes int64, err error) {
	err = s.reader().QueryRow(userUsageSQL, userID).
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

// batchChunk is the IN (...) width used by the batch loaders. It stays well
// under SQLite's bound-variable limit and keeps each statement small.
const batchChunk = 200

// uniqueStrings drops repeated values while keeping first-seen order, so batch
// lookups never ask for the same id twice.
func uniqueStrings(vals []string) []string {
	seen := make(map[string]bool, len(vals))
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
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
