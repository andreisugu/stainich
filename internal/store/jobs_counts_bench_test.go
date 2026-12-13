package store

// Reproduction for the /api/jobs and /api/queues latency: the handlers asked
// the store for one job type at a time, so a response with N queues paid N
// grouped COUNTs over the jobs table. QueueCounts answers all of them in one
// scan, and these measurements are the before/after that the fix rests on.
//
// The fixture is a 120k-row jobs table over twelve types, so the slope of the
// loop is visible. It lives in a temporary directory, which on this machine is
// RAM-backed: the numbers below are therefore the CPU floor, not what the
// deployment pays. There the same per-type scans come off the device one at a
// time and measured 2.3 s + 32.7 s + 49.9 s for the three live queues, against
// 90 ms warm and 1.4 s cold for the single scan. docs/api-parity.md carries
// those live numbers; this file carries the shape.

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

// benchJobTypes is the number of job types the per-type loop walks. The live
// deployment reports three (faceDetection, ocr, smartSearch), but the loop's
// cost is one scan per entry in whatever list the caller passes.
const benchJobTypes = 12

// benchJobRows matches the live jobs table (116k rows) rounded up.
const benchJobRows = 120000

func benchJobTypeName(i int) string { return fmt.Sprintf("type%02d", i) }

// seedBenchJobs bulk-loads benchJobRows rows spread evenly over benchJobTypes
// types and the four statuses the queues report.
func seedBenchJobs(tb testing.TB, s *Store) {
	tb.Helper()
	statuses := []string{"queued", "claimed", "done", "failed"}
	tx, err := s.db.Begin()
	if err != nil {
		tb.Fatalf("begin: %v", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO jobs (id, type, asset_id, status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		tb.Fatalf("prepare: %v", err)
	}
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < benchJobRows; i++ {
		jobType := benchJobTypeName(i % benchJobTypes)
		status := statuses[(i/benchJobTypes)%len(statuses)]
		created := base.Add(time.Duration(i) * time.Second).Format(timeLayout)
		if _, err := stmt.Exec(fmt.Sprintf("job-%06d", i), jobType, fmt.Sprintf("asset-%06d", i),
			status, created, created); err != nil {
			tb.Fatalf("insert job %d: %v", i, err)
		}
	}
	if err := stmt.Close(); err != nil {
		tb.Fatalf("close stmt: %v", err)
	}
	if err := tx.Commit(); err != nil {
		tb.Fatalf("commit: %v", err)
	}
	// The live table has statistics, which is what lets the planner choose an
	// index for a per-type count at all. Without them the comparison would
	// measure a planner difference instead of the loop.
	if _, err := s.db.Exec(`ANALYZE`); err != nil {
		tb.Fatalf("analyze: %v", err)
	}
}

func newBenchStore(tb testing.TB) *Store {
	tb.Helper()
	s, err := Open(filepath.Join(tb.TempDir(), "stainich.db"))
	if err != nil {
		tb.Fatalf("Open: %v", err)
	}
	tb.Cleanup(func() { _ = s.Close() })
	seedBenchJobs(tb, s)
	return s
}

// legacyLoop is what /api/jobs did per queue: one grouped count for the type and
// one meta lookup for its pause flag.
func legacyLoop(tb testing.TB, s *Store) {
	tb.Helper()
	for i := 0; i < benchJobTypes; i++ {
		jobType := benchJobTypeName(i)
		if _, err := s.QueueStatistics(jobType); err != nil {
			tb.Fatalf("QueueStatistics(%s): %v", jobType, err)
		}
	}
}

// groupedPath is what /api/jobs does now: one scan for every type, one meta
// query for every pause flag.
func groupedPath(tb testing.TB, s *Store) {
	tb.Helper()
	if _, err := s.QueueCounts(); err != nil {
		tb.Fatalf("QueueCounts: %v", err)
	}
	s.QueuePausedNames()
}

// TestQueueCountsAgree pins the two answers together: the grouped scan must
// report exactly what the per-type counts report, or the cheaper path would be
// a different answer rather than the same one. Paused is left out of the
// comparison because it is the handler's flag, not a status in jobs, and this
// fixture pauses nothing.
func TestQueueCountsAgree(t *testing.T) {
	s := newBenchStore(t)
	counts, err := s.QueueCounts()
	if err != nil {
		t.Fatalf("QueueCounts: %v", err)
	}
	total := 0
	for jobType, stats := range counts {
		perType, err := s.QueueStatistics(jobType)
		if err != nil {
			t.Fatalf("QueueStatistics(%s): %v", jobType, err)
		}
		if stats != perType {
			t.Fatalf("%s: grouped %+v, per-type %+v", jobType, stats, perType)
		}
		total += stats.Waiting + stats.Active + stats.Completed + stats.Failed
	}
	if total != benchJobRows {
		t.Fatalf("counts sum to %d, want %d", total, benchJobRows)
	}
	if len(counts) != benchJobTypes {
		t.Fatalf("%d types counted, want %d", len(counts), benchJobTypes)
	}
}

// TestQueueCountsTiming prints both costs once, so the docs quote a measurement
// rather than an extrapolation from the benchmarks.
func TestQueueCountsTiming(t *testing.T) {
	if testing.Short() {
		t.Skip("seeds 120k rows")
	}
	s := newBenchStore(t)

	start := time.Now()
	legacyLoop(t, s)
	loop := time.Since(start)

	start = time.Now()
	groupedPath(t, s)
	grouped := time.Since(start)

	t.Logf("per-type loop (%d types, %d statements): %s", benchJobTypes, benchJobTypes*2, loop)
	t.Logf("one grouped scan plus one pause lookup (2 statements): %s", grouped)
	if grouped > 0 {
		t.Logf("ratio: %.1fx", float64(loop)/float64(grouped))
	}
}

func BenchmarkQueueStatisticsPerTypeLoop(b *testing.B) {
	s := newBenchStore(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		legacyLoop(b, s)
	}
}

func BenchmarkQueueCountsGrouped(b *testing.B) {
	s := newBenchStore(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		groupedPath(b, s)
	}
}
