//go:build vthumb

package vthumb

import (
	"bytes"
	"encoding/binary"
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
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %q: %v", path, err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		t.Fatalf("stat %q: %v", path, err)
	}
	img, err := Frame(file, info.Size())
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
	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer file.Close()
	if _, err := Frame(file, int64(len("definitely not an mp4 container"))); err == nil {
		t.Fatalf("Frame accepted a non-video file")
	}
}

// flvAVC builds a minimal legacy-AVC FLV: a sequence header and one keyframe.
// The config bytes are arbitrary — indexing a file never parses parameter sets —
// so this stays small and needs no binary fixture in the repository.
func flvAVC(codec byte) []byte {
	tag := func(data []byte) []byte {
		b := []byte{9, byte(len(data) >> 16), byte(len(data) >> 8), byte(len(data)), 0, 0, 0, 0, 0, 0, 0}
		b = append(b, data...)
		return binary.BigEndian.AppendUint32(b, uint32(len(data)+11))
	}
	seq := append([]byte{0x10 | codec, 0, 0, 0, 0}, []byte("avcC-config")...)
	frame := []byte{0x10 | codec, 1, 0, 0, 0, 0, 0, 0, 1, 0x65}
	return append([]byte{'F', 'L', 'V', 1, 5, 0, 0, 0, 9, 0, 0, 0, 0},
		append(tag(seq), tag(frame)...)...)
}

// TestH264TrackReadsFLV pins the FLV wiring: the demuxer already indexes the
// file, so only the codec guard stands between an AVC FLV and a frame.
func TestH264TrackReadsFLV(t *testing.T) {
	data := flvAVC(7) // flv.VideoAVC
	track, err := h264Track(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatalf("h264Track(FLV/AVC): %v", err)
	}
	if track == nil || track.Len() != 1 {
		t.Fatalf("h264Track(FLV/AVC) = %v, want one sample", track)
	}
}

// TestH264TrackRefusesFLVHEVC keeps non-H.264 FLV off the decode path: the
// guard must reject codec 12 before any sample is read.
func TestH264TrackRefusesFLVHEVC(t *testing.T) {
	data := flvAVC(12) // flv.VideoHEVC
	if track, err := h264Track(bytes.NewReader(data), int64(len(data))); err == nil || track != nil {
		t.Fatalf("h264Track(FLV/HEVC) = %v, %v; want a refusal", track, err)
	}
}

// TestValidPrefixStopsAtTrailingJunk: WhatsApp exports end with a proprietary
// box and stray bytes; the retry must cut at the last complete box.
func TestValidPrefixStopsAtTrailingJunk(t *testing.T) {
	var buf []byte
	add := func(kind string, size int) {
		box := make([]byte, size)
		box[0] = byte(size >> 24)
		box[1] = byte(size >> 16)
		box[2] = byte(size >> 8)
		box[3] = byte(size)
		copy(box[4:8], kind)
		buf = append(buf, box...)
	}
	add("ftyp", 24)
	add("moov", 16)
	good := len(buf)
	add("mdat", 32)
	good += 32
	// trailing bytes that claim to be an enormous box
	buf = append(buf, 0x72, 0xd6, 0xbc, 0xe0, 0x00, 0x00, 0x00, 0x01)
	buf = append(buf, make([]byte, 16)...)

	got := validPrefix(bytes.NewReader(buf), int64(len(buf)))
	if int(got) != good {
		t.Fatalf("validPrefix = %d, want %d", got, good)
	}

	broken := []byte{0xff, 0xff, 0xff, 0xff, 'j', 'u', 'n', 'k', 1, 2, 3, 4}
	if got := validPrefix(bytes.NewReader(broken), int64(len(broken))); got != 0 {
		t.Fatalf("validPrefix on a broken file = %d, want 0", got)
	}
}
