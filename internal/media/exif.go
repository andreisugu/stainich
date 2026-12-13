package media

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	_ "golang.org/x/image/bmp"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

// Meta is the subset of asset metadata Stainich stores.
type Meta struct {
	Width            int
	Height           int
	Orientation      string
	DateTimeOriginal *time.Time
	Make             string
	Model            string
	LensModel        string
	FNumber          *float64
	FocalLength      *float64
	ISO              *int
	ExposureTime     string
	Latitude         *float64
	Longitude        *float64
	DurationMs       *int64
	FPS              *float64
	MimeType         string
	AssetType        string
}

// ClassifyExt maps a filename extension to an Immich asset type and MIME type.
func ClassifyExt(filename string) (assetType string, mimeType string, supported bool) {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".jpg", ".jpeg":
		return "IMAGE", "image/jpeg", true
	case ".png":
		return "IMAGE", "image/png", true
	case ".webp":
		return "IMAGE", "image/webp", true
	case ".gif":
		return "IMAGE", "image/gif", true
	case ".heic":
		return "IMAGE", "image/heic", true
	case ".heif":
		return "IMAGE", "image/heif", true
	case ".avif":
		return "IMAGE", "image/avif", true
	case ".bmp":
		return "IMAGE", "image/bmp", true
	case ".tif", ".tiff":
		return "IMAGE", "image/tiff", true
	// A RAW container is an IMAGE: it carries a JPEG preview an ordinary
	// thumbnail pipeline cannot reach, which is why the scanner admits it here
	// and the thumbnailer routes it to ExtractRAWPreview.
	case ".dng":
		return "IMAGE", "image/x-adobe-dng", true
	case ".cr2":
		return "IMAGE", "image/x-canon-cr2", true
	case ".cr3":
		return "IMAGE", "image/x-canon-cr3", true
	case ".nef":
		return "IMAGE", "image/x-nikon-nef", true
	case ".arw":
		return "IMAGE", "image/x-sony-arw", true
	case ".rw2":
		return "IMAGE", "image/x-panasonic-rw2", true
	case ".orf":
		return "IMAGE", "image/x-olympus-orf", true
	case ".raf":
		return "IMAGE", "image/x-fuji-raf", true
	case ".pef":
		return "IMAGE", "image/x-pentax-pef", true
	case ".srw":
		return "IMAGE", "image/x-samsung-srw", true
	case ".mp4", ".m4v":
		return "VIDEO", "video/mp4", true
	case ".mov":
		return "VIDEO", "video/quicktime", true
	case ".mkv":
		return "VIDEO", "video/x-matroska", true
	case ".webm":
		return "VIDEO", "video/webm", true
	case ".avi":
		return "VIDEO", "video/x-msvideo", true
	case ".3gp":
		return "VIDEO", "video/3gpp", true
	case ".mts":
		return "VIDEO", "video/mp2t", true
	case ".flv":
		return "VIDEO", "video/x-flv", true
	}
	return "", "application/octet-stream", false
}

// ProbeHeader extracts metadata from the first bytes of a media file. It never
// fails: unknown or truncated formats simply yield a partially filled Meta.
func ProbeHeader(filename string, head []byte) Meta {
	assetType, mimeType, supported := ClassifyExt(filename)
	if !supported {
		return Meta{MimeType: mimeType}
	}
	m := Meta{MimeType: mimeType, AssetType: assetType}
	switch {
	case IsRAWExtension(filepath.Ext(filename)):
		// A RAW keeps its camera fields in a directory the image decoders cannot
		// open, so ExtractMeta reads them out of the same head. The head stands
		// in for the whole file: ExtractMeta consults IFD0, the RAF header and
		// the CR3 boxes, and bounds-checks every offset it follows.
		if raw, ok := ExtractMeta(bytes.NewReader(head), int64(len(head))); ok {
			raw.MimeType, raw.AssetType = mimeType, assetType
			m = raw
		}
	case len(head) >= 4 && head[0] == 0xFF && head[1] == 0xD8:
		parseJPEG(head, &m)
	case len(head) >= 12 && string(head[4:8]) == "ftyp":
		parseMP4(head, &m)
	case len(head) >= 4:
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(head)); err == nil {
			m.Width, m.Height = cfg.Width, cfg.Height
		}
	}
	if (m.Width == 0 || m.Height == 0) && m.AssetType == "IMAGE" {
		if cfg, _, err := image.DecodeConfig(bytes.NewReader(head)); err == nil {
			m.Width, m.Height = cfg.Width, cfg.Height
		}
	}
	if m.DateTimeOriginal == nil {
		m.DateTimeOriginal = ParseFilenameDate(filename)
	}
	return m
}

