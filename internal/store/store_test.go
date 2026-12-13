package store

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func newTestStore(t testing.TB) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "stainich.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func mustUser(t *testing.T, s *Store, email string) *User {
	t.Helper()
	u, err := s.CreateUser(email, "", "correct horse battery", false, "")
	if err != nil {
		t.Fatalf("CreateUser(%q): %v", email, err)
	}
	return u
}

func mustAsset(t *testing.T, s *Store, ownerID, name string, created time.Time, checksum string) *Asset {
	t.Helper()
	a := &Asset{
		OwnerID:          ownerID,
		DeviceAssetID:    "dev-" + name,
		DeviceID:         "device-1",
		Type:             "IMAGE",
		OriginalPath:     "immich/library/" + name,
		OriginalFileName: name,
		OriginalMimeType: "image/jpeg",
		Checksum:         checksum,
		FileCreatedAt:    created,
		FileModifiedAt:   created,
		SizeBytes:        1024,
		Exif: &AssetExif{
			Description: "trip photo of " + name,
			City:        "Berlin",
			State:       "Berlin",
			Country:     "Germany",
			Make:        "Canon",
			Model:       "R6",
		},
	}
	if err := s.UpsertAsset(a); err != nil {
		t.Fatalf("UpsertAsset(%q): %v", name, err)
	}
	return a
}

func ptrBool(v bool) *bool        { return &v }
func ptrString(v string) *string  { return &v }
func ptrFloat(v float64) *float64 { return &v }
func ptrInt(v int) *int           { return &v }
func ptrTime(v time.Time) *time.Time {
	return &v
}

func TestOpenMetaReopen(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "stainich.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.SetMeta("schemaVersion", "7"); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}
	if err := s.SetMeta("schemaVersion", "8"); err != nil {
		t.Fatalf("SetMeta overwrite: %v", err)
	}
	got, err := s.GetMeta("schemaVersion")
	if err != nil || got != "8" {
		t.Fatalf("GetMeta = %q, %v; want 8", got, err)
	}
	if _, err := s.GetMeta("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetMeta(missing) err = %v; want ErrNotFound", err)
	}
	mustUser(t, s, "alice@example.com")
	if n, err := s.CountUsers(); err != nil || n != 1 {
		t.Fatalf("CountUsers = %d, %v; want 1", n, err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	if n, err := reopened.CountUsers(); err != nil || n != 1 {
		t.Fatalf("reopen CountUsers = %d, %v; want 1", n, err)
	}
	if got, err := reopened.GetMeta("schemaVersion"); err != nil || got != "8" {
		t.Fatalf("reopen GetMeta = %q, %v", got, err)
	}
}

func TestUsersAuthAndProfile(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "Alice@Example.com")
	if u.Email != "alice@example.com" {
		t.Fatalf("email = %q; want lowercased", u.Email)
	}
	if !strings.HasPrefix(u.PasswordHash, "$2") {
		t.Fatalf("password hash = %q; want bcrypt", u.PasswordHash)
	}
	if u.ID == "" || u.UpdateID == "" {
		t.Fatal("CreateUser must assign id and updateId")
	}
	if _, err := s.CreateUser("ALICE@example.com", "Dup", "x", false, ""); err == nil {
		t.Fatal("duplicate email must fail")
	}

	authed, err := s.AuthenticateUser("alice@example.com", "correct horse battery")
	if err != nil || authed.ID != u.ID {
		t.Fatalf("AuthenticateUser = %v, %v", authed, err)
	}
	if _, err := s.AuthenticateUser("alice@example.com", "wrong"); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("wrong password err = %v; want ErrAuthFailed", err)
	}
	if _, err := s.AuthenticateUser("nobody@example.com", "x"); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("unknown user err = %v; want ErrAuthFailed", err)
	}

	byEmail, err := s.GetUserByEmail("  ALICE@example.com ")
	if err != nil || byEmail.ID != u.ID {
		t.Fatalf("GetUserByEmail = %v, %v", byEmail, err)
	}
	if _, err := s.GetUserByID("does-not-exist"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetUserByID missing err = %v", err)
	}
	users, err := s.ListUsers()
	if err != nil || len(users) != 1 {
		t.Fatalf("ListUsers = %d, %v", len(users), err)
	}

	if err := s.UpdateUserPassword(u.ID, "new secret"); err != nil {
		t.Fatalf("UpdateUserPassword: %v", err)
	}
	if _, err := s.AuthenticateUser(u.Email, "correct horse battery"); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("old password still works: %v", err)
	}
	if _, err := s.AuthenticateUser(u.Email, "new secret"); err != nil {
		t.Fatalf("new password rejected: %v", err)
	}

	profiled, err := s.UpdateUserProfile(u.ID, "Alice A.", "#3949AB", ptrBool(true), ptrString("/profile/a.jpg"))
	if err != nil {
		t.Fatalf("UpdateUserProfile: %v", err)
	}
	if profiled.Name != "Alice A." || profiled.AvatarColor != "#3949AB" ||
		!profiled.HasProfileImage || profiled.ProfileImagePath != "/profile/a.jpg" {
		t.Fatalf("profile = %+v", profiled)
	}
	unchanged, err := s.UpdateUserProfile(u.ID, "", "", nil, nil)
	if err != nil || unchanged.Name != "Alice A." {
		t.Fatalf("partial profile update = %+v, %v", unchanged, err)
	}

	if err := s.DeleteUser(u.ID); err != nil {
		t.Fatalf("DeleteUser: %v", err)
	}
	if _, err := s.GetUserByID(u.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted user still readable: %v", err)
	}
	if err := s.DeleteUser(u.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteUser err = %v", err)
	}
}

func TestUpsertImportedUserPreservesCredentials(t *testing.T) {
	s := newTestStore(t)
	hash, err := bcrypt.GenerateFromPassword([]byte("immich-pw"), 10)
	if err != nil {
		t.Fatalf("bcrypt: %v", err)
	}
	created := time.Date(2021, 5, 4, 3, 2, 1, 0, time.UTC)
	imported := &User{
		ID:           "11111111-2222-4333-8444-555555555555",
		Email:        "Import@Example.com",
		Name:         "Imported",
		PasswordHash: string(hash),
		IsAdmin:      true,
		CreatedAt:    created,
	}
	if err := s.UpsertImportedUser(imported); err != nil {
		t.Fatalf("UpsertImportedUser: %v", err)
	}
	got, err := s.GetUserByID(imported.ID)
	if err != nil {
		t.Fatalf("GetUserByID: %v", err)
	}
	if got.PasswordHash != string(hash) {
		t.Fatal("import must preserve the bcrypt hash verbatim")
	}
	if got.Email != "import@example.com" || !got.IsAdmin {
		t.Fatalf("imported user = %+v", got)
	}
	authed, err := s.AuthenticateUser("import@example.com", "immich-pw")
	if err != nil || authed.ID != imported.ID {
		t.Fatalf("imported login = %v, %v", authed, err)
	}
	if err := s.UpsertImportedUser(imported); err != nil {
		t.Fatalf("re-import: %v", err)
	}
	if n, _ := s.CountUsers(); n != 1 {
		t.Fatalf("re-import created a duplicate: %d users", n)
	}
}

