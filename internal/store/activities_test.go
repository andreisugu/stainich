package store

import "testing"

// TestActivities: album comments and likes. A like is idempotent per user and
// target (tapping twice does not stack), a comment needs text, and the statistics
// count both.
func TestActivities(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "activity@example.com")
	album := "album-1"
	asset := "asset-1"

	if _, err := s.AddActivity(u.ID, "", "", "comment", "hi"); err == nil {
		t.Fatal("activity without album or asset was accepted")
	}
	if _, err := s.AddActivity(u.ID, album, "", "comment", "   "); err == nil {
		t.Fatal("empty comment was accepted")
	}
	if _, err := s.AddActivity(u.ID, album, "", "shrug", ""); err == nil {
		t.Fatal("unknown activity type was accepted")
	}

	c1, err := s.AddActivity(u.ID, album, "", "comment", "first")
	if err != nil {
		t.Fatalf("add comment: %v", err)
	}
	if c1.ID == "" || c1.Type != "comment" || c1.Comment != "first" {
		t.Fatalf("comment = %#v", c1)
	}
	if _, err := s.AddActivity(u.ID, album, asset, "comment", "on the asset"); err != nil {
		t.Fatalf("asset comment: %v", err)
	}

	// Two likes from the same user collapse into one.
	first, err := s.AddActivity(u.ID, album, "", "like", "")
	if err != nil {
		t.Fatalf("like: %v", err)
	}
	second, err := s.AddActivity(u.ID, album, "", "like", "")
	if err != nil {
		t.Fatalf("second like: %v", err)
	}
	if first.ID != second.ID {
		t.Fatalf("likes created two rows: %q and %q", first.ID, second.ID)
	}

	all, err := s.ListActivities(album, "", "", 50)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(all) != 3 { // two comments + one like
		t.Fatalf("album activity = %d rows, want 3", len(all))
	}
	likes, err := s.ListActivities(album, "", "like", 50)
	if err != nil || len(likes) != 1 {
		t.Fatalf("likes = %d (%v)", len(likes), err)
	}
	onAsset, err := s.ListActivities("", asset, "", 50)
	if err != nil || len(onAsset) != 1 {
		t.Fatalf("asset activity = %d (%v)", len(onAsset), err)
	}

	comments, likeCount, err := s.ActivityStatistics(album)
	if err != nil || comments != 2 || likeCount != 1 {
		t.Fatalf("statistics = %d comments, %d likes (%v)", comments, likeCount, err)
	}

	if err := s.DeleteActivity(u.ID, c1.ID); err != nil {
		t.Fatalf("delete comment: %v", err)
	}
	if err := s.DeleteActivity(u.ID, c1.ID); err != ErrNotFound {
		t.Fatalf("second delete = %v, want ErrNotFound", err)
	}
	if all, _ := s.ListActivities(album, "", "", 50); len(all) != 2 {
		t.Fatalf("activity after delete = %d", len(all))
	}
}