func parseJPEG(head []byte, m *Meta) {
	i := 2
	for i+4 <= len(head) {
		if head[i] != 0xFF {
			i++
			continue
		}
		marker := head[i+1]
		if marker == 0xFF {
			i++
			continue
		}
		if marker == 0xD8 || marker == 0x01 || (marker >= 0xD0 && marker <= 0xD7) {
			i += 2
			continue
		}
		if marker == 0xD9 || marker == 0xDA {
			return
		}
		segLen := int(binary.BigEndian.Uint16(head[i+2 : i+4]))
		if segLen < 2 {
			return
		}
		end := i + 2 + segLen
		if end > len(head) {
			end = len(head)
		}
		seg := head[i+4 : end]
		switch {
		case marker >= 0xC0 && marker <= 0xCF && marker != 0xC4 && marker != 0xC8 && marker != 0xCC:
			if len(seg) >= 5 {
				h := int(binary.BigEndian.Uint16(seg[1:3]))
				w := int(binary.BigEndian.Uint16(seg[3:5]))
				if w > 0 && h > 0 {
					m.Width, m.Height = w, h
				}
			}
		case marker == 0xE1:
			if len(seg) >= 6 && string(seg[:6]) == "Exif\x00\x00" {
				parseEXIF(seg[6:], m)
			}
		}
		i = end
	}
}

// tiffEntry is one 12-byte IFD record with its value resolved.
type tiffEntry struct {
	tag    uint16
	typ    uint16
	count  uint32
	valOff int
	size   int
}

type tiff struct {
	b  []byte
	bo binary.ByteOrder
}

func parseEXIF(data []byte, m *Meta) {
	if len(data) < 8 {
		return
	}
	t := &tiff{b: data}
	switch string(data[:2]) {
	case "II":
		t.bo = binary.LittleEndian
	case "MM":
		t.bo = binary.BigEndian
	default:
		return
	}
	magic, ok := t.u16(2)
	if !ok || magic != 42 {
		return
	}
	ifd0, ok := t.u32(4)
	if !ok {
		return
	}
	parseTIFFDir(t, int(ifd0), m)
}

