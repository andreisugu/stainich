package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Job is one unit of offloaded work (face detection, OCR, embeddings, ...).
// Workers claim with a lease, report a result, and PicLite applies it once.
type Job struct {
	ID         string
	Type       string
	AssetID    string
	Status     string
	ClaimedBy  string
	LeaseUntil string
	Attempts   int
	Payload    string
	Result     string
	Error      string
	Applied    bool
}

type faceBox struct {
	X1    float64 `json:"x1"`
	Y1    float64 `json:"y1"`
	X2    float64 `json:"x2"`
	Y2    float64 `json:"y2"`
	Score float64 `json:"score"`
}

// EnqueueJob queues a job unless one is already pending or running.
func (s *Store) EnqueueJob(jobType, assetID string) error {
	now := ts(time.Now().UTC())
	_, err := s.db.Exec(`INSERT INTO jobs (id, type, asset_id, status, created_at, updated_at)
		VALUES (?, ?, ?, 'queued', ?, ?)
		ON CONFLICT(type, asset_id) DO UPDATE SET
			status = CASE WHEN jobs.status IN ('queued', 'claimed') THEN jobs.status ELSE 'queued' END,
			error = '', updated_at = excluded.updated_at`,
		NewUUIDv4(), jobType, assetID, now, now)
	if err != nil {
		return fmt.Errorf("store: enqueue job: %w", err)
	}
	return nil
}

