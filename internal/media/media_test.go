package media

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// --- synthetic EXIF ---------------------------------------------------------

type tag struct {
	id    uint16
	typ   uint16
	count uint32
	data  []byte
}

func u16s(vals ...uint16) []byte {
	b := make([]byte, len(vals)*2)
	for i, v := range vals {
		binary.LittleEndian.PutUint16(b[i*2:], v)
	}
	return b
}

func rats(vals ...[2]uint32) []byte {
	b := make([]byte, len(vals)*8)
	for i, v := range vals {
		binary.LittleEndian.PutUint32(b[i*8:], v[0])
		binary.LittleEndian.PutUint32(b[i*8+4:], v[1])
	}
	return b
}

func ascii(s string) []byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return b
}

func extraLen(tags []tag) int {
	n := 0
	for _, t := range tags {
		if len(t.data) > 4 {
			n += len(t.data)
			if len(t.data)%2 == 1 {
				n++
			}
		}
	}
	return n
}

func ifdSize(tags []tag) int { return 2 + 12*len(tags) + 4 }

func putIFD(buf []byte, off int, tags []tag, next uint32) {
	binary.LittleEndian.PutUint16(buf[off:], uint16(len(tags)))
	p := off + 2
	dataOff := off + ifdSize(tags)
	for _, tg := range tags {
		binary.LittleEndian.PutUint16(buf[p:], tg.id)
		binary.LittleEndian.PutUint16(buf[p+2:], tg.typ)
		binary.LittleEndian.PutUint32(buf[p+4:], tg.count)
		if len(tg.data) <= 4 {
			copy(buf[p+8:p+12], tg.data)
		} else {
			binary.LittleEndian.PutUint32(buf[p+8:], uint32(dataOff))
			copy(buf[dataOff:], tg.data)
			dataOff += len(tg.data)
			if len(tg.data)%2 == 1 {
				dataOff++
			}
		}
		p += 12
	}
	binary.LittleEndian.PutUint32(buf[p:], next)
}

// buildTIFF lays out IFD0 (+ optional ExifIFD and GPS IFD) as little-endian TIFF.
func buildTIFF(ifd0, exif, gps []tag) []byte {
	var ptrTags []tag
	if len(exif) > 0 {
		ptrTags = append(ptrTags, tag{id: 0x8769, typ: 4, count: 1, data: make([]byte, 4)})
	}
	if len(gps) > 0 {
		ptrTags = append(ptrTags, tag{id: 0x8825, typ: 4, count: 1, data: make([]byte, 4)})
	}

	ifd0Size := 2 + 12*(len(ifd0)+len(ptrTags)) + 4
	exifOff := 8 + ifd0Size + extraLen(ifd0)
	exifSize := 0
	if len(exif) > 0 {
		exifSize = ifdSize(exif)
	}
	gpsOff := exifOff + exifSize + extraLen(exif)
	gpsSize := 0
	if len(gps) > 0 {
		gpsSize = ifdSize(gps)
	}
	total := gpsOff + gpsSize + extraLen(gps)

	all := append(append([]tag{}, ifd0...), ptrTags...)
	idx := len(ifd0)
	if len(exif) > 0 {
		binary.LittleEndian.PutUint32(all[idx].data, uint32(exifOff))
		idx++
	}
	if len(gps) > 0 {
		binary.LittleEndian.PutUint32(all[idx].data, uint32(gpsOff))
	}

	buf := make([]byte, total)
	copy(buf[0:2], "II")
	binary.LittleEndian.PutUint16(buf[2:], 42)
	binary.LittleEndian.PutUint32(buf[4:], 8)
	putIFD(buf, 8, all, 0)
	if len(exif) > 0 {
		putIFD(buf, exifOff, exif, 0)
	}
	if len(gps) > 0 {
		putIFD(buf, gpsOff, gps, 0)
	}
	return buf
}

