package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"strconv"
	"strings"
)

// RAW containers are handled here without decoding a single sensor pixel. Every
// camera in the list below writes a finished JPEG preview into the file, and
// that preview is all a thumbnail asks for: the container only names the byte
// range. Decoding the raw data itself needs libraw-class code behind cgo, which
// is why this file exists instead — it keeps the tree buildable with
// CGO_ENABLED=0 and adds no dependency.
//
// Nothing here buffers a whole RAW. The TIFF header is read once into a bounded
// window, the ISO-BMFF boxes are walked by size, and only the preview range that
// won the comparison is ever read.
const (
	// maxRAWPreviewBytes caps a candidate preview. Real previews are 20 KB
	// (thumbnail) to 4 MB (full-size preview), so 20 MiB is past all of them and
	// is what stops a hostile length field from becoming an allocation.
	maxRAWPreviewBytes = 20 << 20

	// rawHeaderWindow is the slice of a TIFF-based file the IFD walk reads. IFD0
	// and its children sit in the first kilobytes of every real RAW; the window
	// is generous because DNG writes a long tag list, and it is a hard bound so a
	// pointer cannot make the walk read the file.
	rawHeaderWindow = 1 << 20

	// rawMaxIFDs and rawMaxIFDEntries bound the walk. A cycle in the IFD chain is
	// defeated by the visited map; these two stop a long acyclic chain and a
	// single oversized directory.
	rawMaxIFDs       = 32
	rawMaxIFDEntries = 256

	// rawHeadProbe is how much of a candidate JPEG is read to learn its
	// dimensions. The SOF lives in the first kilobytes; 128 KiB is the same head
	// budget the JPEG thumbnail path already uses.
	rawHeadProbe = 128 << 10

	// rawMaxBoxes bounds the ISO-BMFF walk in a CR3, rawScanBytes the search for
	// the JPEG marker inside a preview box, and rawMaxCMTBytes the CMT1 payload
	// parsed as a TIFF directory.
	rawMaxBoxes    = 256
	rawScanBytes   = 256
	rawMaxCMTBytes = 256 << 10

	// rawMaxReadBytes is the absolute ceiling for one readAtN. It is above the
	// preview cap so a caller cannot ask for something the cap already refused.
	rawMaxReadBytes = 32 << 20
)

// rafMagic opens every Fujifilm RAF, whatever the sensor generation.
var rafMagic = []byte("FUJIFILMCCD-RAW ")

// canonCR3UUID is the vendor extension box Canon uses inside a CR3's moov to
// carry the preview, the thumbnail and copies of the EXIF directories
// (85c0b687-820f-11e0-8111-f4ce462b6a48).
var canonCR3UUID = [16]byte{
	0x85, 0xc0, 0xb6, 0x87, 0x82, 0x0f, 0x11, 0xe0,
	0x81, 0x11, 0xf4, 0xce, 0x46, 0x2b, 0x6a, 0x48,
}

// rawExtensions is the set of extensions IsRAWExtension accepts.
var rawExtensions = map[string]bool{
	".dng": true, ".cr2": true, ".cr3": true, ".nef": true, ".arw": true,
	".rw2": true, ".orf": true, ".raf": true, ".pef": true, ".srw": true,
}

// IsRAWExtension reports whether ext names a RAW container this package can pull
// an embedded preview out of. The leading dot is optional and the match is
// case-insensitive.
func IsRAWExtension(ext string) bool {
	e := strings.ToLower(strings.TrimSpace(ext))
	if e == "" {
		return false
	}
	if e[0] != '.' {
		e = "." + e
	}
	return rawExtensions[e]
}

// rawCandidate is one embedded JPEG a container field points at: an absolute
// file offset and the byte length the container declares.
type rawCandidate struct {
	offset int64
	length int64
	width  int
	height int
}

