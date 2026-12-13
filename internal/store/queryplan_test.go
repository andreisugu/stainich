package store

import "testing"

// explainPlan returns the EXPLAIN QUERY PLAN detail lines for one statement, so a
// test can assert which index answered it. Wall clock is not a usable guard for a
// query shape: the same plan measures milliseconds warm and seconds cold, and a
// small test database never shows the difference at all.
func explainPlan(t *testing.T, s *Store, query string, args ...any) []string {
	t.Helper()
	rows, err := s.reader().Query("EXPLAIN QUERY PLAN "+query, args...)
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
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("explain rows: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("explain close: %v", err)
	}
	return plan
}