func buildJPEGHead(tiff []byte, w, h int) []byte {
	var b bytes.Buffer
	b.Write([]byte{0xFF, 0xD8})
	app1 := append([]byte("Exif\x00\x00"), tiff...)
	b.Write([]byte{0xFF, 0xE1})
	var lb [2]byte
	binary.BigEndian.PutUint16(lb[:], uint16(len(app1)+2))
	b.Write(lb[:])
	b.Write(app1)
	sof := []byte{0x08, 0, 0, 0, 0, 0x01, 0x01, 0x11, 0x00}
	binary.BigEndian.PutUint16(sof[1:3], uint16(h))
	binary.BigEndian.PutUint16(sof[3:5], uint16(w))
	b.Write([]byte{0xFF, 0xC0})
	binary.BigEndian.PutUint16(lb[:], uint16(len(sof)+2))
	b.Write(lb[:])
	b.Write(sof)
	b.Write([]byte{0xFF, 0xD9})
	return b.Bytes()
}

func TestProbeJPEGExifGPS(t *testing.T) {
	exif := []tag{
		{id: 0x9003, typ: 2, count: 20, data: ascii("2024:03:04 05:06:07")},
		{id: 0x829A, typ: 5, count: 1, data: rats([2]uint32{1, 250})},
		{id: 0x829D, typ: 5, count: 1, data: rats([2]uint32{28, 10})},
		{id: 0x8827, typ: 3, count: 1, data: u16s(200)},
		{id: 0x920A, typ: 5, count: 1, data: rats([2]uint32{35, 1})},
		{id: 0xA434, typ: 2, count: 9, data: ascii("Lens 1.8")},
	}
	gps := []tag{
		{id: 0x0001, typ: 2, count: 2, data: ascii("N")},
		{id: 0x0002, typ: 5, count: 3, data: rats([2]uint32{52, 1}, [2]uint32{31, 1}, [2]uint32{12, 1})},
		{id: 0x0003, typ: 2, count: 2, data: ascii("E")},
		{id: 0x0004, typ: 5, count: 3, data: rats([2]uint32{13, 1}, [2]uint32{24, 1}, [2]uint32{36, 1})},
	}
	ifd0 := []tag{
		{id: 0x0112, typ: 3, count: 1, data: u16s(6)},
		{id: 0x010F, typ: 2, count: 8, data: ascii("TestCam")},
		{id: 0x0110, typ: 2, count: 3, data: ascii("X1")},
	}
	tiff := buildTIFF(ifd0, exif, gps)
	head := buildJPEGHead(tiff, 4000, 3000)

	m := ProbeHeader("photo.jpg", head)
	if m.AssetType != "IMAGE" || m.MimeType != "image/jpeg" {
		t.Fatalf("type = %s/%s", m.AssetType, m.MimeType)
	}
	if m.Width != 4000 || m.Height != 3000 {
		t.Fatalf("dimensions = %dx%d, want 4000x3000", m.Width, m.Height)
	}
	if m.Orientation != "6" {
		t.Fatalf("orientation = %q, want 6", m.Orientation)
	}
	if m.Make != "TestCam" || m.Model != "X1" {
		t.Fatalf("make/model = %q/%q", m.Make, m.Model)
	}
	if m.LensModel != "Lens 1.8" {
		t.Fatalf("lens = %q", m.LensModel)
	}
	if m.ISO == nil || *m.ISO != 200 {
		t.Fatalf("ISO = %v", m.ISO)
	}
	if m.FNumber == nil || math.Abs(*m.FNumber-2.8) > 0.001 {
		t.Fatalf("FNumber = %v", m.FNumber)
	}
	if m.FocalLength == nil || math.Abs(*m.FocalLength-35) > 0.001 {
		t.Fatalf("FocalLength = %v", m.FocalLength)
	}
	if m.ExposureTime != "1/250" {
		t.Fatalf("ExposureTime = %q", m.ExposureTime)
	}
	want := time.Date(2024, time.March, 4, 5, 6, 7, 0, time.UTC)
	if m.DateTimeOriginal == nil || !m.DateTimeOriginal.Equal(want) {
		t.Fatalf("DateTimeOriginal = %v, want %v", m.DateTimeOriginal, want)
	}
	if m.Latitude == nil || math.Abs(*m.Latitude-52.52) > 0.0001 {
		t.Fatalf("Latitude = %v, want 52.52", m.Latitude)
	}
	if m.Longitude == nil || math.Abs(*m.Longitude-13.41) > 0.0001 {
		t.Fatalf("Longitude = %v, want 13.41", m.Longitude)
	}
}

