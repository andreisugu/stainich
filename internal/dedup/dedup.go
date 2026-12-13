// Package dedup finds near-duplicate photos. It is deliberately standalone:
// standard library only, no database, no photo decoding beyond image.Image, so
// the matching rules can be tested and benchmarked on their own and reused by
// the importer, the API and the CLI without dragging any of them in.
//
// There are three independent screens, cheap to expensive:
//
//   - DHash64, a 64-bit perceptual difference hash of the whole frame. It is
//     invariant to scale, to JPEG re-encoding and, to a point, to brightness,
//     so the same photo saved twice from the same library collapses onto one
//     hash. FindDHashPairs turns a catalogue of those hashes into candidate
//     pairs in one pass over multi-index-hashing bands.
//   - FindBucketCLIPPairs, a cosine screen inside one k-means bucket, for the
//     pairs a dHash cannot see: a re-crop, a screenshot of a photo, or the same
//     scene rendered at a different exposure.
//   - ClusterPairs, which turns whichever pairs the screens produced into
//     connected components, because near-duplication is transitive inside a
//     group even though the distance measure is not.
//
// Nothing here decides what to delete. SuggestKeep ranks a group so a caller can
// propose the copy worth keeping, and the decision stays with the user.
package dedup

import (
	"image"
	"math/bits"
	"sort"
	"time"
)

const (
	// hashCellsX and hashCellsY are the difference-hash grid: 9 columns and 8
	// rows of luminance cells yield one comparison per row, so 64 bits.
	hashCellsX = 9
	hashCellsY = 8

	// DefaultMaxHamming is the distance under which two dHashes are treated as
	// the same picture. Six is the measured sweet spot: a resized, recompressed
	// or messaging-app copy of a photo lands within it, while unrelated images
	// normally differ by more than twenty bits.
	DefaultMaxHamming = 6

	// minHashBits and maxHashBits bound the popcount of a meaningful hash. A
	// near-blank frame, black or white, hashes to all zeros or all ones; those
	// hashes are within a few bits of every other blank frame, so they must be
	// kept out of the pair search or one flat colour would collapse the whole
	// library into a single group.
	minHashBits = 4
	maxHashBits = 60

	// maxBucketScan bounds the quadratic screen inside one CLIP bucket. A bucket
	// this large means the clustering degenerated; scanning it pairwise would
	// cost more than the import it is trying to help.
	maxBucketScan = 1024

	// unitNormSquared is the squared length of a fully saturating int8 vector,
	// 127*127. It is what turns a cosine threshold into a fast dot-product
	// bound for the vectors the quantiser actually stores.
	unitNormSquared = 127 * 127
)