func TestSessions(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "sess@example.com")
	raw, sess, err := s.CreateSession(u.ID, "iOS", "17.1", "1.100.0")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if len(raw) != 43 {
		t.Fatalf("raw token length = %d; want 43", len(raw))
	}
	if sess.TokenHash == raw || len(sess.TokenHash) != 64 {
		t.Fatalf("token hash = %q; want sha256 hex", sess.TokenHash)
	}
	gotSess, gotUser, err := s.LookupSession(raw)
	if err != nil || gotSess.ID != sess.ID || gotUser.ID != u.ID {
		t.Fatalf("LookupSession = %v, %v, %v", gotSess, gotUser, err)
	}
	if gotSess.DeviceOS != "17.1" || gotSess.AppVersion != "1.100.0" {
		t.Fatalf("session device fields = %+v", gotSess)
	}
	if _, _, err := s.LookupSession("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bogus token err = %v", err)
	}
	sessions, err := s.ListSessions(u.ID)
	if err != nil || len(sessions) != 1 {
		t.Fatalf("ListSessions = %d, %v", len(sessions), err)
	}
	if err := s.SetSessionPendingSyncReset(sess.ID, true); err != nil {
		t.Fatalf("SetSessionPendingSyncReset: %v", err)
	}
	if again, _, err := s.LookupSession(raw); err != nil || !again.IsPendingSync {
		t.Fatalf("pending sync = %v, %v", again, err)
	}
	if err := s.DeleteSessionByToken(raw); err != nil {
		t.Fatalf("DeleteSessionByToken: %v", err)
	}
	if _, _, err := s.LookupSession(raw); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted session still valid: %v", err)
	}
	if err := s.DeleteSession(sess.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteSession err = %v", err)
	}
}

func TestAPIKeys(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "keys@example.com")
	raw, key, err := s.CreateAPIKey(u.ID, "laptop", []string{"asset.read", "album.read"})
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if raw == "" || key.KeyHash == raw {
		t.Fatal("API key must be hashed at rest")
	}
	gotKey, gotUser, err := s.LookupAPIKey(raw)
	if err != nil || gotKey.ID != key.ID || gotUser.ID != u.ID {
		t.Fatalf("LookupAPIKey = %v, %v, %v", gotKey, gotUser, err)
	}
	if len(gotKey.Permissions) != 2 || gotKey.Permissions[0] != "asset.read" {
		t.Fatalf("permissions = %v", gotKey.Permissions)
	}
	keys, err := s.ListAPIKeys(u.ID)
	if err != nil || len(keys) != 1 {
		t.Fatalf("ListAPIKeys = %d, %v", len(keys), err)
	}
	if _, _, err := s.LookupAPIKey("bogus"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bogus key err = %v", err)
	}
	if err := s.DeleteAPIKey(u.ID, key.ID); err != nil {
		t.Fatalf("DeleteAPIKey: %v", err)
	}
	if _, _, err := s.LookupAPIKey(raw); !errors.Is(err, ErrNotFound) {
		t.Fatalf("revoked key still valid: %v", err)
	}
	if err := s.DeleteAPIKey(u.ID, key.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteAPIKey err = %v", err)
	}
}

func TestAssetsDedupFTSAndQuery(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "assets@example.com")
	created := time.Date(2024, 3, 5, 10, 0, 0, 0, time.UTC)
	beach := mustAsset(t, s, u.ID, "beach.jpg", created, "sha1-beach")
	if beach.ID == "" || beach.UpdateID == "" {
		t.Fatal("UpsertAsset must assign ids")
	}

	got, err := s.GetAsset(beach.ID)
	if err != nil {
		t.Fatalf("GetAsset: %v", err)
	}
	if got.Exif == nil || got.Exif.City != "Berlin" || got.Exif.Make != "Canon" {
		t.Fatalf("exif = %+v", got.Exif)
	}
	if got.OriginalFileName != "beach.jpg" || got.Visibility != "timeline" {
		t.Fatalf("asset = %+v", got)
	}
	if _, err := s.GetAsset("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetAsset missing err = %v", err)
	}

	byChecksum, err := s.GetAssetByChecksum(u.ID, "sha1-beach")
	if err != nil || byChecksum.ID != beach.ID {
		t.Fatalf("GetAssetByChecksum = %v, %v", byChecksum, err)
	}
	if _, err := s.GetAssetByChecksum(u.ID, "sha1-unknown"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown checksum err = %v", err)
	}
	byPath, err := s.GetAssetByPath(beach.OriginalPath)
	if err != nil || byPath.ID != beach.ID {
		t.Fatalf("GetAssetByPath = %v, %v", byPath, err)
	}
	if _, err := s.GetAssetByPath(""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty path err = %v", err)
	}
	deviceIDs, err := s.GetDeviceAssetIDs(u.ID, "device-1")
	if err != nil || len(deviceIDs) != 1 || deviceIDs[0] != beach.ID {
		t.Fatalf("GetDeviceAssetIDs = %v, %v", deviceIDs, err)
	}
	bulk, err := s.BulkCheckChecksums(u.ID, []string{"sha1-beach", "sha1-unknown"})
	if err != nil || bulk["sha1-beach"] != beach.ID {
		t.Fatalf("BulkCheckChecksums = %v, %v", bulk, err)
	}
	if _, ok := bulk["sha1-unknown"]; ok {
		t.Fatalf("unknown checksum must be absent: %v", bulk)
	}

	mountain := mustAsset(t, s, u.ID, "mountain.jpg", created.AddDate(0, 0, 1), "sha1-mountain")
	mountain.Exif = &AssetExif{
		Description: "alpine ridge",
		City:        "Zermatt",
		Country:     "Switzerland",
		Make:        "Nikon",
		Model:       "Z8",
	}
	if err := s.UpsertAsset(mountain); err != nil {
		t.Fatalf("re-upsert exif: %v", err)
	}

	page, total, err := s.QueryAssets(AssetFilter{OwnerID: u.ID, Query: "beach"})
	if err != nil || total != 1 || len(page) != 1 || page[0].ID != beach.ID {
		t.Fatalf("fts filename search = %d/%d, %v", len(page), total, err)
	}
	page, total, err = s.QueryAssets(AssetFilter{OwnerID: u.ID, Query: "Zermatt"})
	if err != nil || total != 1 || page[0].ID != mountain.ID {
		t.Fatalf("fts city search = %d/%d, %v", len(page), total, err)
	}
	page, total, err = s.QueryAssets(AssetFilter{OwnerID: u.ID, Query: "alpine"})
	if err != nil || total != 1 || page[0].ID != mountain.ID {
		t.Fatalf("fts description search = %d/%d, %v", len(page), total, err)
	}
	if _, total, err = s.QueryAssets(AssetFilter{OwnerID: u.ID, Query: "nothing-matches"}); err != nil || total != 0 {
		t.Fatalf("fts miss = %d, %v", total, err)
	}
	if _, total, err = s.QueryAssets(AssetFilter{OwnerID: u.ID, IsFavorite: ptrBool(true)}); err != nil || total != 0 {
		t.Fatalf("favorite filter = %d, %v", total, err)
	}
	if _, total, err = s.QueryAssets(AssetFilter{OwnerID: u.ID, Type: "VIDEO"}); err != nil || total != 0 {
		t.Fatalf("type filter = %d, %v", total, err)
	}
	page, total, err = s.QueryAssets(AssetFilter{OwnerID: u.ID, Size: 1, Page: 1, Order: "asc"})
	if err != nil || total != 2 || len(page) != 1 || page[0].ID != beach.ID {
		t.Fatalf("paginated asc = %d/%d, %v", len(page), total, err)
	}
	page, _, err = s.QueryAssets(AssetFilter{OwnerID: u.ID, Size: 1, Page: 2, Order: "asc"})
	if err != nil || len(page) != 1 || page[0].ID != mountain.ID {
		t.Fatalf("page 2 = %v, %v", page, err)
	}
	page, _, err = s.QueryAssets(AssetFilter{OwnerID: u.ID, Query: "Zermatt", City: "Zermatt"})
	if err != nil || len(page) != 1 {
		t.Fatalf("direct city filter = %v, %v", page, err)
	}
}

