package store

// Perceptual near-duplicate detection: the difference-hash screen, the
// bucket-local CLIP screen, and the dismissal bookkeeping around them.
//
// The fixtures are built from a low-frequency picture, because that is the
// content a perceptual hash is stable on: a resized or re-encoded copy of a
// smooth photo stays within a few bits, which is exactly what the screen has to
// detect.

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"math/rand"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/dedup"
)

// dedupPicture renders a smooth pseudo-random picture: a coarse random field
// bilinearly upsampled to w x h, so every source cell contributes to a broad
// area of the frame.
func dedupPicture(w, h int, seed uint32) *image.RGBA {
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

// dedupResize averages the source into a w x h frame, the way a library's
// thumbnailer does.
func dedupResize(src image.Image, w, h int) *image.RGBA {
	b := src.Bounds()
	sw, sh := b.Dx(), b.Dy()
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		sy0, sy1 := y*sh/h, (y+1)*sh/h
		if sy1 <= sy0 {
			sy1 = sy0 + 1
		}
		for x := 0; x < w; x++ {
			sx0, sx1 := x*sw/w, (x+1)*sw/w
			if sx1 <= sx0 {
				sx1 = sx0 + 1
			}
			var r, g, bl uint64
			var n uint64
			for sy := sy0; sy < sy1; sy++ {
				for sx := sx0; sx < sx1; sx++ {
					cr, cg, cb, _ := src.At(b.Min.X+sx, b.Min.Y+sy).RGBA()
					r += uint64(cr >> 8)
					g += uint64(cg >> 8)
					bl += uint64(cb >> 8)
					n++
				}
			}
			out.SetRGBA(x, y, color.RGBA{R: uint8(r / n), G: uint8(g / n), B: uint8(bl / n), A: 255})
		}
	}
	return out
}

// dedupRecompress runs a frame through the JPEG encoder and decoder at the given
// quality, which is what a messaging app's copy has actually been through.
func dedupRecompress(t *testing.T, src image.Image, quality int) image.Image {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, src, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	img, err := jpeg.Decode(&buf)
	if err != nil {
		t.Fatalf("jpeg.Decode: %v", err)
	}
	return img
}

func dedupHash(t *testing.T, img image.Image) uint64 {
	t.Helper()
	hash, ok := dedup.DHash64(img)
	if !ok {
		t.Fatalf("DHash64 rejected a rendered fixture")
	}
	return hash
}

// dedupAsset stores one asset with the dimensions SuggestKeep ranks by.
func dedupAsset(t *testing.T, s *Store, ownerID, name string, created time.Time, checksum string, width, height int, size int64) *Asset {
	t.Helper()
	a := &Asset{
		OwnerID:          ownerID,
		DeviceAssetID:    "dev-" + name,
		DeviceID:         "device-1",
		Type:             "IMAGE",
		OriginalPath:     "immich/library/" + name,
		OriginalFileName: name,
		OriginalMimeType: "image/jpeg",
		Checksum:         checksum,
		FileCreatedAt:    created,
		FileModifiedAt:   created,
		SizeBytes:        size,
		Width:            &width,
		Height:           &height,
	}
	if err := s.UpsertAsset(a); err != nil {
		t.Fatalf("UpsertAsset(%q): %v", name, err)
	}
	return a
}

