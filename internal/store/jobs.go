package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Job is one unit of offloaded work (face detection, OCR, embeddings, ...).
// Workers claim with a lease, report a result, and Stainich applies it once.
type Job struct {
	ID         string
	Type       string
	AssetID    string
	Status     string
	ClaimedBy  string
	ClaimToken string
	LeaseUntil string
	Attempts   int
	Payload    string
	Result     string
	Error      string
	Applied    bool
}

// ErrClaimLost means the caller no longer owns the job: its lease expired and
// another worker reclaimed (and possibly completed) it. Callers must discard
// their local result and accept the new owner's outcome.
var ErrClaimLost = errors.New("store: job claim lost")

type faceBox struct {
	X1        float64      `json:"x1"`
	Y1        float64      `json:"y1"`
	X2        float64      `json:"x2"`
	Y2        float64      `json:"y2"`
	Score     float64      `json:"score"`
	Landmarks [][2]float64 `json:"landmarks"`
}

// EnqueueJob queues a job unless one is already pending or running.
func (s *Store) EnqueueJob(jobType, assetID string) error {
	return s.enqueueJobTx(s.db, jobType, assetID, "")
}

// EnqueueJobWithPayload queues a job together with the payload its worker needs
// to do it, e.g. the media type an offloaded rendition should be rendered as.
// The payload travels to the worker in the claim response, so no extra request
// is needed to learn it.
func (s *Store) EnqueueJobWithPayload(jobType, assetID, payload string) error {
	return s.enqueueJobTx(s.db, jobType, assetID, payload)
}

// enqueueJobTx queues inside an existing transaction (or *sql.DB).
func (s *Store) enqueueJobTx(ex execer, jobType, assetID, payload string) error {
	now := ts(time.Now().UTC())
	_, err := ex.Exec(`INSERT INTO jobs (id, type, asset_id, status, payload, created_at, updated_at)
		VALUES (?, ?, ?, 'queued', ?, ?, ?)
		ON CONFLICT(type, asset_id) DO UPDATE SET
			status = CASE WHEN jobs.status IN ('queued', 'claimed') THEN jobs.status ELSE 'queued' END,
			-- Re-queueing always clears the applied marker and the old result: an
			-- enqueue means "compute this again", and a stale marker (left on a job
			-- whose earlier run applied before being re-queued or stranded claimed)
			-- made the next worker's result get ignored, so a backfill re-run would
			-- drain the queue and write nothing.
			applied = 0,
			result = '',
			payload = CASE WHEN excluded.payload <> '' THEN excluded.payload ELSE jobs.payload END,
			error = '', updated_at = excluded.updated_at`,
		NewUUIDv4(), jobType, assetID, payload, now, now)
	if err != nil {
		return fmt.Errorf("store: enqueue job: %w", err)
	}
	return nil
}

type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
	QueryRow(query string, args ...any) *sql.Row
}

// EnqueueJobs queues several job types for one asset in a single transaction.
//
// The types an upload needs are known together (a rendition, its OCR and its
// embedding), and one commit per type paid one fsync per type inside the writer
// lock. An empty list is a no-op.
func (s *Store) EnqueueJobs(assetID string, jobTypes []string) error {
	if assetID == "" || len(jobTypes) == 0 {
		return nil
	}
	if len(jobTypes) == 1 {
		return s.EnqueueJob(jobTypes[0], assetID)
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: enqueue jobs: %w", err)
	}
	defer tx.Rollback()
	for _, jobType := range jobTypes {
		if jobType == "" {
			continue
		}
		if err := s.enqueueJobTx(tx, jobType, assetID, ""); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: enqueue jobs: %w", err)
	}
	return nil
}

