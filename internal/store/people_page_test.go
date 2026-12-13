package store

// The people list moved from filtering in the handler to filtering in SQL. These
// tests pin the parts of the old behaviour that are easy to lose in that move:
// which filter wins when two disagree, that a name is matched literally, that
// unnamed people sort last, and that the page, its totals and hasNextPage agree
// with each other.

import (
	"slices"
	"strings"
	"testing"
)

// seedPerson adds one person with the flags the filter needs.
func seedPerson(t *testing.T, s *Store, ownerID, name string, hidden, favorite bool) *Person {
	t.Helper()
	p := &Person{OwnerID: ownerID, Name: name, IsHidden: hidden, IsFavorite: favorite}
	if err := s.UpsertPerson(p); err != nil {
		t.Fatalf("upsert person %q: %v", name, err)
	}
	return p
}

func personNames(people []Person) []string {
	names := make([]string, 0, len(people))
	for i := range people {
		names = append(names, people[i].Name)
	}
	return names
}

func TestListPeoplePageFilters(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "page@example.com")
	other := mustUser(t, s, "other@example.com")

	alice := seedPerson(t, s, u.ID, "Alice", false, true)
	seedPerson(t, s, u.ID, "Bob", false, false)
	seedPerson(t, s, u.ID, "Carol", true, true)
	seedPerson(t, s, u.ID, "Dave", true, false)
	// Someone else's people must never appear.
	seedPerson(t, s, other.ID, "Alice", false, true)

	check := func(name string, filter PeopleFilter, want ...string) PeoplePage {
		t.Helper()
		page, err := s.ListPeoplePage(u.ID, filter)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := personNames(page.People); !slices.Equal(got, want) {
			t.Fatalf("%s: got %v, want %v", name, got, want)
		}
		return page
	}

	// Default hides hidden people and counts both halves of what it looked at.
	page := check("default", PeopleFilter{}, "Alice", "Bob")
	if page.Visible != 2 || page.Hidden != 0 {
		t.Fatalf("default counts: visible=%d hidden=%d, want 2 and 0", page.Visible, page.Hidden)
	}

	page = check("with hidden", PeopleFilter{WithHidden: true}, "Alice", "Bob", "Carol", "Dave")
	if page.Visible != 2 || page.Hidden != 2 {
		t.Fatalf("withHidden counts: visible=%d hidden=%d, want 2 and 2", page.Visible, page.Hidden)
	}

	check("favorite", PeopleFilter{WithHidden: true, IsFavorite: ptrBool(true)}, "Alice", "Carol")
	check("not favorite", PeopleFilter{WithHidden: true, IsFavorite: ptrBool(false)}, "Bob", "Dave")
	check("hidden", PeopleFilter{WithHidden: true, IsHidden: ptrBool(true)}, "Carol", "Dave")
	check("not hidden", PeopleFilter{WithHidden: true, IsHidden: ptrBool(false)}, "Alice", "Bob")
	// withHidden=false wins over an explicit isHidden=true, exactly as the handler
	// behaved: the base filter has already removed them.
	check("hidden without withHidden", PeopleFilter{IsHidden: ptrBool(true)})

	check("name substring", PeopleFilter{WithHidden: true, Name: "CAR"}, "Carol")
	check("name padded", PeopleFilter{WithHidden: true, Name: "  ali  "}, "Alice")
	check("name mixed with hidden", PeopleFilter{WithHidden: true, IsHidden: ptrBool(true), Name: "dave"}, "Dave")
	// without withHidden the base filter has already excluded hidden people, so
	// asking for them by name returns nothing rather than one contradiction.
	check("hidden name without withHidden", PeopleFilter{IsHidden: ptrBool(true), Name: "dave"})

	// The counts describe the filtered set, not the page and not the owner.
	page, err := s.ListPeoplePage(u.ID, PeopleFilter{WithHidden: true, IsFavorite: ptrBool(true)})
	if err != nil {
		t.Fatalf("count favorites: %v", err)
	}
	if page.Visible != 1 || page.Hidden != 1 {
		t.Fatalf("favorite counts: visible=%d hidden=%d, want 1 and 1", page.Visible, page.Hidden)
	}

	// The same person twice on purpose: a returned id has to be the owner's.
	if len(page.People) != 2 || page.People[0].ID != alice.ID {
		t.Fatalf("page holds %d people, first is %q", len(page.People), page.People[0].ID)
	}
}

// TestListPeoplePageNameIsLiteral: a name is data, not a pattern. A person called
// "100% cotton" must not answer a search for a percent, and "a_b" must not match
// "axb" the way an unescaped LIKE would.
func TestListPeoplePageNameIsLiteral(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "literal@example.com")
	seedPerson(t, s, u.ID, "100% cotton", false, false)
	seedPerson(t, s, u.ID, "axb", false, false)
	seedPerson(t, s, u.ID, "a_b", false, false)
	seedPerson(t, s, u.ID, "plain name", false, false)

	cases := []struct {
		query string
		want  []string
	}{
		{"%", []string{"100% cotton"}},
		{"_", []string{"a_b"}},
		{"a_b", []string{"a_b"}},
		{"100%", []string{"100% cotton"}},
		{"plain", []string{"plain name"}},
		{"nomatch", nil},
	}
	for _, c := range cases {
		page, err := s.ListPeoplePage(u.ID, PeopleFilter{Name: c.query})
		if err != nil {
			t.Fatalf("name %q: %v", c.query, err)
		}
		if got := personNames(page.People); !slices.Equal(got, c.want) && !(len(got) == 0 && len(c.want) == 0) {
			t.Fatalf("name %q matched %v, want %v", c.query, got, c.want)
		}
	}
}

