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
	// library: small enough that eight probes stay a few milliseconds, large
	// enough that a cluster of similar photos is not split across every bucket.
	clipDefaultBuckets = 1024
	// clipProbeBuckets is how many centroids a query enters. Eight of a thousand
	// is 0.8% of the library scored per search.
	clipProbeBuckets = 8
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
func dotInt8(a, b []int8) int32 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	var sum int32
	for i := 0; i < n; i++ {
		sum += int32(a[i]) * int32(b[i])
	}
	return sum
}

type clipCandidate struct {
	assetID string
	score   int32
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
		}
		progress("k-means round %d: %d components adjusted", round+1, moved)
		if moved == 0 {
			break
		}
	}
	return centroids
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
	type pending struct {
		ownerID string
		assetID string
		vector  []int8
		bucket  int
	}
	batch := make([]pending, 0, 2000)
	indexed := 0

	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		tx, err := s.db.Begin()
		if err != nil {
			return fmt.Errorf("store: clip index write: %w", err)
		}
		stmt, err := tx.Prepare(`INSERT INTO clip_index(owner_id, bucket, asset_id, vector)
			VALUES(?, ?, ?, ?) ON CONFLICT(owner_id, bucket, asset_id) DO UPDATE SET vector = excluded.vector`)
		if err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("store: clip index write: %w", err)
		}
		for _, row := range batch {
			if _, err := stmt.Exec(row.ownerID, row.bucket, row.assetID, encodeInt8(row.vector)); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				return fmt.Errorf("store: clip index row: %w", err)
			}
		}
		_ = stmt.Close()
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: clip index commit: %w", err)
		}
		indexed += len(batch)
		batch = batch[:0]
		return nil
	}

	// The index is replaced wholesale: a stale bucket left behind would keep
	// scoring a vector that no longer exists.
	if _, err := s.db.Exec(`DELETE FROM clip_index`); err != nil {
		rows.Close()
		return 0, fmt.Errorf("store: clear clip index: %w", err)
	}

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
		batch = append(batch, pending{ownerID: ownerID, assetID: assetID, vector: quant, bucket: best})
		if len(batch) == cap(batch) {
			if err := flush(); err != nil {
				rows.Close()
				return 0, err
			}
			if indexed%20000 == 0 {
				progress("assigned %d vectors", indexed)
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("store: assign embeddings: %w", err)
	}
	rows.Close()
	if err := flush(); err != nil {
		return 0, err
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
	type probe struct {
		bucket int
		score  int32
	}
	probes := make([]probe, 0, len(centroids))
	for b, vec := range centroids {
		probes = append(probes, probe{bucket: b, score: dotInt8(query, vec)})
	}
	sort.Slice(probes, func(i, j int) bool { return probes[i].score > probes[j].score })
	probeCount := clipProbeBuckets
	if probeCount > len(probes) {
		probeCount = len(probes)
	}
	probes = probes[:probeCount]

	placeholders := make([]byte, 0, probeCount*2)
	args := make([]any, 0, probeCount+1)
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
		return nil, false, fmt.Errorf("store: clip index query: %w", err)
	}
	defer rows.Close()
	candidates := make([]clipCandidate, 0, 4096)
	for rows.Next() {
		var assetID string
		var blob []byte
		if err := rows.Scan(&assetID, &blob); err != nil {
			return nil, false, fmt.Errorf("store: clip index scan: %w", err)
		}
		candidates = append(candidates, clipCandidate{assetID: assetID, score: dotInt8(query, decodeInt8(blob))})
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("store: clip index scan: %w", err)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].score > candidates[j].score })
	if len(candidates) > limit {
		candidates = candidates[:limit]
	}
	ids := make([]string, 0, len(candidates))
	for _, c := range candidates {
		ids = append(ids, c.assetID)
	}
	return ids, true, nil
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