// parseTIFFDir folds the EXIF directories reachable from ifd0 into m. It is the
// body of parseEXIF split out of it so a RAW container, whose header magic is
// Olympus' 0x4F52 or Panasonic's 0x0055 rather than 42, can reuse the same tag
// handling.
func parseTIFFDir(t *tiff, ifd0 int, m *Meta) {
	var exifOff, gpsOff uint32
	var legacyDate *time.Time
	t.walkIFD(ifd0, func(e tiffEntry) {
		switch e.tag {
		case 0x0112:
			if v, ok := t.intVal(e); ok && v >= 1 && v <= 8 {
				m.Orientation = strconv.Itoa(int(v))
			}
		case 0x010F:
			m.Make = t.stringVal(e)
		case 0x0110:
			m.Model = t.stringVal(e)
		case 0x0132:
			if d := parseExifTime(t.stringVal(e)); d != nil {
				legacyDate = d
			}
		case 0x8769:
			if v, ok := t.intVal(e); ok && v > 0 {
				exifOff = uint32(v)
			}
		case 0x8825:
			if v, ok := t.intVal(e); ok && v > 0 {
				gpsOff = uint32(v)
			}
		}
	})
	if m.DateTimeOriginal == nil && legacyDate != nil {
		m.DateTimeOriginal = legacyDate
	}
	if exifOff > 0 {
		t.walkIFD(int(exifOff), func(e tiffEntry) {
			switch e.tag {
			case 0x9003:
				if d := parseExifTime(t.stringVal(e)); d != nil {
					m.DateTimeOriginal = d
				}
			case 0x829A:
				if r := t.rationals(e); len(r) > 0 {
					m.ExposureTime = formatExposure(r[0])
				}
			case 0x829D:
				if r := t.rationals(e); len(r) > 0 && r[0] > 0 {
					v := r[0]
					m.FNumber = &v
				}
			case 0x8827:
				if v, ok := t.intVal(e); ok && v > 0 {
					iso := int(v)
					m.ISO = &iso
				}
			case 0x920A:
				if r := t.rationals(e); len(r) > 0 && r[0] > 0 {
					v := r[0]
					m.FocalLength = &v
				}
			case 0xA434:
				m.LensModel = t.stringVal(e)
			}
		})
	}
	if gpsOff > 0 {
		var latRef, lonRef string
		var lat, lon []float64
		t.walkIFD(int(gpsOff), func(e tiffEntry) {
			switch e.tag {
			case 0x0001:
				latRef = strings.ToUpper(t.stringVal(e))
			case 0x0002:
				lat = t.rationals(e)
			case 0x0003:
				lonRef = strings.ToUpper(t.stringVal(e))
			case 0x0004:
				lon = t.rationals(e)
			}
		})
		if v, ok := dmsToDecimal(lat, latRef == "S"); ok {
			m.Latitude = &v
		}
		if v, ok := dmsToDecimal(lon, lonRef == "W"); ok {
			m.Longitude = &v
		}
	}
}

func dmsToDecimal(parts []float64, negative bool) (float64, bool) {
	if len(parts) < 3 {
		return 0, false
	}
	v := parts[0] + parts[1]/60 + parts[2]/3600
	if negative {
		v = -v
	}
	if math.IsNaN(v) || v < -180 || v > 180 {
		return 0, false
	}
	return v, true
}

func (t *tiff) walkIFD(off int, fn func(tiffEntry)) {
	n, ok := t.u16(off)
	if !ok || n == 0 || n > 512 {
		return
	}
	for i := 0; i < int(n); i++ {
		p := off + 2 + i*12
		tag, ok1 := t.u16(p)
		typ, ok2 := t.u16(p + 2)
		count, ok3 := t.u32(p + 4)
		if !ok1 || !ok2 || !ok3 {
			return
		}
		sz := tiffTypeSize(typ) * int(count)
		if sz < 0 {
			continue
		}
		valOff := p + 8
		if sz > 4 {
			v, ok := t.u32(p + 8)
			if !ok {
				continue
			}
			valOff = int(v)
		}
		if valOff < 0 || valOff+sz > len(t.b) {
			continue
		}
		fn(tiffEntry{tag: tag, typ: typ, count: count, valOff: valOff, size: sz})
	}
}

func tiffTypeSize(typ uint16) int {
	switch typ {
	case 1, 2, 6, 7:
		return 1
	case 3, 8:
		return 2
	case 4, 9, 11:
		return 4
	case 5, 10, 12:
		return 8
	}
	return 0
}

func (t *tiff) u16(off int) (uint16, bool) {
	if off < 0 || off+2 > len(t.b) {
		return 0, false
	}
	return t.bo.Uint16(t.b[off:]), true
}

func (t *tiff) u32(off int) (uint32, bool) {
	if off < 0 || off+4 > len(t.b) {
		return 0, false
	}
	return t.bo.Uint32(t.b[off:]), true
}

