package api

// POST /api/people: the app's "create person" path. Rename, merge and delete
// already work, so this is the last curated half of people management — making
// a person the face scanner never produced.

import (
	"net/http"
	"strings"
	"testing"
)

func TestCreatePersonEndpoint(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/people", token, map[string]any{
		"name":       "Grandma",
		"birthDate":  "1940-05-06",
		"isFavorite": true,
		"color":      "#ff8800",
	}, nil)
	w5RequireStatus(t, "create person", resp, http.StatusCreated)
	created := w5DecodeMap(t, body)
	id := w5StringField(t, created, "id")
	if id == "" {
		t.Fatalf("created person has no id: %#v", created)
	}
	if got := w5StringField(t, created, "name"); got != "Grandma" {
		t.Fatalf("name = %q, want Grandma", got)
	}
	if got := w5StringField(t, created, "birthDate"); got != "1940-05-06" {
		t.Fatalf("birthDate = %q, want 1940-05-06", got)
	}
	if created["isFavorite"] != true {
		t.Fatalf("isFavorite = %#v, want true", created["isFavorite"])
	}
	if created["isHidden"] != false {
		t.Fatalf("isHidden = %#v, want false", created["isHidden"])
	}
	if got := w5StringField(t, created, "color"); !strings.EqualFold(got, "#ff8800") {
		t.Fatalf("color = %q, want #ff8800", got)
	}

	// The person the app will draw is the one the list returns.
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/people", token, nil, nil)
	w5RequireStatus(t, "list people", resp, http.StatusOK)
	listed, _ := w5DecodeMap(t, body)["people"].([]any)
	found := false
	for _, row := range listed {
		entry, _ := row.(map[string]any)
		if entry["id"] == id {
			found = true
			if entry["name"] != "Grandma" {
				t.Fatalf("listed person name = %#v", entry["name"])
			}
		}
	}
	if !found {
		t.Fatalf("created person %s missing from GET /api/people", id)
	}

	// A person made by hand has no faces, so statistics must say so rather
	// than 404 — the detail screen calls it as soon as the person opens.
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/people/"+id+"/statistics", token, nil, nil)
	w5RequireStatus(t, "person statistics", resp, http.StatusOK)
	if got, _ := w5DecodeMap(t, body)["assets"].(float64); got != 0 {
		t.Fatalf("statistics assets = %v, want 0", got)
	}

	// A birth date in the future is refused, as the create schema requires.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/people", token,
		map[string]any{"name": "Not Yet", "birthDate": "2999-01-01"}, nil)
	w5RequireStatus(t, "future birth date", resp, http.StatusBadRequest)

	// Sending no fields at all is legal: every field of the schema is optional.
	// The name comes back as an empty string, not as a missing key.
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/people", token, map[string]any{}, nil)
	w5RequireStatus(t, "create unnamed person", resp, http.StatusCreated)
	unnamed := w5DecodeMap(t, body)
	if got, ok := unnamed["name"].(string); !ok || got != "" {
		t.Fatalf("unnamed person name = %#v, want an empty string", unnamed["name"])
	}

	// An empty body is the same request without the JSON object.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/people", token, nil, nil)
	w5RequireStatus(t, "create person without body", resp, http.StatusCreated)

	// Unauthenticated callers are refused.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/people", "", map[string]any{"name": "Nobody"}, nil)
	w5RequireStatus(t, "unauthenticated create", resp, http.StatusUnauthorized)
}
