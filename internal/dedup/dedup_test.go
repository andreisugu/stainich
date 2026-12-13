package dedup

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math/rand"
	"testing"
	"time"
)

// lowFreqImage renders a smooth pseudo-random picture: a coarse random field
// bilinearly upsampled to w x h. Low-frequency content is what makes a
// perceptual hash stable under resize and re-encoding, so every near-duplicate
// fixture here is built from one.
func lowFreqImage(w, h int, seed uint32) *image.RGBA {
	const cw, ch = 13, 10
	var field [ch][cw][3]byte
	rnd := rand.New(rand.NewSource(int64(seed)*2654435761 + 1))
	for y := 0; y < ch; y++ {
		for x := 0; x < cw; x++ {
			for c := 0; c < 3; c++ {
				field[y][x][c] = byte(30 + rnd.Intn(196))
			}
		}
	}
	// pos maps an output coordinate onto the coarse grid: the cell below it and
	// the fraction towards the next one.
	pos := func(i, size, cells int) (int, float64) {
		if size <= 1 {
			return 0, 0
		}
		at := float64(i) * float64(cells-1) / float64(size-1)
		lo := int(at)
		if lo > cells-2 {
			lo = cells - 2
		}
		return lo, at - float64(lo)
	}
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		y0, ty := pos(y, h, ch)
		y1 := y0 + 1
		for x := 0; x < w; x++ {
			x0, tx := pos(x, w, cw)
			x1 := x0 + 1
			for c := 0; c < 3; c++ {
				top := float64(field[y0][x0][c])*(1-tx) + float64(field[y0][x1][c])*tx
				bot := float64(field[y1][x0][c])*(1-tx) + float64(field[y1][x1][c])*tx
				img.Pix[y*img.Stride+x*4+c] = uint8(top*(1-ty) + bot*ty)
			}
			img.Pix[y*img.Stride+x*4+3] = 0xff
		}
	}
	return img
}

// boxResize averages source pixels into a w x h frame, the way a library's
// thumbnailer does, so the resized fixture differs from the original by the
// resampling alone.
func boxResize(src image.Image, w, h int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		sy0, sy1 := cellSpan(y, sh, h)
		for x := 0; x < w; x++ {
			sx0, sx1 := cellSpan(x, sw, w)
			var r, g, bl uint64
			for sy := sy0; sy < sy1; sy++ {
				for sx := sx0; sx < sx1; sx++ {
					cr, cg, cb, _ := src.At(b.Min.X+sx, b.Min.Y+sy).RGBA()
					r += uint64(cr >> 8)
					g += uint64(cg >> 8)
					bl += uint64(cb >> 8)
				}
			}
			n := uint64((sx1 - sx0) * (sy1 - sy0))
			out.SetRGBA(x, y, color.RGBA{uint8(r / n), uint8(g / n), uint8(bl / n), 0xff})
		}
	}
	return out
}

// jpegRoundTrip encodes and decodes the image, which is how most copies of a
// photo reach a library.
func jpegRoundTrip(t *testing.T, src image.Image, quality int) image.Image {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, src, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	decoded, err := jpeg.Decode(&buf)
	if err != nil {
		t.Fatalf("jpeg.Decode: %v", err)
	}
	return decoded
}

// brightnessShift brightens or darkens every pixel, clamping at the ends.
func brightnessShift(src image.Image, delta int) *image.RGBA {
	b := src.Bounds()
	out := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	clamp := func(v int) uint8 {
		if v < 0 {
			return 0
		}
		if v > 255 {
			return 255
		}
		return uint8(v)
	}
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			r, g, bl, _ := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
			out.SetRGBA(x, y, color.RGBA{
				clamp(int(r>>8) + delta),
				clamp(int(g>>8) + delta),
				clamp(int(bl>>8) + delta),
				0xff,
			})
		}
	}
	return out
}