// TestUpsertAssetDHashRoundTrips: the hash is stored as a signed integer so
// SQLite can hold it, and it must read back as the same 64 bits — including the
// top bit, which is where a naive int64 conversion loses information.
func TestUpsertAssetDHashRoundTrips(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "hashes@example.com")
	a := dedupAsset(t, s, u.ID, "hash.jpg", time.Now().UTC(), "sum-hash", 96, 64, 2048)

	for _, hash := range []uint64{0, 1, 0x0123456789abcdef, 1 << 63, ^uint64(0)} {
		if err := s.UpsertAssetDHash(u.ID, a.ID, hash); err != nil {
			t.Fatalf("UpsertAssetDHash(%#x): %v", hash, err)
		}
		entries, err := s.liveDHashEntries(u.ID)
		if err != nil {
			t.Fatalf("liveDHashEntries: %v", err)
		}
		if len(entries) != 1 || entries[0].Hash != hash {
			t.Fatalf("stored hash %#x read back as %#v", hash, entries)
		}
	}

	// A second upsert for the same asset replaces the hash instead of adding a
	// row, so a re-rendered thumbnail cannot double-count an asset.
	if err := s.UpsertAssetDHash(u.ID, a.ID, 0xdeadbeef); err != nil {
		t.Fatalf("UpsertAssetDHash replace: %v", err)
	}
	var n int
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM asset_hashes WHERE asset_id = ?`, a.ID).Scan(&n); err != nil {
		t.Fatalf("count hashes: %v", err)
	}
	if n != 1 {
		t.Fatalf("asset_hashes holds %d rows for one asset, want 1", n)
	}
}

// TestListUnhashedAssetIDsPagesLiveImages: the backfill walks a bounded batch at
// a time and offers only what it can hash: live, unlocked images with no row yet.
func TestListUnhashedAssetIDsPagesLiveImages(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "unhashed@example.com")
	now := time.Now().UTC()

	first := dedupAsset(t, s, u.ID, "a-unhashed.jpg", now, "sum-a", 96, 64, 1024)
	second := dedupAsset(t, s, u.ID, "b-unhashed.jpg", now, "sum-b", 96, 64, 1024)
	hashed := dedupAsset(t, s, u.ID, "c-hashed.jpg", now, "sum-c", 96, 64, 1024)
	trashed := dedupAsset(t, s, u.ID, "d-trashed.jpg", now, "sum-d", 96, 64, 1024)
	locked := dedupAsset(t, s, u.ID, "e-locked.jpg", now, "sum-e", 96, 64, 1024)

	if err := s.UpsertAssetDHash(u.ID, hashed.ID, 0x1234); err != nil {
		t.Fatalf("UpsertAssetDHash: %v", err)
	}
	if err := s.TrashAssets(u.ID, []string{trashed.ID}); err != nil {
		t.Fatalf("trash: %v", err)
	}
	if _, err := s.UpdateAssetFields(u.ID, locked.ID, nil, ptrString("locked"), nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("lock: %v", err)
	}
	// A video is not a dHash candidate: a frame is not the file.
	if err := s.UpsertAsset(&Asset{
		OwnerID: u.ID, DeviceAssetID: "dev-video", DeviceID: "device-1", Type: "VIDEO",
		OriginalPath: "immich/library/video.mp4", OriginalFileName: "video.mp4",
		OriginalMimeType: "video/mp4", Checksum: "sum-video",
		FileCreatedAt: now, FileModifiedAt: now, SizeBytes: 4096,
	}); err != nil {
		t.Fatalf("UpsertAsset(video): %v", err)
	}

	// One at a time, so the page bound and the keyset cursor are both exercised.
	cursor := ""
	seen := make([]string, 0, 2)
	for {
		page, err := s.ListUnhashedAssetIDs(u.ID, cursor, 1)
		if err != nil {
			t.Fatalf("ListUnhashedAssetIDs: %v", err)
		}
		if len(page) == 0 {
			break
		}
		cursor = page[len(page)-1]
		seen = append(seen, page...)
	}
	if len(seen) != 2 {
		t.Fatalf("unhashed ids = %v, want the two plain images", seen)
	}
	want := map[string]bool{first.ID: true, second.ID: true}
	for _, id := range seen {
		if !want[id] {
			t.Fatalf("unhashed ids = %v, want only %v", seen, []string{first.ID, second.ID})
		}
	}
}

// TestComputeDuplicateGroupsFindsResizedCopy is the whole point of the dHash
// screen: a resized, re-encoded copy is the same picture, so it lands in one
// group with the original, which is suggested for keeping because it has more
// pixels.
func TestComputeDuplicateGroupsFindsResizedCopy(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "perceptual@example.com")
	now := time.Now().UTC()

	original := dedupPicture(200, 150, 7)
	copyImage := dedupRecompress(t, dedupResize(original, 100, 75), 55)
	other := dedupPicture(200, 150, 91)

	originalHash := dedupHash(t, original)
	copyHash := dedupHash(t, copyImage)
	otherHash := dedupHash(t, other)
	if d := dedup.Hamming(originalHash, copyHash); d > dedup.DefaultMaxHamming {
		t.Fatalf("fixture is not a near-duplicate: resized copy differs by %d bits", d)
	}
	if d := dedup.Hamming(originalHash, otherHash); d <= dedup.DefaultMaxHamming {
		t.Fatalf("fixture is not distinct: unrelated picture differs by %d bits", d)
	}

	// Different bytes, so a checksum screen sees nothing and only the perceptual
	// one can find them.
	big := dedupAsset(t, s, u.ID, "perceptual-original.jpg", now, "sum-big", 200, 150, 8192)
	small := dedupAsset(t, s, u.ID, "perceptual-copy.jpg", now.Add(time.Minute), "sum-small", 100, 75, 2048)
	distinct := dedupAsset(t, s, u.ID, "perceptual-other.jpg", now, "sum-other", 200, 150, 8192)
	for id, hash := range map[string]uint64{big.ID: originalHash, small.ID: copyHash, distinct.ID: otherHash} {
		if err := s.UpsertAssetDHash(u.ID, id, hash); err != nil {
			t.Fatalf("UpsertAssetDHash: %v", err)
		}
	}

	groups, assets, err := s.ComputeDuplicateGroups(u.ID, 0, 0)
	if err != nil {
		t.Fatalf("ComputeDuplicateGroups: %v", err)
	}
	if groups != 1 || assets != 2 {
		t.Fatalf("ComputeDuplicateGroups = %d groups / %d assets, want 1 / 2", groups, assets)
	}

	shown, err := s.DuplicateGroups(u.ID, 10)
	if err != nil {
		t.Fatalf("DuplicateGroups: %v", err)
	}
	if len(shown) != 1 {
		t.Fatalf("groups shown = %d, want 1: %+v", len(shown), shown)
	}
	members := map[string]bool{}
	for _, id := range shown[0].AssetIDs {
		members[id] = true
	}
	if !members[big.ID] || !members[small.ID] || members[distinct.ID] {
		t.Fatalf("group members = %v, want the two copies only", shown[0].AssetIDs)
	}
	// Resolution decides first, so the 200x150 original is the suggestion.
	if len(shown[0].SuggestedKeepIDs) != 1 || shown[0].SuggestedKeepIDs[0] != big.ID {
		t.Fatalf("suggested keep = %v, want [%s]", shown[0].SuggestedKeepIDs, big.ID)
	}
	// The stored ID is derived from membership, so it is stable across runs and
	// reusable as a URL segment.
	if id := shown[0].DuplicateID; len(id) < 2 || id[0] != 'p' {
		t.Fatalf("duplicate id = %q, want a perceptual id", id)
	}
	if groups2, _, err := s.ComputeDuplicateGroups(u.ID, 0, 0); err != nil || groups2 != 1 {
		t.Fatalf("rerun = %d groups, %v; want the same single group", groups2, err)
	}
	again, err := s.DuplicateGroups(u.ID, 10)
	if err != nil {
		t.Fatalf("DuplicateGroups after rerun: %v", err)
	}
	if len(again) != 1 || again[0].DuplicateID != shown[0].DuplicateID {
		t.Fatalf("rerun changed the group id: %+v then %+v", shown, again)
	}
}

// TestComputeDuplicateGroupsFindsCLIPNeighbours: a nearby embedding in the same
// k-means bucket is the second screen. It sees what a dHash cannot — a copy that
// was re-cropped or re-filtered — without reading more than one bucket of the
// quantised index at a time.
func TestComputeDuplicateGroupsFindsCLIPNeighbours(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "clip-dupes@example.com")
	now := time.Now().UTC()
	const dims = 8

	first := dedupAsset(t, s, u.ID, "clip-a.jpg", now, "sum-clip-a", 96, 64, 2048)
	second := dedupAsset(t, s, u.ID, "clip-b.jpg", now.Add(time.Minute), "sum-clip-b", 96, 64, 1024)
	// A third vector that shares the bucket and the dominant component but
	// carries a second one, so its cosine is about 0.71: a neighbour, not a copy.
	apart := dedupAsset(t, s, u.ID, "clip-c.jpg", now, "sum-clip-c", 96, 64, 2048)

	vec := func(values ...int8) []byte {
		out := make([]byte, dims)
		for i, v := range values {
			out[i] = byte(v)
		}
		return out
	}
	if _, err := s.db.Exec(`INSERT INTO clip_index(owner_id, bucket, asset_id, vector) VALUES
		(?, 3, ?, ?), (?, 3, ?, ?), (?, 3, ?, ?)`,
		u.ID, first.ID, vec(127), u.ID, second.ID, vec(126),
		u.ID, apart.ID, vec(127, 127)); err != nil {
		t.Fatalf("insert clip vectors: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO clip_index_state(id, dims, buckets, indexed, built_at)
		VALUES(1, ?, 4, 1, ?)`, dims, ts(now)); err != nil {
		t.Fatalf("insert clip index state: %v", err)
	}

	groups, assets, err := s.ComputeDuplicateGroups(u.ID, 0, 0)
	if err != nil {
		t.Fatalf("ComputeDuplicateGroups: %v", err)
	}
	if groups != 1 || assets != 2 {
		t.Fatalf("ComputeDuplicateGroups = %d groups / %d assets, want 1 / 2", groups, assets)
	}
	shown, err := s.DuplicateGroups(u.ID, 10)
	if err != nil {
		t.Fatalf("DuplicateGroups: %v", err)
	}
	if len(shown) != 1 {
		t.Fatalf("groups shown = %d, want 1: %+v", len(shown), shown)
	}
	members := map[string]bool{}
	for _, id := range shown[0].AssetIDs {
		members[id] = true
	}
	if !members[first.ID] || !members[second.ID] || members[apart.ID] {
		t.Fatalf("group members = %v, want the two near embeddings only", shown[0].AssetIDs)
	}

	// A threshold below the neighbour's cosine pulls the third vector in, which
	// shows the screen is thresholded and not just "same bucket".
	if _, _, err := s.ComputeDuplicateGroups(u.ID, 0, 0.6); err != nil {
		t.Fatalf("ComputeDuplicateGroups(0.6): %v", err)
	}
	loose, err := s.DuplicateGroups(u.ID, 10)
	if err != nil {
		t.Fatalf("DuplicateGroups(0.6): %v", err)
	}
	if len(loose) != 1 || len(loose[0].AssetIDs) != 3 {
		t.Fatalf("loose threshold grouped %+v, want all three in one group", loose)
	}
}

