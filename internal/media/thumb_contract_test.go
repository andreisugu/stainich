package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"testing"
)

// TestThumbCachePreviewMatchesImmichContract: Immich serves size=preview at a
// 1440px bound. A 1080px image is the wrong size for the mobile viewer and
// forces an upscale on the phone.
func TestThumbCachePreviewMatchesImmichContract(t *testing.T) {
	cache := NewThumbCache(t.TempDir())
	src := image.NewRGBA(image.Rect(0, 0, 3000, 2000))
	for y := 0; y < 2000; y++ {
		for x := 0; x < 3000; x++ {
			src.Set(x, y, color.RGBA{R: uint8(x % 255), G: uint8(y % 255), B: 80, A: 255})
		}
	}
	raw := encodeJPEG(t, src)
	path, _, _, _, err := cache.GenerateFromReader(bytes.NewReader(raw), "preview-size", "preview", "1")
	if err != nil {
		t.Fatalf("GenerateFromReader: %v", err)
	}
	cfg, err := decodeConfigFile(path)
	if err != nil {
		t.Fatalf("decode preview: %v", err)
	}
	if cfg.Width != 1440 || cfg.Height != 960 {
		t.Fatalf("preview dims = %dx%d, want Immich's 1440x960 bound", cfg.Width, cfg.Height)
	}
}

// TestThumbCacheThumbnailUsesEmbeddedEXIFThumb: a grid thumbnail must not decode
// a multi-megapixel original when the camera already embedded a small JPEG.
// The main image is red and the EXIF thumbnail green, so the colour proves
// which source was rendered.
func TestThumbCacheThumbnailUsesEmbeddedEXIFThumb(t *testing.T) {
	cache := NewThumbCache(t.TempDir())
	main := image.NewRGBA(image.Rect(0, 0, 800, 600))
	for y := 0; y < 600; y++ {
		for x := 0; x < 800; x++ {
			main.Set(x, y, color.RGBA{R: 220, A: 255})
		}
	}
	thumb := image.NewRGBA(image.Rect(0, 0, 320, 240))
	for y := 0; y < 240; y++ {
		for x := 0; x < 320; x++ {
			thumb.Set(x, y, color.RGBA{G: 220, A: 255})
		}
	}
	var thumbBuf bytes.Buffer
	if err := jpeg.Encode(&thumbBuf, thumb, nil); err != nil {
		t.Fatalf("encode thumb: %v", err)
	}
	raw := withEXIF(encodeJPEG(t, main), buildTIFFWithThumb(thumbBuf.Bytes()))

	path, _, ow, oh, err := cache.GenerateFromReader(bytes.NewReader(raw), "exif-thumb", "thumbnail", "1")
	if err != nil {
		t.Fatalf("GenerateFromReader: %v", err)
	}
	if ow != 800 || oh != 600 {
		t.Fatalf("original dims = %dx%d, want the main image 800x600", ow, oh)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	img, err := jpeg.Decode(f)
	f.Close()
	if err != nil {
		t.Fatalf("decode generated thumb: %v", err)
	}
	r, g, _ := rgbAt(img, img.Bounds().Dx()/2, img.Bounds().Dy()/2)
	if !(g > 150 && r < 120) {
		t.Fatalf("thumbnail centre = (%d,%d), want green from the embedded EXIF thumbnail", r, g)
	}
}

// buildTIFFWithThumb builds a little-endian EXIF TIFF block whose IFD1 points
// at an embedded JPEG thumbnail.
func buildTIFFWithThumb(thumb []byte) []byte {
	const ifd0Off, ifd1Off = 8, 26
	const thumbOff = 56
	b := make([]byte, thumbOff+len(thumb))
	copy(b[0:2], "II")
	binary.LittleEndian.PutUint16(b[2:4], 42)
	binary.LittleEndian.PutUint32(b[4:8], ifd0Off)

	binary.LittleEndian.PutUint16(b[ifd0Off:], 1)
	binary.LittleEndian.PutUint16(b[ifd0Off+2:], 0x0112)
	binary.LittleEndian.PutUint16(b[ifd0Off+4:], 3)
	binary.LittleEndian.PutUint32(b[ifd0Off+6:], 1)
	binary.LittleEndian.PutUint16(b[ifd0Off+10:], 1)
	binary.LittleEndian.PutUint32(b[ifd0Off+14:], ifd1Off)

	binary.LittleEndian.PutUint16(b[ifd1Off:], 2)
	binary.LittleEndian.PutUint16(b[ifd1Off+2:], 0x0201)
	binary.LittleEndian.PutUint16(b[ifd1Off+4:], 4)
	binary.LittleEndian.PutUint32(b[ifd1Off+6:], 1)
	binary.LittleEndian.PutUint32(b[ifd1Off+10:], thumbOff)
	binary.LittleEndian.PutUint16(b[ifd1Off+14:], 0x0202)
	binary.LittleEndian.PutUint16(b[ifd1Off+16:], 4)
	binary.LittleEndian.PutUint32(b[ifd1Off+18:], 1)
	binary.LittleEndian.PutUint32(b[ifd1Off+22:], uint32(len(thumb)))

	copy(b[thumbOff:], thumb)
	return b
}

// TestGenerateFromReaderRefusesOverBudgetImage: decoding a 100MP original on a
// 128MiB box is what made the photo viewer spin forever. The check must happen
// from the header, before pixel memory is allocated.
func TestGenerateFromReaderRefusesOverBudgetImage(t *testing.T) {
	old := DecodePixelBudget
	DecodePixelBudget = 100
	t.Cleanup(func() { DecodePixelBudget = old })

	cache := NewThumbCache(t.TempDir())
	src := image.NewRGBA(image.Rect(0, 0, 20, 20))
	raw := encodeJPEG(t, src)
	if _, _, _, _, err := cache.GenerateFromReader(bytes.NewReader(raw), "too-big", "preview", "1"); !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("error = %v, want ErrImageTooLarge", err)
	}
}