// solidImage is a flat frame of one colour: the degenerate case a library is
// full of (blank scans, screenshots of a loading screen).
func solidImage(w, h int, c color.RGBA) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

// ycbcrImage converts any frame to the subsampled YCbCr layout a JPEG decoder
// produces, so the Y-plane fast path is exercised on known content.
func ycbcrImage(src image.Image) *image.YCbCr {
	b := src.Bounds()
	out := image.NewYCbCr(image.Rect(0, 0, b.Dx(), b.Dy()), image.YCbCrSubsampleRatio420)
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			r, g, bl, _ := src.At(b.Min.X+x, b.Min.Y+y).RGBA()
			yy, cb, cr := color.RGBToYCbCr(uint8(r>>8), uint8(g>>8), uint8(bl>>8))
			out.Y[out.YOffset(x, y)] = yy
			ci := out.COffset(x, y)
			out.Cb[ci] = cb
			out.Cr[ci] = cr
		}
	}
	return out
}

// wrapped hides the concrete image type, forcing DHash64 down its generic
// img.At path.
type wrapped struct {
	image.Image
}

// greyPlane reinterprets the picture as an image.Gray, the other fast path.
func greyPlane(src image.Image) *image.Gray {
	b := src.Bounds()
	out := image.NewGray(image.Rect(0, 0, b.Dx(), b.Dy()))
	for y := 0; y < b.Dy(); y++ {
		for x := 0; x < b.Dx(); x++ {
			out.Set(x, y, src.At(b.Min.X+x, b.Min.Y+y))
		}
	}
	return out
}

func TestDHash64RejectsDegenerateImages(t *testing.T) {
	var nilRGBA *image.RGBA
	cases := []struct {
		name string
		img  image.Image
	}{
		{"nil interface", nil},
		{"nil typed pointer", nilRGBA},
		{"empty", image.NewRGBA(image.Rect(0, 0, 0, 0))},
		{"single pixel", image.NewRGBA(image.Rect(0, 0, 1, 1))},
		{"one wide", image.NewRGBA(image.Rect(0, 0, 1, 40))},
		{"one tall", image.NewRGBA(image.Rect(0, 0, 40, 1))},
	}
	for _, tc := range cases {
		if h, ok := DHash64(tc.img); ok || h != 0 {
			t.Errorf("%s: DHash64 = (%#x, %v), want (0, false)", tc.name, h, ok)
		}
	}
}

func TestDHash64StableAcrossCopies(t *testing.T) {
	base := lowFreqImage(200, 150, 7)
	want, ok := DHash64(base)
	if !ok {
		t.Fatal("DHash64(base) = false")
	}
	cases := []struct {
		name string
		img  image.Image
	}{
		{"identical", base},
		{"resized 200x150 to 80x60", boxResize(base, 80, 60)},
		{"jpeg quality 70", jpegRoundTrip(t, base, 70)},
		{"brighter", brightnessShift(base, 25)},
		{"darker", brightnessShift(base, -25)},
		{"ycbcr plane", ycbcrImage(base)},
		{"gray plane", greyPlane(base)},
	}
	for _, tc := range cases {
		got, ok := DHash64(tc.img)
		if !ok {
			t.Errorf("%s: DHash64 = false", tc.name)
			continue
		}
		if d := Hamming(want, got); d > DefaultMaxHamming {
			t.Errorf("%s: Hamming = %d, want <= %d (want %#x, got %#x)", tc.name, d, DefaultMaxHamming, want, got)
		}
	}
}

