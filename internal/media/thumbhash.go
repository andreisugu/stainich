package media

import (
	"encoding/base64"
	"image"
	"image/color"
	"math"
)

// ThumbHash is Evan Wallace's compact placeholder format. The encoder below is
// a bit-exact pure-Go port of evanw/thumbhash (rgbaToThumbHash): the image is
// downsampled to at most 100x100, converted to LPQA (luminance, yellow-blue,
// red-green, alpha), DCT-encoded into DC + 4-bit nibble-packed AC terms.
//
// Header layout (5 bytes, or 6 bytes when hasAlpha is set):
//
//	header24: l_dc(6) | p_dc(6)<<6 | q_dc(6)<<12 | l_scale(5)<<18 | hasAlpha<<23
//	header16: short_l(3) | p_scale(6)<<3 | q_scale(6)<<9 | isLandscape<<15
//	byte[5] (if hasAlpha): a_dc(4) | a_scale(4)<<4
//	ac bytes: 4-bit nibbles (2 per byte, low nibble first) for l, p, q[, a]
const (
	thumbHashGridSize = 100
)

// EncodeThumbHash returns the binary ThumbHash of img (nil for empty images).
func EncodeThumbHash(img image.Image) []byte {
	if img == nil {
		return nil
	}
	b := img.Bounds()
	iw, ih := b.Dx(), b.Dy()
	if iw <= 0 || ih <= 0 {
		return nil
	}
	w, h := iw, ih
	if w > thumbHashGridSize || h > thumbHashGridSize {
		if w >= h {
			h = maxInt(1, int(math.Round(float64(thumbHashGridSize)*float64(ih)/float64(iw))))
			w = thumbHashGridSize
		} else {
			w = maxInt(1, int(math.Round(float64(thumbHashGridSize)*float64(iw)/float64(ih))))
			h = thumbHashGridSize
		}
	}
	rgba := make([]byte, w*h*4)
	for y := 0; y < h; y++ {
		sy := b.Min.Y + y*ih/h
		for x := 0; x < w; x++ {
			sx := b.Min.X + x*iw/w
			c := color.NRGBAModel.Convert(img.At(sx, sy)).(color.NRGBA)
			i := (y*w + x) * 4
			rgba[i] = c.R
			rgba[i+1] = c.G
			rgba[i+2] = c.B
			rgba[i+3] = c.A
		}
	}
	return encodeThumbHashRGBA(w, h, rgba)
}

// EncodeThumbHashBase64 returns the standard base64 form stored in the DB.
func EncodeThumbHashBase64(img image.Image) string {
	raw := EncodeThumbHash(img)
	if len(raw) == 0 {
		return ""
	}
	return base64.StdEncoding.EncodeToString(raw)
}

type hashChannel struct {
	dc    float64
	ac    []float64
	scale float64
}

