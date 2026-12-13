package store

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// hotPathProbe is one statement on the upload or first-paint path, and the plan
// it must keep.
type hotPathProbe struct {
	name  string
	query string
	args  []any
	// want lists the plan fragments the statement must produce. Naming the index
	// is the point: "not a full scan" alone would still pass a plan that walked a
	// 221k-row index, which is the shape both of these bugs had.
	want []string
	// reject lists fragments that must not appear — the index the planner reaches
	// for when the statistics mislead it, or one that reads the wrong table.
	reject []string
	// allowTempBTee permits a sort. The two checksum and scanner lookups sort the
	// handful of rows they matched, the folder and duplicate pages sort one page,
	// and the place list sorts its own small summary table. Everything else has to
	// arrive in cursor order from an index.
	allowTempBTee bool
}

// TestUploadAndHotPathQueryPlans pins the plans of the statements an upload and
// the first screens run, on a library that is skewed the way the live one is.
//
// Wall clock cannot guard these: the queries measure milliseconds on an empty
// test database and seconds on a real library, and the difference is the plan.
//
// The skew matters as much as the query. On the live library sqlite_stat1 said
// 220,976 rows share one device id, so an index seek on the device looked no
// better than walking the owner's dated timeline index, and the scanner lookup
// measured 1,426 ms inside POST /api/assets. GetAssetByChecksum is planned the
// same way for the same reason — the planner reaches for
// idx_assets_owner_del_date_vis and reads every asset the owner has — and it runs
// three times per upload, so both statements name the index that carries their
// equality columns instead of leaving the choice to statistics that mislead.
// This test seeds the skew and runs ANALYZE, so a change that drops one of those
// hints is planned against statistics that look like the live ones and fails
// here rather than as a 60-second upload.
//
// The sync cursor streams keep their own guard in TestSyncQueryPlans.
func TestUploadAndHotPathQueryPlans(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "hotpath-plans@example.com")
	now := time.Now().UTC()

	// The scanner rows are what an incoming upload is compared against.
	const scannerName = "IMG_0007.dng"
	const scannerSize = 4242
	seedSkewedLibrary(t, s, owner, now, scannerName, scannerSize)
	seedClaimableJobs(t, s, now)

	cityQuery, cityArgs := representativeCityAssetQuery(owner.ID, "Berlin", "Germany")
	cases := []hotPathProbe{
		{
			name:  "FindScannerCandidates",
			query: findScannerCandidatesSQL,
			args:  []any{owner.ID, scannerName, scannerSize},
			want:  []string{"USING INDEX idx_assets_device"},
			// The dated timeline index is what the planner prefers when it believes
			// the device ids are unselective, and it reads the whole library.
			reject:        []string{"idx_assets_owner_del_date_vis"},
			allowTempBTee: true,
		},
		{
			name:          "GetAssetByChecksum",
			query:         getAssetByChecksumSQL,
			args:          []any{owner.ID, "sum-bulk-000"},
			want:          []string{"USING INDEX idx_assets_checksum"},
			reject:        []string{"idx_assets_owner_del_date_vis"},
			allowTempBTee: true,
		},
		{
			// Every worker names the types it handles, and with an equality on
			// status and type the page arrives in created_at order from the index.
			name:  "ClaimJobs/queued/typed",
			query: claimJobsSQL(claimJobsQueuedFrom, " AND type IN (?)"),
			args:  []any{"w", "token", now, now, "face", 10},
			want:  []string{"SEARCH jobs USING INDEX idx_jobs_claim"},
		},
		{
			// A claim with no type list is "anything queued": idx_jobs_claim would
			// then walk all 54,894 queued rows of the live library and sort them
			// inside the writer transaction, so the queued index answers instead.
			name:  "ClaimJobs/queued/any type",
			query: claimJobsSQL(claimJobsQueuedAnyTypeFrom, ""),
			args:  []any{"w", "token", now, now, 10},
			want:  []string{"USING INDEX idx_jobs_queued"},
		},
		{
			// A crashed worker's lease is reclaimed through the same status and
			// type seek, so a stuck job costs one row, not a queue walk.
			name:  "ClaimJobs/expired/typed",
			query: claimJobsSQL(claimJobsExpiredFrom, " AND type IN (?)"),
			args:  []any{"w", "token", now, now, now, "face", 10},
			want:  []string{"SEARCH jobs USING INDEX idx_jobs_claim"},
		},
		{
			name:          "DuplicateGroups",
			query:         storedDuplicateGroupsSQL,
			args:          []any{owner.ID},
			want:          []string{"USING INDEX idx_asset_duplicates_owner"},
			reject:        []string{"idx_assets_checksum"},
			allowTempBTee: true,
		},
		{
			name:  "RepresentativeCityAsset",
			query: cityQuery,
			args:  cityArgs,
			want:  []string{"USING INDEX idx_asset_exif_city"},
			// The country index is the broader of the two: a (city, country) pair
			// the library does not hold would walk every row of the country.
			reject: []string{"idx_asset_exif_country"},
		},
		{
			name:          "GetDistinctCities",
			query:         distinctCitiesSQL,
			args:          []any{owner.ID},
			want:          []string{"SEARCH asset_city_counts"},
			reject:        []string{"asset_exif"},
			allowTempBTee: true,
		},
		{
			name:          "AssetsInFolder",
			query:         assetsInFolderSQL,
			args:          []any{owner.ID, "immich/library", 100},
			want:          []string{"USING INDEX idx_assets_owner_folder"},
			allowTempBTee: true,
		},
	}

	for _, tc := range cases {
		plan := strings.Join(explainPlan(t, s, tc.query, tc.args...), "\n")
		for _, want := range tc.want {
			if !strings.Contains(plan, want) {
				t.Errorf("%s: plan lost %q:\n%s", tc.name, want, plan)
			}
		}
		for _, bad := range tc.reject {
			if strings.Contains(plan, bad) {
				t.Errorf("%s: plan fell back to %s:\n%s", tc.name, bad, plan)
			}
		}
		for _, line := range strings.Split(plan, "\n") {
			if field, scanned := scansTable(line); scanned && containsString(hotPathTables, field) {
				t.Errorf("%s: full scan of %s:\n%s", tc.name, field, plan)
			}
			if strings.Contains(line, "TEMP B-TREE") && !tc.allowTempBTee {
				t.Errorf("%s: sorts its page:\n%s", tc.name, plan)
			}
		}
	}
}