// EnqueueJobsForExistingAssets queues jobType for each of assetIDs that still
// exists, and reports how many jobs it queued. Stale ids are skipped rather than
// aborting the batch, so a caller replaying a client's list does not fail on one
// asset somebody deleted in the meantime.
//
// The live ids are resolved in chunked reads on the read pool and every job goes
// in with one commit: a five-hundred-asset batch used to be five hundred
// separate writer transactions.
func (s *Store) EnqueueJobsForExistingAssets(ownerID, jobType string, assetIDs []string) (int, error) {
	ids := uniqueStrings(assetIDs)
	if jobType == "" || len(ids) == 0 {
		return 0, nil
	}
	live := make(map[string]struct{}, len(ids))
	for start := 0; start < len(ids); start += batchChunk {
		end := start + batchChunk
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		args := make([]any, 0, len(chunk)+1)
		filter := ""
		if ownerID != "" {
			filter = " AND owner_id = ?"
			args = append(args, ownerID)
		}
		args = append(args, stringArgs(chunk)...)
		rows, err := s.reader().Query(`SELECT id FROM assets
			WHERE deleted_at IS NULL`+filter+` AND id IN (`+placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return 0, fmt.Errorf("store: enqueue jobs live assets: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return 0, fmt.Errorf("store: enqueue jobs live assets: %w", err)
			}
			live[id] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return 0, fmt.Errorf("store: enqueue jobs live assets: %w", err)
		}
		if err := rows.Close(); err != nil {
			return 0, fmt.Errorf("store: enqueue jobs live assets: %w", err)
		}
	}
	if len(live) == 0 {
		return 0, nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return 0, fmt.Errorf("store: enqueue jobs: %w", err)
	}
	defer tx.Rollback()
	queued := 0
	for _, id := range ids {
		if _, ok := live[id]; !ok {
			continue
		}
		if err := s.enqueueJobTx(tx, jobType, id, ""); err != nil {
			return 0, err
		}
		queued++
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("store: enqueue jobs: %w", err)
	}
	return queued, nil
}

// ClaimJobs atomically leases up to limit queued jobs, or jobs whose lease has
// expired. Workers are independent: any worker may reclaim an expired lease,
// including the same worker after a crash/restart. A single UPDATE ... RETURNING
// is used so two workers can never claim the same row.
func (s *Store) ClaimJobs(workerID string, types []string, limit, leaseSeconds int) ([]Job, error) {
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	if leaseSeconds <= 0 {
		leaseSeconds = 180
	}
	if leaseSeconds < 30 {
		leaseSeconds = 30
	}
	if leaseSeconds > 900 {
		leaseSeconds = 900
	}
	now := time.Now().UTC()
	lease := ts(now.Add(time.Duration(leaseSeconds) * time.Second))
	// A fresh token per claim call. If this worker's lease expires and another
	// worker takes the job, the old token no longer matches and any late result
	// is rejected instead of being applied twice.
	claimToken := NewUpdateID()

	typeFilter := ""
	typeArgs := []any{}
	setArgs := []any{workerID, claimToken, lease, ts(now)}
	// A paused queue hands out nothing. Pausing during a big import is the whole
	// point of the queue controls, so claims have to honour it. The paused set
	// is served from memory, so this costs no read.
	pausedTypes := s.QueuePausedNames()
	if len(pausedTypes) > 0 && len(types) > 0 {
		keep := make([]string, 0, len(types))
		for _, t := range types {
			skip := false
			for _, p := range pausedTypes {
				if p == t {
					skip = true
					break
				}
			}
			if !skip {
				keep = append(keep, t)
			}
		}
		types = keep
		if len(types) == 0 {
			return []Job{}, nil
		}
	}
	if len(types) == 0 && len(pausedTypes) > 0 {
		// No type list means "anything queued", so the paused types are excluded
		// by name instead of by narrowing to the caller's own list.
		typeFilter = " AND type NOT IN (" + placeholders(len(pausedTypes)) + ")"
		typeArgs = stringArgs(pausedTypes)
	}
	// Two claims, not one OR: `status = 'queued' OR (claimed AND lease_until <
	// …)` ordered by created_at makes SQLite build a temp b-tree over every
	// queued row of the type - 54,894 of them here - on every claim call, and
	// inside a writer transaction that starved the whole server. Each half uses
	// an index of its own instead.
	out := make([]Job, 0, limit)
	claim := func(from string, queryArgs []any, typeFilter string, typeArgs []any) error {
		rows, err := s.db.Query(claimJobsSQL(from, typeFilter),
			append(append(append([]any{}, setArgs...), queryArgs...),
				append(typeArgs, limit-len(out))...)...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var j Job
			if err := rows.Scan(&j.ID, &j.Type, &j.AssetID, &j.Status, &j.ClaimedBy,
				&j.ClaimToken, &j.LeaseUntil, &j.Attempts, &j.Payload); err != nil {
				return err
			}
			out = append(out, j)
		}
		return rows.Err()
	}
	// One statement per type, not one `type IN (?, ?, ...)`: with an equality on
	// status and type the queued or expired rows arrive in created_at order
	// straight from idx_jobs_claim, while a multi-value IN makes SQLite collect
	// the matches and sort them, which is the temp b-tree this loop removes.
	claimHalf := func(from string, queryArgs []any) error {
		if len(types) == 0 {
			return claim(from, queryArgs, typeFilter, typeArgs)
		}
		for _, t := range types {
			if len(out) >= limit {
				return nil
			}
			if err := claim(from, queryArgs, " AND type IN (?)", []any{t}); err != nil {
				return err
			}
		}
		return nil
	}
	queuedFrom := claimJobsQueuedFrom
	if len(types) == 0 {
		queuedFrom = claimJobsQueuedAnyTypeFrom
	}
	if err := claimHalf(queuedFrom, nil); err != nil {
		return nil, fmt.Errorf("store: claim jobs: %w", err)
	}
	if len(out) < limit {
		if err := claimHalf(claimJobsExpiredFrom, []any{ts(now)}); err != nil {
			return nil, fmt.Errorf("store: claim jobs: %w", err)
		}
	}
	return out, nil
}