func TestDHash64FastPathsMatchGenericPath(t *testing.T) {
	base := lowFreqImage(120, 90, 3)
	want, _ := DHash64(base)
	// The wrapper defeats the type switch, so this is the img.At fallback. The
	// two paths average the same pixels with different rounding, hence the
	// slack of one bit.
	if got, ok := DHash64(wrapped{base}); !ok {
		t.Fatal("DHash64(generic) = false")
	} else if d := Hamming(want, got); d > 1 {
		t.Errorf("generic path: Hamming = %d (want %#x, got %#x), want <= 1", d, want, got)
	}
	// A gray reinterpretation of the same frame is the third fast path.
	if got, ok := DHash64(greyPlane(base)); !ok {
		t.Fatal("DHash64(gray) = false")
	} else if d := Hamming(want, got); d > 1 {
		t.Errorf("gray path: Hamming = %d (want %#x, got %#x), want <= 1", d, want, got)
	}
}

func TestDHash64DifferentImagesDiffer(t *testing.T) {
	a := lowFreqImage(200, 150, 11)
	for _, seed := range []uint32{12, 13, 14, 99, 4207} {
		b := lowFreqImage(200, 150, seed)
		ha, _ := DHash64(a)
		hb, _ := DHash64(b)
		if d := Hamming(ha, hb); d <= 15 {
			t.Errorf("seed %d: Hamming = %d, want > 15 (%#x vs %#x)", seed, d, ha, hb)
		}
	}
	// A ramp and its inverse are maximally different, which is the strongest
	// statement the hash can make.
	ramp := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := 0; y < 64; y++ {
		for x := 0; x < 64; x++ {
			ramp.SetRGBA(x, y, color.RGBA{uint8(x * 4), 0, 0, 0xff})
		}
	}
	hr, _ := DHash64(ramp)
	hm, _ := DHash64(brightnessShift(ramp, 0))
	if hm != hr {
		t.Fatalf("rebuilt ramp hashes differently: %#x vs %#x", hr, hm)
	}
}

func TestBandsAndHamming(t *testing.T) {
	var h uint64 = 0x0123456789abcdef
	b0, b1, b2, b3 := Bands(h)
	if b0 != 0xcdef || b1 != 0x89ab || b2 != 0x4567 || b3 != 0x0123 {
		t.Fatalf("Bands = %#x %#x %#x %#x", b0, b1, b2, b3)
	}
	if got := Hamming(h, h); got != 0 {
		t.Errorf("Hamming(h, h) = %d, want 0", got)
	}
	if got := Hamming(0, ^uint64(0)); got != 64 {
		t.Errorf("Hamming(0, all ones) = %d, want 64", got)
	}
	// The pigeonhole property the search relies on: three flipped bits cannot
	// clear all four bands, so a shared band is a sound prefilter.
	perturbed := h ^ 0b111
	q0, q1, q2, q3 := Bands(perturbed)
	shared := 0
	for _, pair := range [][2]uint16{{b0, q0}, {b1, q1}, {b2, q2}, {b3, q3}} {
		if pair[0] == pair[1] {
			shared++
		}
	}
	if shared == 0 {
		t.Errorf("three flipped bits cleared every band: %#x vs %#x", h, perturbed)
	}
	if Hamming(h, perturbed) != 3 {
		t.Errorf("Hamming = %d, want 3", Hamming(h, perturbed))
	}
}

func TestIsDegenerateHash(t *testing.T) {
	black, _ := DHash64(solidImage(64, 64, color.RGBA{0, 0, 0, 0xff}))
	white, _ := DHash64(solidImage(64, 64, color.RGBA{255, 255, 255, 0xff}))
	for name, h := range map[string]uint64{"black": black, "white": white, "zero": 0, "all ones": ^uint64(0)} {
		if !IsDegenerateHash(h) {
			t.Errorf("%s frame: IsDegenerateHash(%#x) = false, want true", name, h)
		}
	}
	real, _ := DHash64(lowFreqImage(200, 150, 21))
	if IsDegenerateHash(real) {
		t.Errorf("real image: IsDegenerateHash(%#x) = true", real)
	}
	// The boundary: three set bits is a blank frame, four is a real frame.
	if !IsDegenerateHash(0x07) {
		t.Error("hash with three set bits is not degenerate")
	}
	if IsDegenerateHash(0x0f) {
		t.Error("hash with four set bits is degenerate")
	}
}

