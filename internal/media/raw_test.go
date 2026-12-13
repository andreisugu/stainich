package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// --- synthetic RAW builders ------------------------------------------------

// rawIFDTag is one entry of a synthetic RAW directory. data is the inline value
// when it is at most four bytes and an overflow payload otherwise.
type rawIFDTag struct {
	id    uint16
	typ   uint16
	count uint32
	data  []byte
}

// rawLayout lays out TIFF directories and their overflow payloads in one buffer
// at caller-chosen offsets, which is what lets a fixture point a SubIFD or a
// strip offset at real bytes in the same file.
type rawLayout struct {
	order  binary.ByteOrder
	buf    []byte
	cursor int
	dirs   map[string]int
}

func newRawLayout(order binary.ByteOrder, prefix []byte, size int) *rawLayout {
	l := &rawLayout{order: order, buf: make([]byte, size), dirs: map[string]int{}}
	copy(l.buf, prefix)
	l.cursor = len(prefix)
	return l
}

// reserveDir claims room for a directory of n tags and returns its offset.
func (l *rawLayout) reserveDir(name string, n int) int {
	off := l.cursor
	l.cursor += 2 + 12*n + 4
	if l.cursor > len(l.buf) {
		panic("rawLayout: buffer too small")
	}
	l.dirs[name] = off
	return off
}

// payload places b at the cursor and returns its offset.
func (l *rawLayout) payload(b []byte) int {
	off := l.cursor
	copy(l.buf[off:], b)
	l.cursor += len(b)
	if l.cursor%2 == 1 {
		l.cursor++
	}
	if l.cursor > len(l.buf) {
		panic("rawLayout: buffer too small")
	}
	return off
}

// fill writes the directory reserved under name, chaining next as IFD1 does.
func (l *rawLayout) fill(name string, tags []rawIFDTag, next uint32) {
	off := l.dirs[name]
	l.order.PutUint16(l.buf[off:], uint16(len(tags)))
	p := off + 2
	for _, tg := range tags {
		l.order.PutUint16(l.buf[p:], tg.id)
		l.order.PutUint16(l.buf[p+2:], tg.typ)
		l.order.PutUint32(l.buf[p+4:], tg.count)
		if len(tg.data) <= 4 {
			copy(l.buf[p+8:p+12], tg.data)
		} else {
			l.order.PutUint32(l.buf[p+8:], uint32(l.payload(tg.data)))
		}
		p += 12
	}
	l.order.PutUint32(l.buf[p:], next)
}

func (l *rawLayout) bytes() []byte { return l.buf[:l.cursor] }

func ord16(order binary.ByteOrder, v uint16) []byte {
	b := make([]byte, 2)
	order.PutUint16(b, v)
	return b
}

func ord32(order binary.ByteOrder, v uint32) []byte {
	b := make([]byte, 4)
	order.PutUint32(b, v)
	return b
}

// solidJPEG encodes a w×h image of one colour, so a rendered thumbnail proves
// which preview was used.
func solidJPEG(t *testing.T, w, h int, c color.RGBA, orientation string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	jpg := encodeJPEG(t, img)
	if orientation == "" {
		return jpg
	}
	var tags []tag
	tags = append(tags, tag{id: 0x0112, typ: 3, count: 1, data: u16s(parseOrientationValue(t, orientation))})
	return withEXIF(jpg, buildTIFF(tags, nil, nil))
}

func parseOrientationValue(t *testing.T, s string) uint16 {
	t.Helper()
	switch s {
	case "1":
		return 1
	case "3":
		return 3
	case "6":
		return 6
	case "8":
		return 8
	}
	t.Fatalf("unsupported orientation %q", s)
	return 1
}

var (
	redPixel   = color.RGBA{R: 220, A: 255}
	greenPixel = color.RGBA{G: 220, A: 255}
	bluePixel  = color.RGBA{B: 220, A: 255}
)