func TestListPeoplePageOrderingAndPaging(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "paging@example.com")
	// Unnamed people sort last regardless of id, then names, then id.
	seedPerson(t, s, u.ID, "", false, false)
	seedPerson(t, s, u.ID, "Zoe", false, false)
	seedPerson(t, s, u.ID, "", false, false)
	seedPerson(t, s, u.ID, "Ada", false, false)
	seedPerson(t, s, u.ID, "Bob", false, false)
	seedPerson(t, s, u.ID, "Amy", false, false)
	seedPerson(t, s, u.ID, "", false, false)

	all, err := s.ListPeoplePage(u.ID, PeopleFilter{})
	if err != nil {
		t.Fatalf("all: %v", err)
	}
	if got, want := personNames(all.People), []string{"Ada", "Amy", "Bob", "Zoe", "", "", ""}; !slices.Equal(got, want) {
		t.Fatalf("order is %v, want %v", got, want)
	}
	if all.HasNextPage {
		t.Fatalf("a single full page reports a next page")
	}
	if all.Visible != 7 || all.Hidden != 0 {
		t.Fatalf("counts: visible=%d hidden=%d", all.Visible, all.Hidden)
	}

	// Three pages of three, three, one: the boundary cases the handler had to
	// clamp by hand before.
	pages := []struct {
		page      int
		want      []string
		hasNext   bool
		wantCount int
	}{
		{1, []string{"Ada", "Amy", "Bob"}, true, 7},
		{2, []string{"Zoe", "", ""}, true, 7},
		{3, []string{""}, false, 7},
		{4, nil, false, 7},
		{0, []string{"Ada", "Amy", "Bob"}, true, 7},  // page < 1 means page 1
		{-3, []string{"Ada", "Amy", "Bob"}, true, 7}, // so does a negative one
		{99, nil, false, 7},                          // past the end
	}
	for _, c := range pages {
		got, err := s.ListPeoplePage(u.ID, PeopleFilter{Page: c.page, Size: 3})
		if err != nil {
			t.Fatalf("page %d: %v", c.page, err)
		}
		if !slices.Equal(personNames(got.People), c.want) {
			t.Fatalf("page %d is %v, want %v", c.page, personNames(got.People), c.want)
		}
		if got.HasNextPage != c.hasNext {
			t.Fatalf("page %d hasNextPage=%v, want %v", c.page, got.HasNextPage, c.hasNext)
		}
		if got.Visible+got.Hidden != c.wantCount {
			t.Fatalf("page %d counted %d people, want %d", c.page, got.Visible+got.Hidden, c.wantCount)
		}
	}

	// Size is clamped: 0 and below fall back to 500, above 1000 to 1000.
	for _, size := range []int{0, -5, 5000} {
		got, err := s.ListPeoplePage(u.ID, PeopleFilter{Size: size})
		if err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		if len(got.People) != 7 {
			t.Fatalf("size %d returned %d people, want all 7", size, len(got.People))
		}
	}
}

// TestListPeoplePageMatchesHandlerSemantics runs the filter through both the
// store's SQL path and the in-Go filtering the handler used to do, over a small
// matrix of filters, and requires the same list. The handler now delegates, so
// this is the guard that its answers did not move.
func TestListPeoplePageMatchesHandlerSemantics(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "parity@example.com")
	seedPerson(t, s, u.ID, "Alice", false, true)
	seedPerson(t, s, u.ID, "Bob", false, false)
	seedPerson(t, s, u.ID, "Carol", true, true)
	seedPerson(t, s, u.ID, "", true, false)
	seedPerson(t, s, u.ID, "alice smith", false, false)

	// The handler's own filtering, kept here as the reference implementation.
	reference := func(withHidden bool, favorite, hidden *bool, name string) []string {
		people, err := s.ListPeople(u.ID, withHidden)
		if err != nil {
			t.Fatalf("ListPeople: %v", err)
		}
		names := make([]string, 0, len(people))
		for _, person := range people {
			if favorite != nil && person.IsFavorite != *favorite {
				continue
			}
			if hidden != nil && person.IsHidden != *hidden {
				continue
			}
			if name != "" && !strings.Contains(strings.ToLower(person.Name), name) {
				continue
			}
			names = append(names, person.Name)
		}
		return names
	}

	bools := []*bool{nil, ptrBool(true), ptrBool(false)}
	names := []string{"", "alice", "ALICE", "o", "zzz"}
	for _, withHidden := range []bool{false, true} {
		for _, favorite := range bools {
			for _, hidden := range bools {
				for _, name := range names {
					want := reference(withHidden, favorite, hidden, strings.ToLower(strings.TrimSpace(name)))
					got, err := s.ListPeoplePage(u.ID, PeopleFilter{
						WithHidden: withHidden, IsFavorite: favorite, IsHidden: hidden, Name: name,
					})
					if err != nil {
						t.Fatalf("ListPeoplePage: %v", err)
					}
					if !slices.Equal(personNames(got.People), want) {
						t.Fatalf("withHidden=%v favorite=%v hidden=%v name=%q: sql gave %v, handler gave %v",
							withHidden, favorite, hidden, name, personNames(got.People), want)
					}
				}
			}
		}
	}
}
