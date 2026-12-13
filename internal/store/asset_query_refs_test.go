package store

import (
	"strings"
	"testing"
	"time"
)

// TestPunctuationOnlyQueryMatchesNothing: a query with no letters or digits has
// no prefix the FTS index could match, and the fallback it used to take — a LIKE
// over original_file_name — was an unindexed scan of every asset the owner has.
func TestPunctuationOnlyQueryMatchesNothing(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "punct@example.com")
	base := time.Date(2025, time.January, 2, 12, 0, 0, 0, time.UTC)
	asset := mustAsset(t, s, u.ID, "IMG_0007.jpg", base, "sum-punct")

	for _, query := range []string{"!!!", "...", "…", "-- --"} {
		// The shape is the fix: an empty match, not a LIKE over the file name.
		where, _ := assetWhereParts(AssetFilter{OwnerID: u.ID, Query: query})
		if !containsString(where, "1 = 0") {
			t.Fatalf("assetWhereParts(%q) = %v, want an empty-match clause", query, where)
		}
		for _, clause := range where {
			if strings.Contains(clause, "LIKE") {
				t.Fatalf("assetWhereParts(%q) still builds %q", query, clause)
			}
		}
		got, total, err := s.QueryAssets(AssetFilter{OwnerID: u.ID, Query: query})
		if err != nil {
			t.Fatalf("QueryAssets(%q): %v", query, err)
		}
		if total != 0 || len(got) != 0 {
			t.Fatalf("QueryAssets(%q) = %d assets (total %d), want none", query, len(got), total)
		}
	}

	// A dot is punctuation, but ".jpg" still tokenizes to "jpg", so the prefix
	// search has to keep answering: the empty-match rule is only for a query
	// with nothing left to match.
	got, total, err := s.QueryAssets(AssetFilter{OwnerID: u.ID, Query: ".jpg"})
	if err != nil {
		t.Fatalf("QueryAssets(.jpg): %v", err)
	}
	if total != 1 || len(got) != 1 || got[0].ID != asset.ID {
		t.Fatalf("QueryAssets(.jpg) = %d assets (total %d), want the one asset", len(got), total)
	}
}

// TestListTrashedAssetRefsIsBounded: emptying or restoring the trash walks it in
// bounded batches of refs, not full asset rows with their EXIF.
func TestListTrashedAssetRefsIsBounded(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "trash-refs@example.com")
	other := mustUser(t, s, "trash-refs-other@example.com")
	base := time.Date(2025, time.February, 1, 12, 0, 0, 0, time.UTC)

	trashed := make([]*Asset, 0, 3)
	for i, name := range []string{"trash-a.jpg", "trash-b.jpg", "trash-c.jpg"} {
		a := mustAsset(t, s, u.ID, name, base.Add(time.Duration(i)*time.Hour), "sum-"+name)
		trashed = append(trashed, a)
	}
	live := mustAsset(t, s, u.ID, "trash-live.jpg", base.Add(6*time.Hour), "sum-trash-live")
	foreign := mustAsset(t, s, other.ID, "trash-other.jpg", base, "sum-trash-other")
	if err := s.TrashAssets(u.ID, []string{trashed[0].ID, trashed[1].ID, trashed[2].ID}); err != nil {
		t.Fatalf("TrashAssets: %v", err)
	}
	if err := s.TrashAssets(other.ID, []string{foreign.ID}); err != nil {
		t.Fatalf("TrashAssets(other): %v", err)
	}

	firstBatch, err := s.ListTrashedAssetRefs(u.ID, 2)
	if err != nil {
		t.Fatalf("ListTrashedAssetRefs: %v", err)
	}
	if len(firstBatch) != 2 {
		t.Fatalf("first batch = %d refs, want the requested 2", len(firstBatch))
	}
	for _, ref := range firstBatch {
		if ref.OriginalPath == "" {
			t.Fatalf("ref %q has no path", ref.ID)
		}
		if ref.ID == live.ID || ref.ID == foreign.ID {
			t.Fatalf("ListTrashedAssetRefs returned %q, which is not this owner's trash", ref.ID)
		}
	}

	all, err := s.ListTrashedAssetRefs(u.ID, 10)
	if err != nil {
		t.Fatalf("ListTrashedAssetRefs(all): %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("refs = %d, want the owner's 3 trashed assets", len(all))
	}
	wantPath := map[string]string{
		trashed[0].ID: trashed[0].OriginalPath,
		trashed[1].ID: trashed[1].OriginalPath,
		trashed[2].ID: trashed[2].OriginalPath,
	}
	for _, ref := range all {
		if wantPath[ref.ID] != ref.OriginalPath {
			t.Fatalf("ref %q path = %q, want %q", ref.ID, ref.OriginalPath, wantPath[ref.ID])
		}
	}
}