func encodeThumbHashRGBA(w, h int, rgba []byte) []byte {
	if w <= 0 || h <= 0 || len(rgba) < w*h*4 {
		return nil
	}
	n := w * h
	var avgR, avgG, avgB, avgA float64
	for i, j := 0, 0; i < n; i, j = i+1, j+4 {
		alpha := float64(rgba[j+3]) / 255
		avgR += alpha / 255 * float64(rgba[j])
		avgG += alpha / 255 * float64(rgba[j+1])
		avgB += alpha / 255 * float64(rgba[j+2])
		avgA += alpha
	}
	if avgA > 0 {
		avgR /= avgA
		avgG /= avgA
		avgB /= avgA
	}
	hasAlpha := avgA < float64(n)
	lLimit := 7
	if hasAlpha {
		lLimit = 5
	}
	longSide := w
	if h > longSide {
		longSide = h
	}
	lx := int(math.Max(1, math.Round(float64(lLimit)*float64(w)/float64(longSide))))
	ly := int(math.Max(1, math.Round(float64(lLimit)*float64(h)/float64(longSide))))

	l := make([]float64, n)
	p := make([]float64, n)
	q := make([]float64, n)
	a := make([]float64, n)
	for i, j := 0, 0; i < n; i, j = i+1, j+4 {
		alpha := float64(rgba[j+3]) / 255
		r := avgR*(1-alpha) + alpha/255*float64(rgba[j])
		g := avgG*(1-alpha) + alpha/255*float64(rgba[j+1])
		b := avgB*(1-alpha) + alpha/255*float64(rgba[j+2])
		l[i] = (r + g + b) / 3
		p[i] = (r+g)/2 - b
		q[i] = r - g
		a[i] = alpha
	}

	lch := encodeChannel(l, w, h, maxInt(3, lx), maxInt(3, ly))
	pch := encodeChannel(p, w, h, 3, 3)
	qch := encodeChannel(q, w, h, 3, 3)
	ach := hashChannel{}
	if hasAlpha {
		ach = encodeChannel(a, w, h, 5, 5)
	}

	isLandscape := w > h
	var hasAlphaBit, landscapeBit int
	if hasAlpha {
		hasAlphaBit = 1
	}
	if isLandscape {
		landscapeBit = 1
	}
	shortDim := lx
	if isLandscape {
		shortDim = ly
	}
	header24 := quantize(63*lch.dc, 63) |
		quantize(31.5+31.5*pch.dc, 63)<<6 |
		quantize(31.5+31.5*qch.dc, 63)<<12 |
		quantize(31*lch.scale, 31)<<18 |
		hasAlphaBit<<23
	header16 := (shortDim & 7) |
		quantize(63*pch.scale, 63)<<3 |
		quantize(63*qch.scale, 63)<<9 |
		landscapeBit<<15

	acStart := 5
	acLists := [][]float64{lch.ac, pch.ac, qch.ac}
	if hasAlpha {
		acStart = 6
		acLists = append(acLists, ach.ac)
	}
	totalAC := 0
	for _, list := range acLists {
		totalAC += len(list)
	}
	out := make([]byte, acStart+(totalAC+1)/2)
	out[0] = byte(header24)
	out[1] = byte(header24 >> 8)
	out[2] = byte(header24 >> 16)
	out[3] = byte(header16)
	out[4] = byte(header16 >> 8)
	if hasAlpha {
		out[5] = byte(quantize(15*ach.dc, 15) | (quantize(15*ach.scale, 15) << 4))
	}
	acIndex := 0
	for _, list := range acLists {
		for _, f := range list {
			out[acStart+(acIndex>>1)] |= byte(quantize(15*f, 15) << ((acIndex & 1) << 2))
			acIndex++
		}
	}
	return out
}

// encodeChannel DCT-encodes channel into triangular nx*ny terms, matching
// evanw/thumbhash's encodeChannel bit-for-bit.
func encodeChannel(ch []float64, w, h, nx, ny int) hashChannel {
	var out hashChannel
	fx := make([]float64, w)
	fy := make([]float64, h)
	for cy := 0; cy < ny; cy++ {
		for cx := 0; cx*ny < nx*(ny-cy); cx++ {
			for x := 0; x < w; x++ {
				fx[x] = math.Cos(math.Pi / float64(w) * float64(cx) * (float64(x) + 0.5))
			}
			for y := 0; y < h; y++ {
				fy[y] = math.Cos(math.Pi / float64(h) * float64(cy) * (float64(y) + 0.5))
			}
			var f float64
			for y := 0; y < h; y++ {
				row := y * w
				fyy := fy[y]
				for x := 0; x < w; x++ {
					f += ch[row+x] * fx[x] * fyy
				}
			}
			f /= float64(w * h)
			if cx > 0 || cy > 0 {
				out.ac = append(out.ac, f)
				if abs := math.Abs(f); abs > out.scale {
					out.scale = abs
				}
			} else {
				out.dc = f
			}
		}
	}
	if out.scale > 0 {
		for i := range out.ac {
			out.ac[i] = clamp01(0.5 + 0.5/out.scale*out.ac[i])
		}
	}
	return out
}

func quantize(v float64, max int) int {
	q := int(math.Round(v))
	if q < 0 {
		return 0
	}
	if q > max {
		return max
	}
	return q
}

func clamp01(v float64) float64 {
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