// TestFindDHashPairsFindsScatteredBits pins the recall guarantee at the default
// threshold: six differing bits spread so that every 16-bit band differs. No
// band is shared, so the pair is only found because the search probes each band's
// one-bit neighbours.
func TestFindDHashPairsFindsScatteredBits(t *testing.T) {
	base := uint64(0xaaaaaaaaaaaaaaaa) // 32 set bits: not degenerate
	scattered := base
	for _, bit := range []uint{0, 5, 17, 34, 40, 50} {
		scattered ^= 1 << bit
	}
	if d := Hamming(base, scattered); d != DefaultMaxHamming {
		t.Fatalf("fixture Hamming = %d, want %d", d, DefaultMaxHamming)
	}
	pb0, pb1, pb2, pb3 := Bands(base)
	qb0, qb1, qb2, qb3 := Bands(scattered)
	for i, shared := range []bool{pb0 == qb0, pb1 == qb1, pb2 == qb2, pb3 == qb3} {
		if shared {
			t.Fatalf("band %d is shared, so the fixture does not exercise the neighbour probe", i)
		}
	}
	entries := []HashEntry{{ID: "a", Hash: base}, {ID: "b", Hash: scattered}}
	if got := FindDHashPairs(entries, DefaultMaxHamming); len(got) != 1 || got[0] != [2]string{"a", "b"} {
		t.Fatalf("pairs = %v, want [[a b]]", got)
	}
	// The same catalogue below the threshold must stay empty: the probes widen
	// the candidate set, the Hamming check still decides.
	if got := FindDHashPairs(entries, 3); len(got) != 0 {
		t.Fatalf("pairs at maxHamming 3 = %v, want none", got)
	}
}

func TestFindDHashPairsSkipsBlankFrames(t *testing.T) {
	entries := make([]HashEntry, 0, 120)
	for i := 0; i < 60; i++ {
		h, _ := DHash64(solidImage(32, 32, color.RGBA{0, 0, 0, 0xff}))
		entries = append(entries, HashEntry{ID: fmt.Sprintf("black-%02d", i), Hash: h})
		h, _ = DHash64(solidImage(32, 32, color.RGBA{255, 255, 255, 0xff}))
		entries = append(entries, HashEntry{ID: fmt.Sprintf("white-%02d", i), Hash: h})
	}
	if pairs := FindDHashPairs(entries, DefaultMaxHamming); len(pairs) != 0 {
		t.Fatalf("FindDHashPairs grouped %d blank pairs: %v", len(pairs), pairs[:min(5, len(pairs))])
	}
}

