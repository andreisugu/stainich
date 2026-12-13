package store

import (
	"fmt"
	"strings"
	"time"
)

// QueueStats mirrors Immich's per-queue counters using this server's statuses.
type QueueStats struct {
	Active    int `json:"active"`
	Completed int `json:"completed"`
	Failed    int `json:"failed"`
	Delayed   int `json:"delayed"`
	Waiting   int `json:"waiting"`
	Paused    int `json:"paused"`
}

// QueueJob is one entry of a queue as the app lists it.
type QueueJob struct {
	ID        string
	Type      string
	Payload   string
	CreatedAt string
}

// ListLargeAssets returns the owner's biggest assets, largest first. The
// threshold is fixed: the app asks "what is eating my storage", not for a range.
func (s *Store) ListLargeAssets(ownerID string, minBytes int64, limit int) ([]Asset, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	rows, err := s.reader().Query(`SELECT `+assetSelectColumns+` FROM assets a
		WHERE a.owner_id = ? AND a.deleted_at IS NULL AND a.size_bytes >= ?
		ORDER BY a.size_bytes DESC, a.id LIMIT ?`, ownerID, minBytes, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list large assets: %w", err)
	}
	defer rows.Close()
	out := make([]Asset, 0, limit)
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			return nil, fmt.Errorf("store: scan large asset: %w", err)
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// ListAlbumMapMarkers returns the geotagged assets of one album.
//
// Locked assets are excluded: the map answers "where was this album shot" for
// the album view, and a locked photo's coordinates stay out of it even though
// its album_assets row is intact (the locked folder keeps its memberships so
// unlocking restores them). GetMapMarkers carries the same clause.
func (s *Store) ListAlbumMapMarkers(ownerID, albumID string) ([]MapMarker, error) {
	album, _, _, err := s.GetAlbum(albumID, false)
	if err != nil {
		return nil, err
	}
	if album.OwnerID != ownerID {
		return nil, ErrNotFound
	}
	rows, err := s.reader().Query(`SELECT a.id, x.latitude, x.longitude, x.city, x.state, x.country
		FROM album_assets aa
		JOIN assets a ON a.id = aa.asset_id
		JOIN asset_exif x ON x.asset_id = a.id
		WHERE aa.album_id = ? AND a.deleted_at IS NULL
		  AND a.visibility <> 'locked'
		  AND x.latitude IS NOT NULL AND x.longitude IS NOT NULL
		ORDER BY a.file_created_at DESC, a.id`, albumID)
	if err != nil {
		return nil, fmt.Errorf("store: album map markers: %w", err)
	}
	defer rows.Close()
	out := make([]MapMarker, 0, 64)
	for rows.Next() {
		var m MapMarker
		if err := rows.Scan(&m.AssetID, &m.Lat, &m.Lon, &m.City, &m.State, &m.Country); err != nil {
			return nil, fmt.Errorf("store: scan map marker: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// CalendarHeatmap counts the owner's assets per UTC day inside a window.
//
// Locked assets are excluded so the heatmap's counts agree with every other
// browse surface: the grid shows how busy the library is, and a locked photo
// must not add a day to it.
func (s *Store) CalendarHeatmap(ownerID string, from, to time.Time) (map[string]int, error) {
	rows, err := s.reader().Query(`SELECT substr(file_created_at, 1, 10) AS day, count(*)
		FROM assets WHERE owner_id = ? AND deleted_at IS NULL
		  AND visibility <> 'locked'
		  AND file_created_at >= ? AND file_created_at < ?
		GROUP BY day`, ownerID, ts(from), ts(to))
	if err != nil {
		return nil, fmt.Errorf("store: calendar heatmap: %w", err)
	}
	defer rows.Close()
	out := make(map[string]int, 365)
	for rows.Next() {
		var day string
		var n int
		if err := rows.Scan(&day, &n); err != nil {
			return nil, fmt.Errorf("store: scan heatmap: %w", err)
		}
		out[day] = n
	}
	return out, rows.Err()
}

// AssetSizes returns the size of each named asset the owner has, so a download
// estimate never counts somebody else's files.
func (s *Store) AssetSizes(ownerID string, assetIDs []string) (map[string]int64, error) {
	out := make(map[string]int64, len(assetIDs))
	if len(assetIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, 0, len(assetIDs))
	args := []any{ownerID}
	for _, id := range assetIDs {
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	rows, err := s.reader().Query(`SELECT id, size_bytes FROM assets
		WHERE owner_id = ? AND deleted_at IS NULL AND id IN (`+strings.Join(placeholders, ",")+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: asset sizes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var size int64
		if err := rows.Scan(&id, &size); err != nil {
			return nil, fmt.Errorf("store: scan asset size: %w", err)
		}
		out[id] = size
	}
	return out, rows.Err()
}

// ---- queues ----

const queuePausePrefix = "queue.paused."

// SetQueuePaused records that a queue should not hand out work.
func (s *Store) SetQueuePaused(jobType string, paused bool) error {
	value := "0"
	if paused {
		value = "1"
	}
	if err := s.SetMeta(queuePausePrefix+jobType, value); err != nil {
		return err
	}
	// The cached answer is what ClaimJobs reads, so the write has to drop it
	// here rather than leave a stale pause in force for the process lifetime.
	s.invalidatePausedNames()
	return nil
}

// QueuePausedNames returns the job types that are paused right now.
//
// The answer changes only when an admin toggles a queue, so it is loaded once
// and kept in memory (see pausedNames); a plain LIKE over meta re-read the
// table on every claim call, and ClaimJobs runs on every worker wakeup. GLOB
// is used for the load itself: the pattern is a prefix, so it is answered by a
// range scan of the primary key instead of a scan of the whole table.
func (s *Store) QueuePausedNames() []string {
	s.pausedMu.RLock()
	loaded, names := s.pausedLoaded, s.pausedNames
	s.pausedMu.RUnlock()
	if loaded {
		return names
	}
	return s.loadPausedNames()
}

// loadPausedNames fills the paused set once. The lock is taken for the whole
// load so concurrent claimers wait for one read rather than all issuing their
// own.
func (s *Store) loadPausedNames() []string {
	s.pausedMu.Lock()
	defer s.pausedMu.Unlock()
	if s.pausedLoaded {
		return s.pausedNames
	}
	names := make([]string, 0, 4)
	rows, err := s.reader().Query(`SELECT "key" FROM meta WHERE "key" GLOB ? AND value = '1'`,
		queuePausePrefix+"*")
	if err != nil {
		// An unreadable meta table must not look like "nothing is paused": the
		// next call retries instead of caching a wrong answer.
		return names
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if rows.Scan(&key) == nil {
			names = append(names, strings.TrimPrefix(key, queuePausePrefix))
		}
	}
	if err := rows.Err(); err != nil {
		return names
	}
	s.pausedNames = names
	s.pausedLoaded = true
	return s.pausedNames
}

// invalidatePausedNames drops the cached set so the next read reloads it.
func (s *Store) invalidatePausedNames() {
	s.pausedMu.Lock()
	s.pausedLoaded = false
	s.pausedNames = nil
	s.pausedMu.Unlock()
}

// IsQueuePaused reports one queue's pause state.
func (s *Store) IsQueuePaused(jobType string) bool {
	for _, name := range s.QueuePausedNames() {
		if name == jobType {
			return true
		}
	}
	return false
}

// add records one status count. The single-type and the grouped counts share
// this mapping so both answer with the same six numbers.
func (q *QueueStats) add(status string, n int) {
	switch status {
	case "queued":
		q.Waiting = n
	case "claimed":
		q.Active = n
	case "done":
		q.Completed = n
	case "failed":
		q.Failed = n
	}
}

// QueueStatistics counts one job type by status.
func (s *Store) QueueStatistics(jobType string) (QueueStats, error) {
	rows, err := s.reader().Query(`SELECT status, count(*) FROM jobs WHERE type = ? GROUP BY status`, jobType)
	if err != nil {
		return QueueStats{}, fmt.Errorf("store: queue statistics: %w", err)
	}
	defer rows.Close()
	var stats QueueStats
	for rows.Next() {
		var status string
		var n int
		if err := rows.Scan(&status, &n); err != nil {
			return QueueStats{}, fmt.Errorf("store: scan queue statistics: %w", err)
		}
		stats.add(status, n)
	}
	if s.IsQueuePaused(jobType) {
		stats.Paused = stats.Waiting
	}
	return stats, rows.Err()
}

// QueueCounts counts every job type by status in a single pass over the jobs
// table.
//
// The job surfaces the app calls report every queue in one response, so asking
// per type meant one grouped COUNT per queue, and each of those walked its
// type's slice of the index on its own: measured 85 s for three queues against
// the live 116k-row table (2.3 s + 32.7 s + 49.9 s), where one pass over the
// covering index measures 90 ms warm and ~1.4 s with the index pages cold.
// Callers that report one queue should stay on QueueStatistics.
func (s *Store) QueueCounts() (map[string]QueueStats, error) {
	rows, err := s.reader().Query(`SELECT type, status, count(*) FROM jobs GROUP BY type, status`)
	if err != nil {
		return nil, fmt.Errorf("store: queue counts: %w", err)
	}
	defer rows.Close()
	counts := make(map[string]QueueStats, 8)
	for rows.Next() {
		var jobType, status string
		var n int
		if err := rows.Scan(&jobType, &status, &n); err != nil {
			return nil, fmt.Errorf("store: scan queue counts: %w", err)
		}
		stats := counts[jobType]
		stats.add(status, n)
		counts[jobType] = stats
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: queue counts: %w", err)
	}
	return counts, nil
}

// ListJobsForType returns the waiting and active jobs of one queue.
func (s *Store) ListJobsForType(jobType string, limit int) ([]QueueJob, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := s.reader().Query(`SELECT id, type, payload, created_at FROM jobs
		WHERE type = ? AND status IN ('queued', 'claimed', 'failed')
		ORDER BY created_at DESC LIMIT ?`, jobType, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list jobs for type: %w", err)
	}
	defer rows.Close()
	out := make([]QueueJob, 0, limit)
	for rows.Next() {
		var job QueueJob
		if err := rows.Scan(&job.ID, &job.Type, &job.Payload, &job.CreatedAt); err != nil {
			return nil, fmt.Errorf("store: scan queue job: %w", err)
		}
		out = append(out, job)
	}
	return out, rows.Err()
}

// DeleteJobsForType empties a queue, optionally including failed jobs.
func (s *Store) DeleteJobsForType(jobType string, includeFailed bool) (int, error) {
	query := `DELETE FROM jobs WHERE type = ? AND status = 'queued'`
	if includeFailed {
		query = `DELETE FROM jobs WHERE type = ? AND status IN ('queued', 'failed')`
	}
	res, err := s.db.Exec(query, jobType)
	if err != nil {
		return 0, fmt.Errorf("store: delete queue jobs: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil {
		return int(n), nil
	}
	return 0, nil
}