func (t *tiff) raw(e tiffEntry) []byte {
	if e.size <= 0 || e.valOff < 0 || e.valOff+e.size > len(t.b) {
		return nil
	}
	return t.b[e.valOff : e.valOff+e.size]
}

func (t *tiff) intVal(e tiffEntry) (int64, bool) {
	b := t.raw(e)
	switch e.typ {
	case 1, 7:
		if len(b) >= 1 {
			return int64(b[0]), true
		}
	case 3, 8:
		if len(b) >= 2 {
			return int64(t.bo.Uint16(b)), true
		}
	case 4:
		if len(b) >= 4 {
			return int64(t.bo.Uint32(b)), true
		}
	case 9:
		if len(b) >= 4 {
			return int64(int32(t.bo.Uint32(b))), true
		}
	}
	return 0, false
}

func (t *tiff) stringVal(e tiffEntry) string {
	b := t.raw(e)
	if len(b) == 0 {
		return ""
	}
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return strings.TrimSpace(string(b))
}

func (t *tiff) rationals(e tiffEntry) []float64 {
	b := t.raw(e)
	if len(b) < 8 {
		return nil
	}
	n := len(b) / 8
	out := make([]float64, 0, n)
	for i := 0; i < n; i++ {
		num := t.bo.Uint32(b[i*8:])
		den := t.bo.Uint32(b[i*8+4:])
		if den == 0 {
			out = append(out, 0)
			continue
		}
		if e.typ == 10 {
			out = append(out, float64(int32(num))/float64(int32(den)))
			continue
		}
		out = append(out, float64(num)/float64(den))
	}
	return out
}

func formatExposure(r float64) string {
	if math.IsNaN(r) || r <= 0 {
		return ""
	}
	if r < 1 {
		if den := math.Round(1 / r); den >= 1 && den <= 100000 && math.Abs(r-1/den) < 0.0005 {
			return "1/" + strconv.Itoa(int(den))
		}
	}
	return strconv.FormatFloat(r, 'g', 4, 64)
}

func parseExifTime(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	layouts := []string{
		"2006:01:02 15:04:05",
		"2006:01:02 15:04",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05",
		"2006:01:02",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			tt := t
			return &tt
		}
	}
	return nil
}

// eachBox iterates ISO-BMFF boxes in b.
func eachBox(b []byte, fn func(typ string, payload []byte)) {
	for len(b) >= 8 {
		size := int64(binary.BigEndian.Uint32(b[0:4]))
		typ := string(b[4:8])
		hdr := int64(8)
		if size == 1 {
			if len(b) < 16 {
				return
			}
			size = int64(binary.BigEndian.Uint64(b[8:16]))
			hdr = 16
		} else if size == 0 {
			size = int64(len(b))
		}
		if size < hdr || size > int64(len(b)) {
			return
		}
		fn(typ, b[hdr:size])
		b = b[size:]
	}
}

func findBox(b []byte, typ string) ([]byte, bool) {
	var out []byte
	found := false
	eachBox(b, func(t string, payload []byte) {
		if !found && t == typ {
			out, found = payload, true
		}
	})
	return out, found
}

func parseMP4(head []byte, m *Meta) {
	moov, ok := findBox(head, "moov")
	if !ok {
		return
	}
	if mvhd, ok := findBox(moov, "mvhd"); ok {
		parseMvhd(mvhd, m)
	}
	eachBox(moov, func(typ string, payload []byte) {
		if typ != "trak" {
			return
		}
		if tkhd, ok := findBox(payload, "tkhd"); ok {
			parseTkhd(tkhd, m)
		}
	})
}

