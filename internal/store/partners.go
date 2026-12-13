package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Partner is another user whose library is shared in one direction.
type Partner struct {
	UserID           string     `json:"userId"`
	Email            string     `json:"email"`
	Name             string     `json:"name"`
	AvatarColor      string     `json:"avatarColor"`
	ProfileImagePath string     `json:"profileImagePath"`
	ProfileChangedAt *time.Time `json:"profileChangedAt"`
	InTimeline       bool       `json:"inTimeline"`
}

// ListPartners returns the users this owner shares with.
func (s *Store) ListPartners(ownerID string) ([]Partner, error) {
	rows, err := s.reader().Query(`SELECT u.id, u.email, u.name, u.avatar_color,
			u.profile_image_path, u.profile_changed_at, p.in_timeline
		FROM partners p JOIN users u ON u.id = p.partner_id
		WHERE p.owner_id = ? AND u.deleted_at IS NULL
		ORDER BY u.name COLLATE NOCASE, u.email`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: list partners: %w", err)
	}
	defer rows.Close()
	out := make([]Partner, 0, 4)
	for rows.Next() {
		var (
			p       Partner
			changed sql.NullString
			inTime  int
		)
		if err := rows.Scan(&p.UserID, &p.Email, &p.Name, &p.AvatarColor,
			&p.ProfileImagePath, &changed, &inTime); err != nil {
			return nil, fmt.Errorf("store: list partners: %w", err)
		}
		p.InTimeline = inTime != 0
		if changed.Valid {
			if t, err := parseTime(changed.String); err == nil {
				p.ProfileChangedAt = &t
			}
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// AddPartner shares with another user. Sharing with yourself is refused, and the
// target must exist.
func (s *Store) AddPartner(ownerID, partnerID string) (*Partner, error) {
	if partnerID == "" || partnerID == ownerID {
		return nil, errors.New("store: invalid partner id")
	}
	if _, err := s.GetUserByID(partnerID); err != nil {
		return nil, err
	}
	if _, err := s.db.Exec(`INSERT INTO partners(owner_id, partner_id, in_timeline, created_at, update_id)
		VALUES(?,?,1,?,?)
		ON CONFLICT(owner_id, partner_id) DO UPDATE SET update_id = excluded.update_id`,
		ownerID, partnerID, ts(time.Now().UTC()), NewUpdateID()); err != nil {
		return nil, fmt.Errorf("store: add partner: %w", err)
	}
	partners, err := s.ListPartners(ownerID)
	if err != nil {
		return nil, err
	}
	for i := range partners {
		if partners[i].UserID == partnerID {
			return &partners[i], nil
		}
	}
	return nil, ErrNotFound
}

// SetPartnerTimeline toggles whether a partner's assets appear in the timeline.
func (s *Store) SetPartnerTimeline(ownerID, partnerID string, inTimeline bool) error {
	res, err := s.db.Exec(`UPDATE partners SET in_timeline = ?, update_id = ?
		WHERE owner_id = ? AND partner_id = ?`,
		b2i(inTimeline), NewUpdateID(), ownerID, partnerID)
	if err != nil {
		return fmt.Errorf("store: update partner: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	return nil
}

// RemovePartner stops sharing.
//
// The removal leaves one PartnerDeleteV1 tombstone holding the pair:
// parent_id is the user who shared, entity_id the user they shared with. A
// single row is enough for both sides because ListPartnerTombstonesAfter looks a
// user up in either column, and the partnership row is gone by then, so a join
// could not answer the question for the recipient at all.
func (s *Store) RemovePartner(ownerID, partnerID string) error {
	now := ts(time.Now().UTC())
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: remove partner: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM partners WHERE owner_id = ? AND partner_id = ?`, ownerID, partnerID)
	if err != nil {
		return fmt.Errorf("store: remove partner: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrNotFound
	}
	if _, err := tx.Exec(`INSERT INTO sync_deletes
		(entity_type, entity_id, parent_id, owner_id, deleted_at, update_id)
		VALUES('PartnerDeleteV1', ?, ?, ?, ?, ?)
		ON CONFLICT(entity_type, entity_id, parent_id) DO UPDATE SET
			deleted_at = excluded.deleted_at, update_id = excluded.update_id`,
		partnerID, ownerID, ownerID, now, NewUpdateID()); err != nil {
		return fmt.Errorf("store: partner tombstone: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: remove partner: %w", err)
	}
	return nil
}

// Notification is one entry in the app's notification list.
type Notification struct {
	ID          string     `json:"id"`
	Level       string     `json:"level"`
	Type        string     `json:"type"`
	Title       string     `json:"title"`
	Description string     `json:"description"`
	Data        string     `json:"data"`
	ReadAt      *time.Time `json:"readAt"`
	CreatedAt   time.Time  `json:"createdAt"`
}

// ListNotifications returns the owner's notifications, newest first.
func (s *Store) ListNotifications(ownerID string) ([]Notification, error) {
	rows, err := s.reader().Query(`SELECT id, level, type, title, description, data, read_at, created_at
		FROM notifications WHERE owner_id = ? ORDER BY created_at DESC, id DESC`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: list notifications: %w", err)
	}
	defer rows.Close()
	out := make([]Notification, 0, 8)
	for rows.Next() {
		var (
			n       Notification
			readAt  sql.NullString
			created string
		)
		if err := rows.Scan(&n.ID, &n.Level, &n.Type, &n.Title, &n.Description, &n.Data, &readAt, &created); err != nil {
			return nil, fmt.Errorf("store: list notifications: %w", err)
		}
		if readAt.Valid {
			if t, err := parseTime(readAt.String); err == nil {
				n.ReadAt = &t
			}
		}
		if t, err := parseTime(created); err == nil {
			n.CreatedAt = t
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// GetNotification returns one notification.
func (s *Store) GetNotification(ownerID, id string) (*Notification, error) {
	list, err := s.ListNotifications(ownerID)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].ID == id {
			return &list[i], nil
		}
	}
	return nil, ErrNotFound
}

// MarkNotificationsRead stamps read_at. An empty id list means "all unread",
// which is what the app's "mark all read" does.
func (s *Store) MarkNotificationsRead(ownerID string, ids []string) (int, error) {
	now := ts(time.Now().UTC())
	if len(ids) == 0 {
		res, err := s.db.Exec(`UPDATE notifications SET read_at = ? WHERE owner_id = ? AND read_at IS NULL`, now, ownerID)
		if err != nil {
			return 0, fmt.Errorf("store: mark notifications read: %w", err)
		}
		n, _ := res.RowsAffected()
		return int(n), nil
	}
	updated := 0
	for _, id := range ids {
		res, err := s.db.Exec(`UPDATE notifications SET read_at = ? WHERE id = ? AND owner_id = ?`, now, id, ownerID)
		if err != nil {
			return updated, fmt.Errorf("store: mark notification read: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			updated += int(n)
		}
	}
	return updated, nil
}

// DeleteNotifications removes entries. An empty id list clears the owner's list.
func (s *Store) DeleteNotifications(ownerID string, ids []string) (int, error) {
	if len(ids) == 0 {
		res, err := s.db.Exec(`DELETE FROM notifications WHERE owner_id = ?`, ownerID)
		if err != nil {
			return 0, fmt.Errorf("store: delete notifications: %w", err)
		}
		n, _ := res.RowsAffected()
		return int(n), nil
	}
	removed := 0
	for _, id := range ids {
		res, err := s.db.Exec(`DELETE FROM notifications WHERE id = ? AND owner_id = ?`, id, ownerID)
		if err != nil {
			return removed, fmt.Errorf("store: delete notification: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			removed += int(n)
		}
	}
	return removed, nil
}

// CreateNotification inserts one entry; the server uses it when a job finishes or
// a backup fails.
func (s *Store) CreateNotification(ownerID, level, kind, title, description, data string) (*Notification, error) {
	if data == "" {
		data = "{}"
	}
	n := &Notification{
		ID: NewUUIDv4(), Level: level, Type: kind, Title: title,
		Description: description, Data: data, CreatedAt: time.Now().UTC(),
	}
	if _, err := s.db.Exec(`INSERT INTO notifications(id, owner_id, level, type, title, description, data, created_at)
		VALUES(?,?,?,?,?,?,?,?)`,
		n.ID, ownerID, n.Level, n.Type, n.Title, n.Description, n.Data, ts(n.CreatedAt)); err != nil {
		return nil, fmt.Errorf("store: create notification: %w", err)
	}
	return n, nil
}
