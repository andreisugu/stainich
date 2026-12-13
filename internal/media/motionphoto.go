package media

import (
	"bytes"
	"encoding/binary"
	"io"
	"math"
)

// A motion photo is a still with a short MP4 appended to it. Nothing in the MP4
// marks where it starts: the phone either records the video's length in the
// still's XMP (Google Camera, Pixel, Android Ultra HDR) or writes a marker
// between the two halves (Samsung). Both are recovered here from headers, and
// every candidate is checked against the ISO-BMFF box at the claimed offset, so
// a wrong offset is refused rather than served.
const (
	// motionHeadBytes is how much of the still is searched for XMP. The packet
	// sits in the first APP1 segment, well inside this bound.
	motionHeadBytes = 128 << 10

	// motionTailBytes is the Samsung search window. The marker precedes the MP4,
	// so it is at most this far from the end of a clip that fits a phone's
	// motion-photo budget.
	motionTailBytes = 256 << 10

	// motionAttrWindow bounds the search from a Container:Item's Semantic to its
	// Length, so a packet with many items cannot make the scan quadratic.
	motionAttrWindow = 512

	// motionMinVideo is the smallest thing that can be a video: a 24-byte ftyp
	// box and nothing else is already degenerate, and anything shorter cannot be
	// a container at all.
	motionMinVideo = 24

	// motionMaxFtypBox and motionMaxSamsungPad bound the two fields that are read
	// before the ftyp check decides.
	motionMaxFtypBox    = 4096
	motionMaxSamsungPad = 64
)

// MotionPhoto locates the video appended to a motion photo.
type MotionPhoto struct {
	VideoOffset int64  // absolute byte offset of the appended MP4
	VideoLength int64  // its length, so the pair is < fileSize
	MimeType    string // "video/mp4"
}

// motionMarkers are the XMP fields the two Google Camera generations use.
var (
	motionSemantic   = []byte(`Item:Semantic="MotionPhoto"`)
	motionLengthAttr = []byte("Item:Length")
	googleV1Offset   = []byte("GCamera:MicroVideoOffset")
	samsungMarker    = []byte("MotionPhoto_Data")
)

// DetectMotionPhoto reports whether the file behind ra is a motion photo and, if
// so, where its video starts and how long it is. Only headers and at most the
// last 256 KiB are read: the MP4 itself is never buffered here.
func DetectMotionPhoto(ra io.ReaderAt, fileSize int64) (MotionPhoto, bool) {
	if ra == nil || fileSize < motionMinVideo {
		return MotionPhoto{}, false
	}
	head := readAtHead(ra, 0, min(fileSize, motionHeadBytes))
	if len(head) < 4 || head[0] != 0xFF || head[1] != 0xD8 {
		return MotionPhoto{}, false
	}
	// Pixel and Ultra HDR files describe the video in a Container:Directory, the
	// older Google Camera files in GCamera:MicroVideoOffset. Both give a length
	// counted backwards from the end of the file.
	if mp, ok := googleMotionPhoto(ra, fileSize, head); ok {
		return mp, true
	}
	return samsungMotionPhoto(ra, fileSize)
}

// OpenMotionPhotoVideo returns a zero-copy view of the appended MP4. The reader
// is a section of ra, so seeking inside the video costs nothing and the still is
// never read.
func OpenMotionPhotoVideo(ra io.ReaderAt, mp MotionPhoto) *io.SectionReader {
	return io.NewSectionReader(ra, mp.VideoOffset, mp.VideoLength)
}

// googleMotionPhoto reads the two Google Camera XMP layouts.
func googleMotionPhoto(ra io.ReaderAt, fileSize int64, head []byte) (MotionPhoto, bool) {
	// Generation 2: Container:Directory with Item:Semantic="MotionPhoto" and the
	// video's length in the same item.
	if at := bytes.Index(head, motionSemantic); at >= 0 {
		// Length follows Semantic in every packet written by the camera; the
		// backward search covers a writer that emits the attributes in another
		// order.
		if n, ok := xmpInt(head, motionLengthAttr, at, motionAttrWindow); ok {
			if mp, ok := motionPhotoFromLength(ra, fileSize, n); ok {
				return mp, true
			}
		}
		if n, ok := xmpInt(head, motionLengthAttr, max(0, at-motionAttrWindow), motionAttrWindow); ok {
			if mp, ok := motionPhotoFromLength(ra, fileSize, n); ok {
				return mp, true
			}
		}
	}
	// Generation 1: GCamera:MicroVideo="1" and the video's length in
	// MicroVideoOffset.
	if bytes.Contains(head, []byte("GCamera:MicroVideo")) {
		if n, ok := xmpInt(head, googleV1Offset, 0, len(head)); ok {
			if mp, ok := motionPhotoFromLength(ra, fileSize, n); ok {
				return mp, true
			}
		}
	}
	return MotionPhoto{}, false
}

