package store

import (
	"encoding/json"
	"testing"
	"time"
)

// centroidAxis returns a 512-dim unit vector along one axis, blurred by `bleed`
// on the next axis so two vectors can be nudged close or apart.
func centroidAxis(axis int, bleed float32) []float32 {
	v := make([]float32, centroidDims)
	v[axis%centroidDims] = 1
	if bleed != 0 {
		v[(axis+1)%centroidDims] = bleed
	}
	return v
}

// faceOnNewAsset creates an asset with one unassigned face, which is what a
// face-embed job works on.
func faceOnNewAsset(t *testing.T, s *Store, ownerID, name string) *AssetFace {
	t.Helper()
	asset := mustAsset(t, s, ownerID, name, time.Now().UTC(), "sum-"+name)
	face := &AssetFace{
		AssetID: asset.ID, OwnerID: ownerID,
		ImageWidth: 200, ImageHeight: 200,
		BoundingBoxX1: 10, BoundingBoxY1: 10, BoundingBoxX2: 60, BoundingBoxY2: 70,
		SourceType: "machine-learning", IsVisible: true,
	}
	if err := s.UpsertAssetFace(face); err != nil {
		t.Fatalf("upsert face for %q: %v", name, err)
	}
	return face
}

// TestApplyFaceEmbeddingsCachesCentroids: the clustering pass used to read every
// person_embeddings row (~15.85 MiB, one slice per person) inside BEGIN IMMEDIATE
// on every face-embed job. The second job must not read the table again, and what
// it matches must stay the same as what the table holds.
func TestApplyFaceEmbeddingsCachesCentroids(t *testing.T) {
	log := installQueryCounter(t)
	s := newTestStore(t)
	u := mustUser(t, s, "centroid-cache@example.com")

	first := faceOnNewAsset(t, s, u.ID, "cache-a.jpg")
	stats, err := s.ApplyFaceEmbeddings(u.ID, []FaceEmbedResult{{FaceID: first.ID, Embedding: centroidAxis(0, 0)}})
	if err != nil {
		t.Fatalf("apply first: %v", err)
	}
	if stats.NewPeople != 1 {
		t.Fatalf("first stats = %+v, want one new person", stats)
	}
	if n := log.count("FROM person_embeddings"); n != 1 {
		t.Fatalf("centroid loads on the first job = %d, want 1", n)
	}

	// The second job is served entirely from the resident set.
	second := faceOnNewAsset(t, s, u.ID, "cache-b.jpg")
	log.reset()
	stats, err = s.ApplyFaceEmbeddings(u.ID, []FaceEmbedResult{{FaceID: second.ID, Embedding: centroidAxis(0, 0.1)}})
	if err != nil {
		t.Fatalf("apply second: %v", err)
	}
	if stats.Assigned != 1 || stats.NewPeople != 0 {
		t.Fatalf("second stats = %+v, want the near face assigned to the existing person", stats)
	}
	if n := log.count("FROM person_embeddings"); n != 0 {
		t.Fatalf("centroid loads on the second job = %d, want 0 (the cache must answer)", n)
	}

	// The job path is the one that runs on every face-embed completion, inside its
	// own BEGIN IMMEDIATE: it must be served from the same resident set.
	jobFace := faceOnNewAsset(t, s, u.ID, "cache-job.jpg")
	if err := s.EnqueueJob("face-embed", jobFace.AssetID); err != nil {
		t.Fatalf("enqueue face-embed: %v", err)
	}
	claimed, err := s.ClaimJobs("w", []string{"face-embed"}, 1, 60)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim face-embed: %v (%d jobs)", err, len(claimed))
	}
	log.reset()
	body, err := json.Marshal([]FaceEmbedResult{{FaceID: jobFace.ID, Embedding: centroidAxis(0, 0.05)}})
	if err != nil {
		t.Fatalf("marshal embedding result: %v", err)
	}
	if err := s.CompleteJob(claimed[0].ID, "w", claimed[0].ClaimToken, string(body)); err != nil {
		t.Fatalf("complete face-embed: %v", err)
	}
	if n := log.count("FROM person_embeddings"); n != 0 {
		t.Fatalf("centroid loads on the face-embed job = %d, want 0", n)
	}

	// What the cache matched has to equal what the table now says: the refreshed
	// centroid is a blend of both faces, so it is still nearest to axis 0.
	people, err := s.ListPeople(u.ID, false)
	if err != nil || len(people) != 1 {
		t.Fatalf("people = %d (%v), want 1", len(people), err)
	}
	if got := facePersonID(t, s, second.ID); got != people[0].ID {
		t.Fatalf("second face person = %q, want %q", got, people[0].ID)
	}
	if got := facePersonID(t, s, jobFace.ID); got != people[0].ID {
		t.Fatalf("face-embed face person = %q, want %q", got, people[0].ID)
	}
	var count int
	var blob []byte
	if err := s.reader().QueryRow(`SELECT face_count, embedding FROM person_embeddings WHERE person_id = ?`,
		people[0].ID).Scan(&count, &blob); err != nil {
		t.Fatalf("read centroid: %v", err)
	}
	if count != 3 {
		t.Fatalf("stored face_count = %d, want 3", count)
	}
	stored, err := decodeEmbedding(blob)
	if err != nil {
		t.Fatalf("decode centroid: %v", err)
	}
	if slot := s.centroids.owners[u.ID].index[people[0].ID]; slot != 0 {
		t.Fatalf("cached slot = %d, want 0", slot)
	}
	cached := s.centroids.owners[u.ID].vector(0)
	for i := range stored {
		if diff := cached[i] - stored[i]; diff > 1e-6 || diff < -1e-6 {
			t.Fatalf("cached centroid[%d] = %v, table has %v", i, cached[i], stored[i])
		}
	}
}

