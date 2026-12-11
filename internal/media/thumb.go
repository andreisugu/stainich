package media

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	stddraw "image/draw"
	"image/jpeg"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	xdraw "golang.org/x/image/draw"
)

const (
	thumbSizeThumbnail = 250
	thumbSizePreview   = 1440
	thumbJPEGQuality   = 82

	// thumbHeadBytes is enough for the JPEG APP1 segment and the SOF header, so
	// orientation, dimensions and an embedded EXIF thumbnail are all available
	// before any pixel buffer is allocated.
	thumbHeadBytes = 128 << 10

	// thumbMinEXIF is the smallest embedded thumbnail worth rendering: below
	// this an upscale looks worse than decoding the original.
	thumbMinEXIF = 64
)

// DecodePixelBudget bounds a single full decode. The service runs in a 128MiB
// cgroup; a 24MP JPEG needs roughly 40-90MiB while decoding, which fits, while
// larger originals are delivered by redirect instead of decoded in place.
// It is a variable so tests can exercise the boundary without a large fixture.
var DecodePixelBudget = 24_000_000

// ErrImageTooLarge reports that rendering the requested variant would require
// decoding more pixels than DecodePixelBudget allows. Callers fall back to the
// original stream rather than risking the memory cap.
var ErrImageTooLarge = errors.New("media: image exceeds the decode pixel budget")

// ThumbCache stores generated JPEG thumbnails under a sharded directory so a
// single folder never holds tens of thousands of files.
type ThumbCache struct {
	dir string
}

// NewThumbCache returns a cache rooted at dir.
func NewThumbCache(dir string) *ThumbCache { return &ThumbCache{dir: dir} }

// PathFor returns the sharded path for an asset variant, e.g.
// <dir>/ab/cd/abcd...-thumbnail.jpg. Missing asset IDs are padded so the shard
// directories always exist.
func (c *ThumbCache) PathFor(assetID, size string) string {
	id := sanitizeToken(assetID)
	for len(id) < 4 {
		id += "0"
	}
	size = sanitizeSize(size)
	return filepath.Join(c.dir, id[0:2], id[2:4], id+"-"+size+".jpg")
}

// Exists reports whether a variant is already cached.
func (c *ThumbCache) Exists(assetID, size string) (string, bool) {
	p := c.PathFor(assetID, size)
	st, err := os.Stat(p)
	if err != nil || st.IsDir() || st.Size() == 0 {
		return p, false
	}
	return p, true
}

// GenerateFromReader decodes a JPEG/PNG/GIF/WebP/BMP/TIFF image, applies the
// EXIF orientation, resizes it to the requested variant and writes a JPEG
// atomically. It returns the file path, the base64 ThumbHash of the rendered
// variant and the (orientation-corrected) original dimensions.
//
// A grid thumbnail is taken from the camera's embedded EXIF preview when one is
// present, so a 250px tile does not pay for a full-resolution decode. Anything
// that would still need more than DecodePixelBudget pixels fails with
// ErrImageTooLarge before allocating a pixel buffer.
func (c *ThumbCache) GenerateFromReader(r io.Reader, assetID, size, orientation string) (path string, thumbhashB64 string, origW, origH int, err error) {
	if r == nil {
		return "", "", 0, 0, fmt.Errorf("media: nil reader")
	}
	br := bufio.NewReaderSize(r, thumbHeadBytes)
	head, _ := br.Peek(thumbHeadBytes)
	isJPEG := len(head) >= 4 && head[0] == 0xFF && head[1] == 0xD8
	if strings.TrimSpace(orientation) == "" && isJPEG {
		var meta Meta
		parseJPEG(head, &meta)
		orientation = meta.Orientation
	}
	declaredW, declaredH := 0, 0
	if cfg, _, cfgErr := image.DecodeConfig(bytes.NewReader(head)); cfgErr == nil {
		declaredW, declaredH = cfg.Width, cfg.Height
	}

	if sanitizeSize(size) == "thumbnail" && isJPEG {
		if thumb := EXIFJPEGThumbnail(head); len(thumb) > 0 {
			if img, decErr := jpeg.Decode(bytes.NewReader(thumb)); decErr == nil {
				b := img.Bounds()
				if b.Dx() >= thumbMinEXIF && b.Dy() >= thumbMinEXIF {
					return c.render(img, declaredW, declaredH, assetID, size, orientation)
				}
			}
		}
	}

	if declaredW > 0 && declaredH > 0 && int64(declaredW)*int64(declaredH) > int64(DecodePixelBudget) {
		return "", "", 0, 0, fmt.Errorf("%w: %dx%d", ErrImageTooLarge, declaredW, declaredH)
	}
	img, _, err := image.Decode(br)
	if err != nil {
		return "", "", 0, 0, fmt.Errorf("media: decode image: %w", err)
	}
	return c.render(img, 0, 0, assetID, size, orientation)
}