// ExtractRAWPreview returns the embedded JPEG a RAW file carries, the EXIF
// orientation that applies to it, and whether one was found. minDim selects the
// cheapest usable preview: the smallest candidate whose longest side is at least
// minDim wins, so a thumbnail request takes the camera's small preview and a
// preview request takes the large one. When no candidate reaches minDim the
// largest valid JPEG is returned rather than nothing.
//
// Only headers plus the chosen preview range are read through ra, so a 50 MB
// .nef costs a 1 MiB header window and the preview itself.
func ExtractRAWPreview(ra io.ReaderAt, fileSize int64, minDim int) (jpegBytes []byte, orientation string, ok bool) {
	if ra == nil || fileSize < 16 {
		return nil, "", false
	}
	head := readAtHead(ra, 0, 64)
	if len(head) < 12 {
		return nil, "", false
	}

	var candidates []rawCandidate
	switch {
	case bytes.HasPrefix(head, rafMagic):
		candidates = rafCandidates(ra, fileSize)
	case isCR3Head(head):
		candidates, orientation = cr3Candidates(ra, fileSize)
	case isTIFFHead(head):
		candidates, orientation = tiffCandidates(ra, fileSize)
	default:
		return nil, "", false
	}

	chosen, found := chooseRAWCandidate(ra, fileSize, candidates, minDim)
	if !found {
		return nil, "", false
	}
	blob, readOK := readAtN(ra, chosen.offset, chosen.length)
	if !readOK || len(blob) < 4 || blob[0] != 0xFF || blob[1] != 0xD8 {
		return nil, "", false
	}
	if orientation == "" {
		// Some writers leave IFD0 at 1 and put the rotation in the preview's own
		// APP1 segment, so the JPEG is the fallback for the container.
		var m Meta
		parseJPEG(clampHead(blob, rawHeadProbe), &m)
		orientation = m.Orientation
	}
	return blob, orientation, true
}

// ExtractMeta reads the camera metadata a RAW header carries: orientation,
// make, model, capture time, GPS and lens. It reads the same bounded header
// window as ExtractRAWPreview and never fails on a truncated or hostile file —
// the second result only reports whether the magic was recognised.
func ExtractMeta(ra io.ReaderAt, fileSize int64) (Meta, bool) {
	if ra == nil || fileSize < 8 {
		return Meta{}, false
	}
	head := readAtHead(ra, 0, 64)
	switch {
	case bytes.HasPrefix(head, rafMagic):
		return rafMeta(ra, fileSize), true
	case isCR3Head(head):
		return cr3Meta(ra, fileSize), true
	case isTIFFHead(head):
		return tiffMeta(ra, fileSize), true
	}
	return Meta{}, false
}

// --- detection -------------------------------------------------------------