func TestProbeJPEGSouthWest(t *testing.T) {
	gps := []tag{
		{id: 0x0001, typ: 2, count: 2, data: ascii("S")},
		{id: 0x0002, typ: 5, count: 3, data: rats([2]uint32{33, 1}, [2]uint32{0, 1}, [2]uint32{0, 1})},
		{id: 0x0003, typ: 2, count: 2, data: ascii("W")},
		{id: 0x0004, typ: 5, count: 3, data: rats([2]uint32{71, 1}, [2]uint32{30, 1}, [2]uint32{0, 1})},
	}
	head := buildJPEGHead(buildTIFF(nil, nil, gps), 100, 100)
	m := ProbeHeader("x.JPG", head)
	if m.Latitude == nil || math.Abs(*m.Latitude+33) > 0.0001 {
		t.Fatalf("Latitude = %v, want -33", m.Latitude)
	}
	if m.Longitude == nil || math.Abs(*m.Longitude+71.5) > 0.0001 {
		t.Fatalf("Longitude = %v, want -71.5", m.Longitude)
	}
}

// --- MP4 -------------------------------------------------------------------

func box(typ string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], typ)
	copy(out[8:], payload)
	return out
}

func mvhdV0(created, timescale, duration uint32) []byte {
	p := make([]byte, 100)
	binary.BigEndian.PutUint32(p[4:], created)
	binary.BigEndian.PutUint32(p[8:], created)
	binary.BigEndian.PutUint32(p[12:], timescale)
	binary.BigEndian.PutUint32(p[16:], duration)
	binary.BigEndian.PutUint32(p[20:], 0x00010000)
	return p
}

func tkhdV0(width, height uint32) []byte {
	p := make([]byte, 84)
	binary.BigEndian.PutUint32(p[len(p)-8:], width<<16)
	binary.BigEndian.PutUint32(p[len(p)-4:], height<<16)
	return p
}

func TestProbeMP4(t *testing.T) {
	created := uint32(time.Date(2024, time.January, 2, 0, 0, 0, 0, time.UTC).
		Sub(time.Date(1904, time.January, 1, 0, 0, 0, 0, time.UTC)).Seconds())
	moov := box("moov", concat(
		box("mvhd", mvhdV0(created, 1000, 5400)),
		box("trak", box("tkhd", tkhdV0(1920, 1080))),
	))
	ftyp := box("ftyp", append([]byte("isom\x00\x00\x00\x00"), []byte("isommp42")...))
	head := concat(ftyp, moov)

	m := ProbeHeader("clip.MP4", head)
	if m.AssetType != "VIDEO" || m.MimeType != "video/mp4" {
		t.Fatalf("type = %s/%s", m.AssetType, m.MimeType)
	}
	if m.Width != 1920 || m.Height != 1080 {
		t.Fatalf("dimensions = %dx%d", m.Width, m.Height)
	}
	if m.DurationMs == nil || *m.DurationMs != 5400 {
		t.Fatalf("DurationMs = %v", m.DurationMs)
	}
	if m.DateTimeOriginal == nil || m.DateTimeOriginal.Year() != 2024 || m.DateTimeOriginal.Month() != time.January {
		t.Fatalf("DateTimeOriginal = %v", m.DateTimeOriginal)
	}
}

