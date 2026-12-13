package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

var userColumns = []string{
	"id", "email", "name", "password_hash", "is_admin", "storage_label",
	"avatar_color", "has_profile_image", "profile_image_path",
	"profile_changed_at", "quota_size_in_bytes", "should_change_password",
	"deleted_at", "created_at", "updated_at", "update_id", "oauth_id",
}

var userSelectColumns = withPrefix("u.", userColumns)

// avatarPalette is a fixed set of Immich-compatible avatar colors.
var avatarPalette = []string{
	"#FFB300", "#F4511E", "#8E24AA", "#3949AB", "#1E88E5",
	"#00897B", "#7CB342", "#C0CA33", "#FB8C00", "#6D4C41",
}

func avatarColorFor(email string) string {
	var sum int
	for _, r := range email {
		sum += int(r)
	}
	if sum < 0 {
		sum = -sum
	}
	return avatarPalette[sum%len(avatarPalette)]
}

type rowScanner interface {
	Scan(dest ...any) error
}

// userScanDest holds the destinations of one users row. database/sql allows a
// single Scan per row, so a query that selects users columns beside another
// table's (LookupAPIKey joins users) needs every destination in one list.
type userScanDest struct {
	u            User
	isAdmin      int
	hasProfile   int
	shouldChange int
	quota        sql.NullInt64
	deletedAt    sql.NullString
	profileAt    string
	createdAt    string
	updatedAt    string
}

// dest lists the destinations in userSelectColumns order.
func (d *userScanDest) dest() []any {
	return []any{
		&d.u.ID, &d.u.Email, &d.u.Name, &d.u.PasswordHash, &d.isAdmin, &d.u.StorageLabel,
		&d.u.AvatarColor, &d.hasProfile, &d.u.ProfileImagePath, &d.profileAt, &d.quota,
		&d.shouldChange, &d.deletedAt, &d.createdAt, &d.updatedAt, &d.u.UpdateID,
		&d.u.OAuthID,
	}
}

func (d *userScanDest) user() (*User, error) {
	u := &d.u
	u.IsAdmin = i2b(d.isAdmin)
	u.HasProfileImage = i2b(d.hasProfile)
	u.ShouldChangePassword = i2b(d.shouldChange)
	if d.quota.Valid {
		v := d.quota.Int64
		u.QuotaSizeInBytes = &v
	}
	var err error
	if u.ProfileChangedAt, err = parseTime(d.profileAt); err != nil {
		return nil, err
	}
	if u.CreatedAt, err = parseTime(d.createdAt); err != nil {
		return nil, err
	}
	if u.UpdatedAt, err = parseTime(d.updatedAt); err != nil {
		return nil, err
	}
	if u.DeletedAt, err = nullTime(d.deletedAt); err != nil {
		return nil, err
	}
	return u, nil
}

func scanUser(sc rowScanner) (*User, error) {
	var d userScanDest
	if err := sc.Scan(d.dest()...); err != nil {
		return nil, err
	}
	return d.user()
}

func userInsertArgs(u *User) []any {
	return []any{
		u.ID, u.Email, u.Name, u.PasswordHash, b2i(u.IsAdmin), u.StorageLabel,
		u.AvatarColor, b2i(u.HasProfileImage), u.ProfileImagePath,
		ts(u.ProfileChangedAt), nullInt64Ptr(u.QuotaSizeInBytes),
		b2i(u.ShouldChangePassword), tsPtr(u.DeletedAt), ts(u.CreatedAt),
		ts(u.UpdatedAt), u.UpdateID, u.OAuthID,
	}
}