func TestFindDHashPairsPlantedDuplicates(t *testing.T) {
	const (
		planted = 20
		fillers = 480
	)
	entries := make([]HashEntry, 0, planted*2+fillers)
	want := make(map[[2]string]bool, planted)
	for k := 0; k < planted; k++ {
		base := lowFreqImage(200, 150, uint32(k+1)*7919)
		var variant image.Image
		switch k % 3 {
		case 0:
			variant = boxResize(base, 80, 60)
		case 1:
			variant = jpegRoundTrip(t, base, 70)
		default:
			variant = brightnessShift(boxResize(base, 120, 90), 18)
		}
		idA := fmt.Sprintf("dup-a-%02d", k)
		idB := fmt.Sprintf("dup-b-%02d", k)
		ha, ok := DHash64(base)
		if !ok {
			t.Fatalf("planted %d: base hashed as degenerate", k)
		}
		hb, ok := DHash64(variant)
		if !ok {
			t.Fatalf("planted %d: variant hashed as degenerate", k)
		}
		if d := Hamming(ha, hb); d > DefaultMaxHamming {
			t.Fatalf("planted %d: variant Hamming = %d, want <= %d", k, d, DefaultMaxHamming)
		}
		entries = append(entries, HashEntry{ID: idA, Hash: ha}, HashEntry{ID: idB, Hash: hb})
		want[[2]string{idA, idB}] = true
	}
	for i := 0; i < fillers; i++ {
		h, ok := DHash64(lowFreqImage(64, 48, uint32(1000+i)))
		if !ok {
			t.Fatalf("filler %d hashed as degenerate", i)
		}
		entries = append(entries, HashEntry{ID: fmt.Sprintf("fill-%03d", i), Hash: h})
	}
	got := FindDHashPairs(entries, DefaultMaxHamming)
	if len(got) != planted {
		t.Errorf("FindDHashPairs returned %d pairs, want %d", len(got), planted)
	}
	for _, p := range got {
		if !want[p] {
			t.Errorf("false positive pair %v", p)
		}
	}
	// Every planted pair must be present, not merely a lucky subset.
	seen := make(map[[2]string]bool, len(got))
	for _, p := range got {
		seen[p] = true
	}
	for p := range want {
		if !seen[p] {
			t.Errorf("planted pair %v missing", p)
		}
	}
	// A second run over the same catalogue must produce the same order.
	again := FindDHashPairs(entries, DefaultMaxHamming)
	if len(again) != len(got) {
		t.Fatalf("second run returned %d pairs, want %d", len(again), len(got))
	}
	for i := range got {
		if got[i] != again[i] {
			t.Fatalf("pair %d differs between runs: %v vs %v", i, got[i], again[i])
		}
	}
}

// quantize scales a float vector so its largest component is 127, which is what
// the int8 CLIP storage does.
func quantize(v []float64) []int8 {
	peak := 0.0
	for _, f := range v {
		if f < 0 {
			f = -f
		}
		if f > peak {
			peak = f
		}
	}
	out := make([]int8, len(v))
	if peak == 0 {
		return out
	}
	for i, f := range v {
		out[i] = int8(f / peak * 127)
	}
	return out
}

func TestFindBucketCLIPPairs(t *testing.T) {
	const dims = 32
	sparse := func(vals ...float64) []float64 {
		v := make([]float64, dims)
		copy(v, vals)
		return v
	}
	// a and a-near differ in one component, at a cosine of about 0.99.
	// far sits at about 0.80, orth is orthogonal, opposite is the mirror image.
	a := quantize(sparse(1, 0.5))
	near := quantize(sparse(1, 0.7))
	far := quantize(sparse(0.5, 1))
	orth := quantize(sparse(0, 0, 1))
	opposite := quantize(sparse(-1, -0.5))
	ids := []string{"a", "near", "far", "orth", "opposite"}
	vecs := make([]int8, 0, len(ids)*dims)
	for _, v := range [][]int8{a, near, far, orth, opposite} {
		vecs = append(vecs, v...)
	}
	got := FindBucketCLIPPairs(ids, vecs, dims, 0.97)
	if len(got) != 1 || got[0] != [2]string{"a", "near"} {
		t.Fatalf("pairs = %v, want [[a near]]", got)
	}
	// Lowering the threshold admits the 0.80 pair but never the orthogonal one.
	loose := FindBucketCLIPPairs(ids, vecs, dims, 0.5)
	found := make(map[[2]string]bool, len(loose))
	for _, p := range loose {
		found[p] = true
	}
	if !found[[2]string{"a", "far"}] && !found[[2]string{"near", "far"}] {
		t.Errorf("0.5 threshold missed the 0.80 pair: %v", loose)
	}
	if found[[2]string{"a", "orth"}] || found[[2]string{"near", "orth"}] || found[[2]string{"far", "orth"}] {
		t.Errorf("orthogonal pair matched at 0.5: %v", loose)
	}
	if found[[2]string{"a", "opposite"}] {
		t.Errorf("opposite pair matched at 0.5: %v", loose)
	}
}