// TestComputeDuplicateGroupsSkipsTrashedAndLocked: the screens read hashes, and
// a hash does not know an asset was trashed or locked. Both must be filtered, or
// the cleanup would offer to delete a photo the user locked on purpose.
func TestComputeDuplicateGroupsSkipsTrashedAndLocked(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "skip-dupes@example.com")
	now := time.Now().UTC()

	picture := dedupPicture(160, 120, 3)
	hash := dedupHash(t, picture)
	copyHash := dedupHash(t, dedupRecompress(t, dedupResize(picture, 80, 60), 60))
	if d := dedup.Hamming(hash, copyHash); d > dedup.DefaultMaxHamming {
		t.Fatalf("fixture is not a near-duplicate: differs by %d bits", d)
	}

	live := dedupAsset(t, s, u.ID, "live.jpg", now, "sum-live", 160, 120, 4096)
	trashed := dedupAsset(t, s, u.ID, "trashed.jpg", now, "sum-trashed", 160, 120, 4096)
	locked := dedupAsset(t, s, u.ID, "locked.jpg", now, "sum-locked", 160, 120, 4096)
	for _, asset := range []*Asset{live, trashed, locked} {
		if err := s.UpsertAssetDHash(u.ID, asset.ID, copyHash); err != nil {
			t.Fatalf("UpsertAssetDHash: %v", err)
		}
	}
	if err := s.TrashAssets(u.ID, []string{trashed.ID}); err != nil {
		t.Fatalf("trash: %v", err)
	}
	if _, err := s.UpdateAssetFields(u.ID, locked.ID, nil, ptrString("locked"), nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("lock: %v", err)
	}

	if groups, assets, err := s.ComputeDuplicateGroups(u.ID, 0, 0); err != nil {
		t.Fatalf("ComputeDuplicateGroups: %v", err)
	} else if groups != 0 || assets != 0 {
		t.Fatalf("ComputeDuplicateGroups = %d groups / %d assets, want none: "+
			"only one live unlocked copy is left", groups, assets)
	}

	// Bring the trashed copy back and the group exists again, with exactly the
	// two live members.
	if err := s.RestoreAssets(u.ID, []string{trashed.ID}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if groups, assets, err := s.ComputeDuplicateGroups(u.ID, 0, 0); err != nil {
		t.Fatalf("ComputeDuplicateGroups after restore: %v", err)
	} else if groups != 1 || assets != 2 {
		t.Fatalf("after restore = %d groups / %d assets, want 1 / 2", groups, assets)
	}
}

