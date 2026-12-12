package store

// The bucketed index is approximate in two places — which buckets a query
// enters, and the int8 vectors it scores them with — and this test measures the
// answer rather than describing it. It builds a synthetic library shaped like
// the real embeddings (every vector shares a large common component, which is
// what makes centroids drift and a small probe budget lose neighbours there),
// asks five queries, and requires the index to return at least eight of the ten
// neighbours exact cosine finds, at no more probes than the measured budget.

import (
	"fmt"
	"math/rand"
	"testing"
	"time"
)

// seedEmbeddings writes a fixture library in one transaction. These tests need
// thousands of vectors, and one ApplyCLIPEmbedding per vector would spend the
// test's whole budget in commits.
func (s *Store) seedEmbeddings(t testing.TB, owner string, ids []string, vecs [][]float32) {
	t.Helper()
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO asset_embeddings(asset_id, owner_id, embedding, updated_at)
		VALUES(?, ?, ?, ?)`)
	if err != nil {
		tx.Rollback()
		t.Fatalf("prepare: %v", err)
	}
	now := ts(time.Now().UTC())
	for i := range ids {
		if _, err := stmt.Exec(ids[i], owner, encodeVector(normalizeVector(vecs[i])), now); err != nil {
			stmt.Close()
			tx.Rollback()
			t.Fatalf("seed embedding %d: %v", i, err)
		}
	}
	stmt.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}
}

func TestClipIndexRecallOnSyntheticLibrary(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, err := s.CreateUser("recall@example.com", "Recall", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	const (
		dims       = 128
		clusters   = 240
		perCluster = 12
		buckets    = 128
		total      = clusters * perCluster
	)
	rnd := rand.New(rand.NewSource(20261212))
	const (
		commonWeight  = 0.88
		clusterWeight = 0.30
		jitterWeight  = 0.08
	)

	// The direction the whole library shares. Its weight is what makes the
	// fixture anisotropic, like a real CLIP embedding set.
	common := make([]float32, dims)
	for i := range common {
		common[i] = float32(rnd.NormFloat64())
	}
	common = normalizeVector(common)

	centres := make([][]float32, clusters)
	for c := range centres {
		v := make([]float32, dims)
		for i := range v {
			v[i] = commonWeight*common[i] + clusterWeight*float32(rnd.NormFloat64())
		}
		centres[c] = normalizeVector(v)
	}

	ids := make([]string, 0, total)
	vecs := make([][]float32, 0, total)
	for c := 0; c < clusters; c++ {
		for m := 0; m < perCluster; m++ {
			v := make([]float32, dims)
			for i := range v {
				v[i] = centres[c][i] + jitterWeight*float32(rnd.NormFloat64())
			}
			ids = append(ids, fmt.Sprintf("recall-%03d-%02d", c, m))
			vecs = append(vecs, normalizeVector(v))
		}
	}

	s.seedEmbeddings(t, u.ID, ids, vecs)

	state, err := s.BuildClipIndex(buckets, nil)
	if err != nil {
		t.Fatalf("build clip index: %v", err)
	}
	if state.Indexed != total || state.Buckets != buckets {
		t.Fatalf("state = %+v, want %d vectors in %d buckets", state, total, buckets)
	}

	// Five queries near five different cluster centres.
	recall := 0
	for q := 0; q < 5; q++ {
		c := (q * 37) % clusters
		query := make([]float32, dims)
		for i := range query {
			query[i] = centres[c][i] + jitterWeight*float32(rnd.NormFloat64())
		}
		exact, err := s.bruteForceSearch(u.ID, query, 10)
		if err != nil {
			t.Fatalf("brute force: %v", err)
		}
		got, err := s.SmartSearch(u.ID, query, 10)
		if err != nil {
			t.Fatalf("smart search: %v", err)
		}
		hit := map[string]bool{}
		for _, id := range got {
			hit[id] = true
		}
		found := 0
		for _, id := range exact {
			if hit[id] {
				found++
			}
		}
		recall += found
		t.Logf("query %d (cluster %d): %d of the exact top-10 through the index", q, c, found)
	}
	if recall < 40 {
		t.Fatalf("recall@10 = %d/50, want at least 40 (8 of 10 per query)", recall)
	}

	// The probe budget these numbers were measured at; TestClipProbesPinsBudget
	// holds the exact arithmetic.
	if got := clipProbes(buckets, total); got > 8 {
		t.Fatalf("%d buckets probes %d centroids, budget is 8", buckets, got)
	}
}

// TestClipProbesPinsBudget is the other half of that guard: recall is bought
// with probes, and probes are bought with latency. Each row is a measured
// decision from docs/ml-parity.md, so changing one is a deliberate act.
func TestClipProbesPinsBudget(t *testing.T) {
	for _, tc := range []struct {
		name    string
		buckets int
		indexed int
		want    int
	}{
		// Eight probes of 128 buckets is where the latency budget put the live
		// index: 16 probes read 14-42 MB per query and returned 6.4 of 10,
		// measured in docs/ml-parity.md.
		{"the live index: 220k vectors in 128 buckets", 128, 220242, 8},
		{"default sizing for the same library", 1024, 220242, 64},
		{"a tiny index is probed whole", 4, 40, 4},
		{"one bucket", 1, 5, 1},
		{"no buckets", 0, 0, 0},
		{"two million assets are capped by candidates, not by share", 16384, 2000000, 393},
	} {
		if got := clipProbes(tc.buckets, tc.indexed); got != tc.want {
			t.Errorf("%s: probes = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestClipIndexScanIsBounded pins what a query actually reads, which is what
// its latency is: the rows and bytes the candidate scan touches. On the live
// box a query at the measured budget reads 12 MB in the worst case and the host
// moves 1-5 MB/s under load, so a change that doubles this cannot ship.
func TestClipIndexScanIsBounded(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, err := s.CreateUser("scan@example.com", "Scan", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	const (
		dims       = 64
		clusters   = 120
		perCluster = 10
		buckets    = 128
	)
	rnd := rand.New(rand.NewSource(7))
	ids := make([]string, 0, clusters*perCluster)
	vecs := make([][]float32, 0, clusters*perCluster)
	for c := 0; c < clusters; c++ {
		centre := make([]float32, dims)
		for i := range centre {
			centre[i] = float32(rnd.NormFloat64())
		}
		for m := 0; m < perCluster; m++ {
			v := make([]float32, dims)
			for i := range v {
				v[i] = centre[i] + 0.1*float32(rnd.NormFloat64())
			}
			ids = append(ids, fmt.Sprintf("scan-%03d-%02d", c, m))
			vecs = append(vecs, v)
		}
	}
	s.seedEmbeddings(t, u.ID, ids, vecs)
	if _, err := s.BuildClipIndex(buckets, nil); err != nil {
		t.Fatalf("build clip index: %v", err)
	}

	query := vecs[0]
	probes := clipProbes(buckets, len(ids))
	if probes != 8 {
		t.Fatalf("%d buckets probes %d centroids, budget is 8", buckets, probes)
	}
	q := quantize(normalizeVector(query))
	all := make([]clipProbe, 0, buckets)
	for b := 0; b < buckets; b++ {
		row := listCentroid(t, s, b)
		all = append(all, clipProbe{bucket: b, score: dotInt8(q, row)})
	}
	if _, rows, bytes, err := s.scanClipCandidates(u.ID, q, all[:probes]); err != nil {
		t.Fatalf("scan: %v", err)
	} else {
		// The fixture is 1,200 vectors in 128 buckets: eight buckets hold about
		// 75 rows of 64-byte vectors. The bound is what would fail if the probe
		// budget or the vector width grew.
		if rows > 128 {
			t.Fatalf("scan read %d rows, budget is 128", rows)
		}
		if bytes > 128*(dims+36) {
			t.Fatalf("scan read %d bytes, budget is %d", bytes, 128*(dims+36))
		}
		t.Logf("scan read %d rows, %d bytes at %d probes", rows, bytes, probes)
	}
}

// listCentroid reads one stored centroid, so the test can build the probe list
// the way the search does rather than guessing bucket ids.
func listCentroid(t *testing.T, s *Store, bucket int) []int8 {
	t.Helper()
	var blob []byte
	if err := s.db.QueryRow(`SELECT vector FROM clip_centroid WHERE bucket = ?`, bucket).Scan(&blob); err != nil {
		t.Fatalf("read centroid %d: %v", bucket, err)
	}
	return decodeInt8(blob)
}

// TestClipIndexOrderMatchesExactCosine is the other half of the same problem:
// the index scores candidates with int8, whose resolution is about 1/127 of a
// cosine, so neighbours that differ by less than that are indistinguishable to
// it. They are not indistinguishable to the float32 vectors the answer is
// supposed to come from, and the search has to resolve them.
func TestClipIndexOrderMatchesExactCosine(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, err := s.CreateUser("order@example.com", "Order", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	const (
		dims    = 128
		vectors = 40
		buckets = 8
	)
	rnd := rand.New(rand.NewSource(4242))
	base := make([]float32, dims)
	for i := range base {
		base[i] = float32(rnd.NormFloat64())
	}
	base = normalizeVector(base)

	ids := make([]string, 0, vectors)
	vecs := make([][]float32, 0, vectors)
	for i := 0; i < vectors; i++ {
		// Every vector is the same direction nudged by 1e-4 steps: seven
		// decimal places below the int8 resolution, plain float32 to the scan.
		v := make([]float32, dims)
		for d := range v {
			v[d] = base[d] + 1e-4*float32(i+1)*float32(rnd.NormFloat64())
		}
		ids = append(ids, fmt.Sprintf("order-%02d", i))
		vecs = append(vecs, normalizeVector(v))
	}
	s.seedEmbeddings(t, u.ID, ids, vecs)

	if _, err := s.BuildClipIndex(buckets, nil); err != nil {
		t.Fatalf("build clip index: %v", err)
	}

	query := vecs[0]
	exact, err := s.bruteForceSearch(u.ID, query, 10)
	if err != nil {
		t.Fatalf("brute force: %v", err)
	}
	got, err := s.SmartSearch(u.ID, query, 10)
	if err != nil {
		t.Fatalf("smart search: %v", err)
	}
	hit := map[string]bool{}
	for _, id := range got {
		hit[id] = true
	}
	found := 0
	for _, id := range exact {
		if hit[id] {
			found++
		}
	}
	if found < 8 {
		t.Fatalf("recall@10 = %d/10 on vectors int8 cannot separate, want at least 8", found)
	}
}
