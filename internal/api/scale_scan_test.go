package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/scanner"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// seedTimeline inserts n assets in one statement so the fixture does not
// dominate the test.
func seedTimeline(t *testing.T, dbPath, ownerID string, n int) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatalf("seed open: %v", err)
	}
	defer db.Close()
	_, err = db.Exec(`WITH RECURSIVE cnt(n) AS (
			SELECT 0 UNION ALL SELECT n+1 FROM cnt WHERE n < ?
		)
		INSERT INTO assets (id, owner_id, type, original_path, original_file_name,
			file_created_at, visibility, deleted_at, size_bytes, created_at, updated_at, update_id)
		SELECT printf('scale-%07d', n), ?,
			'IMAGE',
			printf('lib/WhatsApp/Media/Sent/IMG-%07d.jpg', n),
			printf('IMG-%07d.jpg', n),
			strftime('%Y-%m-%dT%H:%M:%f', '2016-01-01T12:00:00', '+' || (n * 1571) || ' seconds') || '000000Z',
			'timeline', NULL, 2048,
			'2026-01-01T00:00:00.000000000Z', '2026-01-01T00:00:00.000000000Z', 'seed'
		FROM cnt`, n-1, ownerID)
	if err != nil {
		t.Fatalf("seed %d assets: %v", n, err)
	}
}

// slowDAV serves a library root with subdirectories and delays every PROPFIND,
// so a scan stays in flight long enough to measure the API beside it.
func slowDAV(t *testing.T, subdirs int, delay time.Duration) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "PROPFIND" {
			http.NotFound(w, r)
			return
		}
		time.Sleep(delay)
		w.Header().Set("Content-Type", `application/xml; charset="utf-8"`)
		w.WriteHeader(http.StatusMultiStatus)
		var b strings.Builder
		b.WriteString(`<?xml version="1.0" encoding="utf-8"?><d:multistatus xmlns:d="DAV:">`)
		if strings.Trim(r.URL.Path, "/") == "lib" {
			for i := 0; i < subdirs; i++ {
				fmt.Fprintf(&b, `<d:response><d:href>/lib/dir-%02d/</d:href><d:propstat><d:prop>`+
					`<d:resourcetype><d:collection/></d:resourcetype>`+
					`</d:prop><d:status>HTTP/1.1 200 OK</d:status></d:propstat></d:response>`, i)
			}
		}
		b.WriteString(`</d:multistatus>`)
		_, _ = io.WriteString(w, b.String())
	}))
}

// TestScanKeepsAPIServed reproduces the production stall: a scan on a
// 220k-asset library must not freeze /api/timeline/buckets. The old start-up
// path map load held the only SQLite connection for minutes; every request here
// has to answer within a second while the walk runs.
func TestScanKeepsAPIServed(t *testing.T) {
	if testing.Short() {
		t.Skip("scale fixture")
	}
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	user, err := st.CreateUser("scale-scan@example.com", "Scale", "correct horse battery", true, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	const rows = 220980
	seedTimeline(t, filepath.Join(dir, "stainich.db"), user.ID, rows)

	davSrv := slowDAV(t, 6, 120*time.Millisecond)
	defer davSrv.Close()
	dav, err := storage.NewClient(davSrv.URL, "", "", "", "", 0)
	if err != nil {
		t.Fatalf("dav client: %v", err)
	}
	cfg := &config.Config{
		DataDir:      dir,
		UploadPrefix: "lib",
		ScanWorkers:  1,
		Libraries: []config.LibraryConfig{
			{Name: "Library", Prefix: "lib"},
		},
	}
	scan := scanner.New(st, dav, cfg)
	thumbs := media.NewThumbCache(filepath.Join(dir, "thumbs"))
	h := New(Deps{Config: cfg, Store: st, Storage: dav, Scanner: scan, Thumbs: thumbs})
	apiSrv := httptest.NewServer(h)
	defer apiSrv.Close()

	secret, _, err := st.CreateAPIKey(user.ID, "scale-check", []string{"all"})
	if err != nil {
		t.Fatalf("create api key: %v", err)
	}

	getBuckets := func() (time.Duration, error) {
		req, err := http.NewRequest(http.MethodGet, apiSrv.URL+"/api/timeline/buckets", nil)
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+secret)
		started := time.Now()
		resp, err := http.DefaultClient.Do(req)
		elapsed := time.Since(started)
		if err != nil {
			return elapsed, err
		}
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return elapsed, readErr
		}
		if resp.StatusCode != http.StatusOK {
			return elapsed, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		var buckets []map[string]any
		if err := json.Unmarshal(body, &buckets); err != nil {
			return elapsed, fmt.Errorf("decode buckets: %w", err)
		}
		if len(buckets) == 0 {
			return elapsed, fmt.Errorf("no buckets returned for %d assets", rows)
		}
		return elapsed, nil
	}

	// Warm the cache and the SQLite statements so the measurement isolates the
	// scan's contention rather than first-call latency.
	if _, err := getBuckets(); err != nil {
		t.Fatalf("warm buckets: %v", err)
	}

	if !scan.TriggerAsync(false) {
		t.Fatal("TriggerAsync refused to start")
	}
	var worst time.Duration
	answered := 0
	for i := 0; i < 10; i++ {
		elapsed, err := getBuckets()
		if err != nil {
			t.Fatalf("buckets during scan: %v", err)
		}
		answered++
		if elapsed > worst {
			worst = elapsed
		}
		time.Sleep(100 * time.Millisecond)
	}
	if worst > time.Second {
		t.Fatalf("/api/timeline/buckets took %v during the scan, want < 1s", worst)
	}
	t.Logf("%d bucket requests during the scan, worst %v", answered, worst)

	deadline := time.Now().Add(60 * time.Second)
	for scan.Status().Running {
		if time.Now().After(deadline) {
			t.Fatal("scan did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if status := scan.Status(); status.Errors != 0 {
		t.Fatalf("scan reported %d errors, last %q", status.Errors, status.LastError)
	}
}