// dngFixture builds a TIFF-based RAW the way a DNG or CR2 does: IFD0 carries the
// camera tags and a SubIFD pointer, the SubIFD names a full-size JPEG preview as
// a single strip, and IFD1 carries a smaller JPEGInterchangeFormat preview. The
// big preview is blue, the small one green.
func dngFixture(t *testing.T, order binary.ByteOrder) (raw []byte, bigLen, smallLen int) {
	t.Helper()
	big := solidJPEG(t, 1600, 1200, bluePixel, "")
	small := solidJPEG(t, 320, 240, greenPixel, "")

	bom := []byte("II")
	if order == binary.BigEndian {
		bom = []byte("MM")
	}
	prefix := append(bom, ord16(order, 42)...)
	prefix = append(prefix, ord32(order, 8)...)
	l := newRawLayout(order, prefix, 64<<10)

	l.reserveDir("ifd0", 6)
	l.reserveDir("sub", 3)
	l.reserveDir("ifd1", 2)
	l.reserveDir("gps", 4)

	bigOff := l.payload(big)
	smallOff := l.payload(small)

	date := make([]byte, 20)
	copy(date, "2024:05:06 07:08:09")
	makeName := []byte("Synthetic\x00")
	model := []byte("DN-G1\x00")

	l.fill("ifd0", []rawIFDTag{
		{id: 0x010F, typ: 2, count: uint32(len(makeName)), data: makeName},
		{id: 0x0110, typ: 2, count: uint32(len(model)), data: model},
		{id: 0x0112, typ: 3, count: 1, data: ord16(order, 6)},
		{id: 0x0132, typ: 2, count: uint32(len(date)), data: date},
		{id: 0x014A, typ: 4, count: 1, data: ord32(order, uint32(l.dirs["sub"]))},
		{id: 0x8825, typ: 4, count: 1, data: ord32(order, uint32(l.dirs["gps"]))},
	}, uint32(l.dirs["ifd1"]))

	l.fill("sub", []rawIFDTag{
		{id: 0x0103, typ: 3, count: 1, data: ord16(order, 7)},
		{id: 0x0111, typ: 4, count: 1, data: ord32(order, uint32(bigOff))},
		{id: 0x0117, typ: 4, count: 1, data: ord32(order, uint32(len(big)))},
	}, 0)

	l.fill("ifd1", []rawIFDTag{
		{id: 0x0201, typ: 4, count: 1, data: ord32(order, uint32(smallOff))},
		{id: 0x0202, typ: 4, count: 1, data: ord32(order, uint32(len(small)))},
	}, 0)

	lat := rats([2]uint32{52, 1}, [2]uint32{31, 1}, [2]uint32{12, 1})
	lon := rats([2]uint32{13, 1}, [2]uint32{24, 1}, [2]uint32{36, 1})
	l.fill("gps", []rawIFDTag{
		{id: 0x0001, typ: 2, count: 2, data: []byte("N\x00")},
		{id: 0x0002, typ: 5, count: 3, data: lat},
		{id: 0x0003, typ: 2, count: 2, data: []byte("E\x00")},
		{id: 0x0004, typ: 5, count: 3, data: lon},
	}, 0)

	return l.bytes(), len(big), len(small)
}

// rw2Fixture builds a Panasonic RW2: the 0x0055 magic and JpgFromRaw (0x002E)
// pointing straight at an embedded JPEG.
func rw2Fixture(t *testing.T) (raw []byte, jpegLen int) {
	t.Helper()
	preview := solidJPEG(t, 1920, 1440, greenPixel, "")
	prefix := []byte{'I', 'I', 0x55, 0x00, 8, 0, 0, 0}
	l := newRawLayout(binary.LittleEndian, prefix, 64<<10)
	l.reserveDir("ifd0", 3)
	jpegOff := l.payload(preview)
	l.fill("ifd0", []rawIFDTag{
		{id: 0x002E, typ: 7, count: uint32(len(preview)), data: ord32(binary.LittleEndian, uint32(jpegOff))},
		{id: 0x0112, typ: 3, count: 1, data: ord16(binary.LittleEndian, 8)},
		{id: 0x010F, typ: 2, count: 10, data: []byte("Panasonic\x00")},
	}, 0)
	return l.bytes(), len(preview)
}

