package store

// Smart search on a bucketed index.
//
// The straightforward implementation — stream every embedding and score it —
// reads 453 MB for a 221k library at 512 dimensions and allocates a 2 KB slice
// per row. It is also the only thing that fits in neither the memory cap nor a
// user's patience.
//
// So the vectors are stored twice: the float32 original in asset_embeddings,
// which is the rebuildable source of truth, and a quantised copy in clip_index
// tagged with the centroid it is nearest to. A query scores the centroids
// (a few hundred kilobytes), then reads only the buckets that won. Recall is
// approximate by construction; at a thousand buckets and eight probes it covers
// roughly 1.7k candidates, which the tests pin against a brute-force answer.

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

const (
	// clipDefaultBuckets keeps the bucket size near 400 vectors for a 200k
	// library: small enough that the probed share of it stays a few
	// milliseconds, large enough that a cluster of similar photos is not split
	// across every bucket.
	clipDefaultBuckets = 1024
	// clipProbeBuckets is the floor on how many centroids a query enters, so a
	// small index is probed whole rather than proportionally starved.
	clipProbeBuckets = 8
	// clipProbeDivisor is how many buckets share one probe: a query scores one
	// bucket in this many. Sixteen keeps the 128-bucket index at the eight
	// probes it has always used, because probing more was measured to cost
	// latency far faster than it buys recall (32 probes read 20-56 MB per query
	// and still returned 7.0 of 10 neighbours), and 1024 buckets — the default
	// sizing for this library — lands on 64, the same share of the library.
	clipProbeDivisor = 16
	// clipCandidateBudget caps the vectors one query scores. The divisor above
	// fixes the *share* of a library a query looks at, which is what recall
	// depends on, but a share of ten million assets is a hundred thousand
	// candidates and seconds of I/O; this is the bound that keeps the p95.
	clipCandidateBudget = 48000
	// clipRescoreFloor and clipRescoreMax bound how many int8 candidates are
	// rescored in float32 before the answer is ordered.
	clipRescoreFloor = 128
	clipRescoreMax   = 1024
	// clipSampleSize is the training set for the centroids. A tenth of the
	// library is enough to place them; the full pass only assigns.
	clipSampleSize  = 10000
	clipTrainRounds = 6
)

// ClipIndexState is what was built, for the CLI and for staleness checks.
type ClipIndexState struct {
	Dims    int
	Buckets int
	Indexed int
	BuiltAt time.Time
}

// quantize maps a unit-length float vector onto int8. Component magnitudes are
// bounded by 1 because the stored vectors are normalised, so 127 is the whole
// range; the dot product of two such vectors divided by 127² is the cosine
// similarity to within about a percent.
func quantize(v []float32) []int8 {
	out := make([]int8, len(v))
	for i, f := range v {
		scaled := math.Round(float64(f) * 127)
		switch {
		case scaled > 127:
			out[i] = 127
		case scaled < -127:
			out[i] = -127
		default:
			out[i] = int8(scaled)
		}
	}
	return out
}

func encodeInt8(v []int8) []byte {
	b := make([]byte, len(v))
	for i, x := range v {
		b[i] = byte(x)
	}
	return b
}

func decodeInt8(b []byte) []int8 {
	out := make([]int8, len(b))
	for i, x := range b {
		out[i] = int8(x)
	}
	return out
}

// dotInt8 accumulates in int32: 512 terms of at most 127² stays far inside it.
//
// This is the inner loop of a search that scores thousands of vectors per query,
// so it is unrolled eight wide into four independent accumulators: four chains of
// dependent adds let the CPU overlap them instead of waiting on one, and the
// fixed-length slice inside the loop removes the per-element bounds checks the
// compiler would otherwise emit for eight different indexes.
func dotInt8(a, b []int8) int32 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	if n == 0 {
		return 0
	}
	a = a[:n]
	b = b[:n]
	var s0, s1, s2, s3 int32
	i := 0
	for ; i+8 <= n; i += 8 {
		// Slicing to a fixed length inside the loop is what removes the bounds
		// checks: the compiler can prove i+8 <= n here, so the eight constant
		// indexes below are in range without a compare each.
		aa := a[i : i+8 : i+8]
		bb := b[i : i+8 : i+8]
		s0 += int32(aa[0])*int32(bb[0]) + int32(aa[4])*int32(bb[4])
		s1 += int32(aa[1])*int32(bb[1]) + int32(aa[5])*int32(bb[5])
		s2 += int32(aa[2])*int32(bb[2]) + int32(aa[6])*int32(bb[6])
		s3 += int32(aa[3])*int32(bb[3]) + int32(aa[7])*int32(bb[7])
	}
	for ; i < n; i++ {
		s0 += int32(a[i]) * int32(b[i])
	}
	return s0 + s1 + s2 + s3
}