func (s *Store) insertUser(u *User, ignoreConflict bool) error {
	clause := "ON CONFLICT(id) DO UPDATE SET " +
		"email = excluded.email, name = excluded.name, " +
		"password_hash = excluded.password_hash, is_admin = excluded.is_admin, " +
		"storage_label = excluded.storage_label, avatar_color = excluded.avatar_color, " +
		"has_profile_image = excluded.has_profile_image, " +
		"profile_image_path = excluded.profile_image_path, " +
		"profile_changed_at = excluded.profile_changed_at, " +
		"quota_size_in_bytes = excluded.quota_size_in_bytes, " +
		"should_change_password = excluded.should_change_password, " +
		"deleted_at = excluded.deleted_at, updated_at = excluded.updated_at, " +
		"update_id = excluded.update_id"
	// oauth_id is deliberately absent from the update list: a link is made by
	// SetUserOAuthID on this server, and re-importing a dump that never carried
	// one must not silently unlink every account.
	if ignoreConflict {
		clause = "ON CONFLICT DO NOTHING"
	}
	q := `INSERT INTO users (` + strings.Join(userColumns, ", ") + `) VALUES (` +
		placeholders(len(userColumns)) + `) ` + clause
	_, err := s.db.Exec(q, userInsertArgs(u)...)
	if err != nil {
		return fmt.Errorf("store: insert user: %w", err)
	}
	return nil
}

// CreateUser registers a new account with a bcrypt (cost 10) password hash.
func (s *Store) CreateUser(email, name, password string, isAdmin bool, storageLabel string) (*User, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return nil, errors.New("store: email is required")
	}
	if name = strings.TrimSpace(name); name == "" {
		name = email
		if at := strings.IndexByte(name, '@'); at > 0 {
			name = name[:at]
		}
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), 10)
	if err != nil {
		return nil, fmt.Errorf("store: hash password: %w", err)
	}
	now := time.Now().UTC()
	u := &User{
		ID:               NewUUIDv4(),
		Email:            email,
		Name:             name,
		PasswordHash:     string(hash),
		IsAdmin:          isAdmin,
		StorageLabel:     storageLabel,
		AvatarColor:      avatarColorFor(email),
		ProfileChangedAt: now,
		CreatedAt:        now,
		UpdatedAt:        now,
		UpdateID:         NewUpdateID(),
	}
	if err := s.insertUser(u, false); err != nil {
		return nil, err
	}
	return u, nil
}

// UpsertImportedUser inserts a user row imported from an Immich Postgres dump,
// preserving the Immich UUID and bcrypt password hash verbatim.
func (s *Store) UpsertImportedUser(u *User) error {
	if u == nil || u.ID == "" {
		return errors.New("store: imported user requires an id")
	}
	u.Email = strings.ToLower(strings.TrimSpace(u.Email))
	if u.Name == "" {
		u.Name = u.Email
	}
	if u.AvatarColor == "" {
		u.AvatarColor = avatarColorFor(u.Email)
	}
	now := time.Now().UTC()
	if u.CreatedAt.IsZero() {
		u.CreatedAt = now
	}
	if u.UpdatedAt.IsZero() {
		u.UpdatedAt = now
	}
	if u.ProfileChangedAt.IsZero() {
		u.ProfileChangedAt = u.CreatedAt
	}
	if u.UpdateID == "" {
		u.UpdateID = NewUpdateID()
	}
	return s.insertUser(u, false)
}

// AuthenticateUser verifies an email/password pair against the stored bcrypt
// hash. Every failure maps to ErrAuthFailed so callers cannot enumerate users.
func (s *Store) AuthenticateUser(email, password string) (*User, error) {
	u, err := s.GetUserByEmail(email)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, ErrAuthFailed
		}
		return nil, err
	}
	if u.DeletedAt != nil || u.PasswordHash == "" {
		return nil, ErrAuthFailed
	}
	if err := bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)); err != nil {
		return nil, ErrAuthFailed
	}
	return u, nil
}

// GetUserByID loads a single user.
func (s *Store) GetUserByID(id string) (*User, error) {
	row := s.reader().QueryRow(`SELECT `+userSelectColumns+` FROM users u WHERE u.id = ?`, id)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get user %q: %w", id, err)
	}
	return u, nil
}

