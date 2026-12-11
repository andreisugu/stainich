//go:build vthumb

package vthumb

import (
	"os"
	"testing"
)

// TestFrameDecodesFixture runs only when a real video is pointed at by
// PICLITE_VTHUMB_FIXTURE, because no H.264 sample belongs in the repository.
func TestFrameDecodesFixture(t *testing.T) {
	path := os.Getenv("PICLITE_VTHUMB_FIXTURE")
	if path == "" {
		t.Skip("set PICLITE_VTHUMB_FIXTURE to a video file to run this")
	}
	img, err := Frame(path)
	if err != nil {
		t.Fatalf("Frame(%q): %v", path, err)
	}
	if img == nil {
		t.Fatalf("Frame returned no image")
	}
	b := img.Bounds()
	if b.Dx() < 16 || b.Dy() < 16 {
		t.Fatalf("frame is %dx%d, want a real picture", b.Dx(), b.Dy())
	}
	t.Logf("decoded %dx%d from %s", b.Dx(), b.Dy(), path)
}

// TestFrameRejectsGarbage: a file that is not a video must produce an error, not
// a panic and not a blank image.
func TestFrameRejectsGarbage(t *testing.T) {
	path := t.TempDir() + "/not-a-video.mp4"
	if err := os.WriteFile(path, []byte("definitely not an mp4 container"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := Frame(path); err == nil {
		t.Fatalf("Frame accepted a non-video file")
	}
}
