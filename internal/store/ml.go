package store

import (
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"modernc.org/sqlite"
)

// ---------------------------------------------------------------------------
// OCR (Immich's "ocr" worker): text found in an image becomes searchable.
// ---------------------------------------------------------------------------

// OCRLine is one recognized text line with a normalized box.
type OCRLine struct {
	Text string  `json:"text"`
	X1   float64 `json:"x1"`
	Y1   float64 `json:"y1"`
	X2   float64 `json:"x2"`
	Y2   float64 `json:"y2"`
	Conf float64 `json:"confidence,omitempty"`
}

// OCRResult is the worker's result for an ocr job.
type OCRResult struct {
	Text  string    `json:"text"`
	Lines []OCRLine `json:"lines"`
}

// applyOCRResultTx stores recognized text inside an existing transaction and
// reports whether the search index still needs rebuilding after it commits.
// It must not touch s.db: CompleteJob already owns the single writer.
func applyOCRResultTx(ex execer, assetID, result string) (bool, error) {
	if strings.TrimSpace(result) == "" {
		return false, nil
	}
	var parsed OCRResult
	if err := json.Unmarshal([]byte(result), &parsed); err != nil {
		return false, fmt.Errorf("store: invalid ocr result: %w", err)
	}
	text := strings.TrimSpace(parsed.Text)
	linesJSON, err := json.Marshal(parsed.Lines)
	if err != nil {
		return false, fmt.Errorf("store: encode ocr lines: %w", err)
	}
	// The previous line count decides which AssetOcrV1 entries disappeared:
	// their ids are derived from the asset and the line's position, so anything
	// past the new list has to be deleted on the client too.
	var ownerID, previousLines string
	if err := ex.QueryRow(`SELECT COALESCE(a.owner_id, ''), COALESCE(oc.lines, '[]')
		FROM assets a LEFT JOIN asset_ocr oc ON oc.asset_id = a.id
		WHERE a.id = ?`, assetID).Scan(&ownerID, &previousLines); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("store: save ocr: %w", err)
	}
	now := ts(time.Now().UTC())
	if _, err := ex.Exec(`INSERT INTO asset_ocr(asset_id, text, lines, updated_at, update_id)
		VALUES(?, ?, ?, ?, ?)
		ON CONFLICT(asset_id) DO UPDATE SET text = excluded.text, lines = excluded.lines,
			updated_at = excluded.updated_at, update_id = excluded.update_id`,
		assetID, text, string(linesJSON), now, NewUpdateID()); err != nil {
		return false, fmt.Errorf("store: save ocr: %w", err)
	}
	if ownerID != "" {
		if err := pruneOCRLineTombstones(ex, ownerID, assetID, previousLines, len(parsed.Lines), now); err != nil {
			return false, err
		}
	}
	return text != "", nil
}

// ApplyOCRResult stores recognized text and folds it into the search index, so
// `POST /api/search/metadata {"query": "..."}` finds text inside photos.
func (s *Store) ApplyOCRResult(assetID, result string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: apply ocr: %w", err)
	}
	defer tx.Rollback()
	needReindex, err := applyOCRResultTx(tx, assetID, result)
	if err != nil {
		return err
	}
	// Same transaction, one commit: the text this call just wrote is what the
	// index has to carry, and committing first meant a second fsync and a window
	// where search answered without the new lines.
	if needReindex {
		if err := reindexAssetTx(tx, assetID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: apply ocr: %w", err)
	}
	return nil
}

// AssetOCR returns the stored OCR lines for one asset (nil when none).
func (s *Store) AssetOCR(assetID string) ([]OCRLine, string, error) {
	var text, lines string
	err := s.reader().QueryRow(`SELECT text, lines FROM asset_ocr WHERE asset_id = ?`, assetID).
		Scan(&text, &lines)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("store: load ocr: %w", err)
	}
	var out []OCRLine
	if lines != "" {
		_ = json.Unmarshal([]byte(lines), &out)
	}
	return out, text, nil
}

