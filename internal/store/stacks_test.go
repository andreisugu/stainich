package store

import (
	"testing"
	"time"
)

// TestStackLifecycle: stacks already exist in imported data (as assets.stack_id)
// but nothing could read or change them. This covers create, list, primary
// choice, single-asset removal and dissolve.
func TestStackLifecycle(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u := mustUser(t, s, "stacks@example.com")
	now := time.Now().UTC()
	a1 := mustAsset(t, s, u.ID, "burst1.jpg", now, "checksum-stack-1")
	a2 := mustAsset(t, s, u.ID, "burst2.jpg", now.Add(time.Second), "checksum-stack-2")

	// One asset is not a stack.
	if _, err := s.CreateStack(u.ID, []string{a1.ID}); err == nil {
		t.Fatal("a single-asset stack was accepted")
	}

	stack, err := s.CreateStack(u.ID, []string{a1.ID, a2.ID})
	if err != nil {
		t.Fatalf("create stack: %v", err)
	}
	if stack.ID == "" || len(stack.AssetIDs) != 2 {
		t.Fatalf("created stack = %#v", stack)
	}
	if stack.PrimaryAssetID != a1.ID {
		t.Fatalf("primary = %q, want the first asset %q", stack.PrimaryAssetID, a1.ID)
	}

	stacks, err := s.ListStacks(u.ID)
	if err != nil || len(stacks) != 1 {
		t.Fatalf("list stacks = %d (%v)", len(stacks), err)
	}
	if got, _ := s.StackForAsset(a2.ID); got != stack.ID {
		t.Fatalf("StackForAsset = %q, want %q", got, stack.ID)
	}

	moved, err := s.SetStackPrimary(u.ID, stack.ID, a2.ID)
	if err != nil {
		t.Fatalf("set primary: %v", err)
	}
	if moved.PrimaryAssetID != a2.ID {
		t.Fatalf("primary after update = %q", moved.PrimaryAssetID)
	}
	// The primary must be a member.
	if _, err := s.SetStackPrimary(u.ID, stack.ID, "00000000-0000-0000-0000-000000000000"); err == nil {
		t.Fatal("a foreign asset was accepted as primary")
	}

	// A foreign owner cannot touch the stack.
	other := mustUser(t, s, "other-stacks@example.com")
	if _, err := s.GetStack(other.ID, stack.ID); err != ErrNotFound {
		t.Fatalf("foreign GetStack = %v, want ErrNotFound", err)
	}

	if err := s.RemoveAssetFromStack(u.ID, stack.ID, a2.ID); err != nil {
		t.Fatalf("remove asset: %v", err)
	}
	if got, _ := s.StackForAsset(a2.ID); got != "" {
		t.Fatalf("asset still stacked: %q", got)
	}

	if err := s.DeleteStack(u.ID, stack.ID); err != nil {
		t.Fatalf("delete stack: %v", err)
	}
	if stacks, _ := s.ListStacks(u.ID); len(stacks) != 0 {
		t.Fatalf("stacks after delete = %d", len(stacks))
	}
	// Dissolving a stack keeps its assets.
	if _, err := s.GetAsset(a1.ID); err != nil {
		t.Fatalf("asset vanished with its stack: %v", err)
	}
	if err := s.DeleteStack(u.ID, stack.ID); err != ErrNotFound {
		t.Fatalf("second delete = %v, want ErrNotFound", err)
	}
}
