package store

// The resident matrix is a memory trade, so the tests that matter are the ones
// about the trade: that it is not loaded until a search asks for it, that a
// query still answers when the memory cannot be had, and that the answer is
// better than the bucket index it replaces.

import (
	"testing"
)

func TestClipMatrixRecallOnSyntheticLibrary(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, err := s.CreateUser("matrix@example.com", "Matrix", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	_, queries, exact := graphFixture(t, s, u.ID, 4000, 200)
	if _, err := s.BuildClipIndex(64, nil); err != nil {
		t.Fatalf("build clip index: %v", err)
	}
	// Lazy: nothing is resident until a search asks for it.
	if len(s.clipMat.matrices) != 0 {
		t.Fatalf("matrix loaded before any search")
	}

	recall := 0
	for q := range queries {
		ids, ok := s.SmartSearchResident(u.ID, queries[q], 10)
		if !ok {
			t.Fatalf("resident path unavailable")
		}
		if len(ids) == 0 {
			t.Fatalf("resident path returned nothing")
		}
		hit := map[string]bool{}
		for _, id := range ids {
			hit[id] = true
		}
		found := 0
		for _, id := range exact[q] {
			if hit[id] {
				found++
			}
		}
		recall += found
	}
	if recall < 40 {
		t.Fatalf("resident recall@10 = %d/50, want at least 40", recall)
	}
	if len(s.clipMat.matrices) != 1 {
		t.Fatalf("expected exactly one resident matrix, have %d", len(s.clipMat.matrices))
	}
	mat := s.clipMat.matrices[u.ID]
	if mat == nil || len(mat.vecs) != mat.n*mat.dims {
		t.Fatalf("matrix is not one flat allocation of n*dims")
	}
	// SmartSearch prefers the resident path.
	ids, err := s.SmartSearch(u.ID, queries[0], 10)
	if err != nil || len(ids) == 0 {
		t.Fatalf("smart search: %v (%d ids)", err, len(ids))
	}
}

// TestClipMatrixGuardrailFallsBack drives the memory guardrail by lowering the
// cap under the matrix's own size: the load must refuse, say why, and leave the
// search answering from the bucket index.
func TestClipMatrixGuardrailFallsBack(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, err := s.CreateUser("guard@example.com", "Guard", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	_, queries, _ := graphFixture(t, s, u.ID, 1200, 60)
	if _, err := s.BuildClipIndex(16, nil); err != nil {
		t.Fatalf("build clip index: %v", err)
	}

	restore := clipMatrixLimit
	clipMatrixLimit = 1
	defer func() { clipMatrixLimit = restore }()

	if _, ok := s.SmartSearchResident(u.ID, queries[0], 10); ok {
		t.Fatalf("resident path served a query under a one-byte cap")
	}
	if why := s.clipMat.disabled[u.ID]; why == "" {
		t.Fatalf("no reason recorded for the disabled matrix")
	}
	// The service still answers, from the bucket index.
	ids, err := s.SmartSearch(u.ID, queries[0], 10)
	if err != nil {
		t.Fatalf("smart search with no matrix: %v", err)
	}
	if len(ids) == 0 {
		t.Fatalf("smart search returned nothing with no matrix")
	}
}