// motionPhotoFromLength turns an XMP video length into a validated range. The
// video is the tail of the file, so its offset is the length counted backwards.
func motionPhotoFromLength(ra io.ReaderAt, fileSize, length int64) (MotionPhoto, bool) {
	if length <= 0 {
		return MotionPhoto{}, false
	}
	return validatedMotionPhoto(ra, fileSize, fileSize-length, length)
}

// samsungMotionPhoto finds the marker Samsung writes between the still and the
// video. The bytes immediately after the marker are the MP4, so the ftyp check
// is what confirms it; a few bytes of alignment padding are tolerated.
func samsungMotionPhoto(ra io.ReaderAt, fileSize int64) (MotionPhoto, bool) {
	tail := min(fileSize, int64(motionTailBytes))
	start := fileSize - tail
	buf := readAtHead(ra, start, tail)
	for from := 0; ; {
		rel := bytes.Index(buf[from:], samsungMarker)
		if rel < 0 {
			return MotionPhoto{}, false
		}
		afterMarker := start + int64(from+rel) + int64(len(samsungMarker))
		for pad := int64(0); pad <= motionMaxSamsungPad; pad++ {
			offset := afterMarker + pad
			if offset >= fileSize {
				break
			}
			if mp, ok := validatedMotionPhoto(ra, fileSize, offset, fileSize-offset); ok {
				return mp, true
			}
		}
		from += rel + len(samsungMarker)
	}
}

// validatedMotionPhoto is the one place a candidate range is accepted. The
// ftyp box at the offset has to exist, sit inside the file and carry a sane box
// size: that is what turns a hostile or stale XMP field into a refusal instead
// of a broken video range.
func validatedMotionPhoto(ra io.ReaderAt, fileSize, offset, length int64) (MotionPhoto, bool) {
	if offset <= 0 || offset >= fileSize {
		return MotionPhoto{}, false
	}
	if length < motionMinVideo || offset+length > fileSize {
		return MotionPhoto{}, false
	}
	hdr := readAtHead(ra, offset, 12)
	if len(hdr) < 12 || string(hdr[4:8]) != "ftyp" {
		return MotionPhoto{}, false
	}
	if size := int64(binary.BigEndian.Uint32(hdr[0:4])); size < 16 || size > motionMaxFtypBox {
		return MotionPhoto{}, false
	}
	return MotionPhoto{VideoOffset: offset, VideoLength: length, MimeType: "video/mp4"}, true
}

// xmpInt reads the unsigned integer that follows key in buf, searching no more
// than window bytes from from. It accepts both XMP forms: the attribute
// (`Item:Length="12"`) and the element (`>12<`), skipping the separator
// characters between the name and the value.
func xmpInt(buf []byte, key []byte, from, window int) (int64, bool) {
	if from < 0 || from >= len(buf) || window <= 0 {
		return 0, false
	}
	end := min(from+window, len(buf))
	rel := bytes.Index(buf[from:end], key)
	if rel < 0 {
		return 0, false
	}
	p := from + rel + len(key)
	for p < end && xmpValueSeparator(buf[p]) {
		p++
	}
	start := p
	var value int64
	for p < end && buf[p] >= '0' && buf[p] <= '9' {
		if value > (math.MaxInt64-9)/10 {
			return 0, false
		}
		value = value*10 + int64(buf[p]-'0')
		p++
	}
	if p == start {
		return 0, false
	}
	return value, true
}

// xmpValueSeparator reports whether c sits between an XMP name and its value:
// the quote and equals of the attribute form, the bracket of the element form,
// and the whitespace either writer may put there.
func xmpValueSeparator(c byte) bool {
	switch c {
	case '"', '\'', '=', '>', ' ', '\t', '\n', '\r':
		return true
	}
	return false
}