// rafFixture builds a Fujifilm RAF: the fixed 0x5C header names the JPEG range in
// big-endian fields at 0x54 and 0x58.
func rafFixture(t *testing.T) (raw []byte, jpegLen int) {
	t.Helper()
	preview := solidJPEG(t, 1024, 768, greenPixel, "8")
	header := make([]byte, 0x5C)
	copy(header, rafMagic)
	binary.BigEndian.PutUint32(header[0x54:], 0x5C)
	binary.BigEndian.PutUint32(header[0x58:], uint32(len(preview)))
	return append(header, preview...), len(preview)
}

// cr3Fixture builds a Canon CR3: ftyp with the crx brand, then moov holding
// Canon's uuid box with CMT1 (IFD0) and the preview box named by previewType.
func cr3Fixture(t *testing.T, previewType string) (raw []byte, jpegLen int) {
	t.Helper()
	var tags []tag
	tags = append(tags, tag{id: 0x010F, typ: 2, count: 6, data: ascii("Canon")})
	tags = append(tags, tag{id: 0x0110, typ: 2, count: 8, data: ascii("EOS R5")})
	tags = append(tags, tag{id: 0x0112, typ: 3, count: 1, data: u16s(6)})
	cmt1 := box("CMT1", buildTIFF(tags, nil, nil))

	preview := solidJPEG(t, 1620, 1080, greenPixel, "")
	prvwPayload := make([]byte, 28)
	binary.BigEndian.PutUint32(prvwPayload[0:], uint32(len(preview)))
	binary.LittleEndian.PutUint16(prvwPayload[8:], 1620)
	binary.LittleEndian.PutUint16(prvwPayload[10:], 1080)
	prvwPayload = append(prvwPayload, preview...)

	canon := append([]byte{}, canonCR3UUID[:]...)
	if previewType == "PRVW" {
		canon = append(canon, box("PRVW", prvwPayload)...)
	} else {
		canon = append(canon, box("THMB", prvwPayload)...)
	}
	canon = append(canon, cmt1...)

	ftyp := box("ftyp", append([]byte("crx \x00\x00\x00\x01"), []byte("crx isom")...))
	moov := box("moov", box("uuid", canon))
	return concat(ftyp, moov), len(preview)
}

// --- extension handling ----------------------------------------------------

func TestIsRAWExtension(t *testing.T) {
	cases := map[string]bool{
		".dng": true, ".DNG": true, "cr2": true, ".CR3": true, ".nef": true,
		".arw": true, ".rw2": true, ".orf": true, ".raf": true, ".pef": true,
		".srw": true, ".jpg": false, ".tif": false, "": false, ".dngx": false,
		"dng ": true,
	}
	for ext, want := range cases {
		if got := IsRAWExtension(ext); got != want {
			t.Fatalf("IsRAWExtension(%q) = %v, want %v", ext, got, want)
		}
	}
}

// --- TIFF-based containers -------------------------------------------------

func TestExtractRAWPreviewTIFFSelectsBySize(t *testing.T) {
	raw, bigLen, smallLen := dngFixture(t, binary.LittleEndian)
	ra := bytes.NewReader(raw)
	fileSize := int64(len(raw))

	blob, orientation, ok := ExtractRAWPreview(ra, fileSize, 0)
	if !ok {
		t.Fatal("ExtractRAWPreview = false for a DNG with two previews")
	}
	if orientation != "6" {
		t.Fatalf("orientation = %q, want 6 from IFD0", orientation)
	}
	if len(blob) != smallLen {
		t.Fatalf("minDim 0 picked %d bytes, want the %d-byte small preview", len(blob), smallLen)
	}

	if blob, _, ok := ExtractRAWPreview(ra, fileSize, 250); !ok || len(blob) != smallLen {
		t.Fatalf("minDim 250 picked %d bytes, want the small preview %d", len(blob), smallLen)
	}
	if blob, _, ok := ExtractRAWPreview(ra, fileSize, 1440); !ok || len(blob) != bigLen {
		t.Fatalf("minDim 1440 picked %d bytes, want the large preview %d", len(blob), bigLen)
	}
	// Nothing reaches 4000px, so the largest valid JPEG is the answer.
	if blob, _, ok := ExtractRAWPreview(ra, fileSize, 4000); !ok || len(blob) != bigLen {
		t.Fatalf("minDim 4000 picked %d bytes, want the large preview %d", len(blob), bigLen)
	}
}