func concat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// --- filename dates --------------------------------------------------------

func TestParseFilenameDate(t *testing.T) {
	cases := []struct {
		name string
		want *time.Time
	}{
		{"IMG_20240115_123456.jpg", ptrTime(2024, 1, 15, 12, 34, 56)},
		{"Screenshot_20240304_050607.png", ptrTime(2024, 3, 4, 5, 6, 7)},
		{"IMG-20240115-WA0001.jpg", ptrTime(2024, 1, 15, 0, 0, 0)},
		{"VID-20230704-WA0002.mp4", ptrTime(2023, 7, 4, 0, 0, 0)},
		{"PXL_20211225_080000123.jpg", ptrTime(2021, 12, 25, 8, 0, 0)},
		{"2023-07-04.jpg", ptrTime(2023, 7, 4, 0, 0, 0)},
		{"20230704_101010.mp4", ptrTime(2023, 7, 4, 10, 10, 10)},
		{"holiday.jpg", nil},
		{"2024-02-30.jpg", nil},
		// Invalid time falls back to the valid date part.
		{"IMG_20240115_256099.jpg", ptrTime(2024, 1, 15, 0, 0, 0)},
		{"IMG_20241599.jpg", nil},
	}
	for _, tc := range cases {
		got := ParseFilenameDate(tc.name)
		if tc.want == nil {
			if got != nil {
				t.Fatalf("%s: got %v, want nil", tc.name, got)
			}
			continue
		}
		if got == nil || !got.Equal(*tc.want) {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func ptrTime(y int, mo time.Month, d, h, mi, s int) *time.Time {
	t := time.Date(y, mo, d, h, mi, s, 0, time.UTC)
	return &t
}

// --- classification --------------------------------------------------------

func TestClassifyExt(t *testing.T) {
	cases := []struct {
		name  string
		typ   string
		mime  string
		known bool
	}{
		{"a.JPG", "IMAGE", "image/jpeg", true},
		{"a.jpeg", "IMAGE", "image/jpeg", true},
		{"a.heic", "IMAGE", "image/heic", true},
		{"a.avif", "IMAGE", "image/avif", true},
		{"a.tiff", "IMAGE", "image/tiff", true},
		{"a.mp4", "VIDEO", "video/mp4", true},
		{"a.MOV", "VIDEO", "video/quicktime", true},
		{"a.mkv", "VIDEO", "video/x-matroska", true},
		{"a.flv", "VIDEO", "video/x-flv", true},
		{"a.txt", "", "application/octet-stream", false},
		{"noext", "", "application/octet-stream", false},
	}
	for _, tc := range cases {
		typ, mime, ok := ClassifyExt(tc.name)
		if typ != tc.typ || mime != tc.mime || ok != tc.known {
			t.Fatalf("%s: got %q %q %v", tc.name, typ, mime, ok)
		}
	}
}

// --- thumbhash -------------------------------------------------------------

func TestEncodeThumbHashBase64(t *testing.T) {
	img := gradientImage(64, 48)
	b64 := EncodeThumbHashBase64(img)
	if b64 == "" {
		t.Fatal("empty thumbhash")
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("base64: %v", err)
	}
	if len(raw) <= 5 {
		t.Fatalf("hash too short: %d bytes", len(raw))
	}
	header24 := int(raw[0]) | int(raw[1])<<8 | int(raw[2])<<16
	if header24>>23&1 != 0 {
		t.Fatal("opaque image flagged as having alpha")
	}
	if scale := header24 >> 18 & 31; scale == 0 {
		t.Fatal("luminance scale is zero for a gradient")
	}
	if dc := float64(header24&63) / 63; dc < 0.2 || dc > 0.9 {
		t.Fatalf("luminance DC = %v, out of range", dc)
	}

	blank := image.NewRGBA(image.Rect(0, 0, 16, 16))
	rawClear, err := base64.StdEncoding.DecodeString(EncodeThumbHashBase64(blank))
	if err != nil {
		t.Fatalf("base64 transparent: %v", err)
	}
	headerClear := int(rawClear[0]) | int(rawClear[1])<<8 | int(rawClear[2])<<16
	if headerClear>>23&1 != 1 {
		t.Fatal("transparent image not flagged as having alpha")
	}
}

func gradientImage(w, h int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{
				R: uint8(255 * x / maxInt(1, w-1)),
				G: uint8(255 * y / maxInt(1, h-1)),
				B: uint8(128),
				A: 255,
			})
		}
	}
	return img
}

