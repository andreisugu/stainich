package store

// The graph index is measured, not described: recall against exact cosine, the
// rows and bytes one query reads, and the number of distances it computes. Each
// bound is what the live budgets allow (docs/ml-parity.md).

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"sort"
	"testing"
)

// graphFixture writes a library shaped like the live one — every vector sharing
// a large common component, with cluster structure inside it — and returns the
// exact cosine top-10 for five queries.
func graphFixture(t *testing.T, s *Store, owner string, vectors, clusters int) (ids []string, queries [][]float32, exact [][]string) {
	t.Helper()
	const dims = 128
	rnd := rand.New(rand.NewSource(20261212))
	common := make([]float32, dims)
	for i := range common {
		common[i] = float32(rnd.NormFloat64())
	}
	common = normalizeVector(common)
	centres := make([][]float32, clusters)
	for c := range centres {
		v := make([]float32, dims)
		for i := range v {
			v[i] = 0.88*common[i] + 0.30*float32(rnd.NormFloat64())
		}
		centres[c] = normalizeVector(v)
	}
	ids = make([]string, 0, vectors)
	vecs := make([][]float32, 0, vectors)
	for i := 0; i < vectors; i++ {
		c := i % clusters
		v := make([]float32, dims)
		for d := range v {
			v[d] = centres[c][d] + 0.08*float32(rnd.NormFloat64())
		}
		ids = append(ids, fmt.Sprintf("graph-%05d", i))
		vecs = append(vecs, normalizeVector(v))
	}
	s.seedEmbeddings(t, owner, ids, vecs)

	queries = make([][]float32, 0, 5)
	for q := 0; q < 5; q++ {
		c := (q * 23) % clusters
		v := make([]float32, dims)
		for d := range v {
			v[d] = centres[c][d] + 0.08*float32(rnd.NormFloat64())
		}
		queries = append(queries, normalizeVector(v))
		got, err := s.bruteForceSearch(owner, v, 10)
		if err != nil {
			t.Fatalf("brute force: %v", err)
		}
		exact = append(exact, got)
	}
	return ids, queries, exact
}

func TestClipGraphRecallOnSyntheticLibrary(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, err := s.CreateUser("graph@example.com", "Graph", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	const (
		vectors  = 4000
		clusters = 200
	)
	ids, queries, exact := graphFixture(t, s, u.ID, vectors, clusters)
	_ = ids
	// The graph is built from clip_index, so the fixture has to have one.
	if _, err := s.BuildClipIndex(64, nil); err != nil {
		t.Fatalf("build clip index: %v", err)
	}
	state, err := s.BuildClipGraph(u.ID, 8, 64, nil)
	if err != nil {
		t.Fatalf("build clip graph: %v", err)
	}
	if state.Nodes != vectors {
		t.Fatalf("graph has %d nodes, want %d", state.Nodes, vectors)
	}

	recall := 0
	for q := range queries {
		got, _, ok, err := s.SmartSearchGraphStats(u.ID, queries[q], 10)
		if err != nil || !ok {
			t.Fatalf("graph search ok=%v err=%v", ok, err)
		}
		hit := map[string]bool{}
		for _, id := range got {
			hit[id] = true
		}
		found := 0
		for _, id := range exact[q] {
			if hit[id] {
				found++
			}
		}
		recall += found
		t.Logf("query %d: %d of the exact top-10 through the graph", q, found)
	}
	if recall < 40 {
		t.Fatalf("graph recall@10 = %d/50, want at least 40", recall)
	}
}

// TestClipGraphQueryIsBounded pins what a query reads and computes: the live
// budgets are 1.5 MB and a few thousand distances per query.
func TestClipGraphQueryIsBounded(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, err := s.CreateUser("bound@example.com", "Bound", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	_, queries, _ := graphFixture(t, s, u.ID, 4000, 200)
	if _, err := s.BuildClipIndex(64, nil); err != nil {
		t.Fatalf("build clip index: %v", err)
	}
	if _, err := s.BuildClipGraph(u.ID, 8, 64, nil); err != nil {
		t.Fatalf("build clip graph: %v", err)
	}
	_, stats, ok, err := s.SmartSearchGraphStats(u.ID, queries[0], 10)
	if err != nil || !ok {
		t.Fatalf("graph search ok=%v err=%v", ok, err)
	}
	if stats.Bytes > 1536*1024 {
		t.Fatalf("query read %d bytes, budget is 1.5 MB", stats.Bytes)
	}
	if stats.Comparisons > 4096 {
		t.Fatalf("query computed %d distances, budget is 4096", stats.Comparisons)
	}
	t.Logf("query read %d rows / %d bytes and computed %d distances",
		stats.Nodes, stats.Bytes, stats.Comparisons)
}

// TestClipGraphFallsBackToBuckets is the availability guarantee: with no graph
// the smart search still answers, from the bucket index.
func TestClipGraphFallsBackToBuckets(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, err := s.CreateUser("fallback@example.com", "Fallback", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	_, queries, _ := graphFixture(t, s, u.ID, 1200, 60)
	if _, err := s.BuildClipIndex(16, nil); err != nil {
		t.Fatalf("build clip index: %v", err)
	}
	if _, ok := s.ClipGraphState(u.ID); ok {
		t.Fatalf("fixture unexpectedly has a graph")
	}
	ids, err := s.SmartSearch(u.ID, queries[0], 10)
	if err != nil {
		t.Fatalf("smart search: %v", err)
	}
	if len(ids) == 0 {
		t.Fatalf("smart search returned nothing with no graph")
	}
}

// decodeLinks is the on-disk form of a node's links, kept beside the parser so
// a schema change has one place to fail.
func decodeLinks(blob []byte) []int32 {
	out := make([]int32, len(blob)/4)
	for i := range out {
		out[i] = int32(binary.LittleEndian.Uint32(blob[i*4:]))
	}
	sort.Slice(out, func(a, b int) bool { return out[a] < out[b] })
	return out
}