type clipCandidate struct {
	assetID string
	score   int32
}

// clipProbe is one probed bucket and the int8 score that put it in the list.
type clipProbe struct {
	bucket int
	score  int32
}

// ClipIndexState returns the stored index description, and whether one exists.
func (s *Store) ClipIndexState() (ClipIndexState, bool, error) {
	var st ClipIndexState
	var builtAt string
	err := s.reader().QueryRow(`SELECT dims, buckets, indexed, built_at FROM clip_index_state WHERE id = 1`).
		Scan(&st.Dims, &st.Buckets, &st.Indexed, &builtAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ClipIndexState{}, false, nil
	}
	if err != nil {
		return ClipIndexState{}, false, fmt.Errorf("store: clip index state: %w", err)
	}
	if built, err := parseTime(builtAt); err == nil {
		st.BuiltAt = built
	}
	return st, true, nil
}

// BuildClipIndex retrains the centroids and rewrites clip_index from
// asset_embeddings. It streams twice: once to sample vectors for k-means, once
// to assign and store, so peak memory stays near the sample size.
func (s *Store) BuildClipIndex(buckets int, progress func(format string, args ...any)) (ClipIndexState, error) {
	if progress == nil {
		progress = func(string, ...any) {}
	}
	if buckets <= 0 {
		buckets = clipDefaultBuckets
	}
	if buckets > 16384 {
		buckets = 16384
	}

	sample, dims, err := s.sampleClipVectors(clipSampleSize)
	if err != nil {
		return ClipIndexState{}, err
	}
	if len(sample) == 0 {
		return ClipIndexState{}, errors.New("store: no clip embeddings to index")
	}
	if buckets > len(sample) {
		buckets = len(sample)
	}
	progress("training %d centroids on %d sampled vectors of %d dims", buckets, len(sample), dims)

	centroids := trainCentroids(sample, buckets, clipTrainRounds, progress)

	if err := withBusyRetry(func() error { return s.writeCentroids(centroids) }, progress); err != nil {
		return ClipIndexState{}, err
	}

	var indexed int
	if err := withBusyRetry(func() error {
		n, err := s.assignClipVectors(centroids, progress)
		indexed = n
		return err
	}, progress); err != nil {
		return ClipIndexState{}, err
	}

	state := ClipIndexState{Dims: dims, Buckets: len(centroids), Indexed: indexed, BuiltAt: time.Now().UTC()}
	if err := withBusyRetry(func() error { return s.saveClipIndexState(state) }, progress); err != nil {
		return ClipIndexState{}, err
	}
	// The vectors and ids the resident matrix and its cache file were built from
	// are gone, so the next search has to start from the new index. Dropped after
	// the state write: a rebuild that never landed leaves the old matrix valid.
	s.invalidateClipMatrices()
	progress("indexed %d vectors into %d buckets", indexed, len(centroids))
	return state, nil
}

// withBusyRetry re-runs a write phase when SQLite reports the writer is busy.
// The index is rebuilt while workers are completing jobs, so a phase that takes
// a second or two will occasionally lose the lock; every phase here is
// idempotent, which is what makes a plain retry safe.
func withBusyRetry(phase func() error, progress func(string, ...any)) error {
	var err error
	for attempt := 0; attempt < 12; attempt++ {
		if err = phase(); err == nil {
			return nil
		}
		msg := err.Error()
		if !strings.Contains(msg, "database is locked") && !strings.Contains(msg, "SQLITE_BUSY") {
			return err
		}
		progress("writer busy (%s), retrying in %ds", msg, 5*(attempt+1)/2)
		time.Sleep(time.Duration(5*(attempt+1)/2) * time.Second)
	}
	return err
}

func (s *Store) sampleClipVectors(limit int) ([][]int8, int, error) {
	rows, err := s.reader().Query(`SELECT embedding FROM asset_embeddings LIMIT ?`, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("store: sample embeddings: %w", err)
	}
	defer rows.Close()
	sample := make([][]int8, 0, limit)
	dims := 0
	for rows.Next() {
		var blob []byte
		if err := rows.Scan(&blob); err != nil {
			return nil, 0, fmt.Errorf("store: sample embeddings: %w", err)
		}
		vec, err := decodeVector(blob)
		if err != nil {
			continue
		}
		if dims == 0 {
			dims = len(vec)
		}
		if len(vec) != dims {
			continue
		}
		sample = append(sample, quantize(normalizeVector(vec)))
	}
	return sample, dims, rows.Err()
}