func TestTimelineBuckets(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "time@example.com")
	mustAsset(t, s, u.ID, "jan-a.jpg", time.Date(2024, 1, 10, 9, 0, 0, 0, time.UTC), "c-jan-a")
	mustAsset(t, s, u.ID, "jan-b.jpg", time.Date(2024, 1, 20, 9, 0, 0, 0, time.UTC), "c-jan-b")
	feb := mustAsset(t, s, u.ID, "feb.jpg", time.Date(2024, 2, 2, 9, 0, 0, 0, time.UTC), "c-feb")

	buckets, err := s.GetTimeBuckets(u.ID, "", nil, ptrBool(false), "timeline", "desc")
	if err != nil {
		t.Fatalf("GetTimeBuckets: %v", err)
	}
	if len(buckets) != 2 {
		t.Fatalf("buckets = %+v", buckets)
	}
	if buckets[0].TimeBucket != "2024-02-01T00:00:00.000Z" || buckets[0].Count != 1 {
		t.Fatalf("newest bucket = %+v", buckets[0])
	}
	if buckets[1].TimeBucket != "2024-01-01T00:00:00.000Z" || buckets[1].Count != 2 {
		t.Fatalf("oldest bucket = %+v", buckets[1])
	}

	assets, err := s.GetTimeBucketAssets(u.ID, "2024-02-01T00:00:00.000Z", "", nil, ptrBool(false), "timeline", "desc")
	if err != nil || len(assets) != 1 || assets[0].ID != feb.ID {
		t.Fatalf("GetTimeBucketAssets = %v, %v", assets, err)
	}
	assets, err = s.GetTimeBucketAssets(u.ID, "2024-01", "", nil, ptrBool(false), "timeline", "asc")
	if err != nil || len(assets) != 2 {
		t.Fatalf("short bucket form = %v, %v", assets, err)
	}
	if _, err := s.GetTimeBucketAssets(u.ID, "", "", nil, nil, "", "desc"); err == nil {
		t.Fatal("empty bucket must error")
	}
}

func TestUpdateAssetFields(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "edit@example.com")
	other := mustUser(t, s, "other@example.com")
	a := mustAsset(t, s, u.ID, "edit.jpg", time.Date(2024, 4, 1, 0, 0, 0, 0, time.UTC), "c-edit")
	originalUpdate := a.UpdateID
	taken := time.Date(2019, 7, 4, 12, 30, 0, 0, time.UTC)

	updated, err := s.UpdateAssetFields(u.ID, a.ID, ptrBool(true), ptrString("archive"),
		ptrString("sunset over the city"), ptrFloat(52.52), ptrFloat(13.405),
		ptrInt(5), ptrTime(taken))
	if err != nil {
		t.Fatalf("UpdateAssetFields: %v", err)
	}
	if !updated.IsFavorite || updated.Visibility != "archive" {
		t.Fatalf("asset fields = %+v", updated)
	}
	if updated.UpdateID == originalUpdate {
		t.Fatal("updateId must change")
	}
	if updated.Exif == nil || updated.Exif.Description != "sunset over the city" ||
		updated.Exif.Rating == nil || *updated.Exif.Rating != 5 ||
		updated.Exif.Latitude == nil || *updated.Exif.Latitude != 52.52 ||
		updated.Exif.DateTimeOriginal == nil || !updated.Exif.DateTimeOriginal.Equal(taken) {
		t.Fatalf("exif fields = %+v", updated.Exif)
	}
	found, total, err := s.QueryAssets(AssetFilter{OwnerID: u.ID, Query: "sunset"})
	if err != nil || total != 1 || found[0].ID != a.ID {
		t.Fatalf("description reindex = %d/%d, %v", len(found), total, err)
	}
	if _, err := s.UpdateAssetFields(other.ID, a.ID, ptrBool(true), nil, nil, nil, nil, nil, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign owner update err = %v", err)
	}
	if _, err := s.UpdateAssetFields(u.ID, "missing", ptrBool(true), nil, nil, nil, nil, nil, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing asset update err = %v", err)
	}
}

