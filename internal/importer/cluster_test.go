package importer

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const (
	decoyUserID   = "99999999-0000-4000-8000-000000000001"
	decoyAssetID  = "99999999-0000-4000-8000-000000000002"
	decoyAlbumID  = "99999999-0000-4000-8000-000000000003"
	decoyPersonID = "99999999-0000-4000-8000-000000000004"
)

func readFixture(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(raw)
}

// clusterDump builds a minimal pg_dumpall stream: cluster header, declared
// databases, the given database sections and a closing epilogue.
func clusterDump(declared []string, sections ...string) string {
	var b strings.Builder
	b.WriteString("--\n-- PostgreSQL database cluster dump\n--\n\n")
	b.WriteString("\\restrict fixturetoken\n\n")
	b.WriteString("SET default_transaction_read_only = off;\nSET client_encoding = 'UTF8';\n\n")
	b.WriteString("--\n-- Databases\n--\n\n")
	for _, db := range declared {
		fmt.Fprintf(&b, "CREATE DATABASE %s WITH TEMPLATE = template0 ENCODING = 'UTF8';\n", db)
	}
	b.WriteString("\n")
	for _, s := range sections {
		b.WriteString(s)
	}
	b.WriteString("\\unrestrict fixturetoken\n")
	return b.String()
}

func dbSection(name, body string) string {
	return "\\connect " + name + "\n\nSET client_encoding = 'UTF8';\n\n" +
		"--\n-- PostgreSQL database dump\n--\n\n" + body +
		"--\n-- PostgreSQL database dump complete\n--\n\n"
}

// assetCopy renders a small but valid public.asset COPY block.
func assetCopy(id, originalPath string) string {
	cols := []string{"id", "originalPath", "fileCreatedAt", "updatedAt"}
	vals := nullRow(cols)
	vals["id"] = id
	vals["originalPath"] = originalPath
	vals["fileCreatedAt"] = "2024-05-01 12:00:00+00"
	vals["updatedAt"] = "2024-05-01 12:00:00+00"
	return copyStmt("asset", cols, buildRow(cols, vals))
}

func TestImportPGDumpAllClusterSelectsImmichSection(t *testing.T) {
	gz := gzipString(t, readFixture(t, "pg_dumpall_immich.sql"))
	st := &mockImportStore{}

	sum, err := ImportImmichDump(context.Background(), bytes.NewReader(gz), true, st, Options{})
	if err != nil {
		t.Fatalf("ImportImmichDump: %v", err)
	}
	want := Summary{Users: 1, Assets: 2, Exifs: 1, Albums: 1, People: 1, SkippedTables: 1, Database: "immich"}
	if sum != want {
		t.Fatalf("summary = %+v, want %+v", sum, want)
	}

	if len(st.users) != 1 || st.users[0].ID != testAdminID {
		t.Fatalf("users = %+v, want only the immich admin", st.users)
	}
	if len(st.assets) != 2 {
		t.Fatalf("got %d assets, want 2", len(st.assets))
	}
	for _, a := range st.assets {
		if strings.HasPrefix(a.ID, "99999999") {
			t.Fatalf("decoy asset imported: %s", a.ID)
		}
		if strings.Contains(a.OriginalPath, "decoy") {
			t.Fatalf("decoy path imported: %s", a.OriginalPath)
		}
	}
	if len(st.exifs) != 1 || st.exifs[0].AssetID != testAssetImageID {
		t.Fatalf("exifs = %+v, want only %s", st.exifs, testAssetImageID)
	}
	if len(st.albums) != 1 || st.albums[0].ID != testAlbumID || st.albums[0].Name != "Summer" {
		t.Fatalf("albums = %+v, want only the immich album", st.albums)
	}
	if len(st.people) != 1 || st.people[0].ID != testPersonID || st.people[0].Name != "Alice" {
		t.Fatalf("people = %+v, want only the immich person", st.people)
	}
}