// UsersByIDs loads several users in one pass, keyed by id. Ids that do not
// resolve are simply absent, matching GetUserByID's not-found contract.
func (s *Store) UsersByIDs(ids []string) (map[string]*User, error) {
	out := make(map[string]*User, len(ids))
	unique := uniqueStrings(ids)
	for start := 0; start < len(unique); start += batchChunk {
		end := start + batchChunk
		if end > len(unique) {
			end = len(unique)
		}
		chunk := unique[start:end]
		rows, err := s.reader().Query(`SELECT `+userSelectColumns+`
			FROM users u WHERE u.id IN (`+placeholders(len(chunk))+`)`, stringArgs(chunk)...)
		if err != nil {
			return nil, fmt.Errorf("store: users batch: %w", err)
		}
		for rows.Next() {
			u, err := scanUser(rows)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("store: users batch: %w", err)
			}
			out[u.ID] = u
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: users batch: %w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("store: users batch: %w", err)
		}
	}
	return out, nil
}

// GetUserByEmail loads a single user by lowercased email address.
func (s *Store) GetUserByEmail(email string) (*User, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	row := s.reader().QueryRow(`SELECT `+userSelectColumns+` FROM users u WHERE u.email = ?`, email)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get user by email: %w", err)
	}
	return u, nil
}

// GetUserByOAuthID loads the account bound to an OpenID Connect subject. A
// soft-deleted account resolves to nothing, so a disabled user cannot sign in
// through the provider any more than through the password form.
func (s *Store) GetUserByOAuthID(oauthID string) (*User, error) {
	oauthID = strings.TrimSpace(oauthID)
	if oauthID == "" {
		return nil, ErrNotFound
	}
	row := s.reader().QueryRow(`SELECT `+userSelectColumns+`
		FROM users u WHERE u.oauth_id = ? AND u.deleted_at IS NULL`, oauthID)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get user by oauth id: %w", err)
	}
	return u, nil
}

// SetUserOAuthID binds an account to an OpenID Connect subject, or clears the
// binding when oauthID is empty. The partial unique index on oauth_id refuses a
// subject that is already bound, so two accounts cannot claim one identity.
func (s *Store) SetUserOAuthID(userID, oauthID string) error {
	res, err := s.db.Exec(`UPDATE users SET oauth_id = ?, updated_at = ?, update_id = ?
		WHERE id = ?`, strings.TrimSpace(oauthID), ts(time.Now().UTC()), NewUpdateID(), userID)
	if err != nil {
		return fmt.Errorf("store: set user oauth id: %w", err)
	}
	return s.requireAffected(res, "user", userID)
}

// ClearUserOAuthIDs unbinds every account at once, which is what the admin
// "unlink all" button means. It returns how many links were removed.
func (s *Store) ClearUserOAuthIDs() (int64, error) {
	res, err := s.db.Exec(`UPDATE users SET oauth_id = '', updated_at = ?, update_id = ?
		WHERE oauth_id <> ''`, ts(time.Now().UTC()), NewUpdateID())
	if err != nil {
		return 0, fmt.Errorf("store: clear user oauth ids: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("store: clear user oauth ids: %w", err)
	}
	return n, nil
}

// CreateUserOAuth registers an account that has no password: the only way in is
// the OpenID Connect identity it is bound to. The password hash stays empty on
// purpose, which AuthenticateUser already reads as "no password login".
func (s *Store) CreateUserOAuth(email, name, oauthID string) (*User, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	if email == "" {
		return nil, errors.New("store: email is required")
	}
	if name = strings.TrimSpace(name); name == "" {
		name = email
		if at := strings.IndexByte(name, '@'); at > 0 {
			name = name[:at]
		}
	}
	now := time.Now().UTC()
	u := &User{
		ID:               NewUUIDv4(),
		Email:            email,
		Name:             name,
		IsAdmin:          false,
		AvatarColor:      avatarColorFor(email),
		ProfileChangedAt: now,
		CreatedAt:        now,
		UpdatedAt:        now,
		UpdateID:         NewUpdateID(),
		OAuthID:          strings.TrimSpace(oauthID),
	}
	if err := s.insertUser(u, false); err != nil {
		return nil, err
	}
	return u, nil
}

// ListUsers returns every user, oldest first.
func (s *Store) ListUsers() ([]User, error) {
	rows, err := s.reader().Query(`SELECT ` + userSelectColumns + ` FROM users u ORDER BY u.created_at ASC, u.id ASC`)
	if err != nil {
		return nil, fmt.Errorf("store: list users: %w", err)
	}
	users := make([]User, 0, 8)
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: scan user: %w", err)
		}
		users = append(users, *u)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list users: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list users: %w", err)
	}
	return users, nil
}