// trainCentroids is k-means with an evenly spaced seed: the sample is sorted by
// its first component and cut into buckets, which spreads the seeds across the
// space without the k-means++ bookkeeping. Six rounds on ten thousand vectors
// is a few seconds; the assignment pass that follows costs more.
func trainCentroids(sample [][]int8, buckets, rounds int, progress func(string, ...any)) [][]int8 {
	ordered := make([][]int8, len(sample))
	copy(ordered, sample)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i][0] < ordered[j][0] })

	centroids := make([][]int8, buckets)
	for i := range centroids {
		centroids[i] = append([]int8(nil), ordered[(i*len(ordered))/buckets]...)
	}

	for round := 0; round < rounds; round++ {
		sums := make([][]int64, buckets)
		counts := make([]int64, buckets)
		for _, vec := range ordered {
			best, bestScore := 0, int32(math.MinInt32)
			for b := range centroids {
				if score := dotInt8(vec, centroids[b]); score > bestScore {
					best, bestScore = b, score
				}
			}
			if sums[best] == nil {
				sums[best] = make([]int64, len(vec))
			}
			for i, x := range vec {
				sums[best][i] += int64(x)
			}
			counts[best]++
		}
		moved := 0
		for b := range centroids {
			if counts[b] == 0 {
				continue
			}
			for i := range centroids[b] {
				mean := int8(math.Round(float64(sums[b][i]) / float64(counts[b])))
				if mean != centroids[b][i] {
					centroids[b][i] = mean
					moved++
				}
			}
			renormalizeCentroid(centroids[b])
		}
		progress("k-means round %d: %d components adjusted", round+1, moved)
		if moved == 0 {
			break
		}
	}
	return centroids
}

// renormalizeCentroid puts a centroid back on the sphere its members live on.
//
// Without it a centroid is the mean of its members, and these embeddings are
// strongly anisotropic: every mean drifts toward the direction the whole
// library shares, so the centroids stop separating anything and a query's true
// neighbours end up in buckets it never probes. The live index measured a mean
// centroid norm of 103.9 of a possible 127 before this; rescaling is what makes
// a bucket mean a direction rather than a slightly-off average.
func renormalizeCentroid(vec []int8) {
	var sum float64
	for _, x := range vec {
		sum += float64(x) * float64(x)
	}
	if sum <= 0 {
		return
	}
	scale := 127 / math.Sqrt(sum)
	for i, x := range vec {
		v := math.Round(float64(x) * scale)
		switch {
		case v > 127:
			vec[i] = 127
		case v < -127:
			vec[i] = -127
		default:
			vec[i] = int8(v)
		}
	}
}

// clipProbes is how many centroids a query enters: a measured share of the
// bucket list, floored so small indexes are probed whole and capped so the
// candidates one query scores stay bounded.
func clipProbes(buckets, indexed int) int {
	if buckets <= 0 {
		return 0
	}
	probes := (buckets + clipProbeDivisor - 1) / clipProbeDivisor
	if probes < clipProbeBuckets {
		probes = clipProbeBuckets
	}
	if avg := indexed / buckets; avg > 0 {
		if most := clipCandidateBudget / avg; probes > most {
			probes = most
		}
	}
	if probes > buckets {
		probes = buckets
	}
	if probes < 1 {
		probes = 1
	}
	return probes
}

func (s *Store) writeCentroids(centroids [][]int8) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: clip centroids: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM clip_centroid`); err != nil {
		return fmt.Errorf("store: clip centroids: %w", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO clip_centroid(bucket, vector) VALUES(?, ?)`)
	if err != nil {
		return fmt.Errorf("store: clip centroids: %w", err)
	}
	defer stmt.Close()
	for i, vec := range centroids {
		if _, err := stmt.Exec(i, encodeInt8(vec)); err != nil {
			return fmt.Errorf("store: clip centroid %d: %w", i, err)
		}
	}
	return tx.Commit()
}

