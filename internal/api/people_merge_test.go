package api

// People merge and delete. Both are reached from the app's People screen: pick
// two thumbnails and merge them, or delete a person you do not want. Renaming
// already worked, so this is the missing half of people management.

import (
	"net/http"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

// makePerson uploads one asset and attaches a face that belongs to a new person.
func makePerson(t *testing.T, st *store.Store, srvURL, token, userID, name, filename string, seed uint8) string {
	t.Helper()
	person := &store.Person{OwnerID: userID, Name: name}
	if err := st.UpsertPerson(person); err != nil {
		t.Fatalf("upsert person %q: %v", name, err)
	}
	resp, body := w5MultipartUpload(t, srvURL+"/api/assets", token, filename,
		time.Now().UTC(), w5JPEG(t, seed, seed+10, seed+20), nil)
	w5RequireStatus(t, "upload "+filename, resp, http.StatusCreated)
	assetID := w5StringField(t, w5DecodeMap(t, body), "id")
	personID := person.ID
	if err := st.UpsertAssetFace(&store.AssetFace{
		AssetID: assetID, PersonID: &personID, OwnerID: userID,
		ImageWidth: 100, ImageHeight: 100,
		BoundingBoxX1: 1, BoundingBoxY1: 1, BoundingBoxX2: 50, BoundingBoxY2: 50,
		SourceType: "machine-learning", IsVisible: true,
	}); err != nil {
		t.Fatalf("upsert face for %q: %v", name, err)
	}
	return person.ID
}

func TestMergeAndDeletePeopleEndpoints(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)

	keep := makePerson(t, st, srv.URL, token, userID, "Keep Me", "keep.jpg", 20)
	merge := makePerson(t, st, srv.URL, token, userID, "Merge Me", "merge-me.jpg", 90)

	// ---- merge -----------------------------------------------------------
	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/people/merge", token,
		map[string]any{"ids": []string{keep, merge}}, nil)
	w5RequireStatus(t, "merge people", resp, http.StatusOK)
	rows := w5DecodeArray(t, body)
	if len(rows) != 2 {
		t.Fatalf("merge returned %d rows, want one per id: %s", len(rows), body)
	}
	for _, row := range rows {
		entry, _ := row.(map[string]any)
		if entry["success"] != true {
			t.Fatalf("merge row not successful: %#v", entry)
		}
		if id, _ := entry["id"].(string); id != keep && id != merge {
			t.Fatalf("merge row has unexpected id %q", id)
		}
	}

	resp, body = w5Do(t, http.MethodGet, srv.URL+"/api/people", token, nil, nil)
	w5RequireStatus(t, "list people", resp, http.StatusOK)
	people, _ := w5DecodeMap(t, body)["people"].([]any)
	if len(people) != 1 {
		t.Fatalf("people after merge = %d, want 1: %s", len(people), body)
	}
	if name, _ := people[0].(map[string]any)["name"].(string); name != "Keep Me" {
		t.Fatalf("surviving person = %q, want Keep Me", name)
	}

	resp, _ = w5Do(t, http.MethodGet, srv.URL+"/api/people/"+merge, token, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("merged person still readable: %d", resp.StatusCode)
	}

	// A merge that names an unknown id must be refused, not half-applied.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/people/merge", token,
		map[string]any{"ids": []string{keep, "00000000-0000-0000-0000-000000000000"}}, nil)
	if resp.StatusCode != http.StatusBadRequest && resp.StatusCode != http.StatusNotFound {
		t.Fatalf("merge with unknown id = %d, want 4xx", resp.StatusCode)
	}

	// ---- delete ----------------------------------------------------------
	resp, _ = w5Do(t, http.MethodDelete, srv.URL+"/api/people/"+keep, token, nil, nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete person = %d, want 204", resp.StatusCode)
	}
	resp, _ = w5Do(t, http.MethodGet, srv.URL+"/api/people/"+keep, token, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("deleted person still readable: %d", resp.StatusCode)
	}
	resp, _ = w5Do(t, http.MethodDelete, srv.URL+"/api/people/"+keep, token, nil, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("second delete = %d, want 404", resp.StatusCode)
	}
}
