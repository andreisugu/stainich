//go:build !vthumb

package vthumb

import (
	"errors"
	"testing"
)

// TestDisabledBuildReportsUnsupported pins what the default binary promises: the
// caller gets an error it can fall back from, never a panic or a nil image.
func TestDisabledBuildReportsUnsupported(t *testing.T) {
	if Enabled() {
		t.Fatalf("Enabled() = true in a build without the vthumb tag")
	}
	img, err := Frame("/nonexistent.mp4")
	if !errors.Is(err, ErrDisabled) {
		t.Fatalf("Frame error = %v, want ErrDisabled", err)
	}
	if img != nil {
		t.Fatalf("Frame returned an image from a disabled build")
	}
}
