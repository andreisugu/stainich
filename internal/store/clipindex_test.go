package store

// The bucketed index is approximate, so the test pins it against the answer the
// exhaustive scan gives: same top hit, and every result from the right cluster.

import (
	"testing"
)

func clusterVector(axis, jitter int, noise float32) []float32 {
	v := make([]float32, 512)
	v[axis] = 1
	for i := 0; i < 40; i++ {
		v[(axis*7+i*13+jitter)%512] += noise * float32(1+i%3)
	}
	return v
}

func TestClipIndexMatchesBruteForce(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, _ := s.CreateUser("clip@example.com", "Clip", "password123", false, "")

	type placed struct {
		axis int
		id   string
	}
	assets := make([]placed, 0, 60)
	for axis := 0; axis < 3; axis++ {
		for jitter := 0; jitter < 20; jitter++ {
			a := newMLTestAsset(t, s, u.ID, "cluster-"+string(rune('a'+axis))+"-"+string(rune('a'+jitter))+".jpg")
			vec := clusterVector(axis, jitter, 0.02)
			if err := s.ApplyCLIPEmbedding(a.ID, vec); err != nil {
				t.Fatalf("apply embedding: %v", err)
			}
			assets = append(assets, placed{axis: axis, id: a.ID})
		}
	}

	state, err := s.BuildClipIndex(8, nil)
	if err != nil {
		t.Fatalf("build clip index: %v", err)
	}
	if state.Indexed != len(assets) || state.Buckets != 8 || state.Dims != 512 {
		t.Fatalf("state = %+v, want %d vectors in 8 buckets", state, len(assets))
	}

	// A vector inside cluster 1 must find cluster 1, through the index.
	query := clusterVector(1, 3, 0.02)
	indexed, ok, err := s.SmartSearchIndexed(u.ID, query, 5)
	if err != nil || !ok {
		t.Fatalf("indexed search ok=%v err=%v", ok, err)
	}
	if len(indexed) != 5 {
		t.Fatalf("indexed search returned %d ids, want 5", len(indexed))
	}
	axisOf := make(map[string]int, len(assets))
	for _, a := range assets {
		axisOf[a.id] = a.axis
	}
	for _, id := range indexed {
		if axisOf[id] != 1 {
			t.Fatalf("indexed search returned an asset from cluster %d", axisOf[id])
		}
	}

	// Same query through SmartSearch, which prefers the index, then the
	// exhaustive scan, which is the answer to match.
	smart, err := s.SmartSearch(u.ID, query, 5)
	if err != nil {
		t.Fatalf("smart search: %v", err)
	}
	brute, err := s.bruteForceSearch(u.ID, query, 5)
	if err != nil {
		t.Fatalf("brute force: %v", err)
	}
	if len(smart) == 0 || len(brute) == 0 || smart[0] != brute[0] {
		t.Fatalf("top hit differs: indexed %v vs exhaustive %v", smart, brute)
	}
}

// bruteForceSearch is the pre-index implementation, kept here so the test can
// compare the two answers instead of describing them.
func (s *Store) bruteForceSearch(ownerID string, query []float32, limit int) ([]string, error) {
	rows, err := s.reader().Query(`SELECT asset_id, embedding FROM asset_embeddings WHERE owner_id = ?`, ownerID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	norm := normalizeVector(query)
	scored := make([]scoredAsset, 0, 64)
	for rows.Next() {
		var id string
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, err
		}
		vec, err := decodeVector(blob)
		if err != nil || len(vec) != len(norm) {
			continue
		}
		var dot float64
		for i := range vec {
			dot += float64(vec[i]) * float64(norm[i])
		}
		scored = append(scored, scoredAsset{id, dot})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sortScored(scored)
	out := make([]string, 0, limit)
	for _, s := range scored {
		if len(out) == limit {
			break
		}
		out = append(out, s.id)
	}
	return out, nil
}

func sortScored(list []scoredAsset) {
	for i := 1; i < len(list); i++ {
		for j := i; j > 0 && list[j].score > list[j-1].score; j-- {
			list[j], list[j-1] = list[j-1], list[j]
		}
	}
}
