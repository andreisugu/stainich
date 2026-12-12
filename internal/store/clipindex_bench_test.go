package store

// Benchmarks for the two phases a smart search spends its time in. The split
// between them was measured at 60/40 read-to-score with a scratch harness
// against a copy of the live index; the phases are reported separately here so a
// regression shows up against the phase that caused it (docs/ml-parity.md).

import (
	"fmt"
	"math/rand"
	"testing"
	"time"
)

func benchIndex(b *testing.B, vectors, buckets int) (*Store, string, []float32) {
	b.Helper()
	s := newTestStore(b)
	u, err := s.CreateUser("bench@example.com", "Bench", "password123", false, "")
	if err != nil {
		b.Fatalf("create user: %v", err)
	}
	const dims = 128
	rnd := rand.New(rand.NewSource(11))
	ids := make([]string, 0, vectors)
	vecs := make([][]float32, 0, vectors)
	for i := 0; i < vectors; i++ {
		v := make([]float32, dims)
		for d := range v {
			v[d] = 0.9*float32(rnd.NormFloat64()) + 0.3*float32(rnd.NormFloat64())
		}
		ids = append(ids, fmt.Sprintf("bench-%06d", i))
		vecs = append(vecs, v)
	}
	seedFixture(b, s, u.ID, ids, vecs)
	if _, err := s.BuildClipIndex(buckets, nil); err != nil {
		b.Fatalf("build clip index: %v", err)
	}
	query := make([]float32, dims)
	for d := range query {
		query[d] = 0.9*float32(rnd.NormFloat64()) + 0.3*float32(rnd.NormFloat64())
	}
	return s, u.ID, query
}

// seedFixture is seedEmbeddings for benchmarks, which have a *testing.B.
func seedFixture(b *testing.B, s *Store, owner string, ids []string, vecs [][]float32) {
	b.Helper()
	tx, err := s.db.Begin()
	if err != nil {
		b.Fatalf("begin: %v", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO asset_embeddings(asset_id, owner_id, embedding, updated_at)
		VALUES(?, ?, ?, ?)`)
	if err != nil {
		tx.Rollback()
		b.Fatalf("prepare: %v", err)
	}
	now := ts(time.Now().UTC())
	for i := range ids {
		if _, err := stmt.Exec(ids[i], owner, encodeVector(normalizeVector(vecs[i])), now); err != nil {
			stmt.Close()
			tx.Rollback()
			b.Fatalf("seed %d: %v", i, err)
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		b.Fatalf("commit: %v", err)
	}
}

// smartCandidatesForBench returns the shortlist a query produces, for the
// rescore benchmark to re-rank.
func (s *Store) smartCandidatesForBench(owner string, query []float32) ([]clipCandidate, int, int, error) {
	centroids, err := s.loadCentroids()
	if err != nil {
		return nil, 0, 0, err
	}
	state, _, err := s.ClipIndexState()
	if err != nil {
		return nil, 0, 0, err
	}
	q := quantize(normalizeVector(query))
	probes := make([]clipProbe, 0, len(centroids))
	for i := range centroids {
		probes = append(probes, clipProbe{bucket: i, score: dotInt8(q, centroids[i])})
	}
	probes = probes[:clipProbes(len(centroids), state.Indexed)]
	candidates, rows, bytes, err := s.scanClipCandidates(owner, q, probes)
	if err != nil {
		return nil, 0, 0, err
	}
	return candidates, rows, bytes, nil
}

func BenchmarkClipSearchScan(b *testing.B) {
	s, owner, query := benchIndex(b, 20000, 128)
	q := quantize(normalizeVector(query))
	centroids, err := s.loadCentroids()
	if err != nil {
		b.Fatalf("centroids: %v", err)
	}
	probes := make([]clipProbe, 0, len(centroids))
	for i := range centroids {
		probes = append(probes, clipProbe{bucket: i, score: dotInt8(q, centroids[i])})
	}
	probes = probes[:clipProbes(len(centroids), 20000)]
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, _, err := s.scanClipCandidates(owner, q, probes); err != nil {
			b.Fatalf("scan: %v", err)
		}
	}
}

func BenchmarkClipRescore(b *testing.B) {
	s, owner, query := benchIndex(b, 20000, 128)
	candidates, _, _, err := s.smartCandidatesForBench(owner, query)
	if err != nil {
		b.Fatalf("candidates: %v", err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.rescoreClipCandidates(candidates, query, 10); err != nil {
			b.Fatalf("rescore: %v", err)
		}
	}
}
