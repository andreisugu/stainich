package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Passkey is one WebAuthn credential registered by a user. PublicKey holds the
// COSE key exactly as the authenticator encoded it, so an assertion re-parses the
// bytes registration accepted rather than a re-encoding of them.
type Passkey struct {
	ID             string
	UserID         string
	Name           string
	CredentialID   string
	PublicKey      []byte
	SignCount      uint32
	Transports     []string
	BackupEligible bool
	BackupState    bool
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

const passkeyColumns = `id, user_id, name, credential_id, public_key, sign_count,
	transports, backup_eligible, backup_state, created_at, updated_at`

// scanner is the shared shape of *sql.Row and *sql.Rows, so one decoder reads a
// passkey row from a single lookup and from a list alike.
type scanner interface {
	Scan(dest ...any) error
}

// scanPasskey decodes one row selected with passkeyColumns. A missing row is
// reported as ErrNotFound so callers can answer 404 without matching on text.
func scanPasskey(row scanner) (*Passkey, error) {
	var (
		p              Passkey
		signCount      int64
		transports     string
		backupEligible int
		backupState    int
		created        string
		updated        string
	)
	if err := row.Scan(&p.ID, &p.UserID, &p.Name, &p.CredentialID, &p.PublicKey,
		&signCount, &transports, &backupEligible, &backupState, &created, &updated); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("store: scan passkey: %w", err)
	}
	p.SignCount = uint32(signCount)
	p.BackupEligible = backupEligible != 0
	p.BackupState = backupState != 0
	p.Transports = decodePasskeyTransports(transports)
	if t, err := parseTime(created); err == nil {
		p.CreatedAt = t
	}
	if t, err := parseTime(updated); err == nil {
		p.UpdatedAt = t
	}
	return &p, nil
}

// decodePasskeyTransports keeps a malformed or absent JSON list from failing a
// read: the transports are a client hint, and an empty list is a valid answer.
func decodePasskeyTransports(raw string) []string {
	out := []string{}
	if strings.TrimSpace(raw) == "" {
		return out
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return []string{}
	}
	if out == nil {
		return []string{}
	}
	return out
}

func encodePasskeyTransports(transports []string) string {
	if transports == nil {
		return "[]"
	}
	raw, err := json.Marshal(transports)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

// CreatePasskey stores a verified credential. The caller has already checked the
// attestation; this only persists it, refusing an empty id or credential so a
// half-built record never reaches the table.
func (s *Store) CreatePasskey(p *Passkey) error {
	if p == nil {
		return errors.New("store: passkey is required")
	}
	if p.UserID == "" || p.CredentialID == "" {
		return errors.New("store: passkey requires a user and a credential id")
	}
	if len(p.PublicKey) == 0 {
		return errors.New("store: passkey requires a public key")
	}
	now := time.Now().UTC()
	if p.ID == "" {
		p.ID = NewUUIDv4()
	}
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = now
	}
	if _, err := s.db.Exec(`INSERT INTO user_passkeys(id, user_id, name, credential_id,
			public_key, sign_count, transports, backup_eligible, backup_state,
			created_at, updated_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		p.ID, p.UserID, p.Name, p.CredentialID, p.PublicKey, int64(p.SignCount),
		encodePasskeyTransports(p.Transports), b2i(p.BackupEligible),
		b2i(p.BackupState), ts(p.CreatedAt), ts(p.UpdatedAt)); err != nil {
		return fmt.Errorf("store: create passkey: %w", err)
	}
	return nil
}

// ListPasskeys returns a user's credentials oldest first. The result is never
// nil, so a JSON encoder writes [] rather than null for a user with none.
func (s *Store) ListPasskeys(userID string) ([]Passkey, error) {
	rows, err := s.reader().Query(`SELECT `+passkeyColumns+` FROM user_passkeys
		WHERE user_id = ? ORDER BY created_at, id`, userID)
	if err != nil {
		return nil, fmt.Errorf("store: list passkeys: %w", err)
	}
	defer rows.Close()
	out := make([]Passkey, 0, 4)
	for rows.Next() {
		p, err := scanPasskey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

// GetPasskey returns one credential by id, scoped to its owner. A row belonging
// to another user is reported as ErrNotFound, not as a forbidden resource, so a
// caller cannot probe for credential ids it does not own.
func (s *Store) GetPasskey(userID, id string) (*Passkey, error) {
	if userID == "" || id == "" {
		return nil, ErrNotFound
	}
	row := s.reader().QueryRow(`SELECT `+passkeyColumns+` FROM user_passkeys
		WHERE user_id = ? AND id = ?`, userID, id)
	return scanPasskey(row)
}

// GetPasskeyByCredentialID resolves the credential an assertion names. This is
// the unauthenticated lookup, so it returns the owner id instead of a session.
func (s *Store) GetPasskeyByCredentialID(credentialID string) (*Passkey, error) {
	if credentialID == "" {
		return nil, ErrNotFound
	}
	row := s.reader().QueryRow(`SELECT `+passkeyColumns+` FROM user_passkeys
		WHERE credential_id = ?`, credentialID)
	return scanPasskey(row)
}

// UpdatePasskeyName renames a credential the caller owns and returns the stored
// row, so the caller sees exactly what a later read will return.
func (s *Store) UpdatePasskeyName(userID, id, name string) (*Passkey, error) {
	if userID == "" || id == "" {
		return nil, ErrNotFound
	}
	name = strings.TrimSpace(name)
	res, err := s.db.Exec(`UPDATE user_passkeys SET name = ?, updated_at = ?
		WHERE user_id = ? AND id = ?`, name, ts(time.Now().UTC()), userID, id)
	if err != nil {
		return nil, fmt.Errorf("store: update passkey name: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return nil, fmt.Errorf("store: update passkey name: %w", err)
	} else if n == 0 {
		return nil, ErrNotFound
	}
	return s.GetPasskey(userID, id)
}

// UpdatePasskeySignCount records the counter an assertion returned. The counter is
// the anti-clone signal, so this is a targeted write rather than a full-row
// update: two concurrent assertions cannot overwrite each other's name change.
func (s *Store) UpdatePasskeySignCount(id string, signCount uint32) error {
	if id == "" {
		return ErrNotFound
	}
	res, err := s.db.Exec(`UPDATE user_passkeys SET sign_count = ?, updated_at = ?
		WHERE id = ?`, int64(signCount), ts(time.Now().UTC()), id)
	if err != nil {
		return fmt.Errorf("store: update passkey sign count: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("store: update passkey sign count: %w", err)
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeletePasskey removes a credential the caller owns. A foreign or unknown id is
// ErrNotFound, which is what the API turns into 404.
func (s *Store) DeletePasskey(userID, id string) error {
	if userID == "" || id == "" {
		return ErrNotFound
	}
	res, err := s.db.Exec(`DELETE FROM user_passkeys WHERE user_id = ? AND id = ?`, userID, id)
	if err != nil {
		return fmt.Errorf("store: delete passkey: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("store: delete passkey: %w", err)
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}