// isTIFFHead reports whether head opens a TIFF-style file, including the two
// variants that are not 42: Olympus ORF (0x4F52) and Panasonic RW2 (0x0055).
func isTIFFHead(head []byte) bool {
	if len(head) < 8 {
		return false
	}
	var bo binary.ByteOrder
	switch string(head[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return false
	}
	switch bo.Uint16(head[2:4]) {
	case 42, 0x4F52, 0x524F, 0x0055, 0x5500:
		return true
	}
	return false
}

// isCR3Head reports whether head opens an ISO-BMFF file whose ftyp names Canon's
// CR3 brand, as major brand or as one of the compatible brands.
func isCR3Head(head []byte) bool {
	if len(head) < 12 || string(head[4:8]) != "ftyp" {
		return false
	}
	end := min(len(head), 64)
	size := int(binary.BigEndian.Uint32(head[0:4]))
	if size >= 12 && size < end {
		end = size
	}
	for i := 8; i+4 <= end; i += 4 {
		if string(head[i:i+4]) == "crx " {
			return true
		}
	}
	return false
}

// looksLikeRAW reports whether head belongs to a container ExtractRAWPreview
// understands. It is the gate the thumbnail path uses before it tries the RAW
// reader, so a JPEG or PNG never pays for the check.
func looksLikeRAW(head []byte) bool {
	return bytes.HasPrefix(head, rafMagic) || isCR3Head(head) || isTIFFHead(head)
}

// --- Fujifilm RAF ----------------------------------------------------------

// rafCandidates reads the RAF header, which is big-endian whatever the sensor,
// and returns the JPEG its fixed offset/length fields name.
func rafCandidates(ra io.ReaderAt, fileSize int64) []rawCandidate {
	const headerLen = 0x5C
	head := readAtHead(ra, 0, headerLen)
	if len(head) < headerLen || !bytes.HasPrefix(head, rafMagic) {
		return nil
	}
	offset := int64(binary.BigEndian.Uint32(head[0x54:0x58]))
	length := int64(binary.BigEndian.Uint32(head[0x58:0x5C]))
	if !validCandidate(offset, length, fileSize) {
		return nil
	}
	return []rawCandidate{{offset: offset, length: length}}
}

// --- Canon CR3 -------------------------------------------------------------

// isoBox is one ISO-BMFF box: where it starts, where its payload starts, and its
// total size including the header.
type isoBox struct {
	typ          string
	start        int64
	payloadStart int64
	size         int64
}

// readISOBox reads one box header at off. The payload is never read, so a
// multi-gigabyte mdat costs eight bytes here.
func readISOBox(ra io.ReaderAt, off, limit int64) (isoBox, bool) {
	if off < 0 || off+8 > limit {
		return isoBox{}, false
	}
	hdr := readAtHead(ra, off, 16)
	if len(hdr) < 8 {
		return isoBox{}, false
	}
	size := int64(binary.BigEndian.Uint32(hdr[0:4]))
	typ := string(hdr[4:8])
	headerLen := int64(8)
	switch size {
	case 0:
		// "To end of file", which is only legal for the last box.
		size = limit - off
	case 1:
		if len(hdr) < 16 {
			return isoBox{}, false
		}
		size = int64(binary.BigEndian.Uint64(hdr[8:16]))
		headerLen = 16
	}
	if size < headerLen || size > limit-off {
		return isoBox{}, false
	}
	return isoBox{typ: typ, start: off, payloadStart: off + headerLen, size: size}, true
}

// cr3Candidates walks a CR3 just far enough to reach the Canon uuid box inside
// moov, and returns the preview candidates plus the orientation from CMT1.
func cr3Candidates(ra io.ReaderAt, fileSize int64) ([]rawCandidate, string) {
	boxes := 0
	for off := int64(0); off+8 <= fileSize && boxes < rawMaxBoxes; {
		bx, ok := readISOBox(ra, off, fileSize)
		if !ok {
			return nil, ""
		}
		boxes++
		if bx.typ == "moov" {
			return cr3CanonUUIDs(ra, bx, &boxes)
		}
		off = bx.start + bx.size
	}
	return nil, ""
}

// cr3CanonUUIDs scans a moov for Canon's uuid boxes.
func cr3CanonUUIDs(ra io.ReaderAt, moov isoBox, boxes *int) ([]rawCandidate, string) {
	var candidates []rawCandidate
	orientation := ""
	end := moov.start + moov.size
	for off := moov.payloadStart; off+8 <= end && *boxes < rawMaxBoxes; {
		bx, ok := readISOBox(ra, off, end)
		if !ok {
			return candidates, orientation
		}
		*boxes++
		if bx.typ == "uuid" {
			id := readAtHead(ra, bx.payloadStart, 16)
			if len(id) == 16 && [16]byte(id) == canonCR3UUID {
				// The 16-byte identifier is skipped, not the box end: the
				// children still run to the end of the uuid box.
				inner := isoBox{
					typ:          bx.typ,
					start:        bx.start,
					payloadStart: bx.payloadStart + 16,
					size:         bx.size,
				}
				c, o := cr3PreviewBoxes(ra, inner, boxes)
				candidates = append(candidates, c...)
				if orientation == "" {
					orientation = o
				}
			}
		}
		off = bx.start + bx.size
	}
	return candidates, orientation
}

// cr3PreviewBoxes reads the boxes inside Canon's uuid: PRVW holds the preview
// JPEG, THMB the small thumbnail, CMT1 a copy of IFD0. THMB is the fallback for
// a file that carries no PRVW.
func cr3PreviewBoxes(ra io.ReaderAt, parent isoBox, boxes *int) ([]rawCandidate, string) {
	var candidates []rawCandidate
	orientation := ""
	var thumb *isoBox
	end := parent.start + parent.size
	for off := parent.payloadStart; off+8 <= end && *boxes < rawMaxBoxes; {
		bx, ok := readISOBox(ra, off, end)
		if !ok {
			break
		}
		*boxes++
		switch bx.typ {
		case "PRVW":
			if c, ok := cr3ImageBox(ra, bx); ok {
				candidates = append(candidates, c)
			}
		case "THMB":
			t := bx
			thumb = &t
		case "CMT1":
			if o := cr3CMT1Orientation(ra, bx); o != "" {
				orientation = o
			}
		}
		off = bx.start + bx.size
	}
	if len(candidates) == 0 && thumb != nil {
		if c, ok := cr3ImageBox(ra, *thumb); ok {
			candidates = append(candidates, c)
		}
	}
	return candidates, orientation
}

// cr3ImageBox locates the JPEG inside a PRVW or THMB payload. Canon writes a
// short fixed header (declared length, width, height) and then the JPEG itself;
// the box already bounds the blob, so the declared fields are not needed and the
// SOI marker is the authority for where the image starts.
func cr3ImageBox(ra io.ReaderAt, bx isoBox) (rawCandidate, bool) {
	length := bx.start + bx.size - bx.payloadStart
	if length < 16 {
		return rawCandidate{}, false
	}
	length = min(length, maxRAWPreviewBytes)
	head := readAtHead(ra, bx.payloadStart, min(length, rawScanBytes))
	for i := 0; i+3 <= len(head); i++ {
		if head[i] == 0xFF && head[i+1] == 0xD8 && head[i+2] == 0xFF {
			return rawCandidate{offset: bx.payloadStart + int64(i), length: length - int64(i)}, true
		}
	}
	return rawCandidate{}, false
}

// cr3CMT1Orientation reads the orientation out of a CMT1 box, which holds either
// a complete little-endian TIFF block or a bare IFD0.
func cr3CMT1Orientation(ra io.ReaderAt, bx isoBox) string {
	n := bx.start + bx.size - bx.payloadStart
	if n < 8 {
		return ""
	}
	n = min(n, rawMaxCMTBytes)
	return tiffOrientation(readAtHead(ra, bx.payloadStart, n))
}

// tiffOrientation returns tag 0x0112 from the first directory of buf.
func tiffOrientation(buf []byte) string {
	if len(buf) < 8 {
		return ""
	}
	t := &tiff{b: buf, bo: binary.LittleEndian}
	ifd0 := 0
	if bom := string(buf[:2]); bom == "II" || bom == "MM" {
		if bom == "MM" {
			t.bo = binary.BigEndian
		}
		magic, ok := t.u16(2)
		if !ok || (magic != 42 && magic != 0x4F52 && magic != 0x0055) {
			return ""
		}
		off, ok := t.u32(4)
		if !ok {
			return ""
		}
		ifd0 = int(off)
	}
	out := ""
	t.walkIFD(ifd0, func(e tiffEntry) {
		if out != "" || e.tag != 0x0112 {
			return
		}
		if v, ok := t.intVal(e); ok && v >= 1 && v <= 8 {
			out = strconv.Itoa(int(v))
		}
	})
	return out
}

// --- TIFF-based RAW --------------------------------------------------------

// rawTIFF walks the directories of a TIFF-based RAW inside a bounded window.
type rawTIFF struct {
	win      []byte
	t        *tiff
	fileSize int64

	visited     map[uint32]struct{}
	ifds        int
	candidates  []rawCandidate
	orientation string
}

func (r *rawTIFF) add(offset, length int64) {
	if !validCandidate(offset, length, r.fileSize) {
		return
	}
	r.candidates = append(r.candidates, rawCandidate{offset: offset, length: length})
}

// walk visits one IFD, its SubIFDs and the next IFD in the chain. Depth is not
// tracked separately: the visited map plus rawMaxIFDs already bound the walk, and
// a RAW nests SubIFDs at most two deep.
func (r *rawTIFF) walk(off uint32) {
	if r.ifds >= rawMaxIFDs || int64(off) >= int64(len(r.win)) {
		return
	}
	if _, seen := r.visited[off]; seen {
		return
	}
	r.visited[off] = struct{}{}
	r.ifds++

	n, ok := r.t.u16(int(off))
	if !ok || n == 0 {
		return
	}
	entries := min(int(n), rawMaxIFDEntries)

	var (
		jpegOffset, jpegLength   int64 = -1, -1
		stripOffset, stripLength int64 = -1, -1
		compression              int64 = -1
		subIFDs                  []uint32
	)
	for i := 0; i < entries; i++ {
		p := int(off) + 2 + i*12
		tagID, ok := r.t.u16(p)
		if !ok {
			return
		}
		typ, ok := r.t.u16(p + 2)
		if !ok {
			return
		}
		count, ok := r.t.u32(p + 4)
		if !ok {
			return
		}
		size := tiffTypeSize(typ) * int(count)
		if size < 0 {
			continue
		}
		valOff := p + 8
		if size > 4 {
			v, ok := r.t.u32(p + 8)
			if !ok {
				continue
			}
			valOff = int(v)
		}
		e := tiffEntry{tag: tagID, typ: typ, count: count, valOff: valOff, size: size}

		switch tagID {
		case 0x0112: // Orientation
			if r.orientation != "" {
				continue
			}
			if v, ok := r.t.intVal(e); ok && v >= 1 && v <= 8 {
				r.orientation = strconv.Itoa(int(v))
			}
		case 0x0201: // JPEGInterchangeFormat
			if count == 1 {
				if v, ok := r.t.intVal(e); ok {
					jpegOffset = v
				}
			}
		case 0x0202: // JPEGInterchangeFormatLength
			if count == 1 {
				if v, ok := r.t.intVal(e); ok {
					jpegLength = v
				}
			}
		case 0x0111: // StripOffsets
			if count == 1 {
				if v, ok := r.t.intVal(e); ok {
					stripOffset = v
				}
			}
		case 0x0117: // StripByteCounts
			if count == 1 {
				if v, ok := r.t.intVal(e); ok {
					stripLength = v
				}
			}
		case 0x0103: // Compression
			if v, ok := r.t.intVal(e); ok {
				compression = v
			}
		case 0x002E:
			// Panasonic RW2 JpgFromRaw: an undefined blob whose value field is
			// the absolute file offset of a JPEG and whose count is its length.
			if (typ == 7 || typ == 1) && count > 4 {
				r.add(int64(valOff), int64(count))
			}
		case 0x014A: // SubIFDs
			subs := min(int(count), 4)
			for k := 0; k < subs; k++ {
				v, ok := r.t.u32(valOff + k*4)
				if !ok || v == 0 {
					continue
				}
				subIFDs = append(subIFDs, v)
			}
		}
	}

	if jpegOffset > 0 && jpegLength > 0 {
		r.add(jpegOffset, jpegLength)
	}
	// A single-strip directory whose compression is old-style (6) or baseline
	// (7) JPEG is a preview: that is how DNG, NEF, ARW and CR2 store one.
	if stripOffset > 0 && stripLength > 0 && (compression == 6 || compression == 7) {
		r.add(stripOffset, stripLength)
	}

	for _, sub := range subIFDs {
		r.walk(sub)
	}
	// The next-IFD pointer follows the real entry count, not the clamped one, so
	// a hostile count cannot make the chain jump somewhere it does not belong.
	if next, ok := r.t.u32(int(off) + 2 + int(n)*12); ok && next != 0 {
		r.walk(next)
	}
}

// tiffCandidates opens the header window of a TIFF-based RAW and walks it.
func tiffCandidates(ra io.ReaderAt, fileSize int64) ([]rawCandidate, string) {
	win := readAtHead(ra, 0, min(fileSize, rawHeaderWindow))
	if len(win) < 8 {
		return nil, ""
	}
	var bo binary.ByteOrder
	switch string(win[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return nil, ""
	}
	ifd0, ok := (&tiff{b: win, bo: bo}).u32(4)
	if !ok || ifd0 == 0 {
		return nil, ""
	}
	r := &rawTIFF{
		win:      win,
		t:        &tiff{b: win, bo: bo},
		fileSize: fileSize,
		visited:  make(map[uint32]struct{}, 8),
	}
	r.walk(ifd0)
	return r.candidates, r.orientation
}

// --- candidate selection ---------------------------------------------------

// validCandidate applies the bounds every container field must pass before it
// may point at a preview.
func validCandidate(offset, length, fileSize int64) bool {
	if offset <= 0 || length <= 0 || length > maxRAWPreviewBytes {
		return false
	}
	if offset >= fileSize || offset+length > fileSize {
		return false
	}
	return true
}

// chooseRAWCandidate probes each candidate's JPEG header and picks the smallest
// one that still covers minDim, falling back to the largest valid JPEG. Probing
// costs a 128 KiB read per candidate and never allocates pixel memory.
func chooseRAWCandidate(ra io.ReaderAt, fileSize int64, candidates []rawCandidate, minDim int) (rawCandidate, bool) {
	var bestFit, bestAny rawCandidate
	haveFit, haveAny := false, false
	for _, c := range candidates {
		if !validCandidate(c.offset, c.length, fileSize) {
			continue
		}
		head := readAtHead(ra, c.offset, min(c.length, rawHeadProbe))
		if len(head) < 4 || head[0] != 0xFF || head[1] != 0xD8 {
			continue
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(head))
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
			continue
		}
		c.width, c.height = cfg.Width, cfg.Height
		if !haveAny || c.length > bestAny.length {
			bestAny, haveAny = c, true
		}
		longest := max(c.width, c.height)
		if minDim <= 0 || longest >= minDim {
			if !haveFit || c.length < bestFit.length {
				bestFit, haveFit = c, true
			}
		}
	}
	if haveFit {
		return bestFit, true
	}
	return bestAny, haveAny
}

// --- metadata --------------------------------------------------------------

// tiffMeta reads the EXIF directories of a TIFF-based RAW from the header
// window. Offsets are relative to the file, and the window starts at zero, so
// the same tag handling as a JPEG's APP1 block applies.
func tiffMeta(ra io.ReaderAt, fileSize int64) Meta {
	win := readAtHead(ra, 0, min(fileSize, rawHeaderWindow))
	if len(win) < 8 {
		return Meta{}
	}
	var bo binary.ByteOrder
	switch string(win[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return Meta{}
	}
	t := &tiff{b: win, bo: bo}
	ifd0, ok := t.u32(4)
	if !ok || ifd0 == 0 {
		return Meta{}
	}
	var m Meta
	parseTIFFDir(t, int(ifd0), &m)
	return m
}

// rafMeta reads the metadata from the EXIF block of a RAF's embedded JPEG, which
// is where Fujifilm puts it.
func rafMeta(ra io.ReaderAt, fileSize int64) Meta {
	var m Meta
	candidates := rafCandidates(ra, fileSize)
	chosen, ok := chooseRAWCandidate(ra, fileSize, candidates, 0)
	if !ok {
		return m
	}
	head := readAtHead(ra, chosen.offset, min(chosen.length, rawHeadProbe))
	parseJPEG(head, &m)
	return m
}

// cr3Meta reads CMT1, Canon's copy of IFD0, and falls back to the preview's own
// EXIF block for anything CMT1 does not carry.
func cr3Meta(ra io.ReaderAt, fileSize int64) Meta {
	var m Meta
	boxes := 0
	var cmt1 *isoBox
	for off := int64(0); off+8 <= fileSize && boxes < rawMaxBoxes; {
		bx, ok := readISOBox(ra, off, fileSize)
		if !ok {
			break
		}
		boxes++
		if bx.typ != "moov" {
			off = bx.start + bx.size
			continue
		}
		end := bx.start + bx.size
		for inner := bx.payloadStart; inner+8 <= end && boxes < rawMaxBoxes; {
			child, ok := readISOBox(ra, inner, end)
			if !ok {
				break
			}
			boxes++
			if child.typ == "uuid" {
				id := readAtHead(ra, child.payloadStart, 16)
				if len(id) == 16 && [16]byte(id) == canonCR3UUID {
					if b := findCR3CMT1(ra, child, &boxes); b != nil {
						cmt1 = b
					}
				}
			}
			inner = child.start + child.size
		}
		break
	}

	if cmt1 != nil {
		n := min(cmt1.start+cmt1.size-cmt1.payloadStart, rawMaxCMTBytes)
		buf := readAtHead(ra, cmt1.payloadStart, n)
		if len(buf) >= 8 {
			if bom := string(buf[:2]); bom == "II" || bom == "MM" {
				var bo binary.ByteOrder = binary.LittleEndian
				if bom == "MM" {
					bo = binary.BigEndian
				}
				t := &tiff{b: buf, bo: bo}
				if off, ok := t.u32(4); ok {
					parseTIFFDir(t, int(off), &m)
				}
			}
		}
	}
	if m.Orientation == "" || m.Width == 0 {
		candidates, _ := cr3Candidates(ra, fileSize)
		if chosen, ok := chooseRAWCandidate(ra, fileSize, candidates, 0); ok {
			var preview Meta
			parseJPEG(readAtHead(ra, chosen.offset, min(chosen.length, rawHeadProbe)), &preview)
			if m.Orientation == "" {
				m.Orientation = preview.Orientation
			}
			if m.DateTimeOriginal == nil {
				m.DateTimeOriginal = preview.DateTimeOriginal
			}
			if m.Make == "" {
				m.Make = preview.Make
			}
			if m.Model == "" {
				m.Model = preview.Model
			}
		}
	}
	return m
}

// findCR3CMT1 returns the CMT1 box inside a Canon uuid box.
func findCR3CMT1(ra io.ReaderAt, uuidBox isoBox, boxes *int) *isoBox {
	start := uuidBox.payloadStart + 16
	end := uuidBox.start + uuidBox.size
	for off := start; off+8 <= end && *boxes < rawMaxBoxes; {
		bx, ok := readISOBox(ra, off, end)
		if !ok {
			return nil
		}
		*boxes++
		if bx.typ == "CMT1" {
			return &bx
		}
		off = bx.start + bx.size
	}
	return nil
}

// --- reads -----------------------------------------------------------------

// readAtN returns exactly n bytes from off, or false when the file is shorter or
// the read fails. It is the strict form: a short preview is a broken container,
// not an acceptable result.
func readAtN(ra io.ReaderAt, off, n int64) ([]byte, bool) {
	if ra == nil || off < 0 || n <= 0 || n > rawMaxReadBytes {
		return nil, false
	}
	buf := make([]byte, n)
	got, err := ra.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, false
	}
	if int64(got) != n {
		return nil, false
	}
	return buf, true
}

// readAtHead returns up to n bytes from off. It is the lenient form used for
// probes and header windows, where a short file is an ordinary outcome.
func readAtHead(ra io.ReaderAt, off, n int64) []byte {
	if ra == nil || off < 0 || n <= 0 || n > rawMaxReadBytes {
		return nil
	}
	buf := make([]byte, n)
	got, err := ra.ReadAt(buf, off)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil
	}
	if got <= 0 {
		return nil
	}
	return buf[:got]
}

