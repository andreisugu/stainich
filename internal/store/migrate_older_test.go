package store

// A database created by an older build must keep opening. The memories table
// once shipped without update_id, and the sync index reads that column, so the
// index has to be created after the ALTER rather than with the CREATE TABLE
// statements. Getting that order wrong made the service exit on start.

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"
)

func TestOpenMigratesOlderMemoriesTable(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "stainich.db")

	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	// The shape the previous release created: no update_id column.
	if _, err := raw.Exec(`CREATE TABLE memories (
		id         TEXT PRIMARY KEY,
		owner_id   TEXT NOT NULL,
		type       TEXT NOT NULL,
		data       TEXT NOT NULL,
		memory_at  TEXT NOT NULL,
		seen_at    TEXT,
		show_at    TEXT,
		hide_at    TEXT,
		is_saved   INTEGER NOT NULL DEFAULT 0,
		deleted_at TEXT,
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create old memories table: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	// Opening runs migrate, which must add the column before the index that uses it.
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open on an older database: %v", err)
	}
	defer st.Close()

	var found int
	if err := st.reader().QueryRow(
		`SELECT count(*) FROM pragma_table_info('memories') WHERE name = 'update_id'`).Scan(&found); err != nil {
		t.Fatalf("inspect memories columns: %v", err)
	}
	if found != 1 {
		t.Fatalf("memories.update_id missing after migration")
	}

	// The whole write path has to work against the migrated table.
	memory := &Memory{OwnerID: "owner-1", Type: "ON_THIS_DAY", Data: []byte(`{"year":2020}`)}
	if err := st.CreateMemory(memory); err != nil {
		t.Fatalf("create memory on migrated db: %v", err)
	}
	if _, err := st.ListMemoriesAfter("owner-1", "", 10); err != nil {
		t.Fatalf("list memories after: %v", err)
	}
}