// CountUsers returns the number of user rows, including soft-deleted ones.
func (s *Store) CountUsers() (int, error) {
	var n int
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count users: %w", err)
	}
	return n, nil
}

// UpdateUserPassword re-hashes and stores a new password.
func (s *Store) UpdateUserPassword(id, newPw string) error {
	hash, err := bcrypt.GenerateFromPassword([]byte(newPw), 10)
	if err != nil {
		return fmt.Errorf("store: hash password: %w", err)
	}
	res, err := s.db.Exec(`UPDATE users SET password_hash = ?, should_change_password = 0,
		updated_at = ?, update_id = ? WHERE id = ?`,
		string(hash), ts(time.Now().UTC()), NewUpdateID(), id)
	if err != nil {
		return fmt.Errorf("store: update password: %w", err)
	}
	return s.requireAffected(res, "user", id)
}

// UpdateUserProfile updates mutable profile fields. Empty name/avatarColor
// leave the stored value untouched so partial API payloads stay safe.
func (s *Store) UpdateUserProfile(id, name, avatarColor string, hasProfileImg *bool, profilePath *string) (*User, error) {
	sets := make([]string, 0, 6)
	args := make([]any, 0, 8)
	if name != "" {
		sets = append(sets, "name = ?")
		args = append(args, name)
	}
	if avatarColor != "" {
		sets = append(sets, "avatar_color = ?")
		args = append(args, avatarColor)
	}
	if hasProfileImg != nil {
		sets = append(sets, "has_profile_image = ?", "profile_changed_at = ?")
		args = append(args, b2i(*hasProfileImg), ts(time.Now().UTC()))
	}
	if profilePath != nil {
		sets = append(sets, "profile_image_path = ?")
		args = append(args, *profilePath)
	}
	if len(sets) == 0 {
		return s.GetUserByID(id)
	}
	sets = append(sets, "updated_at = ?", "update_id = ?")
	args = append(args, ts(time.Now().UTC()), NewUpdateID(), id)
	res, err := s.db.Exec(`UPDATE users SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: update profile: %w", err)
	}
	if err := s.requireAffected(res, "user", id); err != nil {
		return nil, err
	}
	return s.GetUserByID(id)
}

// DeleteUser removes an account and its credentials.
func (s *Store) DeleteUser(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: delete user: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, id); err != nil {
		return fmt.Errorf("store: delete user sessions: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM api_keys WHERE user_id = ?`, id); err != nil {
		return fmt.Errorf("store: delete user api keys: %w", err)
	}
	res, err := tx.Exec(`DELETE FROM users WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete user: %w", err)
	}
	if err := s.requireAffected(res, "user", id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: delete user: %w", err)
	}
	return nil
}

// ---------------------------------------------------------------------------
// sessions
// ---------------------------------------------------------------------------

var sessionColumns = []string{
	"id", "user_id", "token_hash", "device_type", "device_os", "app_version",
	"is_pending_sync", "is_elevated", "created_at", "updated_at",
}

var sessionSelectColumns = withPrefix("s.", sessionColumns)

func scanSession(sc rowScanner) (*Session, error) {
	var (
		sess     Session
		pending  int
		elevated int
		created  string
		updated  string
	)
	if err := sc.Scan(&sess.ID, &sess.UserID, &sess.TokenHash, &sess.DeviceType,
		&sess.DeviceOS, &sess.AppVersion, &pending, &elevated, &created, &updated); err != nil {
		return nil, err
	}
	sess.IsPendingSync = i2b(pending)
	sess.IsElevated = i2b(elevated)
	var err error
	if sess.CreatedAt, err = parseTime(created); err != nil {
		return nil, err
	}
	if sess.UpdatedAt, err = parseTime(updated); err != nil {
		return nil, err
	}
	return &sess, nil
}

// CreateSession issues a fresh opaque bearer token and stores only its
// SHA-256 hash. The raw token is returned once.
func (s *Store) CreateSession(userID, deviceType, deviceOS, appVersion string) (string, *Session, error) {
	if userID == "" {
		return "", nil, errors.New("store: session requires a user")
	}
	raw, err := randomToken(32)
	if err != nil {
		return "", nil, err
	}
	now := time.Now().UTC()
	sess := &Session{
		ID:         NewUUIDv4(),
		UserID:     userID,
		TokenHash:  sha256Hex(raw),
		DeviceType: deviceType,
		DeviceOS:   deviceOS,
		AppVersion: appVersion,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	_, err = s.db.Exec(`INSERT INTO sessions (`+strings.Join(sessionColumns, ", ")+`)
		VALUES (`+placeholders(len(sessionColumns))+`)`,
		sess.ID, sess.UserID, sess.TokenHash, sess.DeviceType, sess.DeviceOS,
		sess.AppVersion, 0, 0, ts(sess.CreatedAt), ts(sess.UpdatedAt))
	if err != nil {
		return "", nil, fmt.Errorf("store: create session: %w", err)
	}
	return raw, sess, nil
}

// LookupSession resolves a raw bearer token to its session and owning user.
func (s *Store) LookupSession(rawToken string) (*Session, *User, error) {
	if rawToken == "" {
		return nil, nil, ErrNotFound
	}
	row := s.reader().QueryRow(`SELECT `+sessionSelectColumns+`, `+
		strings.Replace(userSelectColumns, "u.deleted_at", "u.pin_code_hash, u.deleted_at", 1)+`
		FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ?`, sha256Hex(rawToken))
	sess := &Session{}
	var (
		pending  int
		elevated int
		created  string
		updated  string
		u        User
		isAdmin  int
		hasProf  int
		should   int
		pinHash  sql.NullString
		quota    sql.NullInt64
		deleted  sql.NullString
		profAt   string
		userCr   string
		userUp   string
	)
	err := row.Scan(
		&sess.ID, &sess.UserID, &sess.TokenHash, &sess.DeviceType, &sess.DeviceOS,
		&sess.AppVersion, &pending, &elevated, &created, &updated,
		&u.ID, &u.Email, &u.Name, &u.PasswordHash, &isAdmin, &u.StorageLabel,
		&u.AvatarColor, &hasProf, &u.ProfileImagePath, &profAt, &quota, &should,
		&pinHash, &deleted, &userCr, &userUp, &u.UpdateID, &u.OAuthID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	if err != nil {
		return nil, nil, fmt.Errorf("store: lookup session: %w", err)
	}
	sess.IsPendingSync = i2b(pending)
	sess.IsElevated = i2b(elevated)
	if pinHash.Valid {
		u.PinCodeHash = pinHash.String
	}
	if sess.CreatedAt, err = parseTime(created); err != nil {
		return nil, nil, err
	}
	if sess.UpdatedAt, err = parseTime(updated); err != nil {
		return nil, nil, err
	}
	u.IsAdmin = i2b(isAdmin)
	u.HasProfileImage = i2b(hasProf)
	u.ShouldChangePassword = i2b(should)
	if quota.Valid {
		v := quota.Int64
		u.QuotaSizeInBytes = &v
	}
	if u.ProfileChangedAt, err = parseTime(profAt); err != nil {
		return nil, nil, err
	}
	if u.CreatedAt, err = parseTime(userCr); err != nil {
		return nil, nil, err
	}
	if u.UpdatedAt, err = parseTime(userUp); err != nil {
		return nil, nil, err
	}
	if u.DeletedAt, err = nullTime(deleted); err != nil {
		return nil, nil, err
	}
	if u.DeletedAt != nil {
		return nil, nil, ErrNotFound
	}
	return sess, &u, nil
}

// DeleteSession revokes a session by id.
func (s *Store) DeleteSession(id string) error {
	res, err := s.db.Exec(`DELETE FROM sessions WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: delete session: %w", err)
	}
	return s.requireAffected(res, "session", id)
}

