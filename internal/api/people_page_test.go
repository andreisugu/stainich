package api

// GET /api/people pages in SQL now. The store has its own parity test against
// the old in-Go filtering; what this file pins is the contract the app sees:
// the page, the totals of the whole filtered set, hasNextPage, and the four
// filters.

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/andreisugu/stainich/internal/store"
)

// newPeoplePageServer seeds four people and returns the fixture, so every case
// below starts from the same set: two visible, two hidden, two favourites.
func newPeoplePageServer(t *testing.T) (*hardeningServer, map[string]string) {
	t.Helper()
	fx := newHardeningServer(t)
	ids := map[string]string{}
	seed := []struct {
		name     string
		hidden   bool
		favorite bool
	}{
		{"Alice", false, true},
		{"Bob", false, false},
		{"Carol", true, false},
		{"Dave", true, true},
	}
	for _, p := range seed {
		person := &store.Person{
			OwnerID:    fx.userID,
			Name:       p.name,
			IsHidden:   p.hidden,
			IsFavorite: p.favorite,
		}
		if err := fx.st.UpsertPerson(person); err != nil {
			t.Fatalf("upsert person %q: %v", p.name, err)
		}
		ids[p.name] = person.ID
	}
	return fx, ids
}

// getPeoplePage calls the endpoint and decodes the envelope.
func getPeoplePage(t *testing.T, fx *hardeningServer, query string) map[string]any {
	t.Helper()
	url := fx.srv.URL + "/api/people"
	if query != "" {
		url += "?" + query
	}
	resp, body := w5Do(t, http.MethodGet, url, fx.token, nil, nil)
	w5RequireStatus(t, "list people "+query, resp, http.StatusOK)
	return w5DecodeMap(t, body)
}

func peopleNames(t *testing.T, envelope map[string]any) []string {
	t.Helper()
	rows, ok := envelope["people"].([]any)
	if !ok {
		t.Fatalf("people is not an array: %#v", envelope)
	}
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		entry, _ := row.(map[string]any)
		name, _ := entry["name"].(string)
		names = append(names, name)
	}
	return names
}

// requireEnvelope checks every field the app reads in one go, so a failure
// names the query that broke.
func requireEnvelope(t *testing.T, query string, envelope map[string]any,
	names []string, visible, hidden int, hasNext bool) {
	t.Helper()
	got := peopleNames(t, envelope)
	if fmt.Sprint(got) != fmt.Sprint(names) {
		t.Fatalf("%q people = %v, want %v", query, got, names)
	}
	// total is the size of this page, not of the filtered set; that is what the
	// app's list header counts and what it counted before the SQL rewrite.
	if total, _ := envelope["total"].(float64); int(total) != len(names) {
		t.Fatalf("%q total = %v, want %d", query, envelope["total"], len(names))
	}
	if v, _ := envelope["visible"].(float64); int(v) != visible {
		t.Fatalf("%q visible = %v, want %d", query, envelope["visible"], visible)
	}
	if h, _ := envelope["hidden"].(float64); int(h) != hidden {
		t.Fatalf("%q hidden = %v, want %d", query, envelope["hidden"], hidden)
	}
	if next, _ := envelope["hasNextPage"].(bool); next != hasNext {
		t.Fatalf("%q hasNextPage = %v, want %v", query, envelope["hasNextPage"], hasNext)
	}
}