// DHash64 returns the 64-bit perceptual difference hash of img, and false for a
// nil or degenerate (at most one pixel on a side) image, so a caller can store
// "no hash" instead of a value that would match every other blank frame.
//
// The whole frame is area-averaged into a 9x8 luminance grid and bit y*8+x is
// set when the cell at x is brighter than its right-hand neighbour. Averaging
// rather than sampling is what makes the hash survive a resize: every source
// pixel contributes to exactly one cell. The grid lives on the stack and the
// common pixel formats are read straight out of their plane, so hashing an
// image allocates nothing.
func DHash64(img image.Image) (uint64, bool) {
	switch v := img.(type) {
	case *image.YCbCr:
		if v == nil {
			return 0, false
		}
		w, h := v.Rect.Dx(), v.Rect.Dy()
		if w <= 1 || h <= 1 {
			return 0, false
		}
		// The Y plane is already luminance, and YOffset(Rect.Min) is zero, so
		// the plane can be walked from its start with local coordinates.
		return dhashGrayPlane(v.Y, v.YStride, w, h), true
	case *image.RGBA:
		if v == nil {
			return 0, false
		}
		w, h := v.Rect.Dx(), v.Rect.Dy()
		if w <= 1 || h <= 1 {
			return 0, false
		}
		return dhashRGBAPlane(v.Pix, v.Stride, w, h), true
	case *image.NRGBA:
		if v == nil {
			return 0, false
		}
		w, h := v.Rect.Dx(), v.Rect.Dy()
		if w <= 1 || h <= 1 {
			return 0, false
		}
		return dhashRGBAPlane(v.Pix, v.Stride, w, h), true
	case *image.Gray:
		if v == nil {
			return 0, false
		}
		w, h := v.Rect.Dx(), v.Rect.Dy()
		if w <= 1 || h <= 1 {
			return 0, false
		}
		return dhashGrayPlane(v.Pix, v.Stride, w, h), true
	}
	if img == nil {
		return 0, false
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 1 || h <= 1 {
		return 0, false
	}
	return dhashGeneric(img, b), true
}

// dhashGrayPlane hashes a one-byte-per-pixel plane, such as a YCbCr Y plane or
// an image.Gray.
func dhashGrayPlane(pix []byte, stride, w, h int) uint64 {
	var grid [hashCellsY][hashCellsX]float64
	for gy := 0; gy < hashCellsY; gy++ {
		y0, y1 := cellSpan(gy, h, hashCellsY)
		for gx := 0; gx < hashCellsX; gx++ {
			x0, x1 := cellSpan(gx, w, hashCellsX)
			var sum uint64
			for y := y0; y < y1; y++ {
				for _, v := range pix[y*stride+x0 : y*stride+x1] {
					sum += uint64(v)
				}
			}
			grid[gy][gx] = float64(sum) / float64((x1-x0)*(y1-y0))
		}
	}
	return hashFromGrid(&grid)
}

// dhashRGBAPlane hashes a four-byte-per-pixel plane: image.RGBA and
// image.NRGBA share the layout of the first three bytes, which is all the
// luminance needs. Only opaque images are worth hashing this way; over a
// transparent pixel the premultiplied bytes read as dark, which is also what
// the generic path produces for the same pixels.
func dhashRGBAPlane(pix []byte, stride, w, h int) uint64 {
	var grid [hashCellsY][hashCellsX]float64
	for gy := 0; gy < hashCellsY; gy++ {
		y0, y1 := cellSpan(gy, h, hashCellsY)
		for gx := 0; gx < hashCellsX; gx++ {
			x0, x1 := cellSpan(gx, w, hashCellsX)
			var sum uint64
			for y := y0; y < y1; y++ {
				row := pix[y*stride+x0*4 : y*stride+x1*4]
				for i := 0; i < len(row); i += 4 {
					// Rec. 601 luma, integer weights, scaled by 1000.
					sum += uint64(299*uint32(row[i]) + 587*uint32(row[i+1]) + 114*uint32(row[i+2]))
				}
			}
			grid[gy][gx] = float64(sum) / float64((x1-x0)*(y1-y0)*1000)
		}
	}
	return hashFromGrid(&grid)
}

// dhashGeneric is the fallback for every other image.Image: one At call per
// source pixel, into the same grid.
func dhashGeneric(img image.Image, b image.Rectangle) uint64 {
	w, h := b.Dx(), b.Dy()
	var grid [hashCellsY][hashCellsX]float64
	for gy := 0; gy < hashCellsY; gy++ {
		y0, y1 := cellSpan(gy, h, hashCellsY)
		for gx := 0; gx < hashCellsX; gx++ {
			x0, x1 := cellSpan(gx, w, hashCellsX)
			var sum uint64
			for y := y0; y < y1; y++ {
				for x := x0; x < x1; x++ {
					r, g, bl, _ := img.At(b.Min.X+x, b.Min.Y+y).RGBA()
					sum += uint64((299*uint64(r) + 587*uint64(g) + 114*uint64(bl)) / 1000)
				}
			}
			grid[gy][gx] = float64(sum) / float64((x1-x0)*(y1-y0))
		}
	}
	return hashFromGrid(&grid)
}

// cellSpan returns the half-open source-pixel range [lo, hi) of cell i in a
// grid of n cells spanning size pixels. Cells stay inside the image and never
// come out empty, even when the image is narrower than the grid.
func cellSpan(i, size, n int) (int, int) {
	lo := i * size / n
	hi := (i + 1) * size / n
	if hi <= lo {
		hi = lo + 1
	}
	if hi > size {
		hi = size
	}
	return lo, hi
}

// hashFromGrid turns the 8x9 luminance grid into bits: bit y*8+x is set when
// cell x is brighter than cell x+1.
func hashFromGrid(grid *[hashCellsY][hashCellsX]float64) uint64 {
	var h uint64
	for y := 0; y < hashCellsY; y++ {
		for x := 0; x < hashCellsX-1; x++ {
			if grid[y][x] > grid[y][x+1] {
				h |= 1 << uint(y*hashCellsY+x)
			}
		}
	}
	return h
}

// Bands splits a hash into the four 16-bit bands the multi-index search buckets
// on, low band first. Two hashes within three bits of each other must share at
// least one band, which is the pigeonhole guarantee that lets FindDHashPairs
// skip almost every comparison.
func Bands(h uint64) (b0, b1, b2, b3 uint16) {
	return uint16(h), uint16(h >> 16), uint16(h >> 32), uint16(h >> 48)
}

// Hamming returns the number of differing bits between two hashes.
func Hamming(a, b uint64) int {
	return bits.OnesCount64(a ^ b)
}

// IsDegenerateHash reports whether a hash carries too little information to
// compare. Flat frames, and the frames that are a single soft gradient, collapse
// onto hashes that are within a few bits of every other flat frame; matching
// them would group thousands of unrelated screenshots, so they are dropped from
// the pair search instead.
func IsDegenerateHash(h uint64) bool {
	n := bits.OnesCount64(h)
	return n < minHashBits || n > maxHashBits
}

// HashEntry is one asset's perceptual hash, ready for FindDHashPairs.
type HashEntry struct {
	ID   string
	Hash uint64
}

// FindDHashPairs returns the pairs of entries whose hashes are within maxHamming
// bits of each other. Degenerate hashes are skipped, and the result is sorted so
// repeated runs over the same catalogue produce the same order.
//
// The search is multi-index hashing: each entry is filed under the four 16-bit
// Bands of its hash, so only entries sharing a band are compared. That is linear
// in the catalogue instead of quadratic, which matters because the catalogue is
// every photo a library holds.
//
// A shared band on its own only guarantees a match up to three bits, and
// DefaultMaxHamming is six, so a distance above three also probes each band's
// one-bit neighbours. Six differing bits spread over four bands must leave one
// band with at most one difference, so nothing at the default threshold is
// missed; the same argument holds up to seven. Each extra probe is one bucket
// scan, and no probe can invent a pair — the Hamming check still gates every
// candidate. Above seven the prefilter is best-effort, which is why the
// threshold belongs in DefaultMaxHamming territory.
func FindDHashPairs(entries []HashEntry, maxHamming int) [][2]string {
	pairs := make([][2]string, 0, 8)
	if len(entries) < 2 {
		return pairs
	}
	if maxHamming < 0 {
		maxHamming = 0
	}
	const nBands = 4
	bandVals := make([][nBands]uint16, len(entries))
	buckets := [nBands]map[uint16][]int32{
		make(map[uint16][]int32, len(entries)),
		make(map[uint16][]int32, len(entries)),
		make(map[uint16][]int32, len(entries)),
		make(map[uint16][]int32, len(entries)),
	}
	live := make([]int32, 0, len(entries))
	for i := range entries {
		if IsDegenerateHash(entries[i].Hash) {
			continue
		}
		b0, b1, b2, b3 := Bands(entries[i].Hash)
		bv := [nBands]uint16{b0, b1, b2, b3}
		bandVals[i] = bv
		for band := 0; band < nBands; band++ {
			buckets[band][bv[band]] = append(buckets[band][bv[band]], int32(i))
		}
		live = append(live, int32(i))
	}
	if len(live) < 2 {
		return pairs
	}
	// Four bands guarantee recall to three bits; anything wider needs the
	// neighbours of each band probed as well.
	probeNeighbours := maxHamming > nBands-1
	// A pair can share more than one band, so the comparisons are deduplicated
	// here rather than in the Hamming loop.
	checked := make(map[[2]int32]struct{}, len(live))
	for _, ia := range live {
		for band := 0; band < nBands; band++ {
			v := bandVals[ia][band]
			probes := [1 + 16]uint16{v}
			nProbes := 1
			if probeNeighbours {
				for bit := 0; bit < 16; bit++ {
					probes[nProbes] = v ^ (1 << uint(bit))
					nProbes++
				}
			}
			for pi := 0; pi < nProbes; pi++ {
				for _, ib := range buckets[band][probes[pi]] {
					if ib <= ia {
						continue
					}
					key := [2]int32{ia, ib}
					if _, seen := checked[key]; seen {
						continue
					}
					checked[key] = struct{}{}
					if Hamming(entries[ia].Hash, entries[ib].Hash) <= maxHamming {
						pairs = append(pairs, [2]string{entries[ia].ID, entries[ib].ID})
					}
				}
			}
		}
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i][0] != pairs[j][0] {
			return pairs[i][0] < pairs[j][0]
		}
		return pairs[i][1] < pairs[j][1]
	})
	return pairs
}

