package storage

import (
	"errors"
	"strings"
	"testing"
	"time"
)

// TestSignStreamRefusesPathsTheVerifierRejects: the router verifier refuses any
// path containing a literal "..", so PicLite must not mint a redirect it knows
// will 403. Auto mode falls back to the proxy instead.
func TestSignStreamRefusesPathsTheVerifierRejects(t *testing.T) {
	c, err := NewClient("http://dav.example", "u", "p",
		"http://stream.example/piclite-stream", "test-secret", time.Hour)
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	if err := c.SetStreamSignPath("/piclite-stream/"); err != nil {
		t.Fatalf("sign path: %v", err)
	}
	now := time.Unix(1700000000, 0)

	for _, rel := range []string{
		"gallery/clip... [1].jpg",
		"gallery/version..2.jpg",
	} {
		if _, err := c.SignStreamURLWithBase("http://stream.example/piclite-stream", rel, now); err == nil {
			t.Fatalf("signed %q, but the verifier rejects any path containing ..", rel)
		} else if !errors.Is(err, ErrUnsignablePath) {
			t.Fatalf("error for %q = %v, want ErrUnsignablePath", rel, err)
		}
	}

	signed, err := c.SignStreamURLWithBase("http://stream.example/piclite-stream", "gallery/photo.jpg", now)
	if err != nil {
		t.Fatalf("sign ordinary path: %v", err)
	}
	if !strings.Contains(signed, "/piclite-stream/gallery/photo.jpg?exp=") {
		t.Fatalf("signed url = %q", signed)
	}
}