func TestTrashRestoreHardDelete(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "trash@example.com")
	a := mustAsset(t, s, u.ID, "trash.jpg", time.Date(2024, 5, 1, 0, 0, 0, 0, time.UTC), "c-trash")

	if err := s.TrashAssets(u.ID, []string{a.ID}); err != nil {
		t.Fatalf("TrashAssets: %v", err)
	}
	trashed, err := s.GetAsset(a.ID)
	if err != nil || trashed.DeletedAt == nil {
		t.Fatalf("trashed asset = %v, %v", trashed, err)
	}
	if _, total, err := s.QueryAssets(AssetFilter{OwnerID: u.ID, IsTrashed: ptrBool(false)}); err != nil || total != 0 {
		t.Fatalf("live assets = %d, %v", total, err)
	}
	if _, total, err := s.QueryAssets(AssetFilter{OwnerID: u.ID, IsTrashed: ptrBool(true)}); err != nil || total != 1 {
		t.Fatalf("trashed count = %d, %v", total, err)
	}
	if err := s.RestoreAssets(u.ID, []string{a.ID}); err != nil {
		t.Fatalf("RestoreAssets: %v", err)
	}
	restored, err := s.GetAsset(a.ID)
	if err != nil || restored.DeletedAt != nil {
		t.Fatalf("restored asset = %v, %v", restored, err)
	}

	paths, err := s.HardDeleteAssets(u.ID, []string{a.ID})
	if err != nil {
		t.Fatalf("HardDeleteAssets: %v", err)
	}
	if len(paths) != 1 || paths[0] != a.OriginalPath {
		t.Fatalf("deleted paths = %v", paths)
	}
	if _, err := s.GetAsset(a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("hard deleted asset still present: %v", err)
	}
	if _, total, err := s.QueryAssets(AssetFilter{OwnerID: u.ID, Query: "trash"}); err != nil || total != 0 {
		t.Fatalf("fts row survived hard delete: %d, %v", total, err)
	}
	tombstones, err := s.ListSyncDeletesAfter(u.ID, "AssetDeleteV1", "")
	if err != nil || len(tombstones) != 1 || tombstones[0].EntityID != a.ID {
		t.Fatalf("asset tombstones = %+v, %v", tombstones, err)
	}
}

func TestAlbumsAndTombstones(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "owner@example.com")
	viewer := mustUser(t, s, "viewer@example.com")
	a1 := mustAsset(t, s, owner.ID, "alb1.jpg", time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC), "c-alb1")
	a2 := mustAsset(t, s, owner.ID, "alb2.jpg", time.Date(2024, 6, 2, 0, 0, 0, 0, time.UTC), "c-alb2")
	a3 := mustAsset(t, s, owner.ID, "alb3.jpg", time.Date(2024, 6, 3, 0, 0, 0, 0, time.UTC), "c-alb3")

	al, err := s.CreateAlbum(owner.ID, "Trip", "summer", []string{a1.ID, a2.ID})
	if err != nil {
		t.Fatalf("CreateAlbum: %v", err)
	}
	if al.AssetCount != 2 || al.ThumbnailAssetID == nil || *al.ThumbnailAssetID != a1.ID {
		t.Fatalf("created album = %+v", al)
	}
	got, assets, members, err := s.GetAlbum(al.ID, true)
	if err != nil {
		t.Fatalf("GetAlbum: %v", err)
	}
	if got.Name != "Trip" || len(assets) != 2 || len(members) != 1 || members[0].Role != "owner" {
		t.Fatalf("album = %+v assets=%d members=%+v", got, len(assets), members)
	}
	if albums, err := s.ListAlbums(viewer.ID); err != nil || len(albums) != 0 {
		t.Fatalf("viewer albums before share = %d, %v", len(albums), err)
	}
	if err := s.AddAlbumUsers(al.ID, []AlbumUser{{UserID: viewer.ID, Role: "viewer"}}); err != nil {
		t.Fatalf("AddAlbumUsers: %v", err)
	}
	if albums, err := s.ListAlbums(viewer.ID); err != nil || len(albums) != 1 {
		t.Fatalf("viewer albums after share = %d, %v", len(albums), err)
	}

	added, err := s.AddAssetsToAlbum(al.ID, []string{a1.ID, a3.ID})
	if err != nil || len(added) != 1 || added[0] != a3.ID {
		t.Fatalf("AddAssetsToAlbum = %v, %v", added, err)
	}
	if err := s.RemoveAssetsFromAlbum(al.ID, []string{a2.ID}); err != nil {
		t.Fatalf("RemoveAssetsFromAlbum: %v", err)
	}
	if _, assets, _, err := s.GetAlbum(al.ID, true); err != nil || len(assets) != 2 {
		t.Fatalf("album assets after remove = %d, %v", len(assets), err)
	}
	tombstones, err := s.ListSyncDeletesAfter(owner.ID, "AlbumToAssetDeleteV1", "")
	if err != nil || len(tombstones) != 1 ||
		tombstones[0].EntityID != a2.ID || tombstones[0].ParentID != al.ID {
		t.Fatalf("album asset tombstones = %+v, %v", tombstones, err)
	}

	renamed, err := s.UpdateAlbum(owner.ID, al.ID, ptrString("Trip 2024"), nil, nil, ptrString("asc"), ptrBool(false))
	if err != nil {
		t.Fatalf("UpdateAlbum: %v", err)
	}
	if renamed.Name != "Trip 2024" || renamed.Order != "asc" || renamed.IsActivityEnabled {
		t.Fatalf("renamed album = %+v", renamed)
	}
	if _, err := s.UpdateAlbum(viewer.ID, al.ID, ptrString("Hijack"), nil, nil, nil, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("non-owner update err = %v", err)
	}

	if err := s.RemoveAlbumUser(al.ID, viewer.ID); err != nil {
		t.Fatalf("RemoveAlbumUser: %v", err)
	}
	if _, _, members, err := s.GetAlbum(al.ID, false); err != nil || len(members) != 1 {
		t.Fatalf("members after removal = %+v, %v", members, err)
	}
	if err := s.RemoveAlbumUser(al.ID, owner.ID); err == nil {
		t.Fatal("removing the owner must fail")
	}

	if err := s.DeleteAlbum(owner.ID, al.ID); err != nil {
		t.Fatalf("DeleteAlbum: %v", err)
	}
	if albums, err := s.ListAlbums(owner.ID); err != nil || len(albums) != 0 {
		t.Fatalf("albums after delete = %d, %v", len(albums), err)
	}
	albumTombstones, err := s.ListSyncDeletesAfter(owner.ID, "AlbumDeleteV1", "")
	if err != nil || len(albumTombstones) != 1 || albumTombstones[0].EntityID != al.ID {
		t.Fatalf("album tombstones = %+v, %v", albumTombstones, err)
	}
	if err := s.DeleteAlbum(owner.ID, al.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteAlbum err = %v", err)
	}
}