// DeleteSessionByToken revokes a session by its raw bearer token.
func (s *Store) DeleteSessionByToken(rawToken string) error {
	res, err := s.db.Exec(`DELETE FROM sessions WHERE token_hash = ?`, sha256Hex(rawToken))
	if err != nil {
		return fmt.Errorf("store: delete session: %w", err)
	}
	return s.requireAffected(res, "session", "token")
}

// ListSessions returns the user's sessions, newest first.
func (s *Store) ListSessions(userID string) ([]Session, error) {
	rows, err := s.reader().Query(`SELECT `+sessionSelectColumns+` FROM sessions s
		WHERE s.user_id = ? ORDER BY s.created_at DESC, s.id DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("store: list sessions: %w", err)
	}
	out := make([]Session, 0, 4)
	for rows.Next() {
		sess, err := scanSession(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: scan session: %w", err)
		}
		out = append(out, *sess)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list sessions: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list sessions: %w", err)
	}
	return out, nil
}

// SetSessionPendingSyncReset flags a session so the next sync stream performs
// a full re-send.
func (s *Store) SetSessionPendingSyncReset(sessionID string, pending bool) error {
	res, err := s.db.Exec(`UPDATE sessions SET is_pending_sync = ?, updated_at = ? WHERE id = ?`,
		b2i(pending), ts(time.Now().UTC()), sessionID)
	if err != nil {
		return fmt.Errorf("store: set session pending sync: %w", err)
	}
	return s.requireAffected(res, "session", sessionID)
}

// ---------------------------------------------------------------------------
// API keys
// ---------------------------------------------------------------------------

var apiKeyColumns = []string{
	"id", "user_id", "name", "key_hash", "permissions", "created_at", "updated_at",
}

var apiKeySelectColumns = withPrefix("k.", apiKeyColumns)

// apiKeyScanDest holds the destinations of one api_keys row, in
// apiKeyColumns order, for the same single-Scan reason as userScanDest.
type apiKeyScanDest struct {
	k       APIKey
	perms   string
	created string
	updated string
}

func (d *apiKeyScanDest) dest() []any {
	return []any{&d.k.ID, &d.k.UserID, &d.k.Name, &d.k.KeyHash, &d.perms, &d.created, &d.updated}
}

func (d *apiKeyScanDest) key() (*APIKey, error) {
	k := &d.k
	if d.perms != "" {
		if err := json.Unmarshal([]byte(d.perms), &k.Permissions); err != nil {
			return nil, fmt.Errorf("store: decode api key permissions: %w", err)
		}
	}
	var err error
	if k.CreatedAt, err = parseTime(d.created); err != nil {
		return nil, err
	}
	if k.UpdatedAt, err = parseTime(d.updated); err != nil {
		return nil, err
	}
	return k, nil
}

func scanAPIKey(sc rowScanner) (*APIKey, error) {
	var d apiKeyScanDest
	if err := sc.Scan(d.dest()...); err != nil {
		return nil, err
	}
	return d.key()
}

// CreateAPIKey issues an API key and returns the raw value once.
func (s *Store) CreateAPIKey(userID, name string, perms []string) (string, *APIKey, error) {
	if userID == "" {
		return "", nil, errors.New("store: api key requires a user")
	}
	raw, err := randomToken(32)
	if err != nil {
		return "", nil, err
	}
	if perms == nil {
		perms = []string{}
	}
	encoded, err := json.Marshal(perms)
	if err != nil {
		return "", nil, fmt.Errorf("store: encode api key permissions: %w", err)
	}
	now := time.Now().UTC()
	key := &APIKey{
		ID:          NewUUIDv4(),
		UserID:      userID,
		Name:        name,
		KeyHash:     sha256Hex(raw),
		Permissions: perms,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	_, err = s.db.Exec(`INSERT INTO api_keys (`+strings.Join(apiKeyColumns, ", ")+`)
		VALUES (`+placeholders(len(apiKeyColumns))+`)`,
		key.ID, key.UserID, key.Name, key.KeyHash, string(encoded),
		ts(key.CreatedAt), ts(key.UpdatedAt))
	if err != nil {
		return "", nil, fmt.Errorf("store: create api key: %w", err)
	}
	return raw, key, nil
}

// LookupAPIKey resolves a raw x-api-key value to its key record and user.
func (s *Store) LookupAPIKey(rawKey string) (*APIKey, *User, error) {
	if rawKey == "" {
		return nil, nil, ErrNotFound
	}
	// One join, like LookupSession: the second query this used to issue was on
	// every authenticated request with an API key.
	var (
		kd apiKeyScanDest
		ud userScanDest
	)
	row := s.reader().QueryRow(`SELECT `+apiKeySelectColumns+`, `+userSelectColumns+`
		FROM api_keys k JOIN users u ON u.id = k.user_id
		WHERE k.key_hash = ?`, sha256Hex(rawKey))
	if err := row.Scan(append(kd.dest(), ud.dest()...)...); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, ErrNotFound
		}
		return nil, nil, fmt.Errorf("store: lookup api key: %w", err)
	}
	key, err := kd.key()
	if err != nil {
		return nil, nil, err
	}
	u, err := ud.user()
	if err != nil {
		return nil, nil, err
	}
	if u.DeletedAt != nil {
		return nil, nil, ErrNotFound
	}
	return key, u, nil
}

// ListAPIKeys returns the user's API keys, newest first.
func (s *Store) ListAPIKeys(userID string) ([]APIKey, error) {
	rows, err := s.reader().Query(`SELECT `+apiKeySelectColumns+` FROM api_keys k
		WHERE k.user_id = ? ORDER BY k.created_at DESC, k.id DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("store: list api keys: %w", err)
	}
	out := make([]APIKey, 0, 4)
	for rows.Next() {
		k, err := scanAPIKey(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: scan api key: %w", err)
		}
		out = append(out, *k)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list api keys: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list api keys: %w", err)
	}
	return out, nil
}