func TestExtractRAWPreviewTIFFBigEndian(t *testing.T) {
	raw, bigLen, _ := dngFixture(t, binary.BigEndian)
	blob, orientation, ok := ExtractRAWPreview(bytes.NewReader(raw), int64(len(raw)), 1440)
	if !ok || len(blob) != bigLen {
		t.Fatalf("big-endian DNG: ok=%v len=%d, want %d", ok, len(blob), bigLen)
	}
	if orientation != "6" {
		t.Fatalf("orientation = %q, want 6", orientation)
	}
}

func TestExtractRAWPreviewRW2JpgFromRaw(t *testing.T) {
	raw, jpegLen := rw2Fixture(t)
	blob, orientation, ok := ExtractRAWPreview(bytes.NewReader(raw), int64(len(raw)), 250)
	if !ok {
		t.Fatal("ExtractRAWPreview = false for RW2")
	}
	if len(blob) != jpegLen {
		t.Fatalf("preview length = %d, want %d", len(blob), jpegLen)
	}
	if orientation != "8" {
		t.Fatalf("orientation = %q, want 8", orientation)
	}
}

// --- RAF -------------------------------------------------------------------

func TestExtractRAWPreviewRAF(t *testing.T) {
	raw, jpegLen := rafFixture(t)
	blob, orientation, ok := ExtractRAWPreview(bytes.NewReader(raw), int64(len(raw)), 250)
	if !ok {
		t.Fatal("ExtractRAWPreview = false for RAF")
	}
	if len(blob) != jpegLen {
		t.Fatalf("preview length = %d, want %d", len(blob), jpegLen)
	}
	// A RAF carries no TIFF header of its own; the orientation comes from the
	// preview's APP1 block.
	if orientation != "8" {
		t.Fatalf("orientation = %q, want 8", orientation)
	}
}

// --- CR3 -------------------------------------------------------------------

func TestExtractRAWPreviewCR3(t *testing.T) {
	raw, jpegLen := cr3Fixture(t, "PRVW")
	blob, orientation, ok := ExtractRAWPreview(bytes.NewReader(raw), int64(len(raw)), 1440)
	if !ok {
		t.Fatal("ExtractRAWPreview = false for CR3")
	}
	if len(blob) != jpegLen {
		t.Fatalf("preview length = %d, want %d", len(blob), jpegLen)
	}
	if orientation != "6" {
		t.Fatalf("orientation = %q, want 6 from CMT1", orientation)
	}
}

// TestExtractRAWPreviewCR3ThumbFallback: a CR3 without a PRVW box still renders
// from the THMB box rather than failing.
func TestExtractRAWPreviewCR3ThumbFallback(t *testing.T) {
	raw, jpegLen := cr3Fixture(t, "THMB")
	blob, _, ok := ExtractRAWPreview(bytes.NewReader(raw), int64(len(raw)), 0)
	if !ok {
		t.Fatal("ExtractRAWPreview = false for a CR3 with only THMB")
	}
	if len(blob) != jpegLen {
		t.Fatalf("preview length = %d, want %d", len(blob), jpegLen)
	}
}

// --- hostile inputs --------------------------------------------------------