// render applies orientation, scales to the variant bound and writes the JPEG.
// declaredW/H are the main image's header dimensions when the source is an
// embedded preview; they keep the stored asset dimensions correct.
func (c *ThumbCache) render(img image.Image, declaredW, declaredH int, assetID, size, orientation string) (path string, thumbhashB64 string, origW, origH int, err error) {
	orientationValue := parseOrientation(orientation)
	oriented := newOrientedImage(img, orientationValue)
	b := oriented.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return "", "", 0, 0, fmt.Errorf("media: image has empty bounds")
	}
	origW, origH = b.Dx(), b.Dy()
	if declaredW > 0 && declaredH > 0 {
		origW, origH = declaredW, declaredH
		if orientationValue >= 5 {
			origW, origH = declaredH, declaredW
		}
	}

	tw, th := fitWithin(b.Dx(), b.Dy(), thumbTarget(size))
	dst := image.NewRGBA(image.Rect(0, 0, tw, th))
	stddraw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, stddraw.Src)
	// ApproxBiLinear scales directly from the decoded image with no temporary
	// full-size buffer; BiLinear allocates ~O(source pixels) and was the bulk
	// of both the latency and the memory peak on the 1 vCPU host.
	xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), oriented, oriented.Bounds(), xdraw.Over, nil)

	path = c.PathFor(assetID, size)
	if err = c.writeJPEG(path, dst); err != nil {
		return "", "", 0, 0, err
	}
	return path, EncodeThumbHashBase64(dst), origW, origH, nil
}

// EXIFJPEGThumbnail returns the JPEG preview embedded in the EXIF APP1 segment
// of a JPEG, or nil when the file has none. The returned slice is a copy.
func EXIFJPEGThumbnail(head []byte) []byte {
	if len(head) < 4 || head[0] != 0xFF || head[1] != 0xD8 {
		return nil
	}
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
			return nil
		}
		segLen := int(binary.BigEndian.Uint16(head[i+2 : i+4]))
		if segLen < 2 {
			return nil
		}
		end := i + 2 + segLen
		if end > len(head) {
			end = len(head)
		}
		if marker == 0xE1 && segLen >= 8 && string(head[i+4:i+10]) == "Exif\x00\x00" {
			if thumb := exifJPEGThumbnail(head[i+10 : end]); len(thumb) > 0 {
				return thumb
			}
		}
		i = end
	}
	return nil
}

// exifJPEGThumbnail walks IFD1 and returns the bytes named by
// JPEGInterchangeFormat/Length (0x0201/0x0202).
func exifJPEGThumbnail(data []byte) []byte {
	if len(data) < 8 {
		return nil
	}
	t := &tiff{b: data}
	switch string(data[:2]) {
	case "II":
		t.bo = binary.LittleEndian
	case "MM":
		t.bo = binary.BigEndian
	default:
		return nil
	}
	if magic, ok := t.u16(2); !ok || magic != 42 {
		return nil
	}
	ifd0, ok := t.u32(4)
	if !ok {
		return nil
	}
	n, ok := t.u16(int(ifd0))
	if !ok {
		return nil
	}
	next, ok := t.u32(int(ifd0) + 2 + int(n)*12)
	if !ok || next == 0 {
		return nil
	}
	var offset, length int
	t.walkIFD(int(next), func(e tiffEntry) {
		switch e.tag {
		case 0x0201:
			if v, ok := t.intVal(e); ok {
				offset = int(v)
			}
		case 0x0202:
			if v, ok := t.intVal(e); ok {
				length = int(v)
			}
		}
	})
	if offset <= 0 || length <= 4 || offset+length > len(t.b) {
		return nil
	}
	thumb := t.b[offset : offset+length]
	if thumb[0] != 0xFF || thumb[1] != 0xD8 {
		return nil
	}
	return append([]byte(nil), thumb...)
}

