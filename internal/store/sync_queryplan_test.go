package store

import (
	"strings"
	"testing"
)

// syncPlanProbe is one sync cursor query and the index that has to answer it.
type syncPlanProbe struct {
	name  string
	query string
	args  []any
	// want lists the plan fragments the query must produce. Naming the index is
	// the point: "not a full scan" alone would still pass a plan that walked the
	// owner's whole asset index and sorted the matches, which is exactly the
	// shape that made the live stream unusable.
	want []string
	// allowTempBTee permits a sort. The two stack streams group the stacked rows
	// and must order the groups; the memory link stream orders a fixed-size
	// table. Everything else has to arrive in cursor order from an index.
	allowTempBTee bool
	// reject lists plan fragments that must not appear. It is how the stack
	// streams keep their primary lookup off the owner's dated timeline index,
	// which read the whole library once per stack.
	reject []string
}

// libraryTables are the tables a sync page must never scan. A page is supposed
// to touch the rows past the cursor plus one lookup each; touching one of these
// whole tables is the regression this test exists for.
var libraryTables = []string{
	"assets", "asset_exif", "asset_faces", "asset_ocr",
	"asset_edits", "asset_metadata", "sync_deletes", "people", "album_assets",
}

// TestSyncQueryPlans pins the plan of every query /api/sync/stream pages with.
//
// Wall clock cannot guard these: the same plan measures milliseconds warm and
// seconds cold, and a small test library never shows the difference. The shape
// can be checked offline, and the shape is what regressed — the OCR, edits and
// metadata streams drove their joins from assets, so each 64-row page scanned
// every asset the owner had and sorted the matches, and the partner streams
// joined partners into the asset scan, so a user with no partners still walked
// the whole library.
func TestSyncQueryPlans(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()

	owner := mustUser(t, s, "sync-plans@example.com")
	partner := mustUser(t, s, "sync-plans-partner@example.com")
	partnerA := partner.ID
	partnerB := mustUser(t, s, "sync-plans-partner-b@example.com").ID
	one, two := stringArgs([]string{partnerA}), stringArgs([]string{partnerA, partnerB})

	cases := []syncPlanProbe{
		{
			name:  "ListAssetsAfter",
			query: listAssetsAfterSQL,
			args:  []any{owner.ID, "", 500},
			want:  []string{"USING INDEX idx_assets_owner_update"},
		},
		{
			name:  "ListAssetExifsAfter",
			query: listAssetExifsAfterSQL,
			args:  []any{owner.ID, "", 500},
			want:  []string{"USING INDEX idx_asset_exif_update"},
		},
		{
			name:  "ListPartnerAssetsAfter/one partner",
			query: partnerAssetsAfterSQL(len(one)),
			args:  append(append([]any{}, one...), "", 500),
			want:  []string{"USING INDEX idx_assets_owner_update"},
		},
		{
			// One owner is an equality on idx_assets_owner_update, so the page
			// arrives in cursor order. Two owners cannot: nothing orders rows
			// across owners, so SQLite merges the two ranges and sorts. That
			// sort is bounded by the rows past the cursor in the shared
			// libraries and only happens when a partnership exists at all,
			// which beats walking every asset to find the partner ones.
			name:          "ListPartnerAssetsAfter/two partners",
			query:         partnerAssetsAfterSQL(len(two)),
			args:          append(append([]any{}, two...), "", 500),
			want:          []string{"USING INDEX idx_assets_owner_update"},
			allowTempBTee: true,
		},
		{
			name:  "ListPartnerAssetExifsAfter/one partner",
			query: partnerAssetExifsAfterSQL(len(one)),
			args:  append(append([]any{}, one...), "", 500),
			want:  []string{"USING INDEX idx_asset_exif_update"},
		},
		{
			// Same cross-owner ordering as the asset page above.
			name:          "ListPartnerAssetExifsAfter/two partners",
			query:         partnerAssetExifsAfterSQL(len(two)),
			args:          append(append([]any{}, two...), "", 500),
			want:          []string{"USING INDEX idx_asset_exif_update"},
			allowTempBTee: true,
		},
		{
			name:          "ListStacksAfter",
			query:         listStacksAfterSQL,
			args:          []any{owner.ID, "", 500},
			want:          []string{"USING INDEX idx_assets_stack"},
			allowTempBTee: true,
			reject:        []string{"idx_assets_owner_del_date_vis"},
		},
		{
			name:          "ListPartnerStacksAfter/one partner",
			query:         partnerStacksAfterSQL(len(one)),
			args:          append(append([]any{}, one...), "", 500),
			want:          []string{"USING INDEX idx_assets_stack"},
			allowTempBTee: true,
			reject:        []string{"idx_assets_owner_del_date_vis"},
		},
		{
			name:  "ListAssetOcrAfter",
			query: listAssetOcrAfterSQL(),
			args:  []any{owner.ID, "", 500},
			want:  []string{"USING INDEX idx_asset_ocr_update"},
		},
		{
			name:  "ListAssetEditsAfter",
			query: listAssetEditsAfterSQL(),
			args:  []any{owner.ID, "", 500},
			want:  []string{"USING INDEX idx_asset_edits_update"},
		},
		{
			name:  "ListAssetMetadataAfter",
			query: listAssetMetadataAfterSQL(),
			args:  []any{owner.ID, "", 500},
			want:  []string{"USING INDEX idx_asset_metadata_update"},
		},
		{
			name:  "ListAlbumAssetsAfter",
			query: listAlbumAssetsAfterSQL,
			args:  []any{owner.ID, owner.ID, "", 500},
			want:  []string{"USING INDEX idx_album_assets_update"},
		},
		{
			// The album pin moves update_id, which is what carries it to the
			// phone, so this stream has to keep paging in cursor order once a
			// user starts pinning. The correlated live-count subquery in
			// albumSelectColumns rides along and probes album_assets by its
			// primary key; it must not turn the page into a sort.
			name:  "ListAlbumsAfter",
			query: listAlbumsAfterSQL,
			args:  []any{owner.ID, owner.ID, ""},
			want:  []string{"USING INDEX idx_albums_update"},
		},
		{
			// The album v2 and album-exif streams page album links and then read
			// the asset rows they named. This is that read: it must stay a
			// primary-key seek per row, never a scan of assets.
			name:  "syncAssetsByIDsSQL",
			query: syncAssetsByIDsSQL + placeholders(2) + ")",
			args:  []any{"asset-a", "asset-b"},
			want:  []string{"SEARCH a"},
			reject: []string{
				"SCAN ",
			},
		},
		{
			name:  "ListAssetFacesAfter",
			query: listAssetFacesAfterSQL,
			args:  []any{owner.ID, "", 500},
			want:  []string{"USING INDEX idx_asset_faces_update"},
		},
		{
			name:  "ListPeopleAfterLimit",
			query: listPeopleAfterSQL,
			args:  []any{owner.ID, "", 500},
			want:  []string{"USING INDEX idx_people_owner_update"},
		},
		{
			name:  "ListSyncDeletesAfter/typed",
			query: listSyncDeletesAfterSQL(true),
			args:  []any{owner.ID, "", "AssetDeleteV1"},
			want:  []string{"USING INDEX idx_sync_deletes_owner"},
		},
		{
			name:  "ListPartnerSyncDeletesAfter/one partner",
			query: partnerSyncDeletesAfterSQL(len(one)),
			args:  append(append([]any{}, one...), "AssetDeleteV1", ""),
			want:  []string{"USING INDEX idx_sync_deletes_owner"},
		},
		{
			name:  "ListPartnerTombstonesAfter",
			query: listPartnerTombstonesAfterSQL,
			args:  []any{owner.ID, owner.ID, ""},
			want:  []string{"USING INDEX idx_sync_deletes_update"},
		},
		{
			name:  "ListMemoriesAfter",
			query: listMemoriesAfterSQL,
			args:  []any{owner.ID, "", 500},
			want:  []string{"USING INDEX idx_memories_update"},
		},
		{
			name:          "ListMemoryAssetsAfter",
			query:         listMemoryAssetsAfterSQL,
			args:          []any{owner.ID, "", 500},
			want:          []string{"USING INDEX idx_memories_update"},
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
			if field, scanned := scansTable(line); scanned && containsString(libraryTables, field) {
				t.Errorf("%s: full scan of %s:\n%s", tc.name, field, plan)
			}
			if strings.Contains(line, "TEMP B-TREE") && !tc.allowTempBTee {
				t.Errorf("%s: sorts its page:\n%s", tc.name, plan)
			}
		}
	}

	// The partner short-circuit: a user with no partnerships must be answered
	// without reading assets at all, which is what makes the single-user account
	// the cheap case instead of the most expensive one.
	owners, err := s.partnerOwnerIDs(owner.ID)
	if err != nil {
		t.Fatalf("partnerOwnerIDs: %v", err)
	}
	if len(owners) != 0 {
		t.Fatalf("a user with no partners has owners %v", owners)
	}
	if _, err := s.AddPartner(partner.ID, owner.ID); err != nil {
		t.Fatalf("add partner: %v", err)
	}
	owners, err = s.partnerOwnerIDs(owner.ID)
	if err != nil {
		t.Fatalf("partnerOwnerIDs: %v", err)
	}
	if len(owners) != 1 || owners[0] != partner.ID {
		t.Fatalf("partner owners = %v, want [%s]", owners, partner.ID)
	}
	// Every partner stream is empty for the user with no partners, and none of
	// them reaches the library to find that out.
	stranger := mustUser(t, s, "sync-plans-stranger@example.com")
	if got, err := s.ListPartnerAssetsAfter(stranger.ID, "", 500); err != nil || len(got) != 0 {
		t.Fatalf("partner assets for a stranger = %d rows, %v", len(got), err)
	}
	if got, err := s.ListPartnerAssetExifsAfter(stranger.ID, "", 500); err != nil || len(got) != 0 {
		t.Fatalf("partner exifs for a stranger = %d rows, %v", len(got), err)
	}
	if got, err := s.ListPartnerStacksAfter(stranger.ID, "", 500); err != nil || len(got) != 0 {
		t.Fatalf("partner stacks for a stranger = %d rows, %v", len(got), err)
	}
	if got, err := s.ListPartnerSyncDeletesAfter(stranger.ID, "AssetDeleteV1", ""); err != nil || len(got) != 0 {
		t.Fatalf("partner deletes for a stranger = %d rows, %v", len(got), err)
	}
}