func (s *Store) assignClipVectors(centroids [][]int8, progress func(string, ...any)) (int, error) {
	rows, err := s.reader().Query(`SELECT asset_id, owner_id, embedding FROM asset_embeddings`)
	if err != nil {
		return 0, fmt.Errorf("store: assign embeddings: %w", err)
	}
	// The whole replacement is one transaction. Batching the writes into
	// separate transactions left a partially cleared index behind whenever the
	// writer lost the lock, which is worse than a stale one: queries would read
	// an index that had been emptied and return nothing.
	tx, err := s.db.Begin()
	if err != nil {
		rows.Close()
		return 0, fmt.Errorf("store: clip index write: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM clip_index`); err != nil {
		rows.Close()
		return 0, fmt.Errorf("store: clear clip index: %w", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO clip_index(owner_id, bucket, asset_id, vector)
		VALUES(?, ?, ?, ?) ON CONFLICT(owner_id, bucket, asset_id) DO UPDATE SET vector = excluded.vector`)
	if err != nil {
		rows.Close()
		return 0, fmt.Errorf("store: clip index write: %w", err)
	}
	defer stmt.Close()
	indexed := 0

	for rows.Next() {
		var assetID, ownerID string
		var blob []byte
		if err := rows.Scan(&assetID, &ownerID, &blob); err != nil {
			rows.Close()
			return 0, fmt.Errorf("store: assign embeddings: %w", err)
		}
		vec, err := decodeVector(blob)
		if err != nil {
			continue
		}
		quant := quantize(normalizeVector(vec))
		best, bestScore := 0, int32(math.MinInt32)
		for b := range centroids {
			if score := dotInt8(quant, centroids[b]); score > bestScore {
				best, bestScore = b, score
			}
		}
		if _, err := stmt.Exec(ownerID, best, assetID, encodeInt8(quant)); err != nil {
			rows.Close()
			return 0, fmt.Errorf("store: clip index row: %w", err)
		}
		indexed++
		if indexed%20000 == 0 {
			progress("assigned %d vectors", indexed)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("store: assign embeddings: %w", err)
	}
	rows.Close()
	if err := stmt.Close(); err != nil {
		return 0, fmt.Errorf("store: clip index write: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: clip index commit: %w", err)
	}
	return indexed, nil
}

func (s *Store) saveClipIndexState(st ClipIndexState) error {
	_, err := s.db.Exec(`INSERT INTO clip_index_state(id, dims, buckets, indexed, built_at)
		VALUES(1, ?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET dims = excluded.dims,
		buckets = excluded.buckets, indexed = excluded.indexed, built_at = excluded.built_at`,
		st.Dims, st.Buckets, st.Indexed, ts(st.BuiltAt))
	if err != nil {
		return fmt.Errorf("store: clip index state: %w", err)
	}
	return nil
}

// scanClipCandidates reads the probed buckets and scores them with int8. It
// returns the candidates plus how many rows and bytes that cost, which is what
// the latency of a smart search actually is: the candidate scan, not the
// ranking. TestClipIndexScanIsBounded pins those numbers.
func (s *Store) scanClipCandidates(ownerID string, query []int8, probes []clipProbe) ([]clipCandidate, int, int, error) {
	placeholders := make([]byte, 0, len(probes)*2)
	args := make([]any, 0, len(probes)+1)
	args = append(args, ownerID)
	for i, p := range probes {
		if i > 0 {
			placeholders = append(placeholders, ',')
		}
		placeholders = append(placeholders, '?')
		args = append(args, p.bucket)
	}
	q := `SELECT asset_id, vector FROM clip_index WHERE owner_id = ? AND bucket IN (` +
		string(placeholders) + `)`
	rows, err := s.reader().Query(q, args...)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("store: clip index query: %w", err)
	}
	defer rows.Close()
	candidates := make([]clipCandidate, 0, 4096)
	read, bytes := 0, 0
	for rows.Next() {
		var assetID string
		var blob []byte
		if err := rows.Scan(&assetID, &blob); err != nil {
			return nil, 0, 0, fmt.Errorf("store: clip index scan: %w", err)
		}
		read++
		bytes += len(blob) + len(assetID)
		candidates = append(candidates, clipCandidate{assetID: assetID, score: dotInt8(query, decodeInt8(blob))})
	}
	if err := rows.Err(); err != nil {
		return nil, 0, 0, fmt.Errorf("store: clip index scan: %w", err)
	}
	return candidates, read, bytes, nil
}

// SmartSearchIndexed answers a query from the bucketed index. It reports false
// when there is no usable index, which is the caller's cue to fall back to a
// scan of asset_embeddings: correct, slow, and fine for a small library.
func (s *Store) SmartSearchIndexed(ownerID string, textEmbedding []float32, limit int) ([]string, bool, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	state, ok, err := s.ClipIndexState()
	if err != nil || !ok {
		return nil, false, err
	}
	if state.Dims != len(textEmbedding) || state.Indexed == 0 {
		return nil, false, nil
	}

	centroids, err := s.loadCentroids()
	if err != nil {
		return nil, false, err
	}
	if len(centroids) == 0 {
		return nil, false, nil
	}

	query := quantize(normalizeVector(textEmbedding))
	probes := make([]clipProbe, 0, len(centroids))
	for b, vec := range centroids {
		probes = append(probes, clipProbe{bucket: b, score: dotInt8(query, vec)})
	}
	sort.Slice(probes, func(i, j int) bool { return probes[i].score > probes[j].score })
	probeCount := clipProbes(len(centroids), state.Indexed)
	if probeCount > len(probes) {
		probeCount = len(probes)
	}
	probes = probes[:probeCount]

	candidates, _, _, err := s.scanClipCandidates(ownerID, query, probes)
	if err != nil {
		return nil, false, err
	}
	if len(candidates) == 0 {
		// An index that answers nothing is either empty or does not cover this
		// owner; fall back to the exhaustive scan instead of reporting no hits.
		return nil, false, nil
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].score > candidates[j].score })

	// int8 is what keeps the candidate scan cheap, and it is also not precise
	// enough to order the answer: measured top-10 overlap of the quantised order
	// against float32 was 7-9 of 10, and on a diffuse query that is the whole
	// answer. So the shortlist is rescored from asset_embeddings, which holds
	// the float32 original, and the answer is ordered by that.
	rescore := limit * 2
	if rescore < clipRescoreFloor {
		rescore = clipRescoreFloor
	}
	if rescore > clipRescoreMax {
		rescore = clipRescoreMax
	}
	if len(candidates) > rescore {
		candidates = candidates[:rescore]
	}
	if ids, err := s.rescoreClipCandidates(candidates, textEmbedding, limit); err == nil && len(ids) > 0 {
		return ids, true, nil
	}

	// A rescore that cannot read the vectors must not lose the answer: fall back
	// to the quantised order, which is what this function used to return.
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	ids := make([]string, 0, len(candidates))
	for _, c := range candidates {
		ids = append(ids, c.assetID)
	}
	return ids, true, nil
}

// rescoreClipCandidates orders the int8 shortlist by exact float32 cosine. It
// reads at most clipRescoreMax vectors of 2 KB, so the cost is a few hundred
// kilobyte of page reads per query, not a scan.
func (s *Store) rescoreClipCandidates(candidates []clipCandidate, query []float32, limit int) ([]string, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(candidates)), ",")
	args := make([]any, 0, len(candidates))
	for _, c := range candidates {
		args = append(args, c.assetID)
	}
	rows, err := s.reader().Query(`SELECT asset_id, embedding FROM asset_embeddings
		WHERE asset_id IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: clip rescore: %w", err)
	}
	defer rows.Close()
	q := normalizeVector(query)
	type exact struct {
		id    string
		score float64
	}
	scored := make([]exact, 0, len(candidates))
	for rows.Next() {
		var id string
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, fmt.Errorf("store: clip rescore scan: %w", err)
		}
		vec, err := decodeVector(blob)
		if err != nil || len(vec) != len(q) {
			continue
		}
		var dot float64
		for i := range vec {
			dot += float64(vec[i]) * float64(q[i])
		}
		scored = append(scored, exact{id: id, score: dot})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: clip rescore: %w", err)
	}
	sort.Slice(scored, func(i, j int) bool { return scored[i].score > scored[j].score })
	if len(scored) > limit {
		scored = scored[:limit]
	}
	ids := make([]string, 0, len(scored))
	for _, e := range scored {
		ids = append(ids, e.id)
	}
	return ids, nil
}

func (s *Store) loadCentroids() ([][]int8, error) {
	rows, err := s.reader().Query(`SELECT vector FROM clip_centroid ORDER BY bucket`)
	if err != nil {
		return nil, fmt.Errorf("store: load centroids: %w", err)
	}
	defer rows.Close()
	out := make([][]int8, 0, clipDefaultBuckets)
	for rows.Next() {
		var blob []byte
		if err := rows.Scan(&blob); err != nil {
			return nil, fmt.Errorf("store: load centroids: %w", err)
		}
		out = append(out, decodeInt8(blob))
	}
	return out, rows.Err()
}