// The two halves of a claim, each written as the FROM clause of its subquery.
// Naming them here is what lets the plan test explain the exact statement the
// workers run.
const (
	claimJobsQueuedFrom = "jobs WHERE status = 'queued'"
	// Without a type list, nothing narrows the queue but its status, and
	// idx_jobs_claim then walks every queued row and sorts it into created_at
	// order — 54,894 of them on the first live library, inside the writer
	// transaction that starves the whole server. idx_jobs_queued is
	// (created_at) WHERE status='queued': the page arrives in claim order and the
	// LIMIT stops the walk.
	claimJobsQueuedAnyTypeFrom = "jobs INDEXED BY idx_jobs_queued WHERE status = 'queued'"
	// The expired half reads status and type together and orders by created_at,
	// which is idx_jobs_claim's own key. idx_jobs_depth carries the lease too,
	// so the planner reaches for it and then has to sort the matches; naming the
	// claim index keeps the page arriving in claim order.
	claimJobsExpiredFrom = "jobs INDEXED BY idx_jobs_claim WHERE status = 'claimed' AND lease_until < ?"
)

// claimJobsSQL is the one UPDATE ... RETURNING that leases jobs, as a function of
// the half being claimed and the queue filter. It has to stay a single statement
// so two workers can never claim the same row, and every half resolves its rows
// through an index: the primary key probes the id, and status plus the type or
// the lease answers the subquery.
func claimJobsSQL(from, typeFilter string) string {
	return `UPDATE jobs SET
			status = 'claimed', claimed_by = ?, lease_id = ?, lease_until = ?,
			attempts = attempts + 1, updated_at = ?
			WHERE id IN (
				SELECT id FROM ` + from + typeFilter + `
				ORDER BY created_at ASC
				LIMIT ?
			)
			RETURNING id, type, asset_id, status, claimed_by, lease_id, lease_until, attempts, payload`
}

// GetJob returns a single job by id.
func (s *Store) GetJob(id string) (*Job, error) {
	var j Job
	var applied int
	err := s.reader().QueryRow(`SELECT id, type, asset_id, status, claimed_by, lease_id,
		lease_until, attempts, payload, result, error, applied FROM jobs WHERE id = ?`, id).
		Scan(&j.ID, &j.Type, &j.AssetID, &j.Status, &j.ClaimedBy, &j.ClaimToken,
			&j.LeaseUntil, &j.Attempts, &j.Payload, &j.Result, &j.Error, &applied)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get job: %w", err)
	}
	j.Applied = applied != 0
	return &j, nil
}

