package media

import (
	"bytes"
	"image"
	"image/color"
	stddraw "image/draw"
	"image/jpeg"
	"os"
	"strconv"
	"sync"
	"testing"

	xdraw "golang.org/x/image/draw"
)

// legacyOrientedPixel freezes the EXIF mapping of the orientedImage view the
// renderer used before scaling was moved ahead of the orientation. It exists so
// the new pixel transform can be checked against the previous behaviour rather
// than against itself; do not rewrite it to call orientedSourcePixel.
func legacyOrientedPixel(x, y, w, h, o int) (sx, sy int) {
	switch o {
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
	return sx, sy
}

// legacyOrientedImage reproduces the pre-optimization orientedImage view.
type legacyOrientedImage struct {
	src image.Image
	o   int
}

func (o *legacyOrientedImage) ColorModel() color.Model { return o.src.ColorModel() }

func (o *legacyOrientedImage) Bounds() image.Rectangle {
	b := o.src.Bounds()
	if o.o >= 5 {
		return image.Rect(0, 0, b.Dy(), b.Dx())
	}
	return image.Rect(0, 0, b.Dx(), b.Dy())
}

func (o *legacyOrientedImage) At(x, y int) color.Color {
	b := o.src.Bounds()
	sx, sy := legacyOrientedPixel(x, y, b.Dx(), b.Dy(), o.o)
	return o.src.At(b.Min.X+sx, b.Min.Y+sy)
}

// legacyRender applies orientation o to img pixel by pixel, the way the old
// renderer did before any scaling.
func legacyRender(img image.Image, o int) *image.RGBA {
	src := &legacyOrientedImage{src: img, o: o}
	b := src.Bounds()
	dst := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			dst.Set(x, y, src.At(x, y))
		}
	}
	return dst
}

// patchedRGBA builds a w×h image where every pixel has its own colour, so a
// transposed pixel is never mistaken for a correct one.
func patchedRGBA(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{
				R: uint8(16 + x*40),
				G: uint8(16 + y*40),
				B: uint8(16 + (x*h+y)*7%200),
				A: 255,
			})
		}
	}
	return img
}

// TestOrientRGBAMatchesLegacyMapping: all eight EXIF orientations must land on
// exactly the pixels the old orientedImage.At path produced. A swap of two
// orientations (7 and 5 are the easy mistake) shows up as a pixel diff here.
func TestOrientRGBAMatchesLegacyMapping(t *testing.T) {
	const w, h = 5, 3
	src := patchedRGBA(w, h)
	for o := 1; o <= 8; o++ {
		want := legacyRender(src, o)
		dw, dh := w, h
		if o >= 5 {
			dw, dh = h, w
		}
		got := image.NewRGBA(image.Rect(0, 0, dw, dh))
		orientRGBA(got, src, o)

		if got.Bounds() != want.Bounds() {
			t.Fatalf("orientation %d: bounds = %v, want %v", o, got.Bounds(), want.Bounds())
		}
		for y := 0; y < dh; y++ {
			for x := 0; x < dw; x++ {
				if got.RGBAAt(x, y) != want.RGBAAt(x, y) {
					t.Fatalf("orientation %d: pixel (%d,%d) = %v, want %v",
						o, x, y, got.RGBAAt(x, y), want.RGBAAt(x, y))
				}
			}
		}
	}
}

// quadrantImage paints four distinct corners so a rendered orientation can be
// checked without comparing every pixel.
func quadrantImage(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			switch {
			case x < w/2 && y < h/2:
				img.Set(x, y, color.RGBA{R: 220, G: 30, B: 30, A: 255}) // top-left, red
			case x >= w/2 && y < h/2:
				img.Set(x, y, color.RGBA{R: 30, G: 200, B: 30, A: 255}) // top-right, green
			case x < w/2:
				img.Set(x, y, color.RGBA{R: 30, G: 30, B: 220, A: 255}) // bottom-left, blue
			default:
				img.Set(x, y, color.RGBA{R: 210, G: 200, B: 30, A: 255}) // bottom-right, yellow
			}
		}
	}
	return img
}

// TestRenderOrientationsMatchLegacy checks the whole render path — scale plus
// orientation — against the legacy view at the four display corners. The source
// is small enough that no downscale happens, so display pixels correspond 1:1
// with source pixels and the corner colours are exact up to JPEG noise.
func TestRenderOrientationsMatchLegacy(t *testing.T) {
	const w, h = 60, 40
	src := quadrantImage(w, h)
	for o := 1; o <= 8; o++ {
		cache := NewThumbCache(t.TempDir())
		path, _, ow, oh, err := cache.render(src, 0, 0, "corner", "thumbnail", strconv.Itoa(o))
		if err != nil {
			t.Fatalf("orientation %d: render: %v", o, err)
		}
		dw, dh := w, h
		if o >= 5 {
			dw, dh = h, w
		}
		if ow != dw || oh != dh {
			t.Fatalf("orientation %d: dims = %dx%d, want %dx%d", o, ow, oh, dw, dh)
		}
		thumb := decodeJPEGFile(t, path)
		want := legacyRender(src, o)
		for _, p := range []image.Point{
			{X: 4, Y: 4},
			{X: dw - 5, Y: 4},
			{X: 4, Y: dh - 5},
			{X: dw - 5, Y: dh - 5},
		} {
			wr, wg, wb := rgbAt(want, p.X, p.Y)
			gr, gg, gb := rgbAt(thumb, p.X, p.Y)
			if !near(wr, gr) || !near(wg, gg) || !near(wb, gb) {
				t.Fatalf("orientation %d: pixel %v = (%d,%d,%d), want (%d,%d,%d)",
					o, p, gr, gg, gb, wr, wg, wb)
			}
		}
	}
}