func TestExtractRAWPreviewHostile(t *testing.T) {
	t.Run("circular IFD chain", func(t *testing.T) {
		preview := solidJPEG(t, 640, 480, greenPixel, "")
		prefix := append([]byte("II"), ord16(binary.LittleEndian, 42)...)
		prefix = append(prefix, ord32(binary.LittleEndian, 8)...)
		l := newRawLayout(binary.LittleEndian, prefix, 64<<10)
		l.reserveDir("ifd0", 3)
		jpegOff := l.payload(preview)
		// IFD0 chains back to itself: without the visited map this walk never
		// ends.
		l.fill("ifd0", []rawIFDTag{
			{id: 0x0103, typ: 3, count: 1, data: ord16(binary.LittleEndian, 7)},
			{id: 0x0111, typ: 4, count: 1, data: ord32(binary.LittleEndian, uint32(jpegOff))},
			{id: 0x0117, typ: 4, count: 1, data: ord32(binary.LittleEndian, uint32(len(preview)))},
		}, 8)

		started := time.Now()
		blob, _, ok := ExtractRAWPreview(bytes.NewReader(l.bytes()), int64(len(l.bytes())), 0)
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("circular IFD chain took %v", elapsed)
		}
		if !ok || len(blob) != len(preview) {
			t.Fatalf("ok=%v len=%d, want the loop to be broken once and the preview returned", ok, len(blob))
		}
	})

	t.Run("offset past EOF", func(t *testing.T) {
		preview := solidJPEG(t, 640, 480, greenPixel, "")
		prefix := append([]byte("II"), ord16(binary.LittleEndian, 42)...)
		prefix = append(prefix, ord32(binary.LittleEndian, 8)...)
		l := newRawLayout(binary.LittleEndian, prefix, 64<<10)
		l.reserveDir("ifd0", 3)
		l.fill("ifd0", []rawIFDTag{
			{id: 0x0103, typ: 3, count: 1, data: ord16(binary.LittleEndian, 7)},
			{id: 0x0111, typ: 4, count: 1, data: ord32(binary.LittleEndian, 1<<30)},
			{id: 0x0117, typ: 4, count: 1, data: ord32(binary.LittleEndian, uint32(len(preview)))},
		}, 0)
		if _, _, ok := ExtractRAWPreview(bytes.NewReader(l.bytes()), int64(len(l.bytes())), 0); ok {
			t.Fatal("an offset past EOF produced a preview")
		}
	})

	t.Run("oversized length", func(t *testing.T) {
		preview := solidJPEG(t, 640, 480, greenPixel, "")
		prefix := append([]byte("II"), ord16(binary.LittleEndian, 42)...)
		prefix = append(prefix, ord32(binary.LittleEndian, 8)...)
		l := newRawLayout(binary.LittleEndian, prefix, 64<<10)
		l.reserveDir("ifd0", 3)
		jpegOff := l.payload(preview)
		l.fill("ifd0", []rawIFDTag{
			{id: 0x0103, typ: 3, count: 1, data: ord16(binary.LittleEndian, 7)},
			{id: 0x0111, typ: 4, count: 1, data: ord32(binary.LittleEndian, uint32(jpegOff))},
			// 30 MiB is over the cap, so it must be refused without a read.
			{id: 0x0117, typ: 4, count: 1, data: ord32(binary.LittleEndian, 30<<20)},
		}, 0)
		if _, _, ok := ExtractRAWPreview(bytes.NewReader(l.bytes()), int64(len(l.bytes())), 0); ok {
			t.Fatal("a 30 MiB declared preview length produced a preview")
		}
	})

	t.Run("truncated preview", func(t *testing.T) {
		raw, _ := rw2Fixture(t)
		// Cut the tail of the only preview so its declared range no longer fits.
		short := raw[:len(raw)-100]
		if _, _, ok := ExtractRAWPreview(bytes.NewReader(short), int64(len(short)), 0); ok {
			t.Fatal("a truncated preview range produced a preview")
		}
	})

	t.Run("truncated containers", func(t *testing.T) {
		cases := map[string][]byte{
			"raf magic only":   append([]byte{}, rafMagic...),
			"cr3 ftyp only":    box("ftyp", append([]byte("crx \x00\x00\x00\x01"), []byte("crx isom")...)),
			"tiff header only": append([]byte("II"), append(ord16(binary.LittleEndian, 42), 8, 0, 0, 0)...),
		}
		for name, raw := range cases {
			if _, _, ok := ExtractRAWPreview(bytes.NewReader(raw), int64(len(raw)), 0); ok {
				t.Fatalf("%s produced a preview", name)
			}
		}
	})

	t.Run("nil and empty", func(t *testing.T) {
		if _, _, ok := ExtractRAWPreview(nil, 0, 0); ok {
			t.Fatal("nil reader produced a preview")
		}
		if _, _, ok := ExtractRAWPreview(bytes.NewReader(nil), 0, 0); ok {
			t.Fatal("empty reader produced a preview")
		}
	})
}

