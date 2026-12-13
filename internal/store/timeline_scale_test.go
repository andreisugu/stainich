package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// seedStepSeconds spaces the synthetic library over about eleven years, the span
// of a real photo collection, without a per-row round trip.
const seedStepSeconds = 1571

var seedBase = time.Date(2016, time.January, 1, 12, 0, 0, 0, time.UTC)

// seedLargeLibrary inserts n timeline assets in one statement, so a scale test
// spends its budget on the query under test instead of on fsyncs.
func seedLargeLibrary(t *testing.T, s *Store, ownerID string, n int) map[string]int {
	t.Helper()
	_, err := s.db.Exec(`WITH RECURSIVE cnt(n) AS (
			SELECT 0 UNION ALL SELECT n+1 FROM cnt WHERE n < ?
		)
		INSERT INTO assets (id, owner_id, type, original_path, original_file_name,
			file_created_at, visibility, deleted_at, size_bytes, created_at, updated_at, update_id)
		SELECT printf('seed-%07d', n), ?,
			'IMAGE',
			printf('Gallery/WhatsApp/Media/%s/IMG-%07d.jpg',
				CASE WHEN n < ? THEN 'Sent' ELSE 'Archive' END, n),
			printf('IMG-%07d.jpg', n),
			strftime('%Y-%m-%dT%H:%M:%f', ?, '+' || (n * ?) || ' seconds') || '000000Z',
			'timeline', NULL, 1024,
			'2026-01-01T00:00:00.000000000Z', '2026-01-01T00:00:00.000000000Z', 'seed-update'
		FROM cnt`, n-1, ownerID, 34861, seedBase.Format("2006-01-02T15:04:05"), seedStepSeconds)
	if err != nil {
		t.Fatalf("seed %d assets: %v", n, err)
	}
	want := make(map[string]int, 132)
	for i := 0; i < n; i++ {
		created := seedBase.Add(time.Duration(i*seedStepSeconds) * time.Second)
		want[created.Format("2006-01")]++
	}
	return want
}

// TestTimeBucketsScale220k pins the interactive budget for the timeline
// endpoint on a library the size of the production one. The old strftime()
// GROUP BY took 5-11 s on the live 1 vCPU VM; the endpoint must answer well
// under a second so the mobile app's first screen is not a stall.
func TestTimeBucketsScale220k(t *testing.T) {
	if testing.Short() {
		t.Skip("scale fixture")
	}
	s, err := Open(filepath.Join(t.TempDir(), "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()

	u, err := s.CreateUser("scale@example.com", "Scale", "correct horse battery", true, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	const rows = 220980
	wantBuckets := seedLargeLibrary(t, s, u.ID, rows)
	notTrashed := false

	// The first call warms the page cache and the prepared statement.
	if _, err := s.GetTimeBuckets(u.ID, "", nil, &notTrashed, "timeline", "desc"); err != nil {
		t.Fatalf("warm buckets: %v", err)
	}

	var best time.Duration
	for i := 0; i < 3; i++ {
		started := time.Now()
		buckets, err := s.GetTimeBuckets(u.ID, "", nil, &notTrashed, "timeline", "desc")
		elapsed := time.Since(started)
		if err != nil {
			t.Fatalf("GetTimeBuckets: %v", err)
		}
		t.Logf("run %d: %v over %d buckets", i+1, elapsed, len(buckets))
		if i == 0 || elapsed < best {
			best = elapsed
		}
		total := 0
		for _, b := range buckets {
			if b.Count <= 0 {
				t.Fatalf("bucket %q has count %d", b.TimeBucket, b.Count)
			}
			if len(b.TimeBucket) != len("2006-01-01T00:00:00.000Z") {
				t.Fatalf("bucket %q is not an Immich time bucket", b.TimeBucket)
			}
			total += b.Count
		}
		if total != rows {
			t.Fatalf("bucket total = %d, want %d", total, rows)
		}
		if len(buckets) != len(wantBuckets) {
			t.Fatalf("bucket count = %d, want %d", len(buckets), len(wantBuckets))
		}
		if buckets[0].TimeBucket <= buckets[len(buckets)-1].TimeBucket {
			t.Fatalf("buckets not descending: first %q last %q",
				buckets[0].TimeBucket, buckets[len(buckets)-1].TimeBucket)
		}
	}
	if best > time.Second {
		t.Fatalf("GetTimeBuckets best run = %v on %d rows, want < 1s", best, rows)
	}
}

// TestTimeBucketsQueryPinsCoveringIndex keeps the query shape honest: a
// regression back to a per-row strftime() or to a plain owner index turns the
// endpoint into a table scan and must fail here, not only on the live VM.
func TestTimeBucketsQueryPinsCoveringIndex(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "pin@example.com")
	notTrashed := false

	q, args := timeBucketsQuery(AssetFilter{
		OwnerID:    u.ID,
		Visibility: "timeline",
		IsTrashed:  &notTrashed,
	}, "desc")
	rows, err := s.reader().Query("EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			rows.Close()
			t.Fatalf("explain scan: %v", err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("explain close: %v", err)
	}
	joined := strings.Join(plan, "\n")
	if !strings.Contains(joined, "idx_assets_timeline_month") {
		t.Fatalf("bucket query does not use idx_assets_timeline_month:\n%s", joined)
	}
	if strings.Contains(joined, "SCAN a") {
		t.Fatalf("bucket query scans the assets table:\n%s", joined)
	}
	if strings.Contains(joined, "TEMP B-TREE") {
		t.Fatalf("bucket query still sorts every row:\n%s", joined)
	}
}

// TestPathSizesInDirScale220k pins the per-directory lookup the scanner now
// uses instead of a whole-library map: one covering-index range scan over a
// production-sized flat directory must stay cheap and must not materialise the
// rest of the library.
func TestPathSizesInDirScale220k(t *testing.T) {
	if testing.Short() {
		t.Skip("scale fixture")
	}
	s, err := Open(filepath.Join(t.TempDir(), "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer s.Close()

	u, err := s.CreateUser("paths@example.com", "Paths", "correct horse battery", true, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	const rows = 220980
	seedLargeLibrary(t, s, u.ID, rows)

	// Warm the index pages, then measure the lookup for the largest real
	// directory (34,861 entries) the walker has to compare.
	const biggestDir = 34861
	if _, err := s.PathSizesInDir("Gallery/WhatsApp/Media/Sent"); err != nil {
		t.Fatalf("warm PathSizesInDir: %v", err)
	}
	var best time.Duration
	for i := 0; i < 3; i++ {
		started := time.Now()
		sizes, err := s.PathSizesInDir("Gallery/WhatsApp/Media/Sent")
		elapsed := time.Since(started)
		if err != nil {
			t.Fatalf("PathSizesInDir: %v", err)
		}
		if len(sizes) != biggestDir {
			t.Fatalf("direct children = %d, want %d", len(sizes), biggestDir)
		}
		t.Logf("run %d: %v for %d paths", i+1, elapsed, len(sizes))
		if i == 0 || elapsed < best {
			best = elapsed
		}
	}
	if best > time.Second {
		t.Fatalf("PathSizesInDir best run = %v on %d paths, want < 1s", best, biggestDir)
	}
}