func TestPeopleAndFaces(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "people@example.com")
	a := mustAsset(t, s, u.ID, "face.jpg", time.Date(2024, 7, 1, 0, 0, 0, 0, time.UTC), "c-face")

	p := &Person{OwnerID: u.ID, Name: "Grandma"}
	if err := s.UpsertPerson(p); err != nil {
		t.Fatalf("UpsertPerson: %v", err)
	}
	if p.ID == "" {
		t.Fatal("person id not assigned")
	}
	face := &AssetFace{
		AssetID:       a.ID,
		PersonID:      &p.ID,
		OwnerID:       u.ID,
		ImageWidth:    4000,
		ImageHeight:   3000,
		BoundingBoxX1: 10,
		BoundingBoxY1: 20,
		BoundingBoxX2: 200,
		BoundingBoxY2: 240,
		SourceType:    "machine-learning",
		IsVisible:     true,
	}
	if err := s.UpsertAssetFace(face); err != nil {
		t.Fatalf("UpsertAssetFace: %v", err)
	}
	people, err := s.ListPeople(u.ID, false)
	if err != nil || len(people) != 1 || people[0].Name != "Grandma" {
		t.Fatalf("ListPeople = %+v, %v", people, err)
	}
	personAssets, err := s.GetPersonAssets(u.ID, p.ID)
	if err != nil || len(personAssets) != 1 || personAssets[0].ID != a.ID {
		t.Fatalf("GetPersonAssets = %v, %v", personAssets, err)
	}

	hidden, err := s.UpdatePerson(u.ID, p.ID, ptrString("Nana"), ptrBool(true), ptrBool(true))
	if err != nil || hidden.Name != "Nana" || !hidden.IsHidden || !hidden.IsFavorite {
		t.Fatalf("UpdatePerson = %+v, %v", hidden, err)
	}
	if visible, err := s.ListPeople(u.ID, false); err != nil || len(visible) != 0 {
		t.Fatalf("hidden person leaked: %d, %v", len(visible), err)
	}
	if all, err := s.ListPeople(u.ID, true); err != nil || len(all) != 1 {
		t.Fatalf("withHidden = %d, %v", len(all), err)
	}
	if _, err := s.GetPerson(u.ID, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetPerson missing err = %v", err)
	}
}

func TestSharedLinks(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "share@example.com")
	a1 := mustAsset(t, s, u.ID, "s1.jpg", time.Date(2024, 8, 1, 0, 0, 0, 0, time.UTC), "c-s1")
	a2 := mustAsset(t, s, u.ID, "s2.jpg", time.Date(2024, 8, 2, 0, 0, 0, 0, time.UTC), "c-s2")

	sl := &SharedLink{UserID: u.ID, Type: "INDIVIDUAL", Description: "two pics",
		AllowDownload: true, ShowMetadata: true, AssetIDs: []string{a1.ID, a2.ID}}
	if err := s.CreateSharedLink(sl); err != nil {
		t.Fatalf("CreateSharedLink: %v", err)
	}
	if sl.ID == "" || sl.Key == "" {
		t.Fatal("shared link ids not assigned")
	}
	byKey, err := s.GetSharedLinkByKey(sl.Key)
	if err != nil {
		t.Fatalf("GetSharedLinkByKey: %v", err)
	}
	if len(byKey.AssetIDs) != 2 || !byKey.AllowDownload || !byKey.ShowMetadata {
		t.Fatalf("shared link = %+v", byKey)
	}
	byID, err := s.GetSharedLinkByID(sl.ID)
	if err != nil || byID.Key != sl.Key {
		t.Fatalf("GetSharedLinkByID = %+v, %v", byID, err)
	}
	links, err := s.ListSharedLinks(u.ID)
	if err != nil || len(links) != 1 || len(links[0].AssetIDs) != 2 {
		t.Fatalf("ListSharedLinks = %+v, %v", links, err)
	}
	if _, err := s.GetSharedLinkByKey("bogus"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bogus key err = %v", err)
	}
	if err := s.DeleteSharedLink(u.ID, sl.ID); err != nil {
		t.Fatalf("DeleteSharedLink: %v", err)
	}
	if _, err := s.GetSharedLinkByID(sl.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted link still present: %v", err)
	}
	if err := s.DeleteSharedLink(u.ID, sl.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second DeleteSharedLink err = %v", err)
	}
}