// --- metadata --------------------------------------------------------------

func TestExtractMetaTIFF(t *testing.T) {
	raw, _, _ := dngFixture(t, binary.LittleEndian)
	m, ok := ExtractMeta(bytes.NewReader(raw), int64(len(raw)))
	if !ok {
		t.Fatal("ExtractMeta = false for a DNG")
	}
	if m.Make != "Synthetic" || m.Model != "DN-G1" {
		t.Fatalf("make/model = %q/%q", m.Make, m.Model)
	}
	if m.Orientation != "6" {
		t.Fatalf("orientation = %q, want 6", m.Orientation)
	}
	want := time.Date(2024, time.May, 6, 7, 8, 9, 0, time.UTC)
	if m.DateTimeOriginal == nil || !m.DateTimeOriginal.Equal(want) {
		t.Fatalf("DateTimeOriginal = %v, want %v", m.DateTimeOriginal, want)
	}
	if m.Latitude == nil || math.Abs(*m.Latitude-52.52) > 0.0001 {
		t.Fatalf("Latitude = %v", m.Latitude)
	}
	if m.Longitude == nil || math.Abs(*m.Longitude-13.41) > 0.0001 {
		t.Fatalf("Longitude = %v", m.Longitude)
	}
}

func TestExtractMetaRAF(t *testing.T) {
	raw, _ := rafFixture(t)
	m, ok := ExtractMeta(bytes.NewReader(raw), int64(len(raw)))
	if !ok {
		t.Fatal("ExtractMeta = false for a RAF")
	}
	if m.Orientation != "8" {
		t.Fatalf("orientation = %q, want 8 from the embedded JPEG", m.Orientation)
	}
	if m.Width != 1024 || m.Height != 768 {
		t.Fatalf("dimensions = %dx%d, want the embedded 1024x768", m.Width, m.Height)
	}
}

func TestExtractMetaCR3(t *testing.T) {
	raw, _ := cr3Fixture(t, "PRVW")
	m, ok := ExtractMeta(bytes.NewReader(raw), int64(len(raw)))
	if !ok {
		t.Fatal("ExtractMeta = false for a CR3")
	}
	if m.Make != "Canon" || m.Model != "EOS R5" {
		t.Fatalf("make/model = %q/%q, want CMT1's Canon/EOS R5", m.Make, m.Model)
	}
	if m.Orientation != "6" {
		t.Fatalf("orientation = %q, want 6", m.Orientation)
	}
}

func TestExtractMetaRejectsNonRAW(t *testing.T) {
	jpg := encodeJPEG(t, image.NewRGBA(image.Rect(0, 0, 32, 32)))
	if _, ok := ExtractMeta(bytes.NewReader(jpg), int64(len(jpg))); ok {
		t.Fatal("ExtractMeta accepted a JPEG")
	}
}

// TestTiffOrientationBareIFD covers Canon's CMT1 form that carries a directory
// with no TIFF header in front of it.
func TestTiffOrientationBareIFD(t *testing.T) {
	l := newRawLayout(binary.LittleEndian, nil, 4096)
	l.reserveDir("dir", 1)
	l.fill("dir", []rawIFDTag{{id: 0x0112, typ: 3, count: 1, data: ord16(binary.LittleEndian, 3)}}, 0)
	if got := tiffOrientation(l.bytes()); got != "3" {
		t.Fatalf("tiffOrientation = %q, want 3", got)
	}
	if got := tiffOrientation([]byte{0, 1, 2}); got != "" {
		t.Fatalf("tiffOrientation on junk = %q, want empty", got)
	}
}

// --- thumbnail rendering ---------------------------------------------------

