package store

import (
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"
)

// FaceEmbedResult is one face embedding returned by the offloaded worker.
type FaceEmbedResult struct {
	FaceID    string    `json:"faceId"`
	Embedding []float32 `json:"embedding"`
}

// FaceData is the worker's input for a face-embed job.
type FaceData struct {
	FaceID    string       `json:"faceId"`
	PersonID  *string      `json:"personId"`
	X1        float64      `json:"x1"`
	Y1        float64      `json:"y1"`
	X2        float64      `json:"x2"`
	Y2        float64      `json:"y2"`
	Landmarks [][2]float64 `json:"landmarks"`
}

// ClusterStats summarizes one applied batch of embeddings.
type ClusterStats struct {
	Stored    int `json:"stored"`
	Assigned  int `json:"assigned"`
	NewPeople int `json:"newPeople"`
	Updated   int `json:"centroidsUpdated"`
}

func encodeEmbedding(v []float32) []byte {
	b := make([]byte, len(v)*4)
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(f))
	}
	return b
}

func decodeEmbedding(b []byte) ([]float32, error) {
	if len(b) == 0 || len(b)%4 != 0 {
		return nil, errors.New("invalid embedding blob")
	}
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return v, nil
}

func normalizeEmbedding(v []float32) []float32 {
	var sum float64
	for _, f := range v {
		sum += float64(f) * float64(f)
	}
	if sum <= 0 {
		return v
	}
	inv := float32(1 / math.Sqrt(sum))
	out := make([]float32, len(v))
	for i, f := range v {
		out[i] = f * inv
	}
	return out
}

func cosine(a, b []float32) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	var dot float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
	}
	return dot
}

// faceMatchThreshold is the standard ArcFace cosine threshold (~0.35 for
// w600k_r50). Immich uses a comparable cutoff for same-identity matches.
const faceMatchThreshold = 0.35

// SetFaceLandmarks stores normalized 5-point landmarks for a detected face.
func (s *Store) SetFaceLandmarks(faceID string, points [][2]float64) error {
	if len(points) == 0 {
		return nil
	}
	b, err := json.Marshal(points)
	if err != nil {
		return fmt.Errorf("store: marshal landmarks: %w", err)
	}
	_, err = s.db.Exec(`INSERT INTO face_landmarks(face_id, points) VALUES(?, ?)
		ON CONFLICT(face_id) DO UPDATE SET points = excluded.points`, faceID, b)
	if err != nil {
		return fmt.Errorf("store: save landmarks: %w", err)
	}
	return nil
}

