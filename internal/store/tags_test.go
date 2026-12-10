package store

import (
	"testing"
	"time"
)

// TestTagLifecycle: the tags screen needs create, list, rename, tag assets,
// untag assets and delete to all work against real rows. Before this the whole
// area was a hardcoded empty array.
func TestTagLifecycle(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "tags@example.com")
	a1 := mustAsset(t, s, u.ID, "one.jpg", time.Now().UTC(), "checksum-tag-one")
	a2 := mustAsset(t, s, u.ID, "two.jpg", time.Now().UTC(), "checksum-tag-two")

	tag, err := s.CreateTag(u.ID, "Holidays", "#ff0000", nil)
	if err != nil {
		t.Fatalf("create tag: %v", err)
	}
	if tag.Value != "holidays" {
		t.Fatalf("tag value = %q, want the lowercased name", tag.Value)
	}
	if tag.ID == "" || tag.UpdateID == "" || tag.CreatedAt.IsZero() {
		t.Fatalf("tag is missing generated fields: %#v", tag)
	}

	// The same name is one tag, not two.
	if _, err := s.CreateTag(u.ID, "holidays", "", nil); err == nil {
		t.Fatal("duplicate tag name was accepted")
	}
	// Another owner can use the same name.
	other := mustUser(t, s, "other@example.com")
	if _, err := s.CreateTag(other.ID, "Holidays", "", nil); err != nil {
		t.Fatalf("second owner could not reuse the name: %v", err)
	}

	tags, err := s.ListTags(u.ID)
	if err != nil {
		t.Fatalf("list tags: %v", err)
	}
	if len(tags) != 1 || tags[0].ID != tag.ID {
		t.Fatalf("list tags = %#v", tags)
	}

	renamed := "Trips"
	colour := "#00ff00"
	updated, err := s.UpdateTag(u.ID, tag.ID, &renamed, &colour)
	if err != nil {
		t.Fatalf("update tag: %v", err)
	}
	if updated.Name != "Trips" || updated.Value != "trips" || updated.Color != colour {
		t.Fatalf("updated tag = %#v", updated)
	}

	added, err := s.TagAssets(u.ID, tag.ID, []string{a1.ID, a2.ID})
	if err != nil {
		t.Fatalf("tag assets: %v", err)
	}
	if added != 2 {
		t.Fatalf("tagged %d assets, want 2", added)
	}
	// Tagging twice is idempotent, not an error and not a second row.
	again, err := s.TagAssets(u.ID, tag.ID, []string{a1.ID})
	if err != nil {
		t.Fatalf("re-tag asset: %v", err)
	}
	if again != 0 {
		t.Fatalf("re-tagging reported %d new links, want 0", again)
	}
	tagged, err := s.AssetsForTag(u.ID, tag.ID)
	if err != nil {
		t.Fatalf("assets for tag: %v", err)
	}
	if len(tagged) != 2 {
		t.Fatalf("tag holds %d assets, want 2", len(tagged))
	}

	removed, err := s.UntagAssets(u.ID, tag.ID, []string{a1.ID})
	if err != nil {
		t.Fatalf("untag: %v", err)
	}
	if removed != 1 {
		t.Fatalf("untagged %d, want 1", removed)
	}
	tagged, _ = s.AssetsForTag(u.ID, tag.ID)
	if len(tagged) != 1 || tagged[0] != a2.ID {
		t.Fatalf("after untag: %#v", tagged)
	}

	// A foreign owner's id must not resolve, let alone mutate.
	if _, err := s.GetTag(other.ID, tag.ID); err != ErrNotFound {
		t.Fatalf("foreign tag lookup = %v, want ErrNotFound", err)
	}
	if _, err := s.TagAssets(other.ID, tag.ID, []string{a1.ID}); err != ErrNotFound {
		t.Fatalf("foreign tagging = %v, want ErrNotFound", err)
	}

	if err := s.DeleteTag(u.ID, tag.ID); err != nil {
		t.Fatalf("delete tag: %v", err)
	}
	if _, err := s.GetTag(u.ID, tag.ID); err != ErrNotFound {
		t.Fatalf("tag still readable after delete: %v", err)
	}
	if err := s.DeleteTag(u.ID, tag.ID); err != ErrNotFound {
		t.Fatalf("second delete = %v, want ErrNotFound", err)
	}
	// Deleting the tag must not take the assets with it.
	if _, err := s.GetAsset(a2.ID); err != nil {
		t.Fatalf("asset disappeared with its tag: %v", err)
	}
}