// TestRenderScaledOrientationsMatchLegacy: the same corner check where the
// render also downscales, which is where a scale-then-rotate pipeline would
// break if the pre-orientation target were the wrong way round.
func TestRenderScaledOrientationsMatchLegacy(t *testing.T) {
	const w, h = 400, 300
	src := quadrantImage(w, h)
	for o := 1; o <= 8; o++ {
		cache := NewThumbCache(t.TempDir())
		path, _, ow, oh, err := cache.render(src, 0, 0, "scaled", "thumbnail", strconv.Itoa(o))
		if err != nil {
			t.Fatalf("orientation %d: render: %v", o, err)
		}
		dw, dh := w, h
		if o >= 5 {
			dw, dh = h, w
		}
		tw, th := fitWithin(dw, dh, thumbSizeThumbnail)
		if ow != dw || oh != dh {
			t.Fatalf("orientation %d: original dims = %dx%d, want %dx%d", o, ow, oh, dw, dh)
		}
		thumb := decodeJPEGFile(t, path)
		if b := thumb.Bounds(); b.Dx() != tw || b.Dy() != th {
			t.Fatalf("orientation %d: thumb = %dx%d, want %dx%d", o, b.Dx(), b.Dy(), tw, th)
		}
		want := legacyRender(src, o)
		for _, p := range []image.Point{
			{X: 6, Y: 6},
			{X: tw - 7, Y: 6},
			{X: 6, Y: th - 7},
			{X: tw - 7, Y: th - 7},
		} {
			fx := p.X * want.Bounds().Dx() / tw
			fy := p.Y * want.Bounds().Dy() / th
			wr, wg, wb := rgbAt(want, fx, fy)
			gr, gg, gb := rgbAt(thumb, p.X, p.Y)
			if !near(wr, gr) || !near(wg, gg) || !near(wb, gb) {
				t.Fatalf("orientation %d: pixel %v = (%d,%d,%d), want (%d,%d,%d)",
					o, p, gr, gg, gb, wr, wg, wb)
			}
		}
	}
}

// TestRenderVideoPlaceholderIsMemoized: the card is drawn and encoded once per
// size and every caller gets its own copy, so a grid of unreadable videos does
// not pay 4.6MiB and a JPEG encode per tile.
func TestRenderVideoPlaceholderIsMemoized(t *testing.T) {
	first, err := RenderVideoPlaceholder("preview")
	if err != nil {
		t.Fatalf("RenderVideoPlaceholder: %v", err)
	}
	second, err := RenderVideoPlaceholder("preview")
	if err != nil {
		t.Fatalf("RenderVideoPlaceholder: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("repeated calls returned different bytes")
	}
	img, err := jpeg.Decode(bytes.NewReader(second))
	if err != nil {
		t.Fatalf("jpeg: %v", err)
	}
	if b := img.Bounds(); b.Dx() != thumbSizePreview || b.Dy() != thumbSizePreview*9/16 {
		t.Fatalf("preview placeholder = %dx%d, want %dx%d",
			b.Dx(), b.Dy(), thumbSizePreview, thumbSizePreview*9/16)
	}

	// A caller that scribbles on its copy must not corrupt the memo.
	first[0] ^= 0xFF
	third, err := RenderVideoPlaceholder("preview")
	if err != nil {
		t.Fatalf("RenderVideoPlaceholder: %v", err)
	}
	if !bytes.Equal(third, second) {
		t.Fatal("a mutated copy leaked back into the memo")
	}

	// The render is a 1440x810 buffer plus a JPEG encode; a memoised call is a
	// slice copy, so a handful of small allocations at most.
	allocs := testing.AllocsPerRun(10, func() {
		if _, err := RenderVideoPlaceholder("preview"); err != nil {
			t.Fatalf("RenderVideoPlaceholder: %v", err)
		}
	})
	if allocs > 3 {
		t.Fatalf("memoised placeholder allocated %.1f objects per call, want at most 3", allocs)
	}

	// The grid size is a separate output and still renders at its own size.
	grid, err := RenderVideoPlaceholder("thumbnail")
	if err != nil {
		t.Fatalf("RenderVideoPlaceholder thumbnail: %v", err)
	}
	if bytes.Equal(grid, second) {
		t.Fatal("thumbnail and preview placeholders are the same JPEG")
	}
	gridImg, err := jpeg.Decode(bytes.NewReader(grid))
	if err != nil {
		t.Fatalf("jpeg: %v", err)
	}
	if b := gridImg.Bounds(); b.Dx() != thumbSizeThumbnail || b.Dy() != thumbSizeThumbnail*9/16 {
		t.Fatalf("thumbnail placeholder = %dx%d, want %dx%d",
			b.Dx(), b.Dy(), thumbSizeThumbnail, thumbSizeThumbnail*9/16)
	}

	// The first render happens under a sync.Once, so concurrent callers must all
	// get the same usable card. Run with -race to make this meaningful.
	var wg sync.WaitGroup
	bodies := make([][]byte, 8)
	for i := range bodies {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body, err := RenderVideoPlaceholder("preview")
			if err != nil {
				t.Errorf("concurrent RenderVideoPlaceholder: %v", err)
				return
			}
			bodies[i] = body
		}(i)
	}
	wg.Wait()
	for i, body := range bodies {
		if !bytes.Equal(body, second) {
			t.Fatalf("concurrent caller %d got different bytes", i)
		}
	}
}