// clampHead returns at most n bytes of b.
func clampHead(b []byte, n int) []byte {
	if len(b) > n {
		return b[:n]
	}
	return b
}

// --- thumbnail integration -------------------------------------------------

// GenerateFromReaderAt renders a thumbnail from an embedded JPEG preview inside
// a RAW container. Only the chosen preview range is read from ra, and the decode
// is charged against DecodePixelBudget from the preview's own SOF before any
// pixel memory is allocated.
//
// The returned dimensions are the preview's, because the sensor frame's size is
// not knowable without decoding it; callers that need the sensor dimensions get
// them from ExtractMeta or from the asset row.
func (c *ThumbCache) GenerateFromReaderAt(ra io.ReaderAt, fileSize int64, assetID, size, orientation string) (path string, thumbhashB64 string, origW, origH int, err error) {
	if ra == nil || fileSize <= 0 {
		return "", "", 0, 0, fmt.Errorf("media: RAW preview needs a readable file")
	}
	preview, previewOrientation, ok := ExtractRAWPreview(ra, fileSize, thumbTarget(size))
	if !ok {
		return "", "", 0, 0, fmt.Errorf("media: no embedded preview in the RAW container")
	}
	if strings.TrimSpace(orientation) == "" {
		orientation = previewOrientation
	}
	cfg, cfgErr := jpeg.DecodeConfig(bytes.NewReader(preview))
	if cfgErr != nil {
		return "", "", 0, 0, fmt.Errorf("media: decode RAW preview header: %w", cfgErr)
	}
	if int64(cfg.Width)*int64(cfg.Height) > int64(DecodePixelBudget) {
		return "", "", 0, 0, fmt.Errorf("%w: %dx%d", ErrImageTooLarge, cfg.Width, cfg.Height)
	}
	img, decErr := jpeg.Decode(bytes.NewReader(preview))
	if decErr != nil {
		return "", "", 0, 0, fmt.Errorf("media: decode RAW preview: %w", decErr)
	}
	return c.render(img, 0, 0, assetID, size, orientation)
}

// rawSource supplies an io.ReaderAt and the file size for a RAW stream. A stream
// that is both seekable and random-access is used as-is; a stream the caller
// already buffered whole in head is served from memory. Anything else declines,
// because a preview offset cannot be trusted without a known file size.
func rawSource(r io.Reader, head []byte) (io.ReaderAt, int64, bool) {
	ra, isReaderAt := r.(io.ReaderAt)
	if isReaderAt {
		if seeker, ok := r.(io.Seeker); ok {
			if cur, err := seeker.Seek(0, io.SeekCurrent); err == nil {
				size, seekErr := seeker.Seek(0, io.SeekEnd)
				_, restoreErr := seeker.Seek(cur, io.SeekStart)
				if seekErr == nil && restoreErr == nil && size > 0 {
					return ra, size, true
				}
			}
		}
	}
	// Peek returns short only at EOF, so a head shorter than the budget is the
	// whole file and can serve as its own ReaderAt.
	if len(head) > 0 && len(head) < thumbHeadBytes {
		return bytes.NewReader(head), int64(len(head)), true
	}
	return nil, 0, false
}
