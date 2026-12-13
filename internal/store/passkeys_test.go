package store

import (
	"bytes"
	"errors"
	"testing"
)

// newPasskey builds a plausible stored credential; only the fields a passkey
// query reads matter here.
func newPasskey(userID, credentialID, name string) *Passkey {
	return &Passkey{
		UserID:         userID,
		Name:           name,
		CredentialID:   credentialID,
		PublicKey:      []byte{0xa5, 0x01, 0x02, 0x03},
		SignCount:      7,
		Transports:     []string{"internal", "hybrid"},
		BackupEligible: true,
	}
}

// TestPasskeyRoundTrip covers the whole store surface a passkey needs: create,
// list, read by id and by credential id, rename, bump the counter, delete, and the
// scoping rules that make another user's credential invisible.
func TestPasskeyRoundTrip(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	me := mustUser(t, s, "me@example.com")
	other := mustUser(t, s, "other@example.com")

	created := newPasskey(me.ID, "credential-one", "Laptop")
	if err := s.CreatePasskey(created); err != nil {
		t.Fatalf("create passkey: %v", err)
	}
	if created.ID == "" {
		t.Fatal("create did not assign an id")
	}

	keys, err := s.ListPasskeys(me.ID)
	if err != nil {
		t.Fatalf("list passkeys: %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("list = %d passkeys, want 1", len(keys))
	}
	got := keys[0]
	if got.Name != "Laptop" || got.SignCount != 7 || !got.BackupEligible || got.BackupState {
		t.Fatalf("stored passkey = %#v", got)
	}
	if !bytes.Equal(got.PublicKey, created.PublicKey) {
		t.Fatalf("public key = %x, want %x", got.PublicKey, created.PublicKey)
	}
	if len(got.Transports) != 2 || got.Transports[0] != "internal" || got.Transports[1] != "hybrid" {
		t.Fatalf("transports = %#v", got.Transports)
	}

	// A user with no credentials gets an empty list, not nil: the API encodes it
	// as [] and the app would treat null as an error.
	empty, err := s.ListPasskeys(other.ID)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty list = %#v (%v), want a non-nil empty slice", empty, err)
	}

	one, err := s.GetPasskey(me.ID, created.ID)
	if err != nil || one.Name != "Laptop" {
		t.Fatalf("get passkey = %#v (%v)", one, err)
	}
	// Reading through another account must behave exactly like a missing row.
	if _, err := s.GetPasskey(other.ID, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-user get = %v, want ErrNotFound", err)
	}

	byCredential, err := s.GetPasskeyByCredentialID("credential-one")
	if err != nil || byCredential.ID != created.ID || byCredential.UserID != me.ID {
		t.Fatalf("get by credential id = %#v (%v)", byCredential, err)
	}
	if _, err := s.GetPasskeyByCredentialID("no-such-credential"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown credential id = %v, want ErrNotFound", err)
	}

	renamed, err := s.UpdatePasskeyName(me.ID, created.ID, "  Work laptop  ")
	if err != nil || renamed.Name != "Work laptop" {
		t.Fatalf("rename = %#v (%v)", renamed, err)
	}
	if _, err := s.UpdatePasskeyName(other.ID, created.ID, "stolen"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-user rename = %v, want ErrNotFound", err)
	}

	if err := s.UpdatePasskeySignCount(created.ID, 9); err != nil {
		t.Fatalf("update sign count: %v", err)
	}
	bumped, err := s.GetPasskey(me.ID, created.ID)
	if err != nil || bumped.SignCount != 9 {
		t.Fatalf("sign count = %d (%v), want 9", bumped.SignCount, err)
	}

	if err := s.DeletePasskey(other.ID, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-user delete = %v, want ErrNotFound", err)
	}
	if err := s.DeletePasskey(me.ID, created.ID); err != nil {
		t.Fatalf("delete passkey: %v", err)
	}
	if _, err := s.GetPasskey(me.ID, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("get after delete = %v, want ErrNotFound", err)
	}
	if err := s.DeletePasskey(me.ID, created.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete = %v, want ErrNotFound", err)
	}
}

// TestCreatePasskeyRefusesIncompleteRecords pins the two fields a half-built
// credential must never reach the table without.
func TestCreatePasskeyRefusesIncompleteRecords(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	me := mustUser(t, s, "me@example.com")

	if err := s.CreatePasskey(nil); err == nil {
		t.Fatal("a nil passkey was accepted")
	}
	if err := s.CreatePasskey(&Passkey{UserID: me.ID, CredentialID: "no-key"}); err == nil {
		t.Fatal("a passkey without a public key was accepted")
	}
	if err := s.CreatePasskey(&Passkey{CredentialID: "no-user", PublicKey: []byte{1}}); err == nil {
		t.Fatal("a passkey without a user was accepted")
	}
}

// TestPasskeyCredentialIDIsUnique keeps one credential from being registered
// twice, which would make an assertion ambiguous.
func TestPasskeyCredentialIDIsUnique(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	me := mustUser(t, s, "me@example.com")
	other := mustUser(t, s, "other@example.com")

	if err := s.CreatePasskey(newPasskey(me.ID, "shared-credential", "first")); err != nil {
		t.Fatalf("first passkey: %v", err)
	}
	if err := s.CreatePasskey(newPasskey(other.ID, "shared-credential", "second")); err == nil {
		t.Fatal("a duplicate credential id was accepted")
	}
}

// TestPasskeysLeaveWithTheirUser is what the ON DELETE CASCADE in the schema
// buys: deleting an account must not leave a credential that can still be
// resolved by credential id.
func TestPasskeysLeaveWithTheirUser(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	me := mustUser(t, s, "me@example.com")

	if err := s.CreatePasskey(newPasskey(me.ID, "credential-gone", "Phone")); err != nil {
		t.Fatalf("create passkey: %v", err)
	}
	if _, err := s.db.Exec(`DELETE FROM users WHERE id = ?`, me.ID); err != nil {
		t.Fatalf("delete user: %v", err)
	}
	if _, err := s.GetPasskeyByCredentialID("credential-gone"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("orphaned credential = %v, want ErrNotFound", err)
	}
}
