package store

import "testing"

// TestPartnerSharing covers the partner rows: sharing with yourself is refused, a
// real partner shows up with their user fields, the timeline flag toggles, and
// removing twice reports ErrNotFound.
func TestPartnerSharing(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	me := mustUser(t, s, "me@example.com")
	friend := mustUser(t, s, "friend@example.com")

	if _, err := s.AddPartner(me.ID, me.ID); err == nil {
		t.Fatal("sharing with yourself was accepted")
	}
	if _, err := s.AddPartner(me.ID, "00000000-0000-0000-0000-000000000000"); err == nil {
		t.Fatal("sharing with an unknown user was accepted")
	}

	partner, err := s.AddPartner(me.ID, friend.ID)
	if err != nil {
		t.Fatalf("add partner: %v", err)
	}
	if partner.UserID != friend.ID || partner.Email != "friend@example.com" {
		t.Fatalf("partner = %#v", partner)
	}
	if !partner.InTimeline {
		t.Fatal("a new partner should start in the timeline")
	}

	// Adding twice is idempotent, not a duplicate.
	if _, err := s.AddPartner(me.ID, friend.ID); err != nil {
		t.Fatalf("re-add partner: %v", err)
	}
	list, err := s.ListPartners(me.ID)
	if err != nil || len(list) != 1 {
		t.Fatalf("partners = %d (%v)", len(list), err)
	}

	if err := s.SetPartnerTimeline(me.ID, friend.ID, false); err != nil {
		t.Fatalf("toggle timeline: %v", err)
	}
	list, _ = s.ListPartners(me.ID)
	if list[0].InTimeline {
		t.Fatal("inTimeline did not turn off")
	}

	if err := s.RemovePartner(me.ID, friend.ID); err != nil {
		t.Fatalf("remove partner: %v", err)
	}
	if list, _ := s.ListPartners(me.ID); len(list) != 0 {
		t.Fatalf("partners after removal = %d", len(list))
	}
	if err := s.RemovePartner(me.ID, friend.ID); err != ErrNotFound {
		t.Fatalf("second removal = %v, want ErrNotFound", err)
	}
}

// TestNotifications cover the notification list the app shows: create, list,
// mark read (all and by id) and dismiss.
func TestNotifications(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "notify@example.com")

	first, err := s.CreateNotification(u.ID, "success", "job", "Backup finished", "ok", `{"job":"backup"}`)
	if err != nil {
		t.Fatalf("create notification: %v", err)
	}
	if _, err := s.CreateNotification(u.ID, "error", "job", "Backup failed", "boom", ""); err != nil {
		t.Fatalf("second notification: %v", err)
	}

	list, err := s.ListNotifications(u.ID)
	if err != nil || len(list) != 2 {
		t.Fatalf("notifications = %d (%v)", len(list), err)
	}
	// Data defaults to a JSON object so the DTO is always an object.
	for _, n := range list {
		if n.Data == "" {
			t.Fatalf("notification %q has empty data", n.Title)
		}
	}

	if _, err := s.GetNotification(u.ID, first.ID); err != nil {
		t.Fatalf("get notification: %v", err)
	}
	if _, err := s.GetNotification(u.ID, "00000000-0000-0000-0000-000000000000"); err != ErrNotFound {
		t.Fatalf("unknown notification = %v, want ErrNotFound", err)
	}

	// Marking one read leaves the other unread.
	if n, err := s.MarkNotificationsRead(u.ID, []string{first.ID}); err != nil || n != 1 {
		t.Fatalf("mark one read = %d (%v)", n, err)
	}
	list, _ = s.ListNotifications(u.ID)
	read := 0
	for _, n := range list {
		if n.ReadAt != nil {
			read++
		}
	}
	if read != 1 {
		t.Fatalf("read notifications = %d, want 1", read)
	}

	// An empty id list marks everything.
	if n, err := s.MarkNotificationsRead(u.ID, nil); err != nil || n != 1 {
		t.Fatalf("mark all read = %d (%v)", n, err)
	}
	if n, err := s.DeleteNotifications(u.ID, nil); err != nil || n != 2 {
		t.Fatalf("delete all = %d (%v)", n, err)
	}
	if list, _ := s.ListNotifications(u.ID); len(list) != 0 {
		t.Fatalf("notifications after delete = %d", len(list))
	}
}