// FindBucketCLIPPairs returns the pairs inside a single k-means bucket whose CLIP
// embedding cosine similarity is at least minCosine.
//
// ids names the embeddings and vecs holds them back to back, dims components
// each, as the int8 quantisation stores them. A bucket under two members, a
// mis-sized vecs slice or a bucket beyond maxBucketScan yields no pairs rather
// than a partial scan: the caller keeps the bucket unscreened and can retry.
//
// The inner loop is one int8 dot product per pair. The cosine threshold becomes
// an integer lower bound on that dot product, valid because no component of a
// stored vector exceeds 127 in magnitude; the bound is only a prefilter, and
// pairs clearing it are re-checked against their real norms so a short vector
// cannot produce a spurious hit.
func FindBucketCLIPPairs(ids []string, vecs []int8, dims int, minCosine float32) [][2]string {
	pairs := make([][2]string, 0)
	n := len(ids)
	if dims <= 0 || n < 2 || n > maxBucketScan || len(vecs) != n*dims {
		return pairs
	}
	// One float comparison per pair beats a square root, so the threshold is
	// handled as an integer first and as a squared ratio afterwards.
	minDot := int32(minCosine * unitNormSquared)
	// Squared norms, one pass over the bucket. Slower than reading them off the
	// vectors per pair and far cheaper than the dot products it guards.
	norms := make([]int32, n)
	for i := 0; i < n; i++ {
		v := vecs[i*dims : (i+1)*dims]
		norms[i] = dotInt8(v, v)
	}
	for i := 0; i < n; i++ {
		a := vecs[i*dims : (i+1)*dims]
		for j := i + 1; j < n; j++ {
			dot := dotInt8(a, vecs[j*dims:(j+1)*dims])
			if dot <= 0 {
				continue
			}
			// Both norms saturating means the required dot product is at least
			// minDot, so a smaller one is a genuine miss.
			if dot < minDot && norms[i] >= unitNormSquared && norms[j] >= unitNormSquared {
				continue
			}
			// dot^2 >= minCosine^2 * |a|^2 * |b|^2, which is the cosine test
			// without the square root. Both sides stay far below 2^53.
			fa, fb := float64(dot), float64(minCosine)
			if fa*fa < fb*fb*float64(norms[i])*float64(norms[j]) {
				continue
			}
			pairs = append(pairs, [2]string{ids[i], ids[j]})
		}
	}
	return pairs
}