// DeleteAPIKey revokes one of the user's API keys.
func (s *Store) DeleteAPIKey(userID, id string) error {
	res, err := s.db.Exec(`DELETE FROM api_keys WHERE user_id = ? AND id = ?`, userID, id)
	if err != nil {
		return fmt.Errorf("store: delete api key: %w", err)
	}
	return s.requireAffected(res, "api key", id)
}

// requireAffected turns a zero-row write into ErrNotFound.
func (s *Store) requireAffected(res sql.Result, kind, id string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: %s rows affected: %w", kind, err)
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------------------------------------------------------------------------
// locked folder: PIN codes and session elevation
// ---------------------------------------------------------------------------

func pinArg(hash string) any {
	if hash == "" {
		return nil
	}
	return hash
}

// SetUserPinHash stores the bcrypt hash of the user's 6-digit PIN (empty clears it).
func (s *Store) SetUserPinHash(userID, hash string) error {
	res, err := s.db.Exec(`UPDATE users SET pin_code_hash = ?, updated_at = ?, update_id = ?
		WHERE id = ?`, pinArg(hash), ts(time.Now().UTC()), NewUpdateID(), userID)
	if err != nil {
		return fmt.Errorf("store: set pin: %w", err)
	}
	return s.requireAffected(res, "user", userID)
}

// GetUserPinHash returns the stored PIN hash ("" when none is set).
func (s *Store) GetUserPinHash(userID string) (string, error) {
	var hash sql.NullString
	err := s.reader().QueryRow(`SELECT pin_code_hash FROM users WHERE id = ?`, userID).Scan(&hash)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("store: get pin: %w", err)
	}
	if hash.Valid {
		return hash.String, nil
	}
	return "", nil
}

