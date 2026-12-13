package store

import (
	"testing"
	"time"
)

// suggestionAsset inserts an asset whose EXIF carries the three fields the search
// box suggests from.
func suggestionAsset(t *testing.T, s *Store, ownerID, name, visibility string, city, make, model string, created time.Time) *Asset {
	t.Helper()
	a := &Asset{
		OwnerID:          ownerID,
		DeviceAssetID:    "dev-" + name,
		DeviceID:         "device-1",
		Type:             "IMAGE",
		OriginalPath:     "immich/library/" + name,
		OriginalFileName: name,
		OriginalMimeType: "image/jpeg",
		Checksum:         "sum-" + name,
		SizeBytes:        1024,
		FileCreatedAt:    created,
		FileModifiedAt:   created,
		Visibility:       visibility,
		Exif:             &AssetExif{City: city, Make: make, Model: model},
	}
	if err := s.UpsertAsset(a); err != nil {
		t.Fatalf("upsert asset %q: %v", name, err)
	}
	return a
}

// TestSearchSuggestionsDeduplicatesAndOrders: the city counts come first, most
// photographed city leading, and each name appears once even though many photos
// share it.
func TestSearchSuggestionsDeduplicatesAndOrders(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "suggest@example.com")
	base := time.Date(2024, time.March, 1, 12, 0, 0, 0, time.UTC)

	suggestionAsset(t, s, u.ID, "s-lisbon-1.jpg", "timeline", "Lisbon", "Canon", "R6", base.Add(-4*time.Hour))
	suggestionAsset(t, s, u.ID, "s-lisbon-2.jpg", "timeline", "Lisbon", "Canon", "R6", base.Add(-3*time.Hour))
	suggestionAsset(t, s, u.ID, "s-berlin.jpg", "timeline", "Berlin", "Fuji", "X100", base.Add(-2*time.Hour))
	suggestionAsset(t, s, u.ID, "s-empty.jpg", "timeline", "", "", "", base.Add(-time.Hour))

	got, err := s.SearchSuggestions(u.ID, "", 0)
	if err != nil {
		t.Fatalf("SearchSuggestions: %v", err)
	}
	if len(got) == 0 || got[0] != "Lisbon" {
		t.Fatalf("suggestions = %v, want the most photographed city first", got)
	}
	seen := make(map[string]bool, len(got))
	for _, v := range got {
		if v == "" {
			t.Fatalf("suggestions contain an empty entry: %v", got)
		}
		if seen[v] {
			t.Fatalf("suggestions repeat %q: %v", v, got)
		}
		seen[v] = true
	}
	for _, want := range []string{"Lisbon", "Berlin", "Canon", "R6", "Fuji", "X100"} {
		if !seen[want] {
			t.Fatalf("suggestions %v are missing %q", got, want)
		}
	}
}

// TestSearchSuggestionsFiltersAndCaps covers the needle (case-insensitive, on
// every field) and the limit, and repeats the browse rules: a locked or trashed
// asset suggests nothing.
func TestSearchSuggestionsFiltersAndCaps(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "suggest-filter@example.com")
	other := mustUser(t, s, "suggest-other@example.com")
	base := time.Date(2024, time.March, 1, 12, 0, 0, 0, time.UTC)

	suggestionAsset(t, s, u.ID, "f-lisbon.jpg", "timeline", "Lisbon", "Canon", "R6", base.Add(-4*time.Hour))
	suggestionAsset(t, s, u.ID, "f-berlin.jpg", "timeline", "Berlin", "Fuji", "X100", base.Add(-3*time.Hour))
	suggestionAsset(t, s, u.ID, "f-locked.jpg", "locked", "Hidden Harbour", "Leica", "Q3", base.Add(-2*time.Hour))
	trashed := suggestionAsset(t, s, u.ID, "f-trashed.jpg", "timeline", "Trashed Town", "Nikon", "Z6", base.Add(-time.Hour))
	if err := s.TrashAssets(u.ID, []string{trashed.ID}); err != nil {
		t.Fatalf("trash asset: %v", err)
	}
	suggestionAsset(t, s, other.ID, "f-foreign.jpg", "timeline", "Foreign City", "Sony", "A7", base)

	all, err := s.SearchSuggestions(u.ID, "", 0)
	if err != nil {
		t.Fatalf("SearchSuggestions: %v", err)
	}
	for _, banned := range []string{"Hidden Harbour", "Leica", "Q3", "Trashed Town", "Nikon", "Z6", "Foreign City", "Sony", "A7"} {
		for _, v := range all {
			if v == banned {
				t.Fatalf("suggestions leaked %q from a locked, trashed or foreign asset: %v", banned, all)
			}
		}
	}

	// A needle matches on any field, ignoring case, and still drops the hidden
	// assets' names.
	for needle, want := range map[string]string{
		"lisb":  "Lisbon",
		"BERL":  "Berlin",
		"caNoN": "Canon",
		"x10":   "X100",
	} {
		got, err := s.SearchSuggestions(u.ID, needle, 0)
		if err != nil {
			t.Fatalf("SearchSuggestions(%q): %v", needle, err)
		}
		if len(got) != 1 || got[0] != want {
			t.Fatalf("SearchSuggestions(%q) = %v, want [%s]", needle, got, want)
		}
	}
	if got, err := s.SearchSuggestions(u.ID, "hidden", 0); err != nil || len(got) != 0 {
		t.Fatalf("SearchSuggestions(hidden) = %v, %v; want none", got, err)
	}

	// The limit caps the result without reordering it.
	full, err := s.SearchSuggestions(u.ID, "", 0)
	if err != nil {
		t.Fatalf("SearchSuggestions: %v", err)
	}
	if len(full) < 3 {
		t.Fatalf("suggestions = %v, want at least three to test the cap", full)
	}
	capped, err := s.SearchSuggestions(u.ID, "", 2)
	if err != nil {
		t.Fatalf("SearchSuggestions(limit 2): %v", err)
	}
	if len(capped) != 2 || capped[0] != full[0] || capped[1] != full[1] {
		t.Fatalf("capped suggestions = %v, want the first two of %v", capped, full)
	}
}