// dotInt8 returns the sum of component-wise products of two equal-length int8
// vectors, unrolled eight ways so the compiler keeps the accumulations
// independent. The worst case, 127*127 per component over 1024 components,
// stays well inside int32.
func dotInt8(a, b []int8) int32 {
	var sum int32
	i := 0
	for ; i+8 <= len(a); i += 8 {
		sum += int32(a[i])*int32(b[i]) +
			int32(a[i+1])*int32(b[i+1]) +
			int32(a[i+2])*int32(b[i+2]) +
			int32(a[i+3])*int32(b[i+3]) +
			int32(a[i+4])*int32(b[i+4]) +
			int32(a[i+5])*int32(b[i+5]) +
			int32(a[i+6])*int32(b[i+6]) +
			int32(a[i+7])*int32(b[i+7])
	}
	for ; i < len(a); i++ {
		sum += int32(a[i]) * int32(b[i])
	}
	return sum
}

// ClusterPairs turns candidate pairs into groups of mutually related assets.
// Near-duplication is transitive inside a group — A resembles B and B resembles
// C, so all three are one decision — while the underlying distance is not, which
// is exactly what connected components express.
//
// Groups are sorted by their ID, members are sorted inside a group, and
// singletons are dropped: a pair list only ever produces groups of two or more,
// but a caller that filters pairs may hand in a stranded one. Each component
// takes the smallest ID in it as its root, so the output does not depend on the
// order of pairs.
func ClusterPairs(pairs [][2]string) [][]string {
	if len(pairs) == 0 {
		return nil
	}
	parent := make(map[string]string, 2*len(pairs))
	add := func(x string) {
		if _, ok := parent[x]; !ok {
			parent[x] = x
		}
	}
	// find walks to the root, halving the path on the way so chains stay flat.
	find := func(x string) string {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	for _, p := range pairs {
		add(p[0])
		add(p[1])
		ra, rb := find(p[0]), find(p[1])
		if ra == rb {
			continue
		}
		// Union towards the smaller ID, which makes the root deterministic.
		if ra < rb {
			parent[rb] = ra
		} else {
			parent[ra] = rb
		}
	}
	members := make(map[string][]string, len(parent))
	for id := range parent {
		root := find(id)
		members[root] = append(members[root], id)
	}
	groups := make([][]string, 0, len(members))
	for _, group := range members {
		if len(group) < 2 {
			continue
		}
		sort.Strings(group)
		groups = append(groups, group)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i][0] < groups[j][0] })
	return groups
}

