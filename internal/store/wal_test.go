package store

// WAL durability and size bounds.
//
// The deployment host mounts its root filesystem with ext4 commit=30, so a
// commit that returns before the journal hits the disk can be lost on a power
// cut, and a WAL that is never truncated reaches hundreds of megabytes of
// stale frames.
// These tests pin the pragmas that fix both and the truncating checkpoint that
// Close runs.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pragmaInt reads a single-integer PRAGMA from the writer connection.
func pragmaInt(t *testing.T, s *Store, pragma string) int64 {
	t.Helper()
	var v int64
	if err := s.db.QueryRow(pragma).Scan(&v); err != nil {
		t.Fatalf("%s: %v", pragma, err)
	}
	return v
}

// TestWriterPragmasAreDurableAndBounded checks the effective state of the
// writer connection, not just the DSN text: modernc.org/sqlite applies the DSN
// pragmas per connection, so a typo there is invisible until something reads
// the value back.
func TestWriterPragmasAreDurableAndBounded(t *testing.T) {
	s := newTestStore(t)
	if got := pragmaInt(t, s, "PRAGMA synchronous"); got != 2 {
		t.Fatalf("PRAGMA synchronous = %d, want 2 (FULL)", got)
	}
	if got := pragmaInt(t, s, "PRAGMA journal_size_limit"); got != 67108864 {
		t.Fatalf("PRAGMA journal_size_limit = %d, want 67108864 (64 MiB)", got)
	}
}

// TestFileDSNCarriesWALBounds guards the writer DSN, which is what every new
// writer connection picks up. A missing entry here silently reverts a
// connection to synchronous=NORMAL with an unbounded WAL.
func TestFileDSNCarriesWALBounds(t *testing.T) {
	dsn, err := dsnFor(filepath.Join(t.TempDir(), "stainich.db"))
	if err != nil {
		t.Fatalf("dsnFor: %v", err)
	}
	for _, want := range []string{
		"journal_mode(WAL)",
		"synchronous(FULL)",
		"journal_size_limit(67108864)",
	} {
		if !strings.Contains(dsn, want) {
			t.Fatalf("writer DSN missing %q: %s", want, dsn)
		}
	}
	read, err := readDSN(filepath.Join(t.TempDir(), "stainich.db"))
	if err != nil {
		t.Fatalf("readDSN: %v", err)
	}
	if strings.Contains(read, "journal_size_limit") {
		t.Fatalf("read DSN should stay query_only and small: %s", read)
	}
}

// TestSetForeignKeysRestoresFullSync proves the importer's bulk mode puts the
// writer back into FULL sync when it leaves sync=OFF behind. A NORMAL restore
// would quietly downgrade durability for the life of the process.
func TestSetForeignKeysRestoresFullSync(t *testing.T) {
	s := newTestStore(t)
	if err := s.SetForeignKeys(false); err != nil {
		t.Fatalf("SetForeignKeys(false): %v", err)
	}
	if got := pragmaInt(t, s, "PRAGMA synchronous"); got != 0 {
		t.Fatalf("bulk import PRAGMA synchronous = %d, want 0 (OFF)", got)
	}
	if err := s.SetForeignKeys(true); err != nil {
		t.Fatalf("SetForeignKeys(true): %v", err)
	}
	if got := pragmaInt(t, s, "PRAGMA synchronous"); got != 2 {
		t.Fatalf("restored PRAGMA synchronous = %d, want 2 (FULL)", got)
	}
	if got := pragmaInt(t, s, "PRAGMA foreign_keys"); got != 1 {
		t.Fatalf("restored PRAGMA foreign_keys = %d, want 1", got)
	}
}

// TestCloseTruncatesWAL inserts more than a page so the frames really sit in
// the -wal file, then asserts Close leaves nothing behind: no -wal bytes and
// the frames readable from a fresh handle. Without the explicit truncating
// checkpoint a lingering reader read mark keeps those bytes around.
func TestCloseTruncatesWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stainich.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.SetMeta("wal-filler", strings.Repeat("x", 1<<20)); err != nil {
		t.Fatalf("SetMeta filler: %v", err)
	}
	if err := s.SetMeta("wal-marker", "ok"); err != nil {
		t.Fatalf("SetMeta marker: %v", err)
	}
	walPath := path + "-wal"
	before, err := os.Stat(walPath)
	if err != nil {
		t.Fatalf("stat %s before Close: %v", walPath, err)
	}
	if before.Size() == 0 {
		t.Fatalf("%s is empty before Close, so truncation is not being proven", walPath)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if after, err := os.Stat(walPath); err == nil && after.Size() != 0 {
		t.Fatalf("%s still holds %d bytes after Close, want it truncated", walPath, after.Size())
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	got, err := reopened.GetMeta("wal-marker")
	if err != nil || got != "ok" {
		t.Fatalf("reopen GetMeta = %q, %v; want ok", got, err)
	}
}
