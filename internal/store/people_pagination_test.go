package store

import (
	"strconv"
	"strings"
	"testing"
)

// TestListPeopleAfterLimitPages: the sync stream reads an owner's people in
// update_id order, so the pages must tile the full list exactly, once each, and an
// unlimited call must still return all of them.
func TestListPeopleAfterLimitPages(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "people-page@example.com")
	other := mustUser(t, s, "people-page-other@example.com")
	const total = 5
	for i := 0; i < total; i++ {
		p := &Person{OwnerID: u.ID, Name: "Person " + strconv.Itoa(i)}
		if err := s.UpsertPerson(p); err != nil {
			t.Fatalf("upsert person %d: %v", i, err)
		}
	}
	if err := s.UpsertPerson(&Person{OwnerID: other.ID, Name: "Foreign"}); err != nil {
		t.Fatalf("upsert foreign person: %v", err)
	}

	all, err := s.ListPeopleAfter(u.ID, "")
	if err != nil {
		t.Fatalf("ListPeopleAfter: %v", err)
	}
	if len(all) != total {
		t.Fatalf("ListPeopleAfter = %d people, want %d", len(all), total)
	}

	var got []string
	cursor := ""
	for page := 0; page < 10; page++ {
		people, err := s.ListPeopleAfterLimit(u.ID, cursor, 2)
		if err != nil {
			t.Fatalf("ListPeopleAfterLimit(page %d): %v", page, err)
		}
		if len(people) == 0 {
			break
		}
		if len(people) > 2 {
			t.Fatalf("page %d has %d people, want at most 2", page, len(people))
		}
		for _, p := range people {
			if p.OwnerID != u.ID {
				t.Fatalf("page %d leaked owner %q", page, p.OwnerID)
			}
			got = append(got, p.ID)
		}
		cursor = people[len(people)-1].UpdateID
	}
	if len(got) != total {
		t.Fatalf("paged people = %v, want %d rows", got, total)
	}
	seen := make(map[string]bool, total)
	for i, id := range got {
		if seen[id] {
			t.Fatalf("person %s appeared twice in the paged stream", id)
		}
		seen[id] = true
		// The pages follow update_id order, which is the order the unpaginated
		// call returns, and which need not be insertion order.
		if id != all[i].ID {
			t.Fatalf("page order = %v, want %v", got, personIDs(all))
		}
	}

	// A page limit of zero or less means "everything", matching ListPeopleAfter.
	if all, err := s.ListPeopleAfterLimit(u.ID, "", 0); err != nil || len(all) != total {
		t.Fatalf("unlimited people = %d, %v; want %d", len(all), err, total)
	}
	if after, err := s.ListPeopleAfterLimit(u.ID, all[total-1].UpdateID, 5); err != nil || len(after) != 0 {
		t.Fatalf("people after the last cursor = %d, %v; want 0", len(after), err)
	}
}

func personIDs(people []Person) []string {
	out := make([]string, 0, len(people))
	for _, p := range people {
		out = append(out, p.ID)
	}
	return out
}

// TestListPeopleAfterLimitUsesOwnerUpdateIndex pins the index: without it the page
// walk uses idx_people_update, which has no owner, so it reads every other owner's
// people before reaching this one.
func TestListPeopleAfterLimitUsesOwnerUpdateIndex(t *testing.T) {
	s := newTestStore(t)
	joined := strings.Join(explainPlan(t, s, listPeopleAfterSQL, "owner", "", 2), "\n")
	if !strings.Contains(joined, "idx_people_owner_update") {
		t.Fatalf("people page does not use idx_people_owner_update:\n%s", joined)
	}
	if strings.Contains(joined, "SCAN people") || strings.Contains(joined, "SCAN p") {
		t.Fatalf("people page scans the people table:\n%s", joined)
	}
}
