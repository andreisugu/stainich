package store

import (
	"strings"
	"testing"
	"time"
)

// TestListMemoriesOnThisDayMatchesExactMonthAndDay covers the substring the
// expression index keys on: a day in a single-digit month, a day in a two-digit
// month, and the neighbours on either side that must not match.
func TestListMemoriesOnThisDayMatchesExactMonthAndDay(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "memories@example.com")

	jan5 := mustAsset(t, s, u.ID, "jan-5.jpg", time.Date(2019, time.January, 5, 9, 0, 0, 0, time.UTC), "sum-jan5")
	mustAsset(t, s, u.ID, "jan-15.jpg", time.Date(2021, time.January, 15, 9, 0, 0, 0, time.UTC), "sum-jan15")
	mustAsset(t, s, u.ID, "jan-4.jpg", time.Date(2020, time.January, 4, 9, 0, 0, 0, time.UTC), "sum-jan4")
	dec25 := mustAsset(t, s, u.ID, "dec-25.jpg", time.Date(2018, time.December, 25, 9, 0, 0, 0, time.UTC), "sum-dec25")

	got, err := s.ListMemoriesOnThisDay(u.ID, 1, 5)
	if err != nil {
		t.Fatalf("ListMemoriesOnThisDay(1, 5): %v", err)
	}
	if len(got) != 1 || got[0].ID != jan5.ID {
		t.Fatalf("memories for 1/5 = %v, want [%s]", memoryIDs(got), jan5.ID)
	}
	if got[0].Exif == nil {
		t.Fatal("memories lost the exif rows")
	}

	got, err = s.ListMemoriesOnThisDay(u.ID, 12, 25)
	if err != nil {
		t.Fatalf("ListMemoriesOnThisDay(12, 25): %v", err)
	}
	if len(got) != 1 || got[0].ID != dec25.ID {
		t.Fatalf("memories for 12/25 = %v, want [%s]", memoryIDs(got), dec25.ID)
	}

	// Neighbouring days stay out: 1/15 and 1/4 are not 1/5, and a month the
	// library does not have returns nothing at all.
	if got, err = s.ListMemoriesOnThisDay(u.ID, 1, 6); err != nil || len(got) != 0 {
		t.Fatalf("memories for 1/6 = %v, %v; want none", memoryIDs(got), err)
	}
	if got, err = s.ListMemoriesOnThisDay(u.ID, 2, 5); err != nil || len(got) != 0 {
		t.Fatalf("memories for 2/5 = %v, %v; want none", memoryIDs(got), err)
	}

	// A different owner has no memories on this day.
	other := mustUser(t, s, "memories-other@example.com")
	if got, err = s.ListMemoriesOnThisDay(other.ID, 1, 5); err != nil || len(got) != 0 {
		t.Fatalf("other owner memories = %v, %v; want none", memoryIDs(got), err)
	}
}

// TestListMemoriesOnThisDaySkipsHiddenRows: the home screen must not surface a
// photo the user trashed, archived or moved into the locked folder.
func TestListMemoriesOnThisDaySkipsHiddenRows(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "memories-hidden@example.com")
	day := time.Date(2020, time.June, 12, 8, 0, 0, 0, time.UTC)

	live := newPersonQueryAsset(t, s, u.ID, "m-live.jpg", "IMAGE", false, "timeline", day)
	newPersonQueryAsset(t, s, u.ID, "m-archive.jpg", "IMAGE", false, "archive", day.Add(-time.Hour))
	newPersonQueryAsset(t, s, u.ID, "m-locked.jpg", "IMAGE", false, "locked", day.Add(-2*time.Hour))
	trashed := newPersonQueryAsset(t, s, u.ID, "m-trashed.jpg", "IMAGE", false, "timeline", day.Add(-3*time.Hour))
	if err := s.TrashAssets(u.ID, []string{trashed.ID}); err != nil {
		t.Fatalf("trash asset: %v", err)
	}

	got, err := s.ListMemoriesOnThisDay(u.ID, 6, 12)
	if err != nil {
		t.Fatalf("ListMemoriesOnThisDay: %v", err)
	}
	if len(got) != 1 || got[0].ID != live.ID {
		t.Fatalf("memories = %v, want only the live timeline asset %s", memoryIDs(got), live.ID)
	}
}

// TestListMemoriesOnThisDayUsesDayIndex pins the query shape: strftime() per row
// can never use an index, so the plan must show the mmdd expression index with no
// table scan and no temporary sort.
func TestListMemoriesOnThisDayUsesDayIndex(t *testing.T) {
	s := newTestStore(t)
	plan := explainPlan(t, s, memoriesOnThisDaySQL, "owner", "06-12")
	joined := strings.Join(plan, "\n")
	if !strings.Contains(joined, "idx_assets_owner_vis_del_mmdd") {
		t.Fatalf("memories query does not use idx_assets_owner_vis_del_mmdd:\n%s", joined)
	}
	if strings.Contains(joined, "SCAN assets") {
		t.Fatalf("memories query scans the assets table:\n%s", joined)
	}
	if strings.Contains(joined, "TEMP B-TREE") {
		t.Fatalf("memories query still sorts every row:\n%s", joined)
	}
}

func memoryIDs(assets []Asset) []string {
	out := make([]string, 0, len(assets))
	for _, a := range assets {
		out = append(out, a.ID)
	}
	return out
}