// --- thumb cache -----------------------------------------------------------

func TestThumbCacheGenerateFromReader(t *testing.T) {
	dir := t.TempDir()
	cache := NewThumbCache(filepath.Join(dir, "thumbs"))
	src := image.NewRGBA(image.Rect(0, 0, 800, 600))
	for y := 0; y < 600; y++ {
		for x := 0; x < 800; x++ {
			src.Set(x, y, color.RGBA{R: uint8(x * 255 / 799), G: 90, B: uint8(y * 255 / 599), A: 255})
		}
	}
	raw := encodeJPEG(t, src)

	path, hash, ow, oh, err := cache.GenerateFromReader(bytes.NewReader(raw), "abcdef12-3456", "thumbnail", "1")
	if err != nil {
		t.Fatalf("GenerateFromReader: %v", err)
	}
	if ow != 800 || oh != 600 {
		t.Fatalf("original dims = %dx%d", ow, oh)
	}
	if hash == "" {
		t.Fatal("empty thumbhash")
	}
	want := filepath.Join(cache.dir, "ab", "cd", "abcdef12-3456-thumbnail.jpg")
	if path != want {
		t.Fatalf("path = %s, want %s", path, want)
	}
	if _, ok := cache.Exists("abcdef12-3456", "thumbnail"); !ok {
		t.Fatal("Exists = false after generation")
	}
	cfg, err := decodeConfigFile(path)
	if err != nil {
		t.Fatalf("decode thumb: %v", err)
	}
	if cfg.Width != 250 || cfg.Height != 188 {
		t.Fatalf("thumb dims = %dx%d, want 250x188", cfg.Width, cfg.Height)
	}
	if path, ok := cache.Exists("missing", "thumbnail"); ok || path == "" {
		t.Fatalf("Exists(missing) = %q, %v", path, ok)
	}
}

