package store

import (
	"errors"
	"testing"
	"time"
)

// personWithFace creates a person and one face on a fresh asset, which is the
// minimum state a merge or delete has to handle.
func personWithFace(t *testing.T, s *Store, ownerID, name, assetName string) (*Person, *Asset, *AssetFace) {
	t.Helper()
	asset := mustAsset(t, s, ownerID, assetName, time.Now().UTC(), "checksum-"+assetName)
	person := &Person{OwnerID: ownerID, Name: name}
	if err := s.UpsertPerson(person); err != nil {
		t.Fatalf("upsert person %q: %v", name, err)
	}
	face := &AssetFace{
		AssetID:       asset.ID,
		PersonID:      &person.ID,
		OwnerID:       ownerID,
		ImageWidth:    100,
		ImageHeight:   100,
		BoundingBoxX1: 1, BoundingBoxY1: 2, BoundingBoxX2: 30, BoundingBoxY2: 40,
		SourceType: "machine-learning",
		IsVisible:  true,
	}
	if err := s.UpsertAssetFace(face); err != nil {
		t.Fatalf("upsert face for %q: %v", name, err)
	}
	return person, asset, face
}

func facePersonID(t *testing.T, s *Store, faceID string) string {
	t.Helper()
	var personID *string
	if err := s.reader().QueryRow(`SELECT person_id FROM asset_faces WHERE id = ?`, faceID).
		Scan(&personID); err != nil {
		t.Fatalf("read face person: %v", err)
	}
	if personID == nil {
		return ""
	}
	return *personID
}

// TestMergePeopleMovesFacesAndRemovesSources: POST /people/merge folds several
// people into one. Every face must end up on the surviving person, the merged
// people must disappear, and their stale embeddings must go with them.
func TestMergePeopleMovesFacesAndRemovesSources(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "merge@example.com")

	target, _, targetFace := personWithFace(t, s, u.ID, "Primary", "primary.jpg")
	dupA, _, dupFaceA := personWithFace(t, s, u.ID, "Duplicate A", "dupa.jpg")
	dupB, _, dupFaceB := personWithFace(t, s, u.ID, "Duplicate B", "dupb.jpg")

	merged, err := s.MergePeopleInto(u.ID, []string{target.ID, dupA.ID, dupB.ID})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if len(merged) != 3 {
		t.Fatalf("merged ids = %v, want all three reported", merged)
	}
	for _, f := range []string{targetFace.ID, dupFaceA.ID, dupFaceB.ID} {
		if got := facePersonID(t, s, f); got != target.ID {
			t.Fatalf("face %s belongs to %q, want the target %q", f, got, target.ID)
		}
	}
	for _, gone := range []string{dupA.ID, dupB.ID} {
		if _, err := s.GetPerson(u.ID, gone); !errors.Is(err, ErrNotFound) {
			t.Fatalf("merged person %s still exists (%v)", gone, err)
		}
	}
	if _, err := s.GetPerson(u.ID, target.ID); err != nil {
		t.Fatalf("target person vanished: %v", err)
	}
	people, err := s.ListPeople(u.ID, true)
	if err != nil {
		t.Fatalf("list people: %v", err)
	}
	if len(people) != 1 {
		t.Fatalf("people after merge = %d, want 1", len(people))
	}
	var embeddings int
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM person_embeddings WHERE owner_id = ?`, u.ID).
		Scan(&embeddings); err != nil {
		t.Fatalf("count embeddings: %v", err)
	}
	if embeddings > 1 {
		t.Fatalf("person embeddings after merge = %d, want at most the target's", embeddings)
	}
}

// TestMergePeopleRejectsForeignOwner: a merge must never touch another owner's
// people, even if the ids are guessed.
func TestMergePeopleRejectsForeignOwner(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	mine := mustUser(t, s, "mine@example.com")
	theirs := mustUser(t, s, "theirs@example.com")

	target, _, _ := personWithFace(t, s, mine.ID, "Mine", "mine.jpg")
	victim, _, victimFace := personWithFace(t, s, theirs.ID, "Theirs", "theirs.jpg")

	if _, err := s.MergePeopleInto(mine.ID, []string{target.ID, victim.ID}); err == nil {
		t.Fatal("merge across owners succeeded, want an error")
	}
	if _, err := s.GetPerson(theirs.ID, victim.ID); err != nil {
		t.Fatalf("foreign person was removed by a rejected merge: %v", err)
	}
	if got := facePersonID(t, s, victimFace.ID); got != victim.ID {
		t.Fatalf("foreign face moved to %q", got)
	}
}

// TestDeletePersonUnassignsFaces: deleting a person removes the person but keeps
// the face rows (Immich sets the reference to null so a re-cluster can reuse the
// bounding boxes) and drops its embedding.
func TestDeletePersonUnassignsFaces(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "delete@example.com")
	person, _, face := personWithFace(t, s, u.ID, "Doomed", "doomed.jpg")

	if err := s.DeletePerson(u.ID, person.ID); err != nil {
		t.Fatalf("delete person: %v", err)
	}
	if _, err := s.GetPerson(u.ID, person.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("person still readable after delete (%v)", err)
	}
	if got := facePersonID(t, s, face.ID); got != "" {
		t.Fatalf("face still points at deleted person %q", got)
	}
	var faces int
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM asset_faces WHERE asset_id = ?`, face.AssetID).
		Scan(&faces); err != nil {
		t.Fatalf("count faces: %v", err)
	}
	if faces != 1 {
		t.Fatalf("face rows after delete = %d, want the row kept", faces)
	}
	if err := s.DeletePerson(u.ID, person.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second delete = %v, want ErrNotFound", err)
	}
}
