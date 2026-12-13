package store

import (
	"strings"
	"testing"
)

// TestUserUsageQueryPinsCoveringIndex keeps the storage totals off the assets
// table: the query that answered it before the aggregate existed walked 221,315
// index entries for type and size, which measured 12.5 s for the first
// /users/me on the live library. The plan must be a primary-key search of
// asset_usage_counts, with no "SCAN assets" anywhere in it.
func TestUserUsageQueryPinsCoveringIndex(t *testing.T) {
	s := newTestStore(t)

	rows, err := s.reader().Query("EXPLAIN QUERY PLAN "+userUsageSQL, "owner")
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
	if !strings.Contains(joined, "asset_usage_counts") {
		t.Fatalf("usage query does not read asset_usage_counts:\n%s", joined)
	}
	if strings.Contains(joined, "SCAN assets") {
		t.Fatalf("usage query scans the assets table:\n%s", joined)
	}
	if !strings.Contains(joined, "USING PRIMARY KEY (owner_id=?)") {
		t.Fatalf("usage query is not a primary-key lookup on the owner:\n%s", joined)
	}
}