func parseMvhd(b []byte, m *Meta) {
	if len(b) < 20 {
		return
	}
	var created, timescale, duration uint64
	if b[0] == 1 {
		if len(b) < 32 {
			return
		}
		created = binary.BigEndian.Uint64(b[4:12])
		timescale = uint64(binary.BigEndian.Uint32(b[20:24]))
		duration = binary.BigEndian.Uint64(b[24:32])
	} else {
		created = uint64(binary.BigEndian.Uint32(b[4:8]))
		timescale = uint64(binary.BigEndian.Uint32(b[12:16]))
		duration = uint64(binary.BigEndian.Uint32(b[16:20]))
	}
	if timescale > 0 && duration > 0 && duration < 1<<40 {
		ms := int64(duration * 1000 / timescale)
		if ms > 0 {
			m.DurationMs = &ms
		}
	}
	if created > 0 {
		t := time.Date(1904, time.January, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(created) * time.Second)
		if t.Year() >= 1970 && t.Year() <= 2200 {
			tt := t
			m.DateTimeOriginal = &tt
		}
	}
}

func parseTkhd(b []byte, m *Meta) {
	if len(b) < 8 {
		return
	}
	w := int(binary.BigEndian.Uint32(b[len(b)-8:]) >> 16)
	h := int(binary.BigEndian.Uint32(b[len(b)-4:]) >> 16)
	if w <= 0 || h <= 0 {
		return
	}
	if w*h > m.Width*m.Height {
		m.Width, m.Height = w, h
	}
}

var (
	reDateTime = regexp.MustCompile(`((?:19|20)\d{2})(\d{2})(\d{2})[_-](\d{2})(\d{2})(\d{2})`)
	reISODate  = regexp.MustCompile(`((?:19|20)\d{2})-(\d{2})-(\d{2})(?:[T_ ](\d{2})[:\-](\d{2})(?:[:\-](\d{2}))?)?`)
	reDateOnly = regexp.MustCompile(`(?:^|[^0-9])((?:19|20)\d{2})(\d{2})(\d{2})(?:[^0-9]|$)`)
)

// ParseFilenameDate extracts a capture date from common camera and messenger
// filename patterns (IMG_20190102_123456, IMG-20240115-WA0001, Screenshot_...).
func ParseFilenameDate(filename string) *time.Time {
	name := filepath.Base(filename)
	if ext := filepath.Ext(name); ext != "" {
		name = strings.TrimSuffix(name, ext)
	}
	if mat := reDateTime.FindStringSubmatch(name); mat != nil {
		if t := makeDate(mat[1], mat[2], mat[3], mat[4], mat[5], mat[6]); t != nil {
			return t
		}
	}
	if mat := reISODate.FindStringSubmatch(name); mat != nil {
		h, mi, s := "00", "00", "00"
		if mat[4] != "" {
			h = mat[4]
		}
		if mat[5] != "" {
			mi = mat[5]
		}
		if mat[6] != "" {
			s = mat[6]
		}
		if t := makeDate(mat[1], mat[2], mat[3], h, mi, s); t != nil {
			return t
		}
	}
	if mat := reDateOnly.FindStringSubmatch(name); mat != nil {
		if t := makeDate(mat[1], mat[2], mat[3], "00", "00", "00"); t != nil {
			return t
		}
	}
	return nil
}

func makeDate(y, mo, d, h, mi, s string) *time.Time {
	yi, e1 := strconv.Atoi(y)
	moi, e2 := strconv.Atoi(mo)
	di, e3 := strconv.Atoi(d)
	hi, e4 := strconv.Atoi(h)
	mii, e5 := strconv.Atoi(mi)
	si, e6 := strconv.Atoi(s)
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil || e5 != nil || e6 != nil {
		return nil
	}
	if yi < 1900 || yi > 2200 || moi < 1 || moi > 12 || di < 1 || di > 31 {
		return nil
	}
	if hi > 23 || mii > 59 || si > 59 {
		return nil
	}
	t := time.Date(yi, time.Month(moi), di, hi, mii, si, 0, time.UTC)
	if t.Day() != di || int(t.Month()) != moi {
		return nil
	}
	return &t
}

// String renders a Meta for debugging.
func (m Meta) String() string {
	return fmt.Sprintf("%s %dx%d orientation=%q date=%v", m.AssetType, m.Width, m.Height, m.Orientation, m.DateTimeOriginal)
}