func TestFindBucketCLIPPairsGuards(t *testing.T) {
	if got := FindBucketCLIPPairs(nil, nil, 8, 0.9); len(got) != 0 {
		t.Errorf("no ids: %v", got)
	}
	if got := FindBucketCLIPPairs([]string{"only"}, []int8{1, 2, 3, 4, 5, 6, 7, 8}, 8, 0.9); len(got) != 0 {
		t.Errorf("single member: %v", got)
	}
	// A vecs slice that does not match ids*dims is a caller bug, and no prefix
	// of it may be scanned.
	if got := FindBucketCLIPPairs([]string{"a", "b"}, make([]int8, 3*dims8-1), dims8, 0.9); len(got) != 0 {
		t.Errorf("mis-sized vecs: %v", got)
	}
	if got := FindBucketCLIPPairs([]string{"a", "b"}, make([]int8, 2*dims8), 0, 0.9); len(got) != 0 {
		t.Errorf("zero dims: %v", got)
	}
	// Duplicate embeddings at every slot: every pair matches at 1.0.
	dup := make([]int8, 4*dims8)
	for i := range dup {
		dup[i] = int8(60 + i%5)
	}
	if got := FindBucketCLIPPairs([]string{"a", "b", "c", "d"}, dup, dims8, 0.99); len(got) != 6 {
		t.Errorf("identical vectors gave %d pairs, want 6: %v", len(got), got)
	}
}

const dims8 = 16

func TestClusterPairsMergesTransitiveChains(t *testing.T) {
	pairs := [][2]string{
		{"c", "a"},
		{"b", "c"}, // chain a-b-c
		{"e", "d"},
		{"f", "f"}, // self pair collapses to a singleton and is dropped
		{"h", "g"},
		{"g", "i"},
	}
	groups := ClusterPairs(pairs)
	want := [][]string{
		{"a", "b", "c"},
		{"d", "e"},
		{"g", "h", "i"},
	}
	if len(groups) != len(want) {
		t.Fatalf("groups = %v, want %v", groups, want)
	}
	for i := range want {
		if len(groups[i]) != len(want[i]) {
			t.Fatalf("group %d = %v, want %v", i, groups[i], want[i])
		}
		for j := range want[i] {
			if groups[i][j] != want[i][j] {
				t.Fatalf("group %d = %v, want %v", i, groups[i], want[i])
			}
		}
	}
	if got := ClusterPairs(nil); got != nil {
		t.Errorf("ClusterPairs(nil) = %v, want nil", got)
	}
	// The grouping must not depend on the order pairs arrive in.
	shuffled := make([][2]string, len(pairs))
	copy(shuffled, pairs)
	rnd := rand.New(rand.NewSource(1))
	rnd.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
	again := ClusterPairs(shuffled)
	if fmt.Sprint(again) != fmt.Sprint(groups) {
		t.Errorf("grouping is order dependent: %v vs %v", again, groups)
	}
}