// TestDismissDuplicateGroupSurvivesRerun: keeping both copies is the user's
// decision, and a later backfill must not put the group back on screen.
func TestDismissDuplicateGroupSurvivesRerun(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "dismiss-dupes@example.com")
	now := time.Now().UTC()

	picture := dedupPicture(180, 140, 12)
	hash := dedupHash(t, picture)
	copyHash := dedupHash(t, dedupRecompress(t, dedupResize(picture, 90, 70), 65))
	if d := dedup.Hamming(hash, copyHash); d > dedup.DefaultMaxHamming {
		t.Fatalf("fixture is not a near-duplicate: differs by %d bits", d)
	}
	first := dedupAsset(t, s, u.ID, "keep-a.jpg", now, "sum-keep-a", 180, 140, 4096)
	second := dedupAsset(t, s, u.ID, "keep-b.jpg", now.Add(time.Minute), "sum-keep-b", 90, 70, 1024)
	if err := s.UpsertAssetDHash(u.ID, first.ID, hash); err != nil {
		t.Fatalf("UpsertAssetDHash: %v", err)
	}
	if err := s.UpsertAssetDHash(u.ID, second.ID, copyHash); err != nil {
		t.Fatalf("UpsertAssetDHash: %v", err)
	}

	if _, _, err := s.ComputeDuplicateGroups(u.ID, 0, 0); err != nil {
		t.Fatalf("ComputeDuplicateGroups: %v", err)
	}
	groups, err := s.DuplicateGroups(u.ID, 10)
	if err != nil {
		t.Fatalf("DuplicateGroups: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("groups = %d, want 1", len(groups))
	}
	if err := s.DismissDuplicateGroup(u.ID, groups[0].DuplicateID); err != nil {
		t.Fatalf("DismissDuplicateGroup: %v", err)
	}
	if shown, err := s.DuplicateGroups(u.ID, 10); err != nil || len(shown) != 0 {
		t.Fatalf("after dismissal groups = %d (%v), want none", len(shown), err)
	}

	// A rerun must not resurrect it, and the dismissed row must still be there.
	if found, assets, err := s.ComputeDuplicateGroups(u.ID, 0, 0); err != nil {
		t.Fatalf("rerun: %v", err)
	} else if found != 0 || assets != 0 {
		t.Fatalf("rerun resurrected %d groups / %d assets", found, assets)
	}
	if shown, err := s.DuplicateGroups(u.ID, 10); err != nil || len(shown) != 0 {
		t.Fatalf("rerun groups = %d (%v), want none", len(shown), err)
	}
	var dismissed int
	if err := s.reader().QueryRow(`SELECT COUNT(*) FROM asset_duplicates
		WHERE owner_id = ? AND dismissed = 1`, u.ID).Scan(&dismissed); err != nil {
		t.Fatalf("count dismissed: %v", err)
	}
	if dismissed != 2 {
		t.Fatalf("dismissed rows = %d, want the group's two members", dismissed)
	}

	// The dismissal survives the group losing a member: a subset of a dismissed
	// group is still a group the user has already answered for.
	if err := s.TrashAssets(u.ID, []string{second.ID}); err != nil {
		t.Fatalf("trash: %v", err)
	}
	if err := s.RestoreAssets(u.ID, []string{second.ID}); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if found, _, err := s.ComputeDuplicateGroups(u.ID, 0, 0); err != nil || found != 0 {
		t.Fatalf("after trash round-trip = %d groups (%v), want none", found, err)
	}
}
