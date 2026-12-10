package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Activity is a comment or a like on an album (or a single asset inside one).
type Activity struct {
	ID        string    `json:"id"`
	AlbumID   *string   `json:"albumId"`
	AssetID   *string   `json:"assetId"`
	UserID    string    `json:"userId"`
	Type      string    `json:"type"`
	Comment   string    `json:"comment"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
}

const activitySelectColumns = `id, album_id, asset_id, user_id, type, comment, created_at, updated_at`

func scanActivity(sc rowScanner) (*Activity, error) {
	var (
		a      Activity
		album  sql.NullString
		asset  sql.NullString
		create string
		update string
	)
	if err := sc.Scan(&a.ID, &album, &asset, &a.UserID, &a.Type, &a.Comment, &create, &update); err != nil {
		return nil, err
	}
	a.AlbumID = strPtr(album)
	a.AssetID = strPtr(asset)
	var err error
	if a.CreatedAt, err = parseTime(create); err != nil {
		return nil, err
	}
	if a.UpdatedAt, err = parseTime(update); err != nil {
		return nil, err
	}
	return &a, nil
}

// AddActivity records a comment or like. A like from the same user on the same
// target replaces the previous one instead of piling up.
func (s *Store) AddActivity(userID, albumID, assetID, kind, comment string) (*Activity, error) {
	kind = strings.TrimSpace(strings.ToLower(kind))
	if kind != "comment" && kind != "like" {
		return nil, errors.New("store: activity type must be comment or like")
	}
	if kind == "comment" && strings.TrimSpace(comment) == "" {
		return nil, errors.New("store: a comment needs text")
	}
	if albumID == "" && assetID == "" {
		return nil, errors.New("store: activity needs an album or asset")
	}
	now := time.Now().UTC()
	if kind == "like" {
		// One like per user per target.
		var existing string
		q := `SELECT id FROM activities WHERE user_id = ? AND type = 'like'`
		args := []any{userID}
		if albumID != "" {
			q += ` AND album_id = ?`
			args = append(args, albumID)
		} else {
			q += ` AND asset_id = ? AND album_id IS NULL`
			args = append(args, assetID)
		}
		if err := s.reader().QueryRow(q, args...).Scan(&existing); err == nil {
			if _, err := s.db.Exec(`UPDATE activities SET updated_at = ? WHERE id = ?`, ts(now), existing); err != nil {
				return nil, fmt.Errorf("store: refresh like: %w", err)
			}
			return s.GetActivity(userID, existing)
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("store: look up like: %w", err)
		}
	}
	a := &Activity{ID: NewUUIDv4(), UserID: userID, Type: kind, Comment: comment, CreatedAt: now, UpdatedAt: now}
	if albumID != "" {
		a.AlbumID = &albumID
	}
	if assetID != "" {
		a.AssetID = &assetID
	}
	if _, err := s.db.Exec(`INSERT INTO activities(`+activitySelectColumns+`) VALUES(?,?,?,?,?,?,?,?)`,
		a.ID, a.AlbumID, a.AssetID, a.UserID, a.Type, a.Comment, ts(a.CreatedAt), ts(a.UpdatedAt)); err != nil {
		return nil, fmt.Errorf("store: add activity: %w", err)
	}
	return a, nil
}

// GetActivity returns one activity the user owns.
func (s *Store) GetActivity(userID, id string) (*Activity, error) {
	a, err := scanActivity(s.reader().QueryRow(
		`SELECT `+activitySelectColumns+` FROM activities WHERE id = ? AND user_id = ?`, id, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get activity: %w", err)
	}
	return a, nil
}

// ListActivities returns the activity for an album or for one asset, newest first.
func (s *Store) ListActivities(albumID, assetID, kind string, limit int) ([]Activity, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := `SELECT ` + activitySelectColumns + ` FROM activities WHERE 1 = 1`
	args := []any{}
	if albumID != "" {
		q += ` AND album_id = ?`
		args = append(args, albumID)
	}
	if assetID != "" {
		q += ` AND asset_id = ?`
		args = append(args, assetID)
	}
	if kind != "" {
		q += ` AND type = ?`
		args = append(args, strings.ToLower(kind))
	}
	if albumID == "" && assetID == "" {
		return nil, errors.New("store: listing activity needs an album or asset")
	}
	q += ` ORDER BY created_at DESC, id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.reader().Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list activities: %w", err)
	}
	defer rows.Close()
	out := make([]Activity, 0, 16)
	for rows.Next() {
		a, err := scanActivity(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list activities: %w", err)
		}
		out = append(out, *a)
	}
	return out, rows.Err()
}

// DeleteActivity removes one the caller wrote.
func (s *Store) DeleteActivity(userID, id string) error {
	res, err := s.db.Exec(`DELETE FROM activities WHERE id = ? AND user_id = ?`, id, userID)
	if err != nil {
		return fmt.Errorf("store: delete activity: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// ActivityStatistics counts comments and likes for an album, which is what the
// album header shows.
func (s *Store) ActivityStatistics(albumID string) (comments, likes int, err error) {
	rows, err := s.reader().Query(`SELECT type, COUNT(*) FROM activities WHERE album_id = ? GROUP BY type`, albumID)
	if err != nil {
		return 0, 0, fmt.Errorf("store: activity statistics: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var n int
		if err := rows.Scan(&kind, &n); err != nil {
			return 0, 0, fmt.Errorf("store: activity statistics: %w", err)
		}
		switch kind {
		case "comment":
			comments = n
		case "like":
			likes = n
		}
	}
	return comments, likes, rows.Err()
}