// CompleteJob stores a worker result and applies it exactly once. A stale
// worker whose lease was taken over gets ErrClaimLost and must conform.
func (s *Store) CompleteJob(id, workerID, claimToken, result string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: complete job: %w", err)
	}
	defer tx.Rollback()
	var jobType, assetID, status, claimedBy, leaseID string
	var applied int
	// faceBatch carries the centroid writes this transaction made, for the
	// resident cache; it is published only after the commit.
	var faceBatch *centroidBatch
	err = tx.QueryRow(`SELECT type, asset_id, status, claimed_by, lease_id, applied
		FROM jobs WHERE id = ?`, id).Scan(&jobType, &assetID, &status, &claimedBy, &leaseID, &applied)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrClaimLost
	}
	if err != nil {
		return fmt.Errorf("store: complete job: %w", err)
	}
	// A retried result for a job this same claim already completed is harmless.
	if status == "done" && leaseID == claimToken {
		return nil
	}
	if status != "claimed" || claimedBy != workerID || leaseID != claimToken {
		return ErrClaimLost
	}
	// These jobs exist to produce a result. An empty one used to be accepted and
	// the job marked done, which lost the work silently: the asset never got its
	// row and the queue never retried. Refuse it instead; the claim stands, so
	// the lease expires and the job is handed out again.
	if strings.TrimSpace(result) == "" && jobNeedsResult(jobType) {
		return fmt.Errorf("store: %s job returned an empty result", jobType)
	}
	if applied == 0 && jobType == "face" && result != "" {
		if err := s.applyFaceResult(tx, assetID, result); err != nil {
			return err
		}
	}
	reindexOCR := false
	if applied == 0 && jobType == "ocr" && result != "" {
		needReindex, err := applyOCRResultTx(tx, assetID, result)
		if err != nil {
			return err
		}
		reindexOCR = needReindex
	}
	if applied == 0 && jobType == "clip-text" && result != "" {
		var payload struct {
			Embedding []float32 `json:"embedding"`
		}
		if err := json.Unmarshal([]byte(result), &payload); err == nil {
			var query string
			if err := tx.QueryRow(`SELECT payload FROM jobs WHERE id = ?`, id).Scan(&query); err == nil {
				var meta struct {
					Query string `json:"query"`
				}
				if json.Unmarshal([]byte(query), &meta) == nil && meta.Query != "" {
					_ = cacheTextEmbeddingTx(tx, meta.Query, payload.Embedding)
				}
			}
		}
	}
	if applied == 0 && jobType == "clip" && result != "" {
		var payload struct {
			Embedding []float32 `json:"embedding"`
		}
		if err := json.Unmarshal([]byte(result), &payload); err != nil {
			return fmt.Errorf("store: invalid clip result: %w", err)
		}
		if err := applyCLIPEmbeddingTx(tx, assetID, payload.Embedding); err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	if applied == 0 && jobType == "face-embed" && result != "" {
		var results []FaceEmbedResult
		if err := json.Unmarshal([]byte(result), &results); err != nil {
			return fmt.Errorf("store: invalid embedding result: %w", err)
		}
		_, batch, err := s.applyFaceEmbeddingsTx(tx, ownerIDForAsset(tx, assetID), results)
		if err != nil {
			return err
		}
		// The cluster centroids enter the resident cache only if this
		// transaction commits; a rollback drops the batch on the floor.
		faceBatch = batch
	}
	// The result is only worth storing when a caller waits on it. clip, face,
	// face-embed and ocr have already written their output into their own
	// tables inside this transaction, so copying the JSON into jobs.result
	// duplicated it verbatim: a live 221k-asset library held 458.5 MiB of dead
	// JSON that no reader ever looked at.
	storedResult := result
	if jobPersistsResult(jobType) {
		storedResult = ""
	}
	if _, err := tx.Exec(`UPDATE jobs SET status = 'done', result = ?, applied = 1, updated_at = ? WHERE id = ?`,
		storedResult, ts(time.Now().UTC()), id); err != nil {
		return fmt.Errorf("store: complete job: %w", err)
	}
	// The search index is folded into this same transaction. The OCR text it has
	// to pick up was written here, so rebuilding afterwards meant committing
	// twice and paying a second fsync for every completion — 118k of them for
	// the 59k OCR jobs on the live library.
	if reindexOCR {
		if err := reindexAssetTx(tx, assetID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: complete job: %w", err)
	}
	// After the commit, never before: a waiter that wakes up has to find the row
	// it was told about.
	s.signalJob(id)
	s.publishCentroids(faceBatch)
	return nil
}

func ownerIDForAsset(tx *sql.Tx, assetID string) string {
	var ownerID string
	_ = tx.QueryRow(`SELECT owner_id FROM assets WHERE id = ?`, assetID).Scan(&ownerID)
	return ownerID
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
	for _, cleanup := range []string{
		`DELETE FROM face_landmarks WHERE face_id IN (
			SELECT id FROM asset_faces WHERE asset_id = ? AND source_type = 'machine-learning' AND person_id IS NULL)`,
		`DELETE FROM face_embeddings WHERE face_id IN (
			SELECT id FROM asset_faces WHERE asset_id = ? AND source_type = 'machine-learning' AND person_id IS NULL)`,
		`DELETE FROM asset_faces WHERE asset_id = ? AND source_type = 'machine-learning' AND person_id IS NULL`,
	} {
		if _, err := tx.Exec(cleanup, assetID); err != nil {
			return fmt.Errorf("store: clear old face results: %w", err)
		}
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
		faceID := NewUUIDv4()
		if _, err := tx.Exec(`INSERT INTO asset_faces
			(id, asset_id, person_id, owner_id, image_width, image_height,
			 bounding_box_x1, bounding_box_y1, bounding_box_x2, bounding_box_y2,
			 source_type, is_visible, deleted_at, updated_at, update_id)
			VALUES (?, ?, NULL, ?, ?, ?, ?, ?, ?, ?, 'machine-learning', 1, NULL, ?, ?)
			ON CONFLICT(id) DO NOTHING`,
			faceID, assetID, ownerID, width.Int64, height.Int64,
			x1, y1, x2, y2, now, NewUpdateID()); err != nil {
			return fmt.Errorf("store: insert face: %w", err)
		}
		if len(b.Landmarks) == 5 {
			points, err := json.Marshal(b.Landmarks)
			if err == nil {
				if _, err := tx.Exec(`INSERT INTO face_landmarks(face_id, points) VALUES(?, ?)
					ON CONFLICT(face_id) DO UPDATE SET points = excluded.points`, faceID, points); err != nil {
					return fmt.Errorf("store: save landmarks: %w", err)
				}
			}
		}
	}
	// Detection feeds recognition. If recognition is not deployed yet, these
	// jobs simply stay queued; nothing else depends on them.
	return s.enqueueJobTx(tx, "face-embed", assetID, "")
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

// FailJob returns a job to the queue (up to 5 reported attempts) or marks it
// failed. A stale claim is rejected with ErrClaimLost; the caller must not
// touch the new owner's job.
func (s *Store) FailJob(id, workerID, claimToken, message string) error {
	now := ts(time.Now().UTC())
	res, err := s.db.Exec(`UPDATE jobs SET
		status = CASE WHEN attempts < 5 THEN 'queued' ELSE 'failed' END,
		claimed_by = '', lease_id = '', lease_until = '', error = ?, updated_at = ?
		WHERE id = ? AND status = 'claimed' AND claimed_by = ? AND lease_id = ?`,
		message, now, id, workerID, claimToken)
	if err != nil {
		return fmt.Errorf("store: fail job: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		// Woken here too: the row moved (to 'failed', or back to 'queued' for a
		// retry), and a waiter has to look rather than sleep on the old status.
		s.signalJob(id)
		return nil
	}
	var status, leaseID string
	if err := s.reader().QueryRow(`SELECT status, lease_id FROM jobs WHERE id = ?`, id).
		Scan(&status, &leaseID); err != nil {
		return ErrClaimLost
	}
	if status == "done" && leaseID == claimToken {
		return nil
	}
	return ErrClaimLost
}

// signalJob wakes everyone waiting on one job. It runs after a status change
// commits, and it never blocks: each waiter has a one-slot channel and looks at
// the row itself, so a wakeup that arrives while nobody is looking is dropped.
func (s *Store) signalJob(id string) {
	s.jobMu.Lock()
	for ch := range s.jobWaiters[id] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	s.jobMu.Unlock()
}

// subscribeJob registers a wakeup channel for one job and returns it with the
// unsubscribe to run when the wait ends. Subscribing before the caller reads the
// row is what closes the race: a completion that lands between the read and the
// block lands on this channel, so the wait cannot miss it.
func (s *Store) subscribeJob(id string) (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.jobMu.Lock()
	if s.jobWaiters == nil {
		s.jobWaiters = map[string]map[chan struct{}]struct{}{}
	}
	waiters := s.jobWaiters[id]
	if waiters == nil {
		waiters = make(map[chan struct{}]struct{}, 1)
		s.jobWaiters[id] = waiters
	}
	waiters[ch] = struct{}{}
	s.jobMu.Unlock()
	return ch, func() {
		s.jobMu.Lock()
		if pending := s.jobWaiters[id]; pending != nil {
			delete(pending, ch)
			if len(pending) == 0 {
				delete(s.jobWaiters, id)
			}
		}
		s.jobMu.Unlock()
	}
}

// closeJobWaiters wakes every blocked WaitJobResult so a closing store does not
// leave goroutines parked on a job whose row it can no longer read.
func (s *Store) closeJobWaiters() {
	s.jobMu.Lock()
	for id, waiters := range s.jobWaiters {
		for ch := range waiters {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
		delete(s.jobWaiters, id)
	}
	s.jobMu.Unlock()
}

// RenewJobLeases keeps a worker's claimed jobs alive and returns the ids it
// still owns. Expired leases are not revived: another worker may already have
// taken those jobs, and the old worker must conform to that outcome.
func (s *Store) RenewJobLeases(workerID string, leaseSeconds int) ([]string, error) {
	if leaseSeconds <= 0 {
		leaseSeconds = 180
	}
	if leaseSeconds < 30 {
		leaseSeconds = 30
	}
	if leaseSeconds > 900 {
		leaseSeconds = 900
	}
	now := time.Now().UTC()
	rows, err := s.db.Query(`UPDATE jobs SET lease_until = ?, updated_at = ?
		WHERE status = 'claimed' AND claimed_by = ? AND lease_until >= ?
		RETURNING id`,
		ts(now.Add(time.Duration(leaseSeconds)*time.Second)), ts(now), workerID, ts(now))
	if err != nil {
		return nil, fmt.Errorf("store: renew jobs: %w", err)
	}
	defer rows.Close()
	owned := make([]string, 0, 8)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: renew jobs: %w", err)
		}
		owned = append(owned, id)
	}
	return owned, rows.Err()
}

// jobStatusQuery counts the whole queue by status for the admin view.
const jobStatusQuery = `SELECT status, count(*) FROM jobs GROUP BY status`

// JobStatus counts jobs by status for the admin view.
func (s *Store) JobStatus() map[string]int {
	out := map[string]int{}
	rows, err := s.reader().Query(jobStatusQuery)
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

// JobDepth is a per-type snapshot used to decide whether a worker is worth
// waking: how much work is waiting, how long the oldest item has waited, and
// how many claims are active right now.
type JobDepth struct {
	Type          string `json:"type"`
	Queued        int    `json:"queued"`
	Claimed       int    `json:"claimed"`
	OldestQueuedS int64  `json:"oldestQueuedSeconds"`
}

// jobDepthsQuery builds the per-type depth query and its arguments, so the plan
// test can explain exactly what the admin queue view runs.
//
// A job whose lease expired is claimable again, and ClaimJobs will hand it to the
// next worker. Counting it as "claimed" made an on-demand trigger see an empty
// queue while work was in fact waiting, so a worker that died mid-batch could
// stall the queue until someone noticed.
func jobDepthsQuery(only string) (string, []any) {
	args := []any{}
	filter := ""
	if only != "" {
		filter = " WHERE type = ?"
		args = append(args, only)
	}
	nowArg := ts(time.Now().UTC())
	queryArgs := append([]any{nowArg, nowArg}, args...)
	return `SELECT type,
			SUM(CASE WHEN status = 'queued' OR (status = 'claimed' AND lease_until <= ?) THEN 1 ELSE 0 END),
			SUM(CASE WHEN status = 'claimed' AND lease_until > ? THEN 1 ELSE 0 END),
			MIN(CASE WHEN status = 'queued' THEN created_at END)
		FROM jobs` + filter + ` GROUP BY type ORDER BY type`, queryArgs
}

// JobDepths reports the queue depth for every job type, optionally limited to
// one type. It is a single grouped scan, cheap enough to poll every few seconds
// from an on-demand trigger: idx_jobs_depth carries type, status, lease_until and
// created_at, so the counts arrive from the index with no temp b-tree.
func (s *Store) JobDepths(only string) ([]JobDepth, error) {
	query, queryArgs := jobDepthsQuery(only)
	rows, err := s.reader().Query(query, queryArgs...)
	if err != nil {
		return nil, fmt.Errorf("store: job depths: %w", err)
	}
	defer rows.Close()
	now := time.Now().UTC()
	out := make([]JobDepth, 0, 8)
	for rows.Next() {
		var d JobDepth
		var oldest sql.NullString
		if err := rows.Scan(&d.Type, &d.Queued, &d.Claimed, &oldest); err != nil {
			return nil, fmt.Errorf("store: job depth scan: %w", err)
		}
		if oldest.Valid {
			if t, err := parseTime(oldest.String); err == nil {
				d.OldestQueuedS = int64(now.Sub(t).Seconds())
				if d.OldestQueuedS < 0 {
					d.OldestQueuedS = 0
				}
			}
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// VerifyJobClaim reports whether workerID still owns jobID's active claim: the
// job is claimed, that worker took it with that token, and the lease has not run
// out. A caller that lost the job to a reclaim gets ErrClaimLost and must
// discard its local result, exactly as CompleteJob tells it; a job that is gone
// gets ErrNotFound.
//
// It exists for the routes that upload a job's output *body* rather than a
// result: those carry their claim in the query string or headers, and a
// rendition must never be stored under a claim another worker now owns.
func (s *Store) VerifyJobClaim(id, workerID, claimToken string) error {
	if workerID == "" || claimToken == "" {
		return ErrClaimLost
	}
	var status, claimedBy, leaseID, leaseUntil string
	err := s.reader().QueryRow(`SELECT status, claimed_by, lease_id, lease_until
		FROM jobs WHERE id = ?`, id).Scan(&status, &claimedBy, &leaseID, &leaseUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: verify job claim: %w", err)
	}
	if status != "claimed" || claimedBy != workerID || leaseID != claimToken {
		return ErrClaimLost
	}
	// An expired lease is handed to the next claimant at any moment, so the
	// output it would answer is no longer this caller's to write.
	if leaseUntil != "" && leaseUntil < ts(time.Now().UTC()) {
		return ErrClaimLost
	}
	return nil
}

// jobNeedsResult reports whether a job type is meaningless without a result.
func jobNeedsResult(jobType string) bool {
	switch jobType {
	case "clip", "ocr", "face", "face-embed", "clip-text":
		return true
	}
	return false
}

// jobPersistsResult reports whether a job's result is already written into its
// own table by the completing transaction. For those types the copy in
// jobs.result is dead weight, so CompleteJob stores an empty string; clip-text
// keeps its result because the embedding it carries is the answer a waiting
// search reads back. media-thumb belongs here too: its output is the JPEG in the
// thumbnail cache, and the `{"sizes": [...]}` it reports is a receipt no reader
// looks at.
func jobPersistsResult(jobType string) bool {
	switch jobType {
	case "clip", "ocr", "face", "face-embed", "media-thumb":
		return true
	}
	return false
}