func TestThumbCacheGenerateFromReaderAt(t *testing.T) {
	raw, _, _ := dngFixture(t, binary.LittleEndian)
	cache := NewThumbCache(t.TempDir())
	fileSize := int64(len(raw))

	// A grid thumbnail must come from the camera's small preview: 250px bound,
	// smallest candidate that covers it.
	path, hash, ow, oh, err := cache.GenerateFromReaderAt(bytes.NewReader(raw), fileSize, "raw-thumb", "thumbnail", "")
	if err != nil {
		t.Fatalf("GenerateFromReaderAt(thumbnail): %v", err)
	}
	if hash == "" {
		t.Fatal("empty thumbhash")
	}
	// Orientation 6 is IFD0's, so it applies to the small preview as well: a
	// stored 320x240 displays as 240x320.
	if ow != 240 || oh != 320 {
		t.Fatalf("thumbnail source dims = %dx%d, want the 320x240 preview rotated to 240x320", ow, oh)
	}
	img := decodeJPEGFile(t, path)
	r, g, b := rgbAt(img, img.Bounds().Dx()/2, img.Bounds().Dy()/2)
	if !(g > 150 && r < 120 && b < 120) {
		t.Fatalf("thumbnail centre = (%d,%d,%d), want green from the small preview", r, g, b)
	}

	// The preview variant must come from the large preview, with IFD0's
	// orientation applied (6 turns 1600x1200 into 1200x1600).
	path, _, ow, oh, err = cache.GenerateFromReaderAt(bytes.NewReader(raw), fileSize, "raw-prev", "preview", "")
	if err != nil {
		t.Fatalf("GenerateFromReaderAt(preview): %v", err)
	}
	if ow != 1200 || oh != 1600 {
		t.Fatalf("preview source dims = %dx%d, want 1200x1600 after orientation 6", ow, oh)
	}
	img = decodeJPEGFile(t, path)
	if dx, dy := img.Bounds().Dx(), img.Bounds().Dy(); dx != 1080 || dy != 1440 {
		t.Fatalf("preview dims = %dx%d, want 1080x1440", dx, dy)
	}
	r, g, b = rgbAt(img, img.Bounds().Dx()/2, img.Bounds().Dy()/2)
	if !(b > 150 && r < 120 && g < 120) {
		t.Fatalf("preview centre = (%d,%d,%d), want blue from the large preview", r, g, b)
	}
}

// TestThumbCacheGenerateFromReaderRawStreams: the same fixture through the
// stream entry point, once fully buffered in a bytes.Reader and once as an
// *os.File, which is what the upload and grid paths actually hand over.
func TestThumbCacheGenerateFromReaderRawStreams(t *testing.T) {
	raw, _, _ := dngFixture(t, binary.LittleEndian)
	cache := NewThumbCache(t.TempDir())

	if _, _, ow, oh, err := cache.GenerateFromReader(bytes.NewReader(raw), "raw-buffered", "thumbnail", ""); err != nil {
		t.Fatalf("buffered RAW stream: %v", err)
	} else if ow != 240 || oh != 320 {
		t.Fatalf("buffered dims = %dx%d, want 240x320", ow, oh)
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "shot.dng")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer f.Close()
	if _, _, ow, oh, err := cache.GenerateFromReader(f, "raw-file", "odd", ""); err != nil {
		t.Fatalf("file RAW stream: %v", err)
	} else if ow != 240 || oh != 320 {
		t.Fatalf("file dims = %dx%d, want 240x320", ow, oh)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatalf("fixture file position was not restored by the size probe: %v", err)
	}
}

func TestGenerateFromReaderAtRefusesOverBudgetPreview(t *testing.T) {
	old := DecodePixelBudget
	DecodePixelBudget = 100
	t.Cleanup(func() { DecodePixelBudget = old })

	raw, _, _ := dngFixture(t, binary.LittleEndian)
	cache := NewThumbCache(t.TempDir())
	_, _, _, _, err := cache.GenerateFromReaderAt(bytes.NewReader(raw), int64(len(raw)), "raw-big", "preview", "1")
	if !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("error = %v, want ErrImageTooLarge", err)
	}
}

func TestGenerateFromReaderAtRejectsEmpty(t *testing.T) {
	cache := NewThumbCache(t.TempDir())
	if _, _, _, _, err := cache.GenerateFromReaderAt(nil, 0, "raw-none", "thumbnail", ""); err == nil {
		t.Fatal("nil reader accepted")
	}
	if _, _, _, _, err := cache.GenerateFromReaderAt(bytes.NewReader(nil), 0, "raw-none", "thumbnail", ""); err == nil {
		t.Fatal("zero size accepted")
	}
}