func TestSyncCheckpointsAndDeltas(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "sync@example.com")
	peer := mustUser(t, s, "peer@example.com")
	old := mustAsset(t, s, u.ID, "old.jpg", time.Date(2023, 3, 5, 8, 0, 0, 0, time.UTC), "c-old")
	// UUIDv7 cursors are millisecond based; keep the two writes in distinct ms.
	time.Sleep(3 * time.Millisecond)
	newer := mustAsset(t, s, u.ID, "new.jpg", time.Date(2024, 9, 5, 8, 0, 0, 0, time.UTC), "c-new")
	memorial := mustAsset(t, s, peer.ID, "memo.jpg", time.Date(2022, 3, 5, 8, 0, 0, 0, time.UTC), "c-memo")

	al, err := s.CreateAlbum(u.ID, "Sync", "", []string{old.ID})
	if err != nil {
		t.Fatalf("CreateAlbum: %v", err)
	}
	p := &Person{OwnerID: u.ID, Name: "Sync Person"}
	if err := s.UpsertPerson(p); err != nil {
		t.Fatalf("UpsertPerson: %v", err)
	}
	if err := s.UpsertAssetFace(&AssetFace{AssetID: old.ID, PersonID: &p.ID,
		OwnerID: u.ID, ImageWidth: 100, ImageHeight: 100, IsVisible: true}); err != nil {
		t.Fatalf("UpsertAssetFace: %v", err)
	}

	raw, sess, err := s.CreateSession(u.ID, "iOS", "17", "1.0")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	_ = raw
	acks := []string{"AssetsV2|" + old.UpdateID, "AlbumsV1|" + al.UpdateID}
	if err := s.SetSyncAcks(sess.ID, acks); err != nil {
		t.Fatalf("SetSyncAcks: %v", err)
	}
	checkpoints, err := s.GetSyncCheckpoints(sess.ID)
	if err != nil || len(checkpoints) != 2 {
		t.Fatalf("GetSyncCheckpoints = %+v, %v", checkpoints, err)
	}
	if err := s.SetSyncAcks(sess.ID, []string{"AssetsV2|" + newer.UpdateID}); err != nil {
		t.Fatalf("SetSyncAcks update: %v", err)
	}
	checkpoints, _ = s.GetSyncCheckpoints(sess.ID)
	if len(checkpoints) != 2 {
		t.Fatalf("ack upsert created duplicates: %+v", checkpoints)
	}
	if err := s.SetSyncAcks(sess.ID, []string{"malformed"}); err == nil {
		t.Fatal("malformed ack must error")
	}
	if err := s.DeleteSyncAcks(sess.ID, []string{"AlbumsV1"}); err != nil {
		t.Fatalf("DeleteSyncAcks: %v", err)
	}
	if checkpoints, _ = s.GetSyncCheckpoints(sess.ID); len(checkpoints) != 1 {
		t.Fatalf("DeleteSyncAcks left %d", len(checkpoints))
	}
	if err := s.DeleteSyncAcks(sess.ID, nil); err != nil {
		t.Fatalf("DeleteSyncAcks all: %v", err)
	}
	if checkpoints, _ = s.GetSyncCheckpoints(sess.ID); len(checkpoints) != 0 {
		t.Fatalf("DeleteSyncAcks all left %d", len(checkpoints))
	}

	users, err := s.ListUsersAfter("")
	if err != nil || len(users) != 2 {
		t.Fatalf("ListUsersAfter = %d, %v", len(users), err)
	}
	if users, err = s.ListUsersAfter("ffffffff-ffff-7fff-8fff-ffffffffffff"); err != nil || len(users) != 0 {
		t.Fatalf("ListUsersAfter cursor = %d, %v", len(users), err)
	}
	assets, err := s.ListAssetsAfter(u.ID, "", -1)
	if err != nil || len(assets) != 2 {
		t.Fatalf("ListAssetsAfter = %d, %v", len(assets), err)
	}
	// UpdateID is UUIDv7: the freshly created asset sorts last.
	assets, err = s.ListAssetsAfter(u.ID, old.UpdateID, -1)
	if err != nil || len(assets) != 1 || assets[0].ID != newer.ID {
		t.Fatalf("ListAssetsAfter cursor = %+v, %v", assets, err)
	}
	exifs, err := s.ListAssetExifsAfter(u.ID, "", -1)
	if err != nil || len(exifs) != 2 {
		t.Fatalf("ListAssetExifsAfter = %d, %v", len(exifs), err)
	}
	albums, err := s.ListAlbumsAfter(u.ID, "")
	if err != nil || len(albums) != 1 {
		t.Fatalf("ListAlbumsAfter = %d, %v", len(albums), err)
	}
	albumUsers, err := s.ListAlbumUsersAfter(u.ID, "")
	if err != nil || len(albumUsers) != 1 {
		t.Fatalf("ListAlbumUsersAfter = %d, %v", len(albumUsers), err)
	}
	albumAssets, err := s.ListAlbumAssetsAfter(u.ID, "", 10)
	if err != nil || len(albumAssets) != 1 || albumAssets[0].AssetID != old.ID {
		t.Fatalf("ListAlbumAssetsAfter = %+v, %v", albumAssets, err)
	}
	people, err := s.ListPeopleAfter(u.ID, "")
	if err != nil || len(people) != 1 {
		t.Fatalf("ListPeopleAfter = %d, %v", len(people), err)
	}
	faces, err := s.ListAssetFacesAfter(u.ID, "", 10)
	if err != nil || len(faces) != 1 {
		t.Fatalf("ListAssetFacesAfter = %d, %v", len(faces), err)
	}
	if deletes, err := s.ListSyncDeletesAfter(u.ID, "", ""); err != nil || len(deletes) != 0 {
		t.Fatalf("ListSyncDeletesAfter = %+v, %v", deletes, err)
	}

	memories, err := s.ListMemoriesOnThisDay(peer.ID, 3, 5)
	if err != nil || len(memories) != 1 || memories[0].ID != memorial.ID {
		t.Fatalf("ListMemoriesOnThisDay = %v, %v", memories, err)
	}
	if memories, err := s.ListMemoriesOnThisDay(peer.ID, 3, 6); err != nil || len(memories) != 0 {
		t.Fatalf("wrong day memories = %d, %v", len(memories), err)
	}
}

func TestStatsAndUsage(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "stats@example.com")
	image := mustAsset(t, s, u.ID, "stats.jpg", time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC), "c-stats")
	video := &Asset{
		OwnerID:       u.ID,
		Type:          "VIDEO",
		OriginalPath:  "immich/library/clip.mp4",
		Checksum:      "c-video",
		FileCreatedAt: time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC),
		SizeBytes:     2048,
	}
	if err := s.UpsertAsset(video); err != nil {
		t.Fatalf("UpsertAsset video: %v", err)
	}
	stats, err := s.GetStats(u.ID)
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	if stats.Photos != 1 || stats.Videos != 1 || stats.PhotoBytes != 1024 ||
		stats.VideoBytes != 2048 || stats.UsageBytes != 3072 || stats.Users != 1 {
		t.Fatalf("stats = %+v", stats)
	}
	photos, videos, photoBytes, videoBytes, err := s.GetUserUsage(u.ID)
	if err != nil || photos != 1 || videos != 1 || photoBytes != 1024 || videoBytes != 2048 {
		t.Fatalf("usage = %d/%d/%d/%d, %v", photos, videos, photoBytes, videoBytes, err)
	}
	if err := s.TrashAssets(u.ID, []string{image.ID}); err != nil {
		t.Fatalf("TrashAssets: %v", err)
	}
	photos, _, photoBytes, _, err = s.GetUserUsage(u.ID)
	if err != nil || photos != 0 || photoBytes != 0 {
		t.Fatalf("usage after trash = %d/%d, %v", photos, photoBytes, err)
	}
}

func TestSnapshotGzipBytes(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "snap@example.com")
	mustAsset(t, s, u.ID, "snap.jpg", time.Date(2024, 2, 2, 0, 0, 0, 0, time.UTC), "c-snap")

	gz, err := s.SnapshotGzipBytes()
	if err != nil {
		t.Fatalf("SnapshotGzipBytes: %v", err)
	}
	if len(gz) == 0 {
		t.Fatal("empty snapshot")
	}
	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	data, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	if err := zr.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	if !bytes.HasPrefix(data, []byte("SQLite format 3\x00")) {
		t.Fatalf("snapshot is not a SQLite database: %q", data[:16])
	}
	snapPath := filepath.Join(t.TempDir(), "snapshot.db")
	if err := os.WriteFile(snapPath, data, 0o600); err != nil {
		t.Fatalf("write snapshot: %v", err)
	}
	snapshot, err := Open(snapPath)
	if err != nil {
		t.Fatalf("open snapshot: %v", err)
	}
	defer snapshot.Close()
	if n, err := snapshot.CountUsers(); err != nil || n != 1 {
		t.Fatalf("snapshot users = %d, %v", n, err)
	}
	assets, total, err := snapshot.QueryAssets(AssetFilter{OwnerID: u.ID})
	if err != nil || total != 1 || assets[0].OriginalFileName != "snap.jpg" {
		t.Fatalf("snapshot assets = %d, %v", total, err)
	}
}

