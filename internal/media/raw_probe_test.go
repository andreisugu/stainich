package media

import (
	"encoding/binary"
	"testing"
)

// TestProbeHeaderRAWMeta pins the header probe the scanner and the upload path
// share: a RAW's camera fields come out of the container directories, and the
// asset type and MIME type still come from the extension.
func TestProbeHeaderRAWMeta(t *testing.T) {
	raw, _, _ := dngFixture(t, binary.LittleEndian)
	// The scanner reads one 64 KiB head and treats it as the whole file.
	head := raw
	if len(head) > 64<<10 {
		head = head[:64<<10]
	}

	m := ProbeHeader("IMG_0001.DNG", head)
	if m.AssetType != "IMAGE" {
		t.Fatalf("AssetType = %q, want IMAGE", m.AssetType)
	}
	if m.MimeType != "image/x-adobe-dng" {
		t.Fatalf("MimeType = %q, want image/x-adobe-dng", m.MimeType)
	}
	if m.Orientation != "6" {
		t.Fatalf("Orientation = %q, want 6", m.Orientation)
	}
	if m.Make != "Synthetic" || m.Model != "DN-G1" {
		t.Fatalf("camera = %q %q, want Synthetic DN-G1", m.Make, m.Model)
	}
	if m.DateTimeOriginal == nil {
		t.Fatal("DateTimeOriginal is nil, want the DateTime tag")
	}
}

// TestProbeHeaderRAWSurvivesGarbage keeps a hostile or truncated container from
// costing the file its identity: the extension still classifies it, and nothing
// panics on the way.
func TestProbeHeaderRAWSurvivesGarbage(t *testing.T) {
	for _, head := range [][]byte{nil, {'I', 'I'}, []byte("FUJIFILMCCD-RAW "), make([]byte, 4096)} {
		m := ProbeHeader("IMG_0001.raf", head)
		if m.AssetType != "IMAGE" || m.MimeType != "image/x-fuji-raf" {
			t.Fatalf("head of %d bytes: type/mime = %q/%q, want IMAGE/image/x-fuji-raf",
				len(head), m.AssetType, m.MimeType)
		}
	}
}