// AssetMeta is what SuggestKeep needs to know about one asset.
type AssetMeta struct {
	ID            string
	Width         int
	Height        int
	SizeBytes     int64
	FileCreatedAt time.Time
}

// SuggestKeep returns the ID of the copy in a duplicate group that is worth
// keeping, and "" for an empty group. Resolution wins first, because the point
// of the cleanup is to lose no pixels; then the larger file, which is the
// better-mastered original more often than it is the same size; then the
// earliest capture time, which is the original the copies came from. The ID
// breaks the remaining ties so the suggestion is stable.
func SuggestKeep(candidates []AssetMeta) string {
	if len(candidates) == 0 {
		return ""
	}
	best := candidates[0]
	for _, c := range candidates[1:] {
		if keepsOver(c, best) {
			best = c
		}
	}
	return best.ID
}

// keepsOver reports whether a is the better copy to keep.
func keepsOver(a, b AssetMeta) bool {
	if ap, bp := a.Width*a.Height, b.Width*b.Height; ap != bp {
		return ap > bp
	}
	if a.SizeBytes != b.SizeBytes {
		return a.SizeBytes > b.SizeBytes
	}
	if !a.FileCreatedAt.Equal(b.FileCreatedAt) {
		return a.FileCreatedAt.Before(b.FileCreatedAt)
	}
	return a.ID < b.ID
}
