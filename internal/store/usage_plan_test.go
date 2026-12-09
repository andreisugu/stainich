package store

import (
	"strings"
	"testing"
)

// TestUserUsageQueryPinsCoveringIndex keeps the storage totals off the assets
// table: on the live 221k-asset library the old owner index fetched every row
// for type and size, costing seconds on each auth-user sync and stats call.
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
	if !strings.Contains(joined, "idx_assets_owner_usage") {
		t.Fatalf("usage query does not use idx_assets_owner_usage:\n%s", joined)
	}
}