// TestSnapshotGzipToStreams: a backup of the live library is 590 MB of database,
// so the snapshot must leave the store through the writer the caller supplies
// instead of being assembled in memory first. The gzip stream has to be complete
// and reusable as a database, and a write failure has to surface.
func TestSnapshotGzipToStreams(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "snap-stream@example.com")
	mustAsset(t, s, u.ID, "stream.jpg", time.Date(2024, 3, 3, 0, 0, 0, 0, time.UTC), "c-stream")

	var buf bytes.Buffer
	if err := s.SnapshotGzipTo(&buf); err != nil {
		t.Fatalf("SnapshotGzipTo: %v", err)
	}
	if buf.Len() == 0 {
		t.Fatal("empty snapshot stream")
	}
	zr, err := gzip.NewReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	data, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("gunzip: %v", err)
	}
	if err := zr.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	if !bytes.HasPrefix(data, []byte("SQLite format 3\x00")) {
		t.Fatalf("streamed snapshot is not a SQLite database: %q", data[:16])
	}

	// A writer that fails immediately must fail the backup instead of being
	// retried into a bigger buffer.
	if err := s.SnapshotGzipTo(failingWriter{}); err == nil {
		t.Fatal("SnapshotGzipTo accepted a failing writer")
	}
}

// failingWriter rejects every write, standing in for a full disk or a closed
// upload stream.
type failingWriter struct{}

func (failingWriter) Write(p []byte) (int, error) {
	return 0, errors.New("write refused")
}

func TestMonthCountsTrackAssetMutations(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "months@example.com")

	jan := mustAsset(t, s, u.ID, "jan.jpg", time.Date(2024, 1, 5, 0, 0, 0, 0, time.UTC), "c-jan")
	feb := mustAsset(t, s, u.ID, "feb.jpg", time.Date(2024, 2, 5, 0, 0, 0, 0, time.UTC), "c-feb")
	locked := mustAsset(t, s, u.ID, "locked.jpg", time.Date(2024, 1, 9, 0, 0, 0, 0, time.UTC), "c-locked")
	if _, err := s.UpdateAssetFields(u.ID, locked.ID, nil, ptrString("locked"), nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("set locked visibility: %v", err)
	}

	check := func(stage string) {
		t.Helper()
		for _, tc := range []struct {
			visibility string
			trashed    bool
		}{
			{"timeline", false},
			{"timeline", true},
			{"locked", false},
		} {
			want := rawMonthCounts(t, s, u.ID, tc.visibility, tc.trashed)
			trashed := tc.trashed
			got, err := s.GetTimeBuckets(u.ID, "", nil, &trashed, tc.visibility, "desc")
			if err != nil {
				t.Fatalf("%s: GetTimeBuckets: %v", stage, err)
			}
			if len(got) != len(want) {
				t.Fatalf("%s: %s trashed=%v got %d buckets, want %d", stage, tc.visibility, tc.trashed, len(got), len(want))
			}
			for i, b := range got {
				month := strings.TrimSuffix(b.TimeBucket, "-01T00:00:00.000Z")
				if want[month] != b.Count {
					t.Fatalf("%s: %s trashed=%v month %s count %d, want %d",
						stage, tc.visibility, tc.trashed, month, b.Count, want[month])
				}
				if i > 0 && got[i-1].TimeBucket <= b.TimeBucket {
					t.Fatalf("%s: buckets not descending: %q then %q", stage, got[i-1].TimeBucket, b.TimeBucket)
				}
			}
		}
	}

	check("inserts")

	// Moving an asset to another month must move its count.
	moved := *jan
	moved.FileCreatedAt = time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)
	moved.Exif = nil
	if err := s.UpsertAsset(&moved); err != nil {
		t.Fatalf("move january asset: %v", err)
	}
	check("month-move")

	if err := s.TrashAssets(u.ID, []string{feb.ID}); err != nil {
		t.Fatalf("trash: %v", err)
	}
	check("trash")
	if err := s.RestoreAssets(u.ID, []string{feb.ID}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	check("restore")

	if _, err := s.UpdateAssetFields(u.ID, locked.ID, nil, ptrString("timeline"), nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	check("visibility")

	if _, err := s.HardDeleteAssets(u.ID, []string{jan.ID}); err != nil {
		t.Fatalf("hard delete: %v", err)
	}
	check("delete")
}

// rawMonthCounts computes the expected monthly buckets directly from assets,
// bypassing the aggregate table.
func rawMonthCounts(t *testing.T, s *Store, ownerID, visibility string, trashed bool) map[string]int {
	t.Helper()
	clause := "deleted_at IS NULL"
	if trashed {
		clause = "deleted_at IS NOT NULL"
	}
	rows, err := s.db.Query(`SELECT substr(file_created_at, 1, 7), COUNT(*) FROM assets
		WHERE owner_id = ? AND visibility = ? AND `+clause+` GROUP BY 1`, ownerID, visibility)
	if err != nil {
		t.Fatalf("raw counts: %v", err)
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var (
			month string
			count int
		)
		if err := rows.Scan(&month, &count); err != nil {
			t.Fatalf("raw counts scan: %v", err)
		}
		out[month] = count
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("raw counts rows: %v", err)
	}
	return out
}

func TestPathSizesInDirDirectChildrenOnly(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "paths@example.com")
	a := mustAsset(t, s, u.ID, "dir/a.jpg", time.Date(2024, 5, 1, 0, 0, 0, 0, time.UTC), "c-a")
	mustAsset(t, s, u.ID, "dir/b.jpg", time.Date(2024, 5, 2, 0, 0, 0, 0, time.UTC), "c-b")
	mustAsset(t, s, u.ID, "dir/sub/c.jpg", time.Date(2024, 5, 3, 0, 0, 0, 0, time.UTC), "c-sub")
	mustAsset(t, s, u.ID, "other/d.jpg", time.Date(2024, 5, 4, 0, 0, 0, 0, time.UTC), "c-other")

	sizes, err := s.PathSizesInDir("immich/library/dir")
	if err != nil {
		t.Fatalf("PathSizesInDir: %v", err)
	}
	if len(sizes) != 2 {
		t.Fatalf("sizes = %v, want only the two direct children", sizes)
	}
	if got := sizes[a.OriginalPath]; got != a.SizeBytes {
		t.Fatalf("size for %q = %d, want %d", a.OriginalPath, got, a.SizeBytes)
	}
	if _, ok := sizes["immich/library/dir/sub/c.jpg"]; ok {
		t.Fatal("subtree asset leaked into the direct-children result")
	}
	if empty, err := s.PathSizesInDir("immich/library/absent"); err != nil || len(empty) != 0 {
		t.Fatalf("absent dir = %v, %v", empty, err)
	}

	meta, err := s.GetPathMeta(a.OriginalPath)
	if err != nil {
		t.Fatalf("GetPathMeta: %v", err)
	}
	if meta.ID != a.ID || meta.SizeBytes != a.SizeBytes {
		t.Fatalf("meta = %+v, want id %s size %d", meta, a.ID, a.SizeBytes)
	}
	if _, err := s.GetPathMeta("immich/library/missing.jpg"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing meta error = %v, want ErrNotFound", err)
	}
}