// decodeJPEGFile decodes a cached variant from disk.
func decodeJPEGFile(t *testing.T, path string) image.Image {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer f.Close()
	img, err := jpeg.Decode(f)
	if err != nil {
		t.Fatalf("decode %s: %v", path, err)
	}
	return img
}

// TestScaleOrientedMatchesLegacyPipeline compares whole renders against the
// pipeline the old renderer ran: one ApproxBiLinear pass over the oriented view.
// ApproxBiLinear is separable and position-invariant, so resampling in the source
// orientation and then permuting must reproduce that pass exactly, which is why
// this asserts equality rather than a tolerance. The gradient is asymmetric in
// both axes, so a transposed, mirrored or stretched result cannot slip through.
func TestScaleOrientedMatchesLegacyPipeline(t *testing.T) {
	const w, h = 400, 300
	src := gradientImage(w, h)
	for o := 1; o <= 8; o++ {
		dw, dh := w, h
		if o >= 5 {
			dw, dh = h, w
		}
		tw, th := fitWithin(dw, dh, thumbSizeThumbnail)
		want := legacyScaled(src, o, tw, th)
		got := scaleOriented(src, o, tw, th)

		if got.Bounds() != want.Bounds() {
			t.Fatalf("orientation %d: bounds = %v, want %v", o, got.Bounds(), want.Bounds())
		}
		for y := 0; y < th; y++ {
			for x := 0; x < tw; x++ {
				if g, w := got.RGBAAt(x, y), want.RGBAAt(x, y); g != w {
					t.Fatalf("orientation %d: pixel (%d,%d) = %v, want %v", o, x, y, g, w)
				}
			}
		}
	}
}

// legacyScaled is the pre-optimization render body: white background, one
// ApproxBiLinear pass over the oriented view.
func legacyScaled(img image.Image, o, tw, th int) *image.RGBA {
	src := &legacyOrientedImage{src: img, o: o}
	dst := image.NewRGBA(image.Rect(0, 0, tw, th))
	stddraw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, stddraw.Src)
	xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Over, nil)
	return dst
}

// benchmarkPortraitYCbCr is the shape a phone sends: a 4:2:0 JPEG decodes to
// *image.YCbCr, which is the source type with the biggest fast-path win.
func benchmarkPortraitYCbCr(w, h int) *image.YCbCr {
	img := image.NewYCbCr(image.Rect(0, 0, w, h), image.YCbCrSubsampleRatio420)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Y[img.YOffset(x, y)] = uint8((x*7 + y*3) % 256)
		}
	}
	for i := range img.Cb {
		img.Cb[i] = uint8(i % 251)
		img.Cr[i] = uint8((i * 3) % 241)
	}
	return img
}

// BenchmarkRenderPortraitThumbnail compares the old oriented-view scaling with
// scale-then-orient on a 2000×1500 portrait (EXIF orientation 6).
func BenchmarkRenderPortraitThumbnail(b *testing.B) {
	img := benchmarkPortraitYCbCr(2000, 1500)
	const o = 6
	dw, dh := img.Bounds().Dy(), img.Bounds().Dx() // orientation 6 transposes
	tw, th := fitWithin(dw, dh, thumbSizeThumbnail)

	b.Run("oriented-view", func(b *testing.B) {
		src := &legacyOrientedImage{src: img, o: o}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			dst := image.NewRGBA(image.Rect(0, 0, tw, th))
			stddraw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, stddraw.Src)
			xdraw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Over, nil)
		}
	})

	b.Run("scale-then-orient", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			scaleOriented(img, o, tw, th)
		}
	})
}

// BenchmarkRenderVideoPlaceholder measures a memoised call, which is the copy a
// caller receives.
func BenchmarkRenderVideoPlaceholder(b *testing.B) {
	if _, err := RenderVideoPlaceholder("thumbnail"); err != nil {
		b.Fatalf("warm: %v", err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := RenderVideoPlaceholder("thumbnail"); err != nil {
			b.Fatalf("RenderVideoPlaceholder: %v", err)
		}
	}
}

func near(a, b uint8) bool {
	d := int(a) - int(b)
	return d >= -48 && d <= 48
}