// ---------------------------------------------------------------------------
// CLIP (Immich's "clip" worker): image/text embeddings for smart search.
// ---------------------------------------------------------------------------

func encodeVector(v []float32) []byte {
	b := make([]byte, len(v)*4)
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(f))
	}
	return b
}

func decodeVector(b []byte) ([]float32, error) {
	if len(b) == 0 || len(b)%4 != 0 {
		return nil, errors.New("invalid embedding blob")
	}
	v := make([]float32, len(b)/4)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return v, nil
}

func normalizeVector(v []float32) []float32 {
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

// applyCLIPEmbeddingTx stores one image embedding inside an existing
// transaction (CompleteJob owns the writer connection there).
func applyCLIPEmbeddingTx(tx *sql.Tx, assetID string, embedding []float32) error {
	if len(embedding) == 0 {
		return nil
	}
	vec := normalizeVector(embedding)
	var ownerID string
	err := tx.QueryRow(`SELECT owner_id FROM assets WHERE id = ?`, assetID).Scan(&ownerID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: clip asset: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO asset_embeddings(asset_id, owner_id, embedding, updated_at)
		VALUES(?, ?, ?, ?)
		ON CONFLICT(asset_id) DO UPDATE SET embedding = excluded.embedding,
			updated_at = excluded.updated_at`,
		assetID, ownerID, encodeVector(vec), ts(time.Now().UTC())); err != nil {
		return fmt.Errorf("store: save clip embedding: %w", err)
	}
	return nil
}

// ApplyCLIPEmbedding stores one image embedding for smart search.
func (s *Store) ApplyCLIPEmbedding(assetID string, embedding []float32) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: apply clip: %w", err)
	}
	defer tx.Rollback()
	if err := applyCLIPEmbeddingTx(tx, assetID, embedding); err != nil {
		return err
	}
	return tx.Commit()
}

// ---------------------------------------------------------------------------
// Importing embeddings from an old Immich database.
//
// A migration brings vectors that were computed on the other side, by the model
// Immich actually ran. They arrive as (checksum, vector) pairs because that is
// the only identifier the two databases share, and they go through one batch
// transaction at a time so a long import never holds the single writer lock for
// more than a batch.
// ---------------------------------------------------------------------------

// ErrBusy reports that SQLite's single writer lock was held by another
// connection for longer than the busy timeout, so the batch made no progress.
// Nothing was written; the caller may retry it.
var ErrBusy = errors.New("store: writer busy")

// busyAs retries-nothing wrapper: it re-labels a driver lock error as ErrBusy so
// an importer can tell "the service is writing, wait" from "this row is broken".
func busyAs(err error) error {
	var serr *sqlite.Error
	if errors.As(err, &serr) {
		// 5 = SQLITE_BUSY, 6 = SQLITE_LOCKED, both mean "try the batch again".
		if code := serr.Code(); code == 5 || code == 6 {
			return fmt.Errorf("%w: %v", ErrBusy, err)
		}
	}
	return err
}

// CLIPImportRow is one exported row: the asset's checksum and its vector.
type CLIPImportRow struct {
	Checksum string
	Vector   []float32
}

// CLIPImportResult counts one batch.
type CLIPImportResult struct {
	Imported        int // stored as a new row
	Replaced        int // existing row overwritten (replace only)
	SkippedExisting int // existing row left alone
	SkippedUnknown  int // no live asset carries that checksum
}

// ImportCLIPBatch resolves each row's checksum to a live asset and stores the
// vector. Rows whose checksum is unknown, whose asset is deleted, or whose
// vector is empty are skipped and counted; nothing about one row can fail the
// batch.
//
// Resolution reads on the read pool and the writes go in one transaction, in
// that order and deliberately not nested. A writer transaction that begins by
// reading takes a WAL read snapshot, and upgrading that snapshot to a write
// after the service has written anything in between fails immediately with
// SQLITE_BUSY — the busy handler is not consulted for a snapshot upgrade. The
// service claims and completes jobs continuously, and the first live batch of
// this import died exactly that way. Reads therefore stay outside the batch
// transaction, which only writes.
func (s *Store) ImportCLIPBatch(rows []CLIPImportRow, replace bool) (CLIPImportResult, error) {
	var out CLIPImportResult
	if len(rows) == 0 {
		return out, nil
	}

	type target struct {
		assetID string
		ownerID string
		vector  []float32
		existed bool
	}

	// One indexed lookup per row rather than an IN list per batch: the checksum
	// index leads with owner_id, so a five-hundred-value IN list became a
	// skip-scan over every owner (measured 0.35 s per batch), while five hundred
	// single probes measured 0.03 s. ORDER BY id makes the pick deterministic
	// when two owners hold the same checksum.
	lookup, err := s.reader().Prepare(`SELECT id, owner_id FROM assets
		WHERE checksum = ? AND deleted_at IS NULL ORDER BY id LIMIT 1`)
	if err != nil {
		return out, fmt.Errorf("store: import clip lookup: %w", err)
	}
	defer lookup.Close()

	// Only --replace has to tell an overwrite from a fresh row, because the
	// insert below silently does nothing for a row that already exists.
	var probe *sql.Stmt
	if replace {
		probe, err = s.reader().Prepare(`SELECT 1 FROM asset_embeddings WHERE asset_id = ?`)
		if err != nil {
			return out, fmt.Errorf("store: import clip exists: %w", err)
		}
		defer probe.Close()
	}

	targets := make([]target, 0, len(rows))
	for _, row := range rows {
		if len(row.Vector) == 0 {
			continue
		}
		t := target{vector: row.Vector}
		switch err := lookup.QueryRow(row.Checksum).Scan(&t.assetID, &t.ownerID); {
		case errors.Is(err, sql.ErrNoRows):
			out.SkippedUnknown++
			continue
		case err != nil:
			return out, fmt.Errorf("store: import clip lookup: %w", err)
		}
		if probe != nil {
			var one int
			switch err := probe.QueryRow(t.assetID).Scan(&one); {
			case err == nil:
				t.existed = true
			case errors.Is(err, sql.ErrNoRows):
			default:
				return out, fmt.Errorf("store: import clip exists: %w", err)
			}
		}
		targets = append(targets, t)
	}
	if len(targets) == 0 {
		return out, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return out, fmt.Errorf("store: import clip batch: %w", busyAs(err))
	}
	defer tx.Rollback()

	insertSQL := `INSERT INTO asset_embeddings(asset_id, owner_id, embedding, updated_at)
		VALUES(?, ?, ?, ?) ON CONFLICT(asset_id) DO NOTHING`
	if replace {
		insertSQL = `INSERT INTO asset_embeddings(asset_id, owner_id, embedding, updated_at)
			VALUES(?, ?, ?, ?) ON CONFLICT(asset_id) DO UPDATE SET owner_id = excluded.owner_id,
				embedding = excluded.embedding, updated_at = excluded.updated_at`
	}
	insert, err := tx.Prepare(insertSQL)
	if err != nil {
		return out, fmt.Errorf("store: import clip write: %w", err)
	}
	defer insert.Close()

	now := ts(time.Now().UTC())
	for _, t := range targets {
		res, err := insert.Exec(t.assetID, t.ownerID, encodeVector(normalizeVector(t.vector)), now)
		if err != nil {
			return out, fmt.Errorf("store: import clip row: %w", busyAs(err))
		}
		written, err := res.RowsAffected()
		if err != nil {
			return out, fmt.Errorf("store: import clip row: %w", err)
		}
		switch {
		case t.existed:
			out.Replaced++
		case written > 0:
			out.Imported++
		default:
			out.SkippedExisting++
		}
	}
	if err := tx.Commit(); err != nil {
		return out, fmt.Errorf("store: import clip commit: %w", busyAs(err))
	}
	return out, nil
}

// CachedTextEmbedding returns a previously computed CLIP text embedding.
func (s *Store) CachedTextEmbedding(query string) ([]float32, bool) {
	var blob []byte
	err := s.reader().QueryRow(`SELECT embedding FROM clip_text_embeddings WHERE query = ?`,
		strings.ToLower(strings.TrimSpace(query))).Scan(&blob)
	if err != nil {
		return nil, false
	}
	vec, err := decodeVector(blob)
	if err != nil {
		return nil, false
	}
	return vec, true
}

// CacheTextEmbedding stores a CLIP text embedding for a query string.
func (s *Store) CacheTextEmbedding(query string, embedding []float32) error {
	if len(embedding) == 0 {
		return nil
	}
	return cacheTextEmbeddingTx(s.db, query, embedding)
}

// cacheTextEmbeddingTx is the transaction-scoped form: CompleteJob already owns
// the single writer connection, so it must not open a second write.
func cacheTextEmbeddingTx(ex execer, query string, embedding []float32) error {
	if len(embedding) == 0 {
		return nil
	}
	vec := normalizeVector(embedding)
	_, err := ex.Exec(`INSERT INTO clip_text_embeddings(query, embedding, updated_at)
		VALUES(?, ?, ?)
		ON CONFLICT(query) DO UPDATE SET embedding = excluded.embedding,
			updated_at = excluded.updated_at`,
		strings.ToLower(strings.TrimSpace(query)), encodeVector(vec), ts(time.Now().UTC()))
	if err != nil {
		return fmt.Errorf("store: cache clip text: %w", err)
	}
	return nil
}

// SmartSearch ranks an owner's embedded assets by cosine similarity to a CLIP
// text embedding. It scans only embeddings (a few hundred MB at worst), never
// the assets table itself, and returns asset IDs best-first.
func (s *Store) SmartSearch(ownerID string, textEmbedding []float32, limit int) ([]string, error) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	// The resident matrix scores every vector in memory and orders the shortlist
	// by exact cosine: the only path measured to reach 8 of 10 exact neighbours.
	// It is a memory trade with guardrails, and it reports false when it cannot
	// or must not be kept (clipmatrix.go).
	if ids, ok := s.SmartSearchResident(ownerID, textEmbedding, limit); ok && len(ids) > 0 {
		return ids, nil
	}
	// The graph answers a query by walking from neighbour to neighbour: a few
	// hundred rows instead of the megabytes a bucket probe reads, though on these
	// embeddings it returns fewer exact neighbours than the buckets do.
	if ids, ok, err := s.SmartSearchGraph(ownerID, textEmbedding, limit); err == nil && ok && len(ids) > 0 {
		return ids, nil
	}
	// The bucketed index is what a library with no graph uses; the scan below is
	// the fallback for a small library, a missing index, or a model change the
	// index has not caught up with. Every step degrades, none of them fails.
	if ids, ok, err := s.SmartSearchIndexed(ownerID, textEmbedding, limit); err == nil && ok {
		return ids, nil
	}
	query := normalizeVector(textEmbedding)
	// The scan is the last resort: it exists for a small library, a missing
	// index or a model change the index has not caught up with. On the live
	// library it would read 221k rows and 453 MB of float32 blobs, which a 96 MiB
	// host cannot hold next to the server, so an owner above this many raw
	// embeddings is answered by the text index instead of by thrashing memory.
	// (nil, nil) means "no vector answer": SmartSearch's caller falls back to
	// FTS.
	var embedded int
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM asset_embeddings WHERE owner_id = ?`,
		ownerID).Scan(&embedded); err != nil {
		return nil, fmt.Errorf("store: smart search: %w", err)
	}
	if embedded > smartSearchScanLimit {
		return nil, nil
	}
	rows, err := s.reader().Query(`SELECT asset_id, embedding FROM asset_embeddings WHERE owner_id = ?`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: smart search: %w", err)
	}
	defer rows.Close()
	best := make([]scoredAsset, 0, limit*4)
	for rows.Next() {
		var id string
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, fmt.Errorf("store: smart search scan: %w", err)
		}
		if dot, ok := dotEmbeddingBlob(blob, query); ok {
			best = append(best, scoredAsset{id, dot})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: smart search: %w", err)
	}
	sort.Slice(best, func(i, j int) bool { return best[i].score > best[j].score })
	if len(best) > limit {
		best = best[:limit]
	}
	out := make([]string, 0, len(best))
	for _, b := range best {
		out = append(out, b.id)
	}
	return out, nil
}

// smartSearchScanLimit bounds the exhaustive embedding scan. Above it the raw
// blobs no longer fit beside the server on a small host, and a model change that
// invalidates the index must degrade to text search rather than to swap.
const smartSearchScanLimit = 25000

// dotEmbeddingBlob is the dot product of one stored little-endian float32
// embedding against a normalised query, read straight out of the row's bytes.
//
// Decoding every row into a fresh []float32 allocated one slice per embedding —
// 221k allocations for one search — when all the scan needs is a dot product.
// A blob whose dimension does not match the query is skipped, exactly as the
// decode-and-compare form skipped it.
func dotEmbeddingBlob(blob []byte, query []float32) (float64, bool) {
	if len(query) == 0 || len(blob) != len(query)*4 {
		return 0, false
	}
	var dot float64
	for i, q := range query {
		dot += float64(math.Float32frombits(binary.LittleEndian.Uint32(blob[i*4:]))) * float64(q)
	}
	return dot, true
}

type scoredAsset struct {
	id    string
	score float64
}

// BackfillJobs queues jobType for assets that have no result for it yet and no
// pending job, in bounded batches. remaining reports what is still missing so a
// caller can loop until zero without guessing.
// resultTable and resultOwnerCol name the table that proves a worker type has
// an answer for an asset, and the predicate that counts a row of it.
func resultTable(jobType string) string {
	switch jobType {
	case "ocr":
		return "asset_ocr"
	case "clip":
		return "asset_embeddings"
	case "face", "face-embed":
		return "asset_faces"
	}
	return "asset_ocr"
}

func resultOwnerCol(jobType string) string {
	switch jobType {
	case "face", "face-embed":
		return "source_type = 'machine-learning'"
	}
	return "1 = 1"
}

func (s *Store) BackfillJobs(jobType string, limit int) (queued, remaining int, err error) {
	if limit <= 0 || limit > 2000 {
		limit = 500
	}
	// What counts as "this asset already has a result for this worker type".
	// EXISTS with an index probe, not NOT IN over a set: with eleven thousand
	// ids in the subquery, the NOT IN form re-checked the whole set per asset
	// and one backfill call took 110 seconds.
	var doneExists string
	switch jobType {
	case "ocr":
		doneExists = `SELECT 1 FROM asset_ocr d WHERE d.asset_id = a.id`
	case "clip":
		doneExists = `SELECT 1 FROM asset_embeddings d WHERE d.asset_id = a.id`
	case "face":
		doneExists = `SELECT 1 FROM asset_faces d WHERE d.asset_id = a.id AND d.source_type = 'machine-learning'`
	case "face-embed":
		doneExists = `SELECT 1 FROM asset_faces f JOIN face_embeddings e ON e.face_id = f.id
			WHERE f.asset_id = a.id`
	default:
		return 0, 0, fmt.Errorf("store: unknown backfill type %q", jobType)
	}
	// face-embed works per asset-with-faces, the others per image asset.
	typeFilter := "a.type = 'IMAGE'"
	if jobType == "face-embed" {
		typeFilter = `EXISTS (SELECT 1 FROM asset_faces x WHERE x.asset_id = a.id AND x.deleted_at IS NULL)`
	}
	where := `WHERE a.deleted_at IS NULL AND a.visibility <> 'locked' AND ` + typeFilter + `
		  AND NOT EXISTS (` + doneExists + `)
		  AND NOT EXISTS (SELECT 1 FROM jobs j WHERE j.asset_id = a.id AND j.type = ?
			AND j.status IN ('queued','claimed'))`

	// The read pool, not the writer: selecting candidates can scan a while on a
	// cold library, and holding the single writer connection for it stalls every
	// job completion behind it. The rows are fully read before the insert
	// transaction below begins.
	rows, err := s.reader().Query(`SELECT a.id FROM assets a `+where+
		` ORDER BY a.file_created_at DESC LIMIT ?`, jobType, limit)
	if err != nil {
		return 0, 0, fmt.Errorf("store: backfill select: %w", err)
	}
	ids := make([]string, 0, limit)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, 0, fmt.Errorf("store: backfill scan: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, 0, fmt.Errorf("store: backfill close: %w", err)
	}
	// One transaction for the batch: five hundred separate commits had to win
	// the writer lock five hundred times against workers completing jobs.
	tx, err := s.db.Begin()
	if err != nil {
		return 0, 0, fmt.Errorf("store: backfill queue: %w", err)
	}
	defer tx.Rollback()
	for _, id := range ids {
		if err := s.enqueueJobTx(tx, jobType, id, ""); err == nil {
			queued++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("store: backfill queue: %w", err)
	}
	// Counting what is missing exactly is a scan with two index probes per
	// asset, which cost 4.6 s of every call. The arithmetic below is the same
	// number for a single-user library and costs milliseconds.
	var images, done, pending int
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM assets
		WHERE deleted_at IS NULL AND visibility <> 'locked' AND type = 'IMAGE'`).Scan(&images); err != nil {
		return queued, 0, fmt.Errorf("store: backfill remaining: %w", err)
	}
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM ` + resultTable(jobType) + ` WHERE ` + resultOwnerCol(jobType)).Scan(&done); err != nil {
		return queued, 0, fmt.Errorf("store: backfill remaining: %w", err)
	}
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM jobs WHERE type = ? AND status IN ('queued','claimed')`,
		jobType).Scan(&pending); err != nil {
		return queued, 0, fmt.Errorf("store: backfill remaining: %w", err)
	}
	left := images - done - pending
	if left < 0 {
		left = 0
	}
	return queued, left, nil
}

// EnqueueTextQuery queues a clip-text job so an online CLIP worker can embed a
// search query. The job is keyed by the query text so repeated searches while a
// worker is offline do not pile up duplicates.
func (s *Store) EnqueueTextQuery(query string) (string, error) {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return "", errors.New("store: empty query")
	}
	assetKey := "q:" + query
	if len(assetKey) > 200 {
		assetKey = assetKey[:200]
	}
	var existing string
	err := s.reader().QueryRow(`SELECT id FROM jobs WHERE type = 'clip-text' AND asset_id = ?
		AND status IN ('queued','claimed')`, assetKey).Scan(&existing)
	if err == nil {
		return existing, nil
	}
	payload, _ := json.Marshal(map[string]string{"query": query})
	jobID := NewUUIDv4()
	now := ts(time.Now().UTC())
	// The job is keyed by the query text, so a row for this query may already
	// exist with a status this call has to move: a completed-but-uncached query
	// (its embedding was never written, or a worker finished after the cache was
	// cleared) and a failed one both have to be queueable again. A plain INSERT
	// tripped the unique index and the search returned no embedding forever.
	err = s.db.QueryRow(`INSERT INTO jobs (id, type, asset_id, status, payload, created_at, updated_at)
		VALUES (?, 'clip-text', ?, 'queued', ?, ?, ?)
		ON CONFLICT(type, asset_id) DO UPDATE SET
			status = 'queued', applied = 0, attempts = 0,
			payload = excluded.payload, updated_at = excluded.updated_at
		RETURNING id`, jobID, assetKey, string(payload), now, now).Scan(&jobID)
	if err != nil {
		return "", fmt.Errorf("store: enqueue text query: %w", err)
	}
	return jobID, nil
}

// WaitJobResult waits for a job to finish and returns its stored result. A false
// second value means "not done": either the job failed, the deadline passed, or
// the store closed under the wait.
//
// It blocks on the job's own channel rather than re-reading the row every 50ms.
// The subscription is taken before the first read, so a completion that lands in
// between is still delivered; every wakeup re-reads the status, because the
// channel only says "something moved".
func (s *Store) WaitJobResult(jobID string, deadline time.Duration) (string, bool) {
	if deadline < 0 {
		deadline = 0
	}
	ch, unsubscribe := s.subscribeJob(jobID)
	defer unsubscribe()
	timer := time.NewTimer(deadline)
	defer timer.Stop()
	for {
		var status, result string
		err := s.reader().QueryRow(`SELECT status, result FROM jobs WHERE id = ?`, jobID).
			Scan(&status, &result)
		switch {
		case err == nil && status == "done":
			return result, true
		case err == nil && status == "failed":
			return "", false
		case err != nil && !errors.Is(err, sql.ErrNoRows):
			// The job cannot be observed any more (the store is closing): stop
			// rather than sleep out a deadline nothing will shorten.
			return "", false
		}
		select {
		case <-ch:
			// Woken by CompleteJob or FailJob: read the row again.
		case <-timer.C:
			return "", false
		}
	}
}

// TextQueryEmbedding returns a CLIP text embedding for a query, waiting briefly
// for an online worker. The job stays queued when no worker answers, so a later
// search finds the cached embedding instead.
func (s *Store) TextQueryEmbedding(query string, wait time.Duration) ([]float32, bool) {
	if vec, ok := s.CachedTextEmbedding(query); ok {
		return vec, true
	}
	jobID, err := s.EnqueueTextQuery(query)
	if err != nil {
		return nil, false
	}
	result, ok := s.WaitJobResult(jobID, wait)
	if !ok {
		return nil, false
	}
	var payload struct {
		Embedding []float32 `json:"embedding"`
	}
	if err := json.Unmarshal([]byte(result), &payload); err != nil || len(payload.Embedding) == 0 {
		return nil, false
	}
	_ = s.CacheTextEmbedding(query, payload.Embedding)
	return payload.Embedding, true
}

// AssetsByIDs loads assets preserving the order of ids (smart-search ranking).
//
// Batched: a ranked page asks for up to two hundred ids, and reading them one
// GetAsset at a time cost a row query plus an exif query per hit. Ids the owner
// does not own, and trashed ids, are simply absent from the result.
func (s *Store) AssetsByIDs(ownerID string, ids []string) ([]Asset, error) {
	byID := make(map[string]Asset, len(ids))
	for _, chunk := range chunkStrings(ids, batchChunk) {
		q := `SELECT ` + assetSelectColumns + ` FROM assets a
			WHERE a.owner_id = ? AND a.deleted_at IS NULL AND a.id IN (` + placeholders(len(chunk)) + `)`
		args := append([]any{ownerID}, stringArgs(chunk)...)
		rows, err := s.reader().Query(q, args...)
		if err != nil {
			return nil, fmt.Errorf("store: assets by ids: %w", err)
		}
		for rows.Next() {
			a, err := scanAsset(rows)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("store: assets by ids: %w", err)
			}
			byID[a.ID] = *a
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: assets by ids: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("store: assets by ids: %w", err)
		}
	}
	out := make([]Asset, 0, len(ids))
	for _, id := range ids {
		a, ok := byID[id]
		if !ok {
			continue
		}
		out = append(out, a)
	}
	if err := s.attachExif(out); err != nil {
		return nil, err
	}
	return out, nil
}