// ClaimJobs leases up to limit pending (or expired) jobs for a worker.
func (s *Store) ClaimJobs(workerID string, types []string, limit int) ([]Job, error) {
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	now := time.Now().UTC()
	lease := ts(now.Add(5 * time.Minute))
	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: claim jobs: %w", err)
	}
	defer tx.Rollback()

	typeFilter := ""
	args := []any{lease, workerID}
	if len(types) > 0 {
		typeFilter = " AND type IN (" + placeholders(len(types)) + ")"
		args = append(args, stringArgs(types)...)
	}
	args = append(args, limit)
	rows, err := tx.Query(`SELECT id, type, asset_id, status, claimed_by, lease_until, attempts, payload
		FROM jobs WHERE (status = 'queued' OR (status = 'claimed' AND lease_until < ?))
		AND claimed_by != ?`+typeFilter+`
		ORDER BY created_at ASC LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: claim jobs: %w", err)
	}
	out := make([]Job, 0, limit)
	for rows.Next() {
		var j Job
		if err := rows.Scan(&j.ID, &j.Type, &j.AssetID, &j.Status, &j.ClaimedBy, &j.LeaseUntil, &j.Attempts, &j.Payload); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: claim jobs: %w", err)
		}
		out = append(out, j)
	}
	rows.Close()
	for i := range out {
		if _, err := tx.Exec(`UPDATE jobs SET status = 'claimed', claimed_by = ?, lease_until = ?,
			attempts = attempts + 1, updated_at = ? WHERE id = ?`, workerID, lease, ts(now), out[i].ID); err != nil {
			return nil, fmt.Errorf("store: claim jobs: %w", err)
		}
		out[i].Status = "claimed"
		out[i].ClaimedBy = workerID
		out[i].LeaseUntil = lease
		out[i].Attempts++
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: claim jobs: %w", err)
	}
	return out, nil
}

// GetJob returns a single job by id.
func (s *Store) GetJob(id string) (*Job, error) {
	var j Job
	var applied int
	err := s.reader().QueryRow(`SELECT id, type, asset_id, status, claimed_by, lease_until,
		attempts, payload, result, error, applied FROM jobs WHERE id = ?`, id).
		Scan(&j.ID, &j.Type, &j.AssetID, &j.Status, &j.ClaimedBy, &j.LeaseUntil,
			&j.Attempts, &j.Payload, &j.Result, &j.Error, &applied)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get job: %w", err)
	}
	j.Applied = applied != 0
	return &j, nil
}

// CompleteJob stores a worker result and applies face detections once.
func (s *Store) CompleteJob(id, workerID, result string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: complete job: %w", err)
	}
	defer tx.Rollback()
	var jobType, assetID string
	var applied int
	if err := tx.QueryRow(`SELECT type, asset_id, applied FROM jobs WHERE id = ? AND status = 'claimed' AND claimed_by = ?`,
		id, workerID).Scan(&jobType, &assetID, &applied); err != nil {
		return fmt.Errorf("store: complete job: %w", err)
	}
	if applied == 0 && jobType == "face" && result != "" {
		if err := s.applyFaceResult(tx, assetID, result); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(`UPDATE jobs SET status = 'done', result = ?, applied = 1, updated_at = ? WHERE id = ?`,
		result, ts(time.Now().UTC()), id); err != nil {
		return fmt.Errorf("store: complete job: %w", err)
	}
	return tx.Commit()
}

func (s *Store) applyFaceResult(tx *sql.Tx, assetID, result string) error {
	boxes, err := decodeFaceBoxes(result)
	if err != nil {
		return err
	}
	var ownerID string
	var width, height sql.NullInt64
	if err := tx.QueryRow(`SELECT owner_id, width, height FROM assets WHERE id = ?`, assetID).
		Scan(&ownerID, &width, &height); err != nil {
		return fmt.Errorf("store: face job asset: %w", err)
	}
	if !width.Valid || !height.Valid || width.Int64 <= 0 || height.Int64 <= 0 {
		return errors.New("asset has no dimensions for face boxes")
	}
	// Reprocessing an asset replaces its unassigned ML faces, so retries and
	// manual re-enqueues never pile up duplicates. Faces already assigned to a
	// person by the user are left untouched.
	if _, err := tx.Exec(`DELETE FROM asset_faces WHERE asset_id = ?
		AND source_type = 'machine-learning' AND person_id IS NULL`, assetID); err != nil {
		return fmt.Errorf("store: clear old face results: %w", err)
	}
	now := ts(time.Now().UTC())
	for _, b := range boxes {
		if b.Score < 0.5 || b.X2 <= b.X1 || b.Y2 <= b.Y1 {
			continue
		}
		x1 := clampInt(int(b.X1*float64(width.Int64)), 0, int(width.Int64))
		y1 := clampInt(int(b.Y1*float64(height.Int64)), 0, int(height.Int64))
		x2 := clampInt(int(b.X2*float64(width.Int64)), x1+1, int(width.Int64))
		y2 := clampInt(int(b.Y2*float64(height.Int64)), y1+1, int(height.Int64))
		if _, err := tx.Exec(`INSERT INTO asset_faces
			(id, asset_id, person_id, owner_id, image_width, image_height,
			 bounding_box_x1, bounding_box_y1, bounding_box_x2, bounding_box_y2,
			 source_type, is_visible, deleted_at, updated_at, update_id)
			VALUES (?, ?, NULL, ?, ?, ?, ?, ?, ?, ?, 'machine-learning', 1, NULL, ?, ?)
			ON CONFLICT(id) DO NOTHING`,
			NewUUIDv4(), assetID, ownerID, width.Int64, height.Int64,
			x1, y1, x2, y2, now, NewUpdateID()); err != nil {
			return fmt.Errorf("store: insert face: %w", err)
		}
	}
	return nil
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// FailJob returns a job to the queue (up to 3 attempts) or marks it failed.
func (s *Store) FailJob(id, workerID, message string) error {
	now := ts(time.Now().UTC())
	_, err := s.db.Exec(`UPDATE jobs SET
		status = CASE WHEN attempts < 3 THEN 'queued' ELSE 'failed' END,
		claimed_by = '', lease_until = '', error = ?, updated_at = ?
		WHERE id = ? AND status = 'claimed' AND claimed_by = ?`, message, now, id, workerID)
	if err != nil {
		return fmt.Errorf("store: fail job: %w", err)
	}
	return nil
}

// RenewJobLeases keeps a worker's claimed jobs alive while it works.
func (s *Store) RenewJobLeases(workerID string) error {
	_, err := s.db.Exec(`UPDATE jobs SET lease_until = ?, updated_at = ?
		WHERE status = 'claimed' AND claimed_by = ?`, ts(time.Now().UTC().Add(5*time.Minute)), ts(time.Now().UTC()), workerID)
	if err != nil {
		return fmt.Errorf("store: renew jobs: %w", err)
	}
	return nil
}

// JobStatus counts jobs by status for the admin view.
func (s *Store) JobStatus() map[string]int {
	out := map[string]int{}
	rows, err := s.reader().Query(`SELECT status, count(*) FROM jobs GROUP BY status`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var status string
		var n int
		if rows.Scan(&status, &n) == nil {
			out[status] = n
		}
	}
	return out
}

// decodeFaceBoxes validates a worker result. An empty array is a valid result:
// it means the worker looked and found no faces, not that it failed.
func decodeFaceBoxes(result string) ([]faceBox, error) {
	var boxes []faceBox
	if err := json.Unmarshal([]byte(result), &boxes); err != nil {
		return nil, fmt.Errorf("invalid face result: %w", err)
	}
	return boxes, nil
}