// SetSessionElevated marks whether a session may access locked assets.
func (s *Store) SetSessionElevated(sessionID string, elevated bool) error {
	res, err := s.db.Exec(`UPDATE sessions SET is_elevated = ?, updated_at = ? WHERE id = ?`,
		b2i(elevated), ts(time.Now().UTC()), sessionID)
	if err != nil {
		return fmt.Errorf("store: set session elevated: %w", err)
	}
	return s.requireAffected(res, "session", sessionID)
}

// GetAPIKey returns one of the user's keys.
func (s *Store) GetAPIKey(userID, id string) (*APIKey, error) {
	key, err := scanAPIKey(s.reader().QueryRow(
		`SELECT `+apiKeySelectColumns+` FROM api_keys k WHERE k.id = ? AND k.user_id = ?`, id, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get api key: %w", err)
	}
	return key, nil
}

// RenameAPIKey changes only the label, leaving the secret working.
func (s *Store) RenameAPIKey(userID, id, name string) (*APIKey, error) {
	key, err := s.GetAPIKey(userID, id)
	if err != nil {
		return nil, err
	}
	key.Name = name
	key.UpdatedAt = time.Now().UTC()
	if _, err := s.db.Exec(`UPDATE api_keys SET name = ?, updated_at = ? WHERE id = ? AND user_id = ?`,
		key.Name, ts(key.UpdatedAt), id, userID); err != nil {
		return nil, fmt.Errorf("store: rename api key: %w", err)
	}
	return key, nil
}

// RotateAPIKey issues a new secret for an existing key and invalidates the old
// one. The permissions and name stay, so a leaked secret can be replaced without
// reconfiguring the worker that uses it.
func (s *Store) RotateAPIKey(userID, id string) (string, *APIKey, error) {
	key, err := s.GetAPIKey(userID, id)
	if err != nil {
		return "", nil, err
	}
	raw, err := randomToken(32)
	if err != nil {
		return "", nil, err
	}
	key.KeyHash = sha256Hex(raw)
	key.UpdatedAt = time.Now().UTC()
	if _, err := s.db.Exec(`UPDATE api_keys SET key_hash = ?, updated_at = ? WHERE id = ? AND user_id = ?`,
		key.KeyHash, ts(key.UpdatedAt), id, userID); err != nil {
		return "", nil, fmt.Errorf("store: rotate api key: %w", err)
	}
	return raw, key, nil
}

// GetAPIKeyByID returns a key without an owner filter. It exists only so the
// handler can answer /api-keys/me for the key that authenticated the request.
func (s *Store) GetAPIKeyByID(id string) (*APIKey, error) {
	key, err := scanAPIKey(s.reader().QueryRow(
		`SELECT `+apiKeySelectColumns+` FROM api_keys k WHERE k.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get api key: %w", err)
	}
	return key, nil
}