// TestQueueQueryPlans pins the two statements the admin queue view runs.
//
// JobDepths groups every job by type and reads its status, lease and created_at;
// JobStatus groups the same table by status. Both have to be answered by
// idx_jobs_depth — which carries those four columns with type leading — as a
// covering scan with no temp b-tree, because the queue view polls them every few
// seconds while the table holds 60k rows.
func TestQueueQueryPlans(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()

	depthQuery, depthArgs := jobDepthsQuery("")
	cases := []struct {
		name  string
		query string
		args  []any
		want  []string
	}{
		{
			name:  "JobDepths/all types",
			query: depthQuery,
			args:  depthArgs,
			want:  []string{"USING COVERING INDEX idx_jobs_depth"},
		},
		{
			name:  "JobDepths/one type",
			query: func() string { q, _ := jobDepthsQuery("ocr"); return q }(),
			args:  func() []any { _, a := jobDepthsQuery("ocr"); return a }(),
			want:  []string{"USING COVERING INDEX idx_jobs_depth"},
		},
		{
			name:  "JobStatus",
			query: jobStatusQuery,
			want:  []string{"USING COVERING INDEX"},
		},
	}
	for _, tc := range cases {
		plan := strings.Join(explainPlan(t, s, tc.query, tc.args...), "\n")
		for _, want := range tc.want {
			if !strings.Contains(plan, want) {
				t.Errorf("%s: plan lost %q:\n%s", tc.name, want, plan)
			}
		}
		if strings.Contains(plan, "TEMP B-TREE") {
			t.Errorf("%s: groups through a temp b-tree:\n%s", tc.name, plan)
		}
		// A covering index scan is the point; reading the table itself is not.
		for _, line := range strings.Split(plan, "\n") {
			if table, scanned := scansTable(line); scanned && table == "jobs" {
				t.Errorf("%s: scans the jobs table instead of an index:\n%s", tc.name, plan)
			}
		}
	}
}

// scansTable reports whether a plan line is a table scan, and of which table or alias. A scan that walks an index instead of the table is not one: the stack
// stream has to walk idx_assets_stack, and that is the fix, not the bug.
func scansTable(line string) (string, bool) {
	if !strings.Contains(line, "SCAN ") || strings.Contains(line, "USING") {
		return "", false
	}
	_, rest, ok := strings.Cut(line, "SCAN ")
	if !ok {
		return "", false
	}
	field, _, _ := strings.Cut(rest, " ")
	return field, true
}

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}