// GenerateFromVideoFrame caches a thumbnail rendered from a decoded video frame.
// The frame carries its own display size, so nothing is declared here.
func (c *ThumbCache) GenerateFromVideoFrame(img image.Image, assetID, size, orientation string) (string, error) {
	path, _, _, _, err := c.render(img, 0, 0, assetID, size, orientation)
	return path, err
}

// RenderVideoPlaceholder returns the cinema card as JPEG bytes. It is never
// written to the cache: a placeholder is what a caller gets when a real frame
// could not be produced, and caching that outcome would keep it forever even
// after the original became readable again. Drawing it costs a few milliseconds.
func RenderVideoPlaceholder(size string) ([]byte, error) {
	w, h := videoDimensions(size)
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		t := 0.0
		if h > 1 {
			t = float64(y) / float64(h-1)
		}
		top := color.RGBA{R: 11, G: 15, B: 20, A: 255}
		bottom := color.RGBA{R: 29, G: 36, B: 44, A: 255}
		row := img.Pix[y*img.Stride : y*img.Stride+w*4]
		for x := 0; x < w; x++ {
			row[x*4] = uint8(float64(top.R) + (float64(bottom.R)-float64(top.R))*t)
			row[x*4+1] = uint8(float64(top.G) + (float64(bottom.G)-float64(top.G))*t)
			row[x*4+2] = uint8(float64(top.B) + (float64(bottom.B)-float64(top.B))*t)
			row[x*4+3] = 255
		}
	}
	radius := math.Min(float64(w), float64(h)) * 0.20
	if radius < 6 {
		radius = 6
	}
	drawPlayGlyph(img, float64(w)/2, float64(h)/2, radius)

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 82}); err != nil {
		return nil, fmt.Errorf("media: encode placeholder: %w", err)
	}
	return buf.Bytes(), nil
}

func (c *ThumbCache) writeJPEG(path string, img image.Image) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("media: create thumb dir %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-thumb-*")
	if err != nil {
		return fmt.Errorf("media: create temp thumb: %w", err)
	}
	name := tmp.Name()
	if err := jpeg.Encode(tmp, img, &jpeg.Options{Quality: thumbJPEGQuality}); err != nil {
		tmp.Close()
		os.Remove(name)
		return fmt.Errorf("media: encode jpeg %s: %w", path, err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return fmt.Errorf("media: close temp thumb: %w", err)
	}
	if err := os.Chmod(name, 0o644); err != nil {
		os.Remove(name)
		return fmt.Errorf("media: chmod temp thumb: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		os.Remove(name)
		return fmt.Errorf("media: rename thumb into place: %w", err)
	}
	return nil
}

func thumbTarget(size string) int {
	switch sanitizeSize(size) {
	case "preview":
		return thumbSizePreview
	case "thumbnail":
		return thumbSizeThumbnail
	default:
		return thumbSizeThumbnail
	}
}

func videoDimensions(size string) (int, int) {
	w := thumbTarget(size)
	h := w * 9 / 16
	if h < 1 {
		h = 1
	}
	return w, h
}

func fitWithin(w, h, maxDim int) (int, int) {
	if maxDim <= 0 || (w <= maxDim && h <= maxDim) {
		return w, h
	}
	if w >= h {
		nh := int(math.Round(float64(h) * float64(maxDim) / float64(w)))
		if nh < 1 {
			nh = 1
		}
		return maxDim, nh
	}
	nw := int(math.Round(float64(w) * float64(maxDim) / float64(h)))
	if nw < 1 {
		nw = 1
	}
	return nw, maxDim
}

func sanitizeToken(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if out == "" {
		return "0000"
	}
	return out
}

func sanitizeSize(size string) string {
	s := strings.ToLower(strings.TrimSpace(size))
	switch s {
	case "":
		return "thumbnail"
	case "thumbnail", "preview":
		return s
	}
	out := sanitizeToken(s)
	if out == "0000" {
		return "thumbnail"
	}
	return out
}

// parseOrientation accepts the EXIF numeric value (1..8) and a few readable
// aliases such as "rotate-90" or "flip-horizontal".
func parseOrientation(s string) int {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "", "1", "normal", "none", "identity":
		return 1
	case "2", "flip-horizontal", "flip-h":
		return 2
	case "3", "rotate-180", "180":
		return 3
	case "4", "flip-vertical", "flip-v":
		return 4
	case "5", "transpose":
		return 5
	case "6", "rotate-90", "rotate-90-cw", "90":
		return 6
	case "7", "transverse":
		return 7
	case "8", "rotate-270", "rotate-90-ccw", "270":
		return 8
	}
	if n, err := strconv.Atoi(s); err == nil && n >= 1 && n <= 8 {
		return n
	}
	return 1
}