func TestImportPGDumpAllMissingImmichSectionFails(t *testing.T) {
	dump := clusterDump(
		[]string{"postgres", "legacy_photos"},
		dbSection("postgres", ""),
		dbSection("legacy_photos", assetCopy(decoyAssetID, "/data/library/decoy/decoy.jpg")),
	)
	st := &mockImportStore{}

	sum, err := ImportImmichDump(context.Background(), strings.NewReader(dump), false, st, Options{})
	if err == nil {
		t.Fatalf("expected an error for a cluster dump without an immich section, summary %+v", sum)
	}
	for _, want := range []string{`"immich"`, `"public"`, "postgres", "legacy_photos"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
	if sum.Assets != 0 || len(st.assets) != 0 {
		t.Fatalf("imported rows from a rejected cluster dump: summary %+v", sum)
	}
}

func TestImportPGDumpAllPrefersImmichOverPublic(t *testing.T) {
	dump := clusterDump(
		[]string{"public", "immich"},
		dbSection("public", assetCopy(decoyAssetID, "/legacy/decoy.jpg")),
		dbSection("immich", assetCopy(testAssetImageID, "/data/library/ab/cd/x.jpg")),
	)
	st := &mockImportStore{}

	sum, err := ImportImmichDump(context.Background(), strings.NewReader(dump), false, st, Options{})
	if err != nil {
		t.Fatalf("ImportImmichDump: %v", err)
	}
	if sum.Assets != 1 || len(st.assets) != 1 || st.assets[0].ID != testAssetImageID {
		t.Fatalf("assets = %+v (summary %+v), want only the immich row", st.assets, sum)
	}
}

func TestImportPGDumpAllFallsBackToPublicDatabase(t *testing.T) {
	dump := clusterDump(
		[]string{"public"},
		dbSection("public", assetCopy(testAssetImageID, "/data/library/ab/cd/x.jpg")),
	)
	st := &mockImportStore{}

	sum, err := ImportImmichDump(context.Background(), strings.NewReader(dump), false, st, Options{})
	if err != nil {
		t.Fatalf("ImportImmichDump: %v", err)
	}
	if sum.Assets != 1 || len(st.assets) != 1 || st.assets[0].ID != testAssetImageID {
		t.Fatalf("assets = %+v (summary %+v), want the public database row", st.assets, sum)
	}
}

func TestImportPGDumpAllDrainsDecoyDatabasesWithBoundedMemory(t *testing.T) {
	var decoy strings.Builder
	decoy.WriteString("\\connect legacy_photos\n\nCOPY public.asset (id, note) FROM stdin;\n")
	for i := 0; i < 20000; i++ {
		fmt.Fprintf(&decoy, "decoy-%05d\t%s\n", i, strings.Repeat("x", 380))
	}
	decoy.WriteString("\\.\n\n")
	dump := clusterDump(
		[]string{"legacy_photos", "immich"},
		decoy.String(),
		dbSection("immich", assetCopy(testAssetImageID, "/data/library/ab/cd/x.jpg")),
	)
	gz := gzipString(t, dump)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	st := &mockImportStore{}
	sum, err := ImportImmichDump(context.Background(), bytes.NewReader(gz), true, st, Options{})
	if err != nil {
		t.Fatalf("ImportImmichDump: %v", err)
	}

	runtime.ReadMemStats(&after)
	if sum.Assets != 1 || len(st.assets) != 1 {
		t.Fatalf("assets = %+v (summary %+v), want 1", st.assets, sum)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 16<<20 {
		t.Fatalf("cluster import allocated %d bytes, want < 16 MiB", allocated)
	}
}

// A single-database dump written with pg_dump --create contains a \connect
// line and a database name that is not immich; it must still import.
func TestImportSingleDatabaseDumpWithCreateStillImports(t *testing.T) {
	dump := "CREATE DATABASE legacy_photos;\n\\connect legacy_photos\n\n" +
		"--\n-- PostgreSQL database dump\n--\n\n" +
		assetCopy(decoyAssetID, "/data/library/legacy.jpg") +
		"--\n-- PostgreSQL database dump complete\n--\n"
	st := &mockImportStore{}

	sum, err := ImportImmichDump(context.Background(), strings.NewReader(dump), false, st, Options{})
	if err != nil {
		t.Fatalf("ImportImmichDump: %v", err)
	}
	if sum.Assets != 1 || len(st.assets) != 1 || st.assets[0].ID != decoyAssetID {
		t.Fatalf("assets = %+v (summary %+v), want the single-database row", st.assets, sum)
	}
}

func TestImportPGDumpAllClusterFile(t *testing.T) {
	filename := filepath.Join(t.TempDir(), "cluster.sql")
	if err := os.WriteFile(filename, []byte(readFixture(t, "pg_dumpall_immich.sql")), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	st := &mockImportStore{}

	sum, err := ImportImmichDumpFile(context.Background(), filename, st, Options{})
	if err != nil {
		t.Fatalf("ImportImmichDumpFile: %v", err)
	}
	if sum.Assets != 2 || sum.Users != 1 || len(st.assets) != 2 {
		t.Fatalf("summary = %+v, assets = %d", sum, len(st.assets))
	}
}

func TestImportPGDumpAllClusterDryRun(t *testing.T) {
	gz := gzipString(t, readFixture(t, "pg_dumpall_immich.sql"))
	st := &mockImportStore{}

	sum, err := ImportImmichDump(context.Background(), bytes.NewReader(gz), true, st, Options{DryRun: true})
	if err != nil {
		t.Fatalf("ImportImmichDump: %v", err)
	}
	if sum.Assets != 2 || sum.Users != 1 || sum.Database != "immich" {
		t.Fatalf("summary = %+v", sum)
	}
	if len(st.users) != 0 || len(st.assets) != 0 || len(st.albums) != 0 || len(st.people) != 0 {
		t.Fatalf("dry run wrote data: %+v", st)
	}
}

func TestImportPGDumpAllDatabaseOverride(t *testing.T) {
	dump := clusterDump(
		[]string{"legacy_photos", "immich"},
		dbSection("legacy_photos", assetCopy(decoyAssetID, "/data/library/legacy/keep.jpg")),
		dbSection("immich", assetCopy(testAssetImageID, "/data/library/ab/cd/x.jpg")),
	)
	st := &mockImportStore{}

	sum, err := ImportImmichDump(context.Background(), strings.NewReader(dump), false, st, Options{Database: "legacy_photos"})
	if err != nil {
		t.Fatalf("ImportImmichDump: %v", err)
	}
	if sum.Database != "legacy_photos" {
		t.Fatalf("summary database = %q, want legacy_photos", sum.Database)
	}
	if len(st.assets) != 1 || st.assets[0].ID != decoyAssetID {
		t.Fatalf("assets = %+v, want only the legacy_photos row", st.assets)
	}
}

func TestImportPGDumpAllDatabaseOverrideMissingFails(t *testing.T) {
	dump := clusterDump(
		[]string{"legacy_photos", "immich"},
		dbSection("legacy_photos", ""),
		dbSection("immich", ""),
	)
	_, err := ImportImmichDump(context.Background(), strings.NewReader(dump), false, &mockImportStore{}, Options{Database: "immich_v2"})
	if err == nil {
		t.Fatal("expected an error for a missing override section")
	}
	for _, want := range []string{`"immich_v2"`, `"legacy_photos"`, `"immich"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %s", err, want)
		}
	}
}

func TestImportPGDumpAllDeclaredButUndumpedSectionFails(t *testing.T) {
	dump := clusterDump(
		[]string{"legacy_photos", "immich"},
		dbSection("legacy_photos", ""),
	)
	_, err := ImportImmichDump(context.Background(), strings.NewReader(dump), false, &mockImportStore{}, Options{})
	if err == nil {
		t.Fatal("expected an error when the declared immich section is absent")
	}
	for _, want := range []string{"does not contain a dump section", `"immich"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not contain %s", err, want)
		}
	}
}

// A cluster dump without CREATE DATABASE lines (edited or produced by an older
// tool) still resolves by the \connect sections in order.
func TestImportPGDumpAllWithoutCreateDatabaseLines(t *testing.T) {
	dump := "--\n-- PostgreSQL database cluster dump\n--\n\nSET client_encoding = 'UTF8';\n\n" +
		"\\connect legacy_photos\n\nSET client_encoding = 'UTF8';\n\n" +
		assetCopy(decoyAssetID, "/data/library/decoy/decoy.jpg") +
		"\\connect immich\n\nSET client_encoding = 'UTF8';\n\n" +
		assetCopy(testAssetImageID, "/data/library/ab/cd/x.jpg") +
		"\\unrestrict fixturetoken\n"
	st := &mockImportStore{}

	sum, err := ImportImmichDump(context.Background(), strings.NewReader(dump), false, st, Options{})
	if err != nil {
		t.Fatalf("ImportImmichDump: %v", err)
	}
	if sum.Database != "immich" || len(st.assets) != 1 || st.assets[0].ID != testAssetImageID {
		t.Fatalf("assets = %+v (summary %+v), want only the immich row", st.assets, sum)
	}
}

func TestImportSingleDatabaseDumpIgnoresDatabaseOption(t *testing.T) {
	dump := "--\n-- PostgreSQL database dump\n--\n\n" + assetCopy(decoyAssetID, "/data/library/legacy.jpg")
	st := &mockImportStore{}

	sum, err := ImportImmichDump(context.Background(), strings.NewReader(dump), false, st, Options{Database: "immich"})
	if err != nil {
		t.Fatalf("ImportImmichDump: %v", err)
	}
	if sum.Database != "" || len(st.assets) != 1 || st.assets[0].ID != decoyAssetID {
		t.Fatalf("assets = %+v (summary %+v), want the single-database row", st.assets, sum)
	}
}

func TestConnectDatabaseParsing(t *testing.T) {
	cases := []struct {
		line string
		want string
		ok   bool
	}{
		{line: `\connect immich`, want: "immich", ok: true},
		{line: `\connect "immich db"`, want: "immich db", ok: true},
		{line: `\c immich`, want: "immich", ok: true},
		{line: `\connect -reuse-previous=on "dbname='template0'"`, want: "template0", ok: true},
		{line: `\connect -reuse-previous=on dbname=immich`, want: "immich", ok: true},
		{line: `\connect "public"`, want: "public", ok: true},
		{line: `\conninfo`},
		{line: `\copy public.asset from stdin`},
		{line: `\connect`},
		{line: `SET client_encoding = 'UTF8';`},
	}
	for _, tc := range cases {
		got, ok := connectDatabase([]byte(tc.line))
		if ok != tc.ok || got != tc.want {
			t.Errorf("connectDatabase(%q) = %q, %v; want %q, %v", tc.line, got, ok, tc.want, tc.ok)
		}
	}
}

func TestCreatedDatabaseParsing(t *testing.T) {
	cases := []struct {
		line string
		want string
		ok   bool
	}{
		{line: `CREATE DATABASE immich WITH TEMPLATE = template0 ENCODING = 'UTF8';`, want: "immich", ok: true},
		{line: `CREATE DATABASE "immich db" WITH TEMPLATE = template0;`, want: "immich db", ok: true},
		{line: `DROP DATABASE immich;`},
		{line: `CREATE DATABASE`},
		{line: `CREATE TABLE public.asset (id uuid);`},
	}
	for _, tc := range cases {
		got, ok := createdDatabase([]byte(tc.line))
		if ok != tc.ok || got != tc.want {
			t.Errorf("createdDatabase(%q) = %q, %v; want %q, %v", tc.line, got, ok, tc.want, tc.ok)
		}
	}
}