func TestSuggestKeep(t *testing.T) {
	early := time.Date(2021, 3, 4, 10, 0, 0, 0, time.UTC)
	late := early.Add(48 * time.Hour)
	cases := []struct {
		name   string
		group  []AssetMeta
		expect string
	}{
		{
			name: "empty group",
		},
		{
			name:   "single candidate",
			group:  []AssetMeta{{ID: "only", Width: 10, Height: 10}},
			expect: "only",
		},
		{
			name: "higher resolution wins",
			group: []AssetMeta{
				{ID: "small", Width: 800, Height: 600, SizeBytes: 900_000, FileCreatedAt: early},
				{ID: "big", Width: 4032, Height: 3024, SizeBytes: 200_000, FileCreatedAt: late},
			},
			expect: "big",
		},
		{
			name: "resolution beats file size",
			group: []AssetMeta{
				{ID: "hd-fat", Width: 1920, Height: 1080, SizeBytes: 8_000_000},
				{ID: "4k-thin", Width: 3840, Height: 2160, SizeBytes: 1_000_000},
			},
			expect: "4k-thin",
		},
		{
			name: "same resolution, larger file wins",
			group: []AssetMeta{
				{ID: "recompressed", Width: 1920, Height: 1080, SizeBytes: 400_000, FileCreatedAt: early},
				{ID: "original", Width: 1920, Height: 1080, SizeBytes: 2_400_000, FileCreatedAt: late},
			},
			expect: "original",
		},
		{
			name: "same size, earliest capture wins",
			group: []AssetMeta{
				{ID: "copy", Width: 1920, Height: 1080, SizeBytes: 2_400_000, FileCreatedAt: late},
				{ID: "capture", Width: 1920, Height: 1080, SizeBytes: 2_400_000, FileCreatedAt: early},
			},
			expect: "capture",
		},
		{
			name: "full tie breaks on id",
			group: []AssetMeta{
				{ID: "b", Width: 1920, Height: 1080, SizeBytes: 100, FileCreatedAt: early},
				{ID: "a", Width: 1920, Height: 1080, SizeBytes: 100, FileCreatedAt: early},
			},
			expect: "a",
		},
		{
			name: "order of the group does not matter",
			group: []AssetMeta{
				{ID: "a", Width: 100, Height: 100},
				{ID: "c", Width: 400, Height: 400},
				{ID: "b", Width: 200, Height: 200},
			},
			expect: "c",
		},
	}
	for _, tc := range cases {
		if got := SuggestKeep(tc.group); got != tc.expect {
			t.Errorf("%s: SuggestKeep = %q, want %q", tc.name, got, tc.expect)
		}
	}
}

func TestDHash64AllocatesNothing(t *testing.T) {
	rgba := lowFreqImage(250, 250, 5)
	ycbcr := ycbcrImage(rgba)
	gray := greyPlane(rgba)
	for _, tc := range []struct {
		name string
		img  image.Image
	}{{"RGBA", rgba}, {"YCbCr", ycbcr}, {"Gray", gray}} {
		if allocs := testing.AllocsPerRun(50, func() { DHash64(tc.img) }); allocs != 0 {
			t.Errorf("%s: DHash64 allocates %v per call, want 0", tc.name, allocs)
		}
	}
}

func BenchmarkDHash64(b *testing.B) {
	rgba := lowFreqImage(250, 250, 11)
	ycbcr := ycbcrImage(rgba)
	gray := greyPlane(rgba)
	runs := []struct {
		name string
		img  image.Image
	}{
		{"RGBA_250x250", rgba},
		{"YCbCr_250x250", ycbcr},
		{"Gray_250x250", gray},
		{"RGBA_80x60", boxResize(rgba, 80, 60)},
	}
	for _, run := range runs {
		b.Run(run.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(run.img.Bounds().Dx() * run.img.Bounds().Dy()))
			var sink uint64
			for i := 0; i < b.N; i++ {
				sink, _ = DHash64(run.img)
			}
			benchSink = sink
		})
	}
}

func BenchmarkFindDHashPairs(b *testing.B) {
	entries := make([]HashEntry, 0, 4000)
	for i := 0; i < 4000; i++ {
		h, _ := DHash64(lowFreqImage(32, 24, uint32(i)))
		entries = append(entries, HashEntry{ID: fmt.Sprintf("asset-%04d", i), Hash: h})
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchSink = uint64(len(FindDHashPairs(entries, DefaultMaxHamming)))
	}
}

func BenchmarkFindBucketCLIPPairs(b *testing.B) {
	const dims = 512
	const n = 256
	vecs := make([]int8, n*dims)
	rnd := rand.New(rand.NewSource(9))
	for i := range vecs {
		vecs[i] = int8(rnd.Intn(255) - 127)
	}
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("asset-%03d", i)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		benchSink = uint64(len(FindBucketCLIPPairs(ids, vecs, dims, 0.97)))
	}
}

// benchSink keeps the measured result alive so the compiler cannot drop the
// work being benchmarked.
var benchSink uint64
