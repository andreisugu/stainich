package store

import (
	"testing"
	"time"
)

// TestAPIKeyRenameAndRotate: renaming keeps the secret working, rotating replaces
// it, and the old secret stops resolving immediately.
func TestAPIKeyRenameAndRotate(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "keys@example.com")

	raw, key, err := s.CreateAPIKey(u.ID, "worker", []string{"worker.jobs"})
	if err != nil {
		t.Fatalf("create key: %v", err)
	}
	if _, _, err := s.LookupAPIKey(raw); err != nil {
		t.Fatalf("new key does not resolve: %v", err)
	}

	got, err := s.GetAPIKey(u.ID, key.ID)
	if err != nil || got.Name != "worker" || len(got.Permissions) != 1 {
		t.Fatalf("get key = %#v (%v)", got, err)
	}
	// Another user must not read it.
	other := mustUser(t, s, "nosy@example.com")
	if _, err := s.GetAPIKey(other.ID, key.ID); err != ErrNotFound {
		t.Fatalf("foreign get = %v, want ErrNotFound", err)
	}

	renamed, err := s.RenameAPIKey(u.ID, key.ID, "renamed worker")
	if err != nil || renamed.Name != "renamed worker" {
		t.Fatalf("rename = %#v (%v)", renamed, err)
	}
	// The secret still works after a rename.
	if _, _, err := s.LookupAPIKey(raw); err != nil {
		t.Fatalf("secret broke on rename: %v", err)
	}

	newRaw, rotated, err := s.RotateAPIKey(u.ID, key.ID)
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if newRaw == raw {
		t.Fatal("rotation reused the old secret")
	}
	if rotated.Name != "renamed worker" || len(rotated.Permissions) != 1 {
		t.Fatalf("rotation changed metadata: %#v", rotated)
	}
	if _, _, err := s.LookupAPIKey(raw); err == nil {
		t.Fatal("the old secret still resolves after rotation")
	}
	if _, _, err := s.LookupAPIKey(newRaw); err != nil {
		t.Fatalf("new secret does not resolve: %v", err)
	}
}

// TestLookupAPIKeyIsOneStatement: every authenticated request with an API key
// resolves the key, and it used to take two queries (the key, then the user) on
// the read pool. One join, like LookupSession.
func TestLookupAPIKeyIsOneStatement(t *testing.T) {
	log := installQueryCounter(t)
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "key-join@example.com")
	raw, key, err := s.CreateAPIKey(u.ID, "worker", []string{"worker.jobs"})
	if err != nil {
		t.Fatalf("create key: %v", err)
	}

	log.reset()
	gotKey, gotUser, err := s.LookupAPIKey(raw)
	if err != nil {
		t.Fatalf("LookupAPIKey: %v", err)
	}
	if gotKey.ID != key.ID || gotUser.ID != u.ID || gotUser.Email != u.Email {
		t.Fatalf("LookupAPIKey = %q/%q, want the key and its user", gotKey.ID, gotUser.ID)
	}
	if n := len(log.statements()); n != 1 {
		t.Fatalf("LookupAPIKey issued %d statements, want 1: %v", n, log.statements())
	}

	// A soft-deleted user must stop resolving, exactly as the second query did.
	if _, err := s.db.Exec(`UPDATE users SET deleted_at = ? WHERE id = ?`, ts(time.Now().UTC()), u.ID); err != nil {
		t.Fatalf("soft delete user: %v", err)
	}
	if _, _, err := s.LookupAPIKey(raw); err != ErrNotFound {
		t.Fatalf("LookupAPIKey for a deleted user = %v, want ErrNotFound", err)
	}
	if _, _, err := s.LookupAPIKey("nonsense"); err != ErrNotFound {
		t.Fatalf("LookupAPIKey(unknown) = %v, want ErrNotFound", err)
	}
}
