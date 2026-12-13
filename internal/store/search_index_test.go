package store

// The metadata search is the one query the phone app sends with an empty body on
// a cold tab, so its plan is the difference between milliseconds and a timeout:
// a COUNT and a date-ordered page over 193k rows must both be answerable from
// one index, without opening a row the page does not return and without sorting
// a temp b-tree. The plans below are asserted, not timed, because the same query
// measures tens of milliseconds warm and minutes when the index pages are cold.

import (
	"strings"
	"testing"
)

// explainSearchPlan returns the query planner's lines for one statement.
func explainSearchPlan(t *testing.T, s *Store, q string, args ...any) []string {
	t.Helper()
	rows, err := s.reader().Query("EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		t.Fatalf("explain %q: %v", q, err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("explain scan: %v", err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("explain rows: %v", err)
	}
	return plan
}

// TestMetadataSearchPlanIsCovering pins the two indexes the unfiltered and
// type-filtered searches depend on. Both a COUNT(*) and the page itself have to
// name the index, and neither may sort in a temp b-tree.
func TestMetadataSearchPlanIsCovering(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "plan@example.com")
	notTrashed := false

	cases := []struct {
		name string
		// index is the covering index both the count and the page must use.
		index string
		// equality is the where clause the live search builds, with the type
		// filter present or absent.
		equality string
		args     []any
		filter   AssetFilter
	}{
		{
			name:     "type filter",
			index:    "idx_assets_owner_type_del_date_vis",
			equality: "a.owner_id = ? AND a.type = ? AND a.deleted_at IS NULL",
			args:     []any{u.ID, "IMAGE"},
			filter:   AssetFilter{OwnerID: u.ID, Type: "IMAGE", IsTrashed: &notTrashed, Size: 1},
		},
		{
			name:     "no type filter",
			index:    "idx_assets_owner_del_date_vis",
			equality: "a.owner_id = ? AND a.deleted_at IS NULL",
			args:     []any{u.ID},
			filter:   AssetFilter{OwnerID: u.ID, IsTrashed: &notTrashed, Size: 1},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The count: no row is returned, so the filtered column has to be in
			// the index or every matching row is opened to read it.
			where, whereArgs := assetWhere(tc.filter)
			for _, q := range []string{
				`SELECT COUNT(*) FROM assets a` + where,
				`SELECT COUNT(*) FROM assets a WHERE ` + tc.equality + ` AND a.visibility <> 'locked'`,
			} {
				args := whereArgs
				if strings.Contains(q, "visibility <> 'locked'") {
					args = tc.args
				}
				plan := strings.Join(explainSearchPlan(t, s, q, args...), "\n")
				if !strings.Contains(plan, "COVERING INDEX "+tc.index) {
					t.Fatalf("count does not scan %s as a covering index:\n%s\n%s", tc.index, q, plan)
				}
				if strings.Contains(plan, "SCAN a") {
					t.Fatalf("count scans the assets table:\n%s\n%s", q, plan)
				}
			}

			// The page: the index supplies the ordering, so rows arrive in the
			// order they are returned and the LIMIT stops the scan.
			for _, q := range []string{
				`SELECT ` + assetSelectColumns + ` FROM assets a` + where +
					` ORDER BY a.file_created_at DESC, a.id DESC LIMIT ? OFFSET ?`,
				`SELECT id, owner_id FROM assets a WHERE ` + tc.equality +
					` AND a.visibility <> 'locked'` +
					` ORDER BY a.file_created_at DESC, a.id DESC LIMIT 1 OFFSET 0`,
			} {
				args := append(append([]any{}, whereArgs...), 1, 0)
				if strings.Contains(q, "visibility <> 'locked'") {
					args = tc.args
				}
				plan := strings.Join(explainSearchPlan(t, s, q, args...), "\n")
				if !strings.Contains(plan, tc.index) {
					t.Fatalf("page does not use %s:\n%s\n%s", tc.index, q, plan)
				}
				if strings.Contains(plan, "TEMP B-TREE") {
					t.Fatalf("page still sorts every row:\n%s\n%s", q, plan)
				}
			}
		})
	}
}