// ListFacesForAsset returns every non-deleted face on an asset with its
// landmarks, for the embedding worker.
func (s *Store) ListFacesForAsset(assetID string) ([]FaceData, error) {
	rows, err := s.reader().Query(`SELECT f.id, f.person_id,
		f.bounding_box_x1, f.bounding_box_y1, f.bounding_box_x2, f.bounding_box_y2,
		f.image_width, f.image_height, l.points
		FROM asset_faces f LEFT JOIN face_landmarks l ON l.face_id = f.id
		WHERE f.asset_id = ? AND f.deleted_at IS NULL`, assetID)
	if err != nil {
		return nil, fmt.Errorf("store: list faces: %w", err)
	}
	defer rows.Close()
	out := make([]FaceData, 0, 4)
	for rows.Next() {
		var f FaceData
		var personID sql.NullString
		var x1, y1, x2, y2, w, h int
		var points []byte
		if err := rows.Scan(&f.FaceID, &personID, &x1, &y1, &x2, &y2, &w, &h, &points); err != nil {
			return nil, fmt.Errorf("store: scan face: %w", err)
		}
		if personID.Valid {
			f.PersonID = strPtr(personID)
		}
		if w > 0 && h > 0 {
			f.X1, f.Y1 = float64(x1)/float64(w), float64(y1)/float64(h)
			f.X2, f.Y2 = float64(x2)/float64(w), float64(y2)/float64(h)
		}
		if len(points) > 0 {
			_ = json.Unmarshal(points, &f.Landmarks)
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// centroidDims is the width every person centroid is stored and compared at.
// The clustering below only ever looks at vectors of exactly this many floats.
const centroidDims = 512

// rowQuerier is the read half of *sql.DB and *sql.Tx, so the centroid load works
// both inside a transaction and on the read pool.
type rowQuerier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// centroidSet is one owner's person centroids as a flat matrix: personIDs[i] and
// counts[i] describe vecs[i*centroidDims:(i+1)*centroidDims]. The previous shape
// allocated one slice per person (7,739 of them, ~15.85 MiB) and rebuilt the
// whole thing inside BEGIN IMMEDIATE on every face-embed job. This is three
// allocations per owner, kept for as long as the process lives.
type centroidSet struct {
	personIDs []string
	counts    []int
	vecs      []float32
	index     map[string]int
}

func (c *centroidSet) len() int { return len(c.personIDs) }

func (c *centroidSet) vector(slot int) []float32 {
	return c.vecs[slot*centroidDims : (slot+1)*centroidDims]
}

// centroidCache holds one centroidSet per owner, loaded on first use.
type centroidCache struct {
	mu     sync.Mutex
	owners map[string]*centroidSet
}

// centroidWrite is one in-place centroid refresh: it replaces the row at its slot
// so the flat layout stays intact.
type centroidWrite struct {
	count int
	vec   []float32
}

// centroidAdded is a person this batch created, appended when the batch is
// published.
type centroidAdded struct {
	personID string
	count    int
	vec      []float32
}

// centroidBatch collects the centroid writes of one transaction. The resident
// cache is only touched by publishCentroids, after the transaction commits, so a
// failed or rolled-back batch cannot leave it inconsistent.
//
// Slots address the committed set first, then this batch's new people, which is
// how a batch matches against what it just created without writing anything the
// rest of the process can see.
type centroidBatch struct {
	ownerID string
	set     *centroidSet
	writes  map[int]centroidWrite
	added   []centroidAdded
}

func (b *centroidBatch) rows() int { return b.set.len() + len(b.added) }

// personID names the person occupying a slot.
func (b *centroidBatch) personID(slot int) string {
	if slot < b.set.len() {
		return b.set.personIDs[slot]
	}
	return b.added[slot-b.set.len()].personID
}

// slotOf finds a person's slot, or -1 when they have no centroid yet.
func (b *centroidBatch) slotOf(personID string) int {
	if slot, ok := b.set.index[personID]; ok {
		return slot
	}
	for i := range b.added {
		if b.added[i].personID == personID {
			return b.set.len() + i
		}
	}
	return -1
}

func (b *centroidBatch) vector(slot int) []float32 {
	if w, ok := b.writes[slot]; ok {
		return w.vec
	}
	if slot < b.set.len() {
		return b.set.vector(slot)
	}
	return b.added[slot-b.set.len()].vec
}

func (b *centroidBatch) countOf(slot int) int {
	if w, ok := b.writes[slot]; ok {
		return w.count
	}
	if slot < b.set.len() {
		return b.set.counts[slot]
	}
	return b.added[slot-b.set.len()].count
}

// closest returns the slot of the nearest centroid above the match threshold, or
// -1. Ties keep the first slot, as the old linear scan over the loaded rows did.
func (b *centroidBatch) closest(emb []float32) int {
	best, bestScore := -1, faceMatchThreshold
	for slot := 0; slot < b.rows(); slot++ {
		if score := cosine(emb, b.vector(slot)); score > bestScore {
			best, bestScore = slot, score
		}
	}
	return best
}

// refresh folds one embedding into a centroid: (vector*count + emb)/(count+1),
// re-normalized. The write stays in this batch.
func (b *centroidBatch) refresh(slot int, emb []float32) {
	count := b.countOf(slot)
	n := float64(count)
	base := b.vector(slot)
	merged := make([]float32, centroidDims)
	for j := range merged {
		merged[j] = float32((float64(base[j])*n + float64(emb[j])) / (n + 1))
	}
	merged = normalizeEmbedding(merged)
	if slot < b.set.len() {
		b.writes[slot] = centroidWrite{count: count + 1, vec: merged}
		return
	}
	i := slot - b.set.len()
	b.added[i].vec = merged
	b.added[i].count = count + 1
}

// add records a person this batch created.
func (b *centroidBatch) add(personID string, emb []float32) {
	b.added = append(b.added, centroidAdded{personID: personID, count: 1, vec: emb})
}

// loadCentroidSet reads one owner's centroids from q. It is the first statement
// the clustering transaction issues, before that transaction writes anything, so
// a set it caches is always the committed state.
func loadCentroidSet(q rowQuerier, ownerID string) (*centroidSet, error) {
	set := &centroidSet{index: make(map[string]int, 128)}
	rows, err := q.Query(`SELECT person_id, embedding, face_count FROM person_embeddings WHERE owner_id = ?`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: load centroids: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			personID string
			blob     []byte
			count    int
		)
		if err := rows.Scan(&personID, &blob, &count); err != nil {
			return nil, fmt.Errorf("store: scan centroid: %w", err)
		}
		vec, err := decodeEmbedding(blob)
		if err != nil || len(vec) != centroidDims {
			// A centroid from another embedding width can never match a face and
			// used to be indexed past its end when refreshed; skip it.
			continue
		}
		set.index[personID] = set.len()
		set.personIDs = append(set.personIDs, personID)
		set.counts = append(set.counts, count)
		set.vecs = append(set.vecs, vec...)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: load centroids: %w", err)
	}
	return set, nil
}

// centroidsFor returns the owner's resident centroid set, loading it once from q.
func (s *Store) centroidsFor(q rowQuerier, ownerID string) (*centroidSet, error) {
	c := s.centroids
	if c == nil {
		return loadCentroidSet(q, ownerID)
	}
	c.mu.Lock()
	set, ok := c.owners[ownerID]
	c.mu.Unlock()
	if ok {
		return set, nil
	}
	loaded, err := loadCentroidSet(q, ownerID)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.owners == nil {
		c.owners = make(map[string]*centroidSet, 1)
	}
	if existing, ok := c.owners[ownerID]; ok {
		return existing, nil
	}
	c.owners[ownerID] = loaded
	return loaded, nil
}

// publishCentroids folds a committed batch into the resident set. A batch whose
// set was invalidated while it ran is dropped: its slots no longer name anything,
// and the next job reloads what is actually stored.
func (s *Store) publishCentroids(b *centroidBatch) {
	if b == nil || b.set == nil || s.centroids == nil {
		return
	}
	c := s.centroids
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.owners[b.ownerID] != b.set {
		return
	}
	set := b.set
	for slot, w := range b.writes {
		if slot >= set.len() {
			continue
		}
		set.counts[slot] = w.count
		copy(set.vector(slot), w.vec)
	}
	for _, a := range b.added {
		set.index[a.personID] = set.len()
		set.personIDs = append(set.personIDs, a.personID)
		set.counts = append(set.counts, a.count)
		set.vecs = append(set.vecs, a.vec...)
	}
}

// invalidateCentroids drops one owner's resident centroids. It is called wherever
// person_embeddings changes outside the clustering path, so the next face-embed
// job reloads instead of matching faces against a person that no longer exists.
func (s *Store) invalidateCentroids(ownerID string) {
	if s.centroids == nil {
		return
	}
	s.centroids.mu.Lock()
	delete(s.centroids.owners, ownerID)
	s.centroids.mu.Unlock()
}

// ApplyFaceEmbeddings stores embeddings and incrementally clusters unassigned
// faces into people. Assigned faces only refresh their person's centroid.
func (s *Store) ApplyFaceEmbeddings(ownerID string, results []FaceEmbedResult) (ClusterStats, error) {
	if len(results) == 0 {
		return ClusterStats{}, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return ClusterStats{}, fmt.Errorf("store: apply embeddings: %w", err)
	}
	defer tx.Rollback()
	stats, batch, err := s.applyFaceEmbeddingsTx(tx, ownerID, results)
	if err != nil {
		return stats, err
	}
	if err := tx.Commit(); err != nil {
		return stats, fmt.Errorf("store: commit embeddings: %w", err)
	}
	s.publishCentroids(batch)
	return stats, nil
}

// applyFaceEmbeddingsTx is the transaction-scoped implementation used by the
// job completion path (which already owns a transaction). It returns the batch of
// centroid writes it made so the caller can publish them once the transaction
// commits; nothing it does reaches the resident cache before that.
func (s *Store) applyFaceEmbeddingsTx(tx *sql.Tx, ownerID string, results []FaceEmbedResult) (ClusterStats, *centroidBatch, error) {
	var stats ClusterStats
	if len(results) == 0 || ownerID == "" {
		return stats, nil, nil
	}

	set, err := s.centroidsFor(tx, ownerID)
	if err != nil {
		return stats, nil, err
	}
	batch := &centroidBatch{ownerID: ownerID, set: set, writes: make(map[int]centroidWrite, 4)}

	now := ts(time.Now().UTC())
	for _, r := range results {
		emb := normalizeEmbedding(r.Embedding)
		if len(emb) != centroidDims {
			continue
		}
		blob := encodeEmbedding(emb)
		if _, err := tx.Exec(`INSERT INTO face_embeddings(face_id, owner_id, embedding, created_at)
			VALUES(?, ?, ?, ?) ON CONFLICT(face_id) DO UPDATE SET embedding = excluded.embedding`,
			r.FaceID, ownerID, blob, now); err != nil {
			return stats, nil, fmt.Errorf("store: store embedding: %w", err)
		}
		stats.Stored++

		var faceOwner, personID sql.NullString
		if err := tx.QueryRow(`SELECT owner_id, person_id FROM asset_faces WHERE id = ?`, r.FaceID).
			Scan(&faceOwner, &personID); err != nil {
			return stats, nil, fmt.Errorf("store: embedding face: %w", err)
		}
		if !faceOwner.Valid || faceOwner.String != ownerID {
			continue
		}

		if personID.Valid && personID.String != "" {
			if err := refreshCentroidTx(tx, batch, personID.String, emb, now); err != nil {
				return stats, nil, err
			}
			stats.Updated++
			continue
		}

		target := ""
		if slot := batch.closest(emb); slot >= 0 {
			target = batch.personID(slot)
			if err := refreshCentroidTx(tx, batch, target, emb, now); err != nil {
				return stats, nil, err
			}
			stats.Assigned++
		} else {
			p := &Person{
				ID: NewUUIDv4(), OwnerID: ownerID, Name: "", Color: "#7b6cff",
				CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
				UpdateID: NewUpdateID(),
			}
			if err := s.upsertPersonTx(tx, p); err != nil {
				return stats, nil, err
			}
			target = p.ID
			batch.add(p.ID, emb)
			if _, err := tx.Exec(`INSERT INTO person_embeddings(person_id, owner_id, embedding, face_count, updated_at)
				VALUES(?, ?, ?, 1, ?)`, p.ID, ownerID, blob, now); err != nil {
				return stats, nil, fmt.Errorf("store: new person centroid: %w", err)
			}
			stats.NewPeople++
		}

		if _, err := tx.Exec(`UPDATE asset_faces SET person_id = ?, updated_at = ?, update_id = ?
			WHERE id = ?`, target, now, NewUpdateID(), r.FaceID); err != nil {
			return stats, nil, fmt.Errorf("store: assign face: %w", err)
		}
	}
	return stats, batch, nil
}

// refreshCentroidTx folds emb into a person's centroid and writes the result back
// to person_embeddings. A face assigned to a person that predates embeddings seeds
// their centroid from this face instead.
func refreshCentroidTx(tx *sql.Tx, batch *centroidBatch, personID string, emb []float32, now string) error {
	slot := batch.slotOf(personID)
	if slot < 0 {
		if _, err := tx.Exec(`INSERT INTO person_embeddings(person_id, owner_id, embedding, face_count, updated_at)
			SELECT id, owner_id, ?, 1, ? FROM people WHERE id = ?
			ON CONFLICT(person_id) DO UPDATE SET embedding = excluded.embedding`,
			encodeEmbedding(emb), now, personID); err != nil {
			return fmt.Errorf("store: seed centroid: %w", err)
		}
		batch.add(personID, emb)
		return nil
	}
	batch.refresh(slot, emb)
	if _, err := tx.Exec(`UPDATE person_embeddings SET embedding = ?, face_count = ?, updated_at = ?
		WHERE person_id = ?`, encodeEmbedding(batch.vector(slot)), batch.countOf(slot), now, personID); err != nil {
		return fmt.Errorf("store: refresh centroid: %w", err)
	}
	return nil
}

// upsertPersonTx mirrors UpsertPerson but inside an existing transaction.
func (s *Store) upsertPersonTx(tx *sql.Tx, p *Person) error {
	_, err := tx.Exec(personUpsertSQL, personArgs(p)...)
	if err != nil {
		return fmt.Errorf("store: upsert person: %w", err)
	}
	return nil
}