// hotPathTables are the tables an upload or a first paint must never scan. jobs
// is on the list because a claim runs inside a writer transaction: walking the
// queue there starves every other request, which is how the server died the first
// time a worker stalled.
var hotPathTables = []string{"assets", "asset_exif", "jobs", "asset_duplicates", "asset_city_counts"}

// seedSkewedLibrary writes the shape the live library has, then runs ANALYZE so
// the planner has statistics to be misled by: most rows share one device id
// because every import path leaves it empty, and only a handful come from the
// library scanner.
func seedSkewedLibrary(t *testing.T, s *Store, owner *User, now time.Time, scannerName string, scannerSize int64) {
	t.Helper()
	const bulk = 500
	for i := 0; i < bulk; i++ {
		a := mustAsset(t, s, owner.ID, fmt.Sprintf("bulk-%03d.jpg", i), now, fmt.Sprintf("sum-bulk-%03d", i))
		if _, err := s.db.Exec(`UPDATE assets SET device_id = '' WHERE id = ?`, a.ID); err != nil {
			t.Fatalf("clear device id of %s: %v", a.ID, err)
		}
	}
	for i := 0; i < 3; i++ {
		name := fmt.Sprintf("scan-%d.dng", i)
		if i == 0 {
			name = scannerName
		}
		a := mustAsset(t, s, owner.ID, name, now, fmt.Sprintf("sum-scan-%d", i))
		if _, err := s.db.Exec(`UPDATE assets SET device_id = 'piclite-scanner', size_bytes = ? WHERE id = ?`,
			scannerSize, a.ID); err != nil {
			t.Fatalf("mark %s as a scanner row: %v", name, err)
		}
	}
	if _, err := s.db.Exec(`ANALYZE`); err != nil {
		t.Fatalf("ANALYZE: %v", err)
	}
}

// seedClaimableJobs fills a queue and a handful of live leases, so the claim
// statements are planned against a queue that has rows to sort. An empty queue
// leaves sqlite_stat1 without entries and the planner guesses.
func seedClaimableJobs(t *testing.T, s *Store, now time.Time) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if _, err := s.db.Exec(`INSERT INTO jobs(id, type, asset_id, status, created_at, updated_at)
			VALUES(?, 'face', ?, 'queued', ?, ?)`,
			fmt.Sprintf("job-q-%03d", i), fmt.Sprintf("seed-%03d", i),
			ts(now.Add(time.Duration(i)*time.Second)), ts(now)); err != nil {
			t.Fatalf("seed queued job: %v", err)
		}
	}
	for i := 0; i < 20; i++ {
		if _, err := s.db.Exec(`INSERT INTO jobs(id, type, asset_id, status, claimed_by, lease_id, lease_until, created_at, updated_at)
			VALUES(?, 'face', ?, 'claimed', 'worker', 'lease', ?, ?, ?)`,
			fmt.Sprintf("job-c-%03d", i), fmt.Sprintf("claimed-%03d", i),
			ts(now.Add(-time.Hour)), ts(now), ts(now)); err != nil {
			t.Fatalf("seed claimed job: %v", err)
		}
	}
	if _, err := s.db.Exec(`ANALYZE`); err != nil {
		t.Fatalf("ANALYZE jobs: %v", err)
	}
}