func TestBoundedReadPoolKeepsReadsOffTheWriter(t *testing.T) {
	s := newTestStore(t)
	if got := s.db.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("writer MaxOpenConnections = %d; want 1", got)
	}
	if s.reader() == s.db {
		t.Fatal("reader pool shares the writer handle on a file database")
	}
	if got := s.reader().Stats().MaxOpenConnections; got != readPoolSize {
		t.Fatalf("reader MaxOpenConnections = %d; want %d", got, readPoolSize)
	}
	u := mustUser(t, s, "deadlock@example.com")
	for i := 0; i < 20; i++ {
		mustAsset(t, s, u.ID, "dl-"+string(rune('a'+i))+".jpg",
			time.Date(2024, 1, 1+i, 0, 0, 0, 0, time.UTC), "c-dl-"+string(rune('a'+i)))
	}

	// Hold the writer's only connection, the way a long write or an open
	// writer cursor does, and prove reads still flow through the pool.
	held, err := s.db.Query(`SELECT id FROM assets`)
	if err != nil {
		t.Fatalf("hold writer: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		for i := 0; i < 5; i++ {
			if _, _, err := s.QueryAssets(AssetFilter{OwnerID: u.ID, Query: "dl", Size: 10}); err != nil {
				done <- err
				return
			}
			if _, err := s.PathSizesInDir("immich/library"); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			held.Close()
			t.Fatalf("read through the pool: %v", err)
		}
	case <-time.After(10 * time.Second):
		held.Close()
		t.Fatal("reads waited on the writer connection held by an open cursor")
	}
	if err := held.Close(); err != nil {
		t.Fatalf("release writer: %v", err)
	}

	// The writer is usable again now that its cursor is drained and closed.
	rows, err := s.db.Query(`SELECT id FROM assets`)
	if err != nil {
		t.Fatalf("raw query: %v", err)
	}
	n := 0
	for rows.Next() {
		n++
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("raw rows: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("rows.Close: %v", err)
	}
	if n != 20 {
		t.Fatalf("raw row count = %d; want 20", n)
	}
	if _, err := s.GetUserByID(u.ID); err != nil {
		t.Fatalf("GetUserByID after release: %v", err)
	}
}

func TestNotFoundOnEmptyDatabase(t *testing.T) {
	s := newTestStore(t)
	if _, err := s.GetUserByID("x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetUserByID err = %v", err)
	}
	if _, err := s.GetAsset("x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetAsset err = %v", err)
	}
	if _, _, _, err := s.GetAlbum("x", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetAlbum err = %v", err)
	}
	if _, err := s.GetPerson("x", "y"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetPerson err = %v", err)
	}
	if _, err := s.GetSharedLinkByID("x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetSharedLinkByID err = %v", err)
	}
	if _, err := s.GetMeta("x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetMeta err = %v", err)
	}
	if users, err := s.ListUsers(); err != nil || len(users) != 0 {
		t.Fatalf("ListUsers = %v, %v", users, err)
	}
	if deletes, err := s.ListSyncDeletesAfter("", "", ""); err != nil || len(deletes) != 0 {
		t.Fatalf("ListSyncDeletesAfter = %v, %v", deletes, err)
	}
}

// TestMigrateAddsLockedFolderColumns pins the idempotent ALTER TABLE path used
// for databases created before the locked-folder columns existed.
func TestMigrateAddsLockedFolderColumns(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()

	// Fresh schema already carries the columns.
	for _, tc := range []struct{ table, column string }{
		{"users", "pin_code_hash"},
		{"sessions", "is_elevated"},
	} {
		if err := s.ensureColumn(tc.table, tc.column, "TEXT"); err != nil {
			t.Fatalf("ensureColumn existing %s.%s: %v", tc.table, tc.column, err)
		}
	}

	// A legacy table without the column gets it added, and re-running is a no-op.
	if _, err := s.db.Exec(`CREATE TABLE legacy_thing (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if err := s.ensureColumn("legacy_thing", "pin_code_hash", "TEXT"); err != nil {
		t.Fatalf("ensureColumn add: %v", err)
	}
	if err := s.ensureColumn("legacy_thing", "pin_code_hash", "TEXT"); err != nil {
		t.Fatalf("ensureColumn idempotent: %v", err)
	}
	var found int
	rows, err := s.db.Query(`PRAGMA table_info(legacy_thing)`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var cid int
		var name, ctype string
		var nn, pk int
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &nn, &dflt, &pk); err != nil {
			t.Fatal(err)
		}
		if name == "pin_code_hash" {
			found = 1
		}
	}
	rows.Close()
	if found != 1 {
		t.Fatalf("pin_code_hash not added to legacy table")
	}

	// PIN + elevation round-trip through the store API.
	u, err := s.CreateUser("pin@example.com", "Pin", "password123", true, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetUserPinHash(u.ID, "hash"); err != nil {
		t.Fatalf("SetUserPinHash: %v", err)
	}
	h, err := s.GetUserPinHash(u.ID)
	if err != nil || h != "hash" {
		t.Fatalf("GetUserPinHash = %q, %v", h, err)
	}
	if err := s.SetUserPinHash(u.ID, ""); err != nil {
		t.Fatalf("clear pin: %v", err)
	}
	if h, _ := s.GetUserPinHash(u.ID); h != "" {
		t.Fatalf("pin not cleared: %q", h)
	}
	raw, sess, err := s.CreateSession(u.ID, "mobile", "android", "3.4.2")
	if err != nil {
		t.Fatal(err)
	}
	if sess.IsElevated {
		t.Fatalf("new session must not be elevated")
	}
	if err := s.SetSessionElevated(sess.ID, true); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.LookupSession(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !got.IsElevated {
		t.Fatalf("LookupSession did not report elevated session")
	}
}