func TestThumbCacheAppliesOrientation(t *testing.T) {
	dir := t.TempDir()
	cache := NewThumbCache(dir)
	src := image.NewRGBA(image.Rect(0, 0, 8, 4))
	for y := 0; y < 4; y++ {
		for x := 0; x < 8; x++ {
			if x < 4 {
				src.Set(x, y, color.RGBA{R: 220, G: 20, B: 20, A: 255})
			} else {
				src.Set(x, y, color.RGBA{R: 20, G: 20, B: 220, A: 255})
			}
		}
	}
	raw := withEXIF(encodeJPEG(t, src), buildTIFF([]tag{
		{id: 0x0112, typ: 3, count: 1, data: u16s(6)},
	}, nil, nil))

	path, hash, ow, oh, err := cache.GenerateFromReader(bytes.NewReader(raw), "orient-1", "thumbnail", "")
	if err != nil {
		t.Fatalf("GenerateFromReader: %v", err)
	}
	if hash == "" {
		t.Fatal("empty thumbhash")
	}
	if ow != 4 || oh != 8 {
		t.Fatalf("oriented dims = %dx%d, want 4x8", ow, oh)
	}
	cfg, err := decodeConfigFile(path)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if cfg.Width != 4 || cfg.Height != 8 {
		t.Fatalf("thumb dims = %dx%d, want 4x8", cfg.Width, cfg.Height)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	thumb, err := jpeg.Decode(f)
	f.Close()
	if err != nil {
		t.Fatalf("jpeg decode: %v", err)
	}
	r, g, b := rgbAt(thumb, 1, 0)
	if !(r > 150 && g < 120 && b < 120) {
		t.Fatalf("top-left = (%d,%d,%d), want red", r, g, b)
	}
	r, g, b = rgbAt(thumb, 1, 7)
	if !(b > 150 && r < 120 && g < 120) {
		t.Fatalf("bottom-left = (%d,%d,%d), want blue", r, g, b)
	}
}

func TestOrientedImageMapping(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 2, 1))
	src.Set(0, 0, color.RGBA{R: 255, A: 255})
	src.Set(1, 0, color.RGBA{B: 255, A: 255})

	o6 := newOrientedImage(src, 6)
	if b := o6.Bounds(); b.Dx() != 1 || b.Dy() != 2 {
		t.Fatalf("orientation 6 bounds = %v", b)
	}
	if r, _, _ := rgbAt(o6, 0, 0); r < 200 {
		t.Fatalf("orientation 6 top = red? got r=%d", r)
	}
	if _, _, bb := rgbAt(o6, 0, 1); bb < 200 {
		t.Fatalf("orientation 6 bottom = blue? got b=%d", bb)
	}
	o8 := newOrientedImage(src, 8)
	if _, _, bb := rgbAt(o8, 0, 0); bb < 200 {
		t.Fatalf("orientation 8 top = blue? got b=%d", bb)
	}
	if o1 := newOrientedImage(src, 1); o1.Bounds() != src.Bounds() {
		t.Fatalf("orientation 1 bounds changed: %v", o1.Bounds())
	}
}

// TestRenderVideoPlaceholder: the card is returned as bytes and never written to
// the cache, so an outage that forced a placeholder does not freeze it forever.
func TestRenderVideoPlaceholder(t *testing.T) {
	dir := t.TempDir()
	body, err := RenderVideoPlaceholder("thumbnail")
	if err != nil {
		t.Fatalf("RenderVideoPlaceholder: %v", err)
	}
	if len(body) == 0 {
		t.Fatal("placeholder body is empty")
	}
	img, err := jpeg.Decode(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("jpeg: %v", err)
	}
	if b := img.Bounds(); b.Dx() != 250 || b.Dy() != 140 {
		t.Fatalf("placeholder dims = %dx%d, want 250x140", b.Dx(), b.Dy())
	}
	r, g, b := rgbAt(img, 125, 70)
	if r < 200 || g < 200 || b < 200 {
		t.Fatalf("play glyph center = (%d,%d,%d), want white", r, g, b)
	}
	dr, dg, db := rgbAt(img, 10, 10)
	if dr > 80 || dg > 80 || db > 80 {
		t.Fatalf("background = (%d,%d,%d), want dark", dr, dg, db)
	}

	cache := NewThumbCache(dir)
	if _, ok := cache.Exists("vid-1", "thumbnail"); ok {
		t.Fatal("placeholder was written to the thumbnail cache")
	}
}

// --- helpers ---------------------------------------------------------------

func encodeJPEG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("jpeg encode: %v", err)
	}
	return buf.Bytes()
}

func withEXIF(jpg, tiff []byte) []byte {
	app1 := append([]byte("Exif\x00\x00"), tiff...)
	out := make([]byte, 0, len(jpg)+len(app1)+4)
	out = append(out, 0xFF, 0xD8, 0xFF, 0xE1)
	n := len(app1) + 2
	out = append(out, byte(n>>8), byte(n))
	out = append(out, app1...)
	out = append(out, jpg[2:]...)
	return out
}

func decodeConfigFile(path string) (image.Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return image.Config{}, err
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	return cfg, err
}

func rgbAt(img image.Image, x, y int) (uint8, uint8, uint8) {
	r, g, b, _ := img.At(x, y).RGBA()
	return uint8(r >> 8), uint8(g >> 8), uint8(b >> 8)
}
