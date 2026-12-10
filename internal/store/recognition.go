package store

import (
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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

type centroid struct {
	personID string
	vector   []float32
	count    int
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
	stats, err := s.applyFaceEmbeddingsTx(tx, ownerID, results)
	if err != nil {
		return stats, err
	}
	if err := tx.Commit(); err != nil {
		return stats, fmt.Errorf("store: commit embeddings: %w", err)
	}
	return stats, nil
}

// applyFaceEmbeddingsTx is the transaction-scoped implementation used by the
// job completion path (which already owns a transaction).
func (s *Store) applyFaceEmbeddingsTx(tx *sql.Tx, ownerID string, results []FaceEmbedResult) (ClusterStats, error) {
	var stats ClusterStats
	if len(results) == 0 || ownerID == "" {
		return stats, nil
	}

	rows, err := tx.Query(`SELECT person_id, embedding, face_count FROM person_embeddings WHERE owner_id = ?`, ownerID)
	if err != nil {
		return stats, fmt.Errorf("store: load centroids: %w", err)
	}
	centroids := make([]centroid, 0, 128)
	for rows.Next() {
		var c centroid
		var blob []byte
		if err := rows.Scan(&c.personID, &blob, &c.count); err != nil {
			rows.Close()
			return stats, fmt.Errorf("store: scan centroid: %w", err)
		}
		if c.vector, err = decodeEmbedding(blob); err != nil {
			rows.Close()
			return stats, err
		}
		centroids = append(centroids, c)
	}
	if err := rows.Close(); err != nil {
		return stats, fmt.Errorf("store: close centroids: %w", err)
	}

	now := ts(time.Now().UTC())
	for _, r := range results {
		emb := normalizeEmbedding(r.Embedding)
		if len(emb) != 512 {
			continue
		}
		blob := encodeEmbedding(emb)
		if _, err := tx.Exec(`INSERT INTO face_embeddings(face_id, owner_id, embedding, created_at)
			VALUES(?, ?, ?, ?) ON CONFLICT(face_id) DO UPDATE SET embedding = excluded.embedding`,
			r.FaceID, ownerID, blob, now); err != nil {
			return stats, fmt.Errorf("store: store embedding: %w", err)
		}
		stats.Stored++

		var faceOwner, personID sql.NullString
		if err := tx.QueryRow(`SELECT owner_id, person_id FROM asset_faces WHERE id = ?`, r.FaceID).
			Scan(&faceOwner, &personID); err != nil {
			return stats, fmt.Errorf("store: embedding face: %w", err)
		}
		if !faceOwner.Valid || faceOwner.String != ownerID {
			continue
		}

		if personID.Valid && personID.String != "" {
			if err := s.refreshCentroid(tx, &centroids, personID.String, emb, now); err != nil {
				return stats, err
			}
			stats.Updated++
			continue
		}

		bestIdx, bestScore := -1, faceMatchThreshold
		for i := range centroids {
			if score := cosine(emb, centroids[i].vector); score > bestScore {
				bestIdx, bestScore = i, score
			}
		}

		target := ""
		if bestIdx >= 0 {
			target = centroids[bestIdx].personID
			if err := s.refreshCentroid(tx, &centroids, target, emb, now); err != nil {
				return stats, err
			}
			stats.Assigned++
		} else {
			p := &Person{
				ID: NewUUIDv4(), OwnerID: ownerID, Name: "", Color: "#7b6cff",
				CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
				UpdateID: NewUpdateID(),
			}
			if err := s.upsertPersonTx(tx, p); err != nil {
				return stats, err
			}
			target = p.ID
			centroids = append(centroids, centroid{p.ID, emb, 1})
			if _, err := tx.Exec(`INSERT INTO person_embeddings(person_id, owner_id, embedding, face_count, updated_at)
				VALUES(?, ?, ?, 1, ?)`, p.ID, ownerID, blob, now); err != nil {
				return stats, fmt.Errorf("store: new person centroid: %w", err)
			}
			stats.NewPeople++
		}

		if _, err := tx.Exec(`UPDATE asset_faces SET person_id = ?, updated_at = ?, update_id = ?
			WHERE id = ?`, target, now, NewUpdateID(), r.FaceID); err != nil {
			return stats, fmt.Errorf("store: assign face: %w", err)
		}
	}
	return stats, nil
}

func (s *Store) refreshCentroid(tx *sql.Tx, centroids *[]centroid, personID string, emb []float32, now string) error {
	for i := range *centroids {
		if (*centroids)[i].personID != personID {
			continue
		}
		n := float64((*centroids)[i].count)
		merged := make([]float32, len(emb))
		for j := range emb {
			merged[j] = float32((float64((*centroids)[i].vector[j])*n + float64(emb[j])) / (n + 1))
		}
		merged = normalizeEmbedding(merged)
		(*centroids)[i].vector = merged
		(*centroids)[i].count++
		_, err := tx.Exec(`UPDATE person_embeddings SET embedding = ?, face_count = ?, updated_at = ?
			WHERE person_id = ?`, encodeEmbedding(merged), (*centroids)[i].count, now, personID)
		if err != nil {
			return fmt.Errorf("store: refresh centroid: %w", err)
		}
		return nil
	}
	// Assigned face whose person predates embeddings: seed the centroid.
	_, err := tx.Exec(`INSERT INTO person_embeddings(person_id, owner_id, embedding, face_count, updated_at)
		SELECT id, owner_id, ?, 1, ? FROM people WHERE id = ?
		ON CONFLICT(person_id) DO UPDATE SET embedding = excluded.embedding`,
		encodeEmbedding(emb), now, personID)
	if err != nil {
		return fmt.Errorf("store: seed centroid: %w", err)
	}
	*centroids = append(*centroids, centroid{personID, emb, 1})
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