func TestListPeoplePagePaginates(t *testing.T) {
	fx, ids := newPeoplePageServer(t)
	if ids["Alice"] == "" {
		t.Fatal("fixture did not create people")
	}

	// Defaults hide the two hidden people, so the filtered set is Alice, Bob in
	// name order and the totals describe that set, not the whole table.
	requireEnvelope(t, "", getPeoplePage(t, fx, ""),
		[]string{"Alice", "Bob"}, 2, 0, false)

	requireEnvelope(t, "size=1&page=1", getPeoplePage(t, fx, "size=1&page=1"),
		[]string{"Alice"}, 2, 0, true)
	requireEnvelope(t, "size=1&page=2", getPeoplePage(t, fx, "size=1&page=2"),
		[]string{"Bob"}, 2, 0, false)
	// A page past the end is empty rather than an error, and the totals do not
	// move with it.
	requireEnvelope(t, "size=1&page=3", getPeoplePage(t, fx, "size=1&page=3"),
		[]string{}, 2, 0, false)
	// page=0 and a missing size fall back to the first page and the 500 default.
	requireEnvelope(t, "page=0", getPeoplePage(t, fx, "page=0"),
		[]string{"Alice", "Bob"}, 2, 0, false)

	// withHidden widens the set to all four and moves the hidden total with it.
	requireEnvelope(t, "withHidden=true", getPeoplePage(t, fx, "withHidden=true"),
		[]string{"Alice", "Bob", "Carol", "Dave"}, 2, 2, false)
	requireEnvelope(t, "withHidden=true&size=1&page=4",
		getPeoplePage(t, fx, "withHidden=true&size=1&page=4"),
		[]string{"Dave"}, 2, 2, false)
	requireEnvelope(t, "withHidden=true&size=2&page=1",
		getPeoplePage(t, fx, "withHidden=true&size=2&page=1"),
		[]string{"Alice", "Bob"}, 2, 2, true)
}

func TestListPeoplePageFilters(t *testing.T) {
	fx, _ := newPeoplePageServer(t)

	// isFavorite narrows to Alice, and the counts follow the filter.
	requireEnvelope(t, "isFavorite=true", getPeoplePage(t, fx, "isFavorite=true"),
		[]string{"Alice"}, 1, 0, false)
	requireEnvelope(t, "isFavorite=true&withHidden=true",
		getPeoplePage(t, fx, "isFavorite=true&withHidden=true"),
		[]string{"Alice", "Dave"}, 1, 1, false)
	requireEnvelope(t, "isFavorite=false", getPeoplePage(t, fx, "isFavorite=false"),
		[]string{"Bob"}, 1, 0, false)

	// isHidden asks for hidden people but cannot defeat withHidden: without it
	// the store ANDs is_hidden=0 against is_hidden=1 and matches nothing, which
	// is what the in-Go filter did.
	requireEnvelope(t, "isHidden=true", getPeoplePage(t, fx, "isHidden=true"),
		[]string{}, 0, 0, false)
	requireEnvelope(t, "isHidden=true&withHidden=true",
		getPeoplePage(t, fx, "isHidden=true&withHidden=true"),
		[]string{"Carol", "Dave"}, 0, 2, false)
	requireEnvelope(t, "isHidden=false&withHidden=true",
		getPeoplePage(t, fx, "isHidden=false&withHidden=true"),
		[]string{"Alice", "Bob"}, 2, 0, false)

	// A name is a case-insensitive substring, padded with whitespace by the app.
	requireEnvelope(t, "name=ca&withHidden=true",
		getPeoplePage(t, fx, "name=%20Ca%20&withHidden=true"),
		[]string{"Carol"}, 0, 1, false)
	requireEnvelope(t, "name=b", getPeoplePage(t, fx, "name=b"),
		[]string{"Bob"}, 1, 0, false)
	// An unparseable boolean is no filter, not a 400.
	requireEnvelope(t, "isFavorite=maybe&withHidden=true",
		getPeoplePage(t, fx, "isFavorite=maybe&withHidden=true"),
		[]string{"Alice", "Bob", "Carol", "Dave"}, 2, 2, false)
	// Size above the thousand cap is clamped, not rejected, and one page still
	// holds the whole filtered set.
	requireEnvelope(t, "withHidden=true&size=5000",
		getPeoplePage(t, fx, "withHidden=true&size=5000"),
		[]string{"Alice", "Bob", "Carol", "Dave"}, 2, 2, false)
}