// orientedImage is a zero-copy view of an image with an EXIF orientation
// applied. Resampling therefore happens in the display orientation directly.
type orientedImage struct {
	src image.Image
	o   int
}

func newOrientedImage(src image.Image, o int) image.Image {
	if o < 2 || o > 8 {
		return src
	}
	return &orientedImage{src: src, o: o}
}

func (o *orientedImage) ColorModel() color.Model { return o.src.ColorModel() }

func (o *orientedImage) Bounds() image.Rectangle {
	b := o.src.Bounds()
	if o.o >= 5 {
		return image.Rect(0, 0, b.Dy(), b.Dx())
	}
	return image.Rect(0, 0, b.Dx(), b.Dy())
}

func (o *orientedImage) At(x, y int) color.Color {
	b := o.src.Bounds()
	w, h := b.Dx(), b.Dy()
	var sx, sy int
	switch o.o {
	case 2:
		sx, sy = w-1-x, y
	case 3:
		sx, sy = w-1-x, h-1-y
	case 4:
		sx, sy = x, h-1-y
	case 5:
		sx, sy = y, x
	case 6:
		sx, sy = y, h-1-x
	case 7:
		sx, sy = w-1-y, h-1-x
	case 8:
		sx, sy = w-1-y, x
	default:
		sx, sy = x, y
	}
	return o.src.At(b.Min.X+sx, b.Min.Y+sy)
}

func drawPlayGlyph(img *image.RGBA, cx, cy, r float64) {
	fillCircle(img, cx, cy, r*1.30, color.RGBA{R: 255, G: 255, B: 255, A: 20})
	x0 := cx - r*0.42
	x1 := cx + r*0.62
	y0 := cy - r*0.62
	y1 := cy + r*0.62
	half := (y1 - y0) / 2
	if half <= 0 {
		return
	}
	for y := int(math.Floor(y0)); y <= int(math.Ceil(y1)); y++ {
		t := math.Abs(float64(y)+0.5-cy) / half
		if t > 1 {
			continue
		}
		xe := x1 - (x1-x0)*t
		for x := int(math.Floor(x0)); x <= int(math.Ceil(xe)); x++ {
			px := float64(x) + 0.5
			if px < x0 || px > xe {
				continue
			}
			blendPixel(img, x, y, color.RGBA{R: 255, G: 255, B: 255, A: 255})
		}
	}
}

func fillCircle(img *image.RGBA, cx, cy, r float64, c color.RGBA) {
	if r <= 0 {
		return
	}
	for y := int(math.Floor(cy - r)); y <= int(math.Ceil(cy+r)); y++ {
		for x := int(math.Floor(cx - r)); x <= int(math.Ceil(cx+r)); x++ {
			dx := float64(x) + 0.5 - cx
			dy := float64(y) + 0.5 - cy
			if dx*dx+dy*dy > r*r {
				continue
			}
			blendPixel(img, x, y, c)
		}
	}
}

func blendPixel(img *image.RGBA, x, y int, c color.RGBA) {
	if !(image.Point{X: x, Y: y}).In(img.Bounds()) {
		return
	}
	i := img.PixOffset(x, y)
	sa := float64(c.A) / 255
	if sa >= 1 {
		img.Pix[i] = c.R
		img.Pix[i+1] = c.G
		img.Pix[i+2] = c.B
		img.Pix[i+3] = 255
		return
	}
	img.Pix[i] = uint8(float64(c.R)*sa + float64(img.Pix[i])*(1-sa))
	img.Pix[i+1] = uint8(float64(c.G)*sa + float64(img.Pix[i+1])*(1-sa))
	img.Pix[i+2] = uint8(float64(c.B)*sa + float64(img.Pix[i+2])*(1-sa))
	img.Pix[i+3] = 255
}