// TestCentroidCacheFollowsPersonChanges: the cache is only safe if every path that
// rewrites person_embeddings drops it. Merge and delete rewrite it outside the
// clustering code, and a rolled-back batch must leave no trace at all.
func TestCentroidCacheFollowsPersonChanges(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "centroid-invalidate@example.com")

	near := faceOnNewAsset(t, s, u.ID, "inv-a.jpg")
	if _, err := s.ApplyFaceEmbeddings(u.ID, []FaceEmbedResult{{FaceID: near.ID, Embedding: centroidAxis(0, 0)}}); err != nil {
		t.Fatalf("apply near: %v", err)
	}
	far := faceOnNewAsset(t, s, u.ID, "inv-b.jpg")
	if _, err := s.ApplyFaceEmbeddings(u.ID, []FaceEmbedResult{{FaceID: far.ID, Embedding: centroidAxis(400, 0)}}); err != nil {
		t.Fatalf("apply far: %v", err)
	}
	nearPerson, farPerson := facePersonID(t, s, near.ID), facePersonID(t, s, far.ID)
	if nearPerson == "" || farPerson == "" || nearPerson == farPerson {
		t.Fatalf("clustering assigned %q and %q, want two distinct people", nearPerson, farPerson)
	}

	// A merge rewrites and removes centroids: the cache must not answer from the
	// people that just disappeared.
	if _, err := s.MergePeopleInto(u.ID, []string{nearPerson, farPerson}); err != nil {
		t.Fatalf("merge: %v", err)
	}
	if s.centroids.owners[u.ID] != nil {
		t.Fatal("merge left a stale centroid set resident")
	}
	afterMerge := faceOnNewAsset(t, s, u.ID, "inv-c.jpg")
	stats, err := s.ApplyFaceEmbeddings(u.ID, []FaceEmbedResult{{FaceID: afterMerge.ID, Embedding: centroidAxis(0, 0.1)}})
	if err != nil {
		t.Fatalf("apply after merge: %v", err)
	}
	if stats.NewPeople != 0 || stats.Assigned != 1 {
		t.Fatalf("after merge stats = %+v, want the face assigned to the surviving person", stats)
	}
	if got := facePersonID(t, s, afterMerge.ID); got != nearPerson {
		t.Fatalf("after merge person = %q, want the surviving %q", got, nearPerson)
	}

	// A delete must invalidate too, so nothing keeps matching the deleted person.
	if err := s.DeletePerson(u.ID, nearPerson); err != nil {
		t.Fatalf("delete person: %v", err)
	}
	if s.centroids.owners[u.ID] != nil {
		t.Fatal("delete left a stale centroid set resident")
	}

	// A rolled-back batch must be invisible: no phantom person in the table and
	// nothing resident for the next job to match against.
	before, err := s.ListPeople(u.ID, true)
	if err != nil {
		t.Fatalf("list people: %v", err)
	}
	rolled := faceOnNewAsset(t, s, u.ID, "inv-rollback.jpg")
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	stats, batch, err := s.applyFaceEmbeddingsTx(tx, u.ID,
		[]FaceEmbedResult{{FaceID: rolled.ID, Embedding: centroidAxis(300, 0)}})
	if err != nil {
		tx.Rollback()
		t.Fatalf("apply inside rolled-back tx: %v", err)
	}
	if stats.NewPeople != 1 || batch == nil || len(batch.added) != 1 {
		tx.Rollback()
		t.Fatalf("rolled-back batch = %+v (batch %v), want one pending person", stats, batch)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if set := s.centroids.owners[u.ID]; set != nil {
		for _, added := range batch.added {
			if _, ok := set.index[added.personID]; ok {
				t.Fatalf("rolled-back person %q leaked into the resident centroids", added.personID)
			}
		}
	}
	if after, err := s.ListPeople(u.ID, true); err != nil || len(after) != len(before) {
		t.Fatalf("people after rollback = %d (%v), want %d", len(after), err, len(before))
	}

	// The next job sees the real table, so it creates exactly one person rather
	// than matching a cluster that was never committed.
	stats, err = s.ApplyFaceEmbeddings(u.ID, []FaceEmbedResult{{FaceID: rolled.ID, Embedding: centroidAxis(300, 0)}})
	if err != nil {
		t.Fatalf("apply after rollback: %v", err)
	}
	if stats.NewPeople != 1 {
		t.Fatalf("after rollback stats = %+v, want exactly one new person", stats)
	}
	if people, err := s.ListPeople(u.ID, true); err != nil || len(people) != len(before)+1 {
		t.Fatalf("people after re-apply = %d (%v), want %d", len(people), err, len(before)+1)
	}
}
