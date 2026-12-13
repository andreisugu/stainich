package main

// `find-duplicates` is pure local work: it hashes the thumbnails the cache
// already holds and stores the groups the server then lists. These tests drive it
// against a data directory laid out by hand, so the thumbnail cache — not a
// WebDAV host — is the only input.

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/store"
)

// dupCmdPicture renders a smooth pseudo-random picture: low-frequency content is
// what keeps a perceptual hash stable through a resize and a re-encode.
func dupCmdPicture(w, h int, seed uint32) image.Image {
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

// dupCmdResize averages a frame down to w x h.
func dupCmdResize(src image.Image, w, h int) *image.RGBA {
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
			var r, g, bl, n uint64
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

// writeThumbnail caches a JPEG tile where the server would have written it, which
// is where find-duplicates reads it from.
func writeThumbnail(t *testing.T, thumbs *media.ThumbCache, assetID string, img image.Image, quality int) {
	t.Helper()
	path := thumbs.PathFor(assetID, "thumbnail")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir thumbnails: %v", err)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatalf("encode thumbnail: %v", err)
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatalf("write thumbnail: %v", err)
	}
}

// dupCmdFixture lays out a data directory holding one user with an original, a
// resized copy of it and an unrelated picture. Only the first two have cached
// thumbnails; the third is uploaded but never rendered.
func dupCmdFixture(t *testing.T) (dir string, originalID, copyID, unrenderedID string) {
	t.Helper()
	dir = t.TempDir()
	st, err := store.Open(filepath.Join(dir, config.DBName))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	user, err := st.CreateUser("dupes@example.com", "Dupes", "correct horse battery", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}

	created := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	add := func(name, checksum string, w, h int, at time.Time) string {
		width, height := w, h
		asset := &store.Asset{
			OwnerID:          user.ID,
			DeviceAssetID:    "dev-" + name,
			DeviceID:         "device-1",
			Type:             "IMAGE",
			OriginalPath:     "immich/library/" + name,
			OriginalFileName: name,
			OriginalMimeType: "image/jpeg",
			Checksum:         checksum,
			FileCreatedAt:    at,
			FileModifiedAt:   at,
			LocalDateTime:    at,
			SizeBytes:        int64(w * h * 4),
			Width:            &width,
			Height:           &height,
			Visibility:       "timeline",
		}
		if err := st.UpsertAsset(asset); err != nil {
			t.Fatalf("upsert %s: %v", name, err)
		}
		return asset.ID
	}

	picture := dupCmdPicture(320, 240, 9)
	originalID = add("original.jpg", "checksum-original", 320, 240, created)
	copyID = add("copy.jpg", "checksum-copy", 160, 120, created.Add(time.Minute))
	unrenderedID = add("unrendered.jpg", "checksum-unrendered", 320, 240, created)

	thumbs := media.NewThumbCache(filepath.Join(dir, "thumbs"))
	writeThumbnail(t, thumbs, originalID, picture, 92)
	writeThumbnail(t, thumbs, copyID, dupCmdResize(picture, 160, 120), 55)
	return dir, originalID, copyID, unrenderedID
}

// TestFindDuplicatesHashesCachedThumbnailsAndGroups runs the command as written
// and then reads the result back: both rendered copies are hashed, the pair is
// stored as one group, and the picture with no cached tile is left alone instead
// of costing a download.
func TestFindDuplicatesHashesCachedThumbnailsAndGroups(t *testing.T) {
	dir, originalID, copyID, unrenderedID := dupCmdFixture(t)

	if err := runFindDuplicates([]string{"--data-dir", dir}); err != nil {
		t.Fatalf("find-duplicates: %v", err)
	}

	st, err := store.Open(filepath.Join(dir, config.DBName))
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st.Close()
	users, err := st.ListUsers()
	if err != nil || len(users) != 1 {
		t.Fatalf("ListUsers = %d users, %v", len(users), err)
	}

	// The unrendered picture is still a hashing candidate: nothing fetched its
	// original, which is the point of the cache-only rule.
	unhashed, err := st.ListUnhashedAssetIDs(users[0].ID, "", 100)
	if err != nil {
		t.Fatalf("ListUnhashedAssetIDs: %v", err)
	}
	if len(unhashed) != 1 || unhashed[0] != unrenderedID {
		t.Fatalf("unhashed ids = %v, want only the unrendered asset %s", unhashed, unrenderedID)
	}

	groups, err := st.DuplicateGroups(users[0].ID, 10)
	if err != nil {
		t.Fatalf("DuplicateGroups: %v", err)
	}
	if len(groups) != 1 {
		t.Fatalf("groups = %d, want 1: %+v", len(groups), groups)
	}
	members := map[string]bool{}
	for _, id := range groups[0].AssetIDs {
		members[id] = true
	}
	if !members[originalID] || !members[copyID] || members[unrenderedID] {
		t.Fatalf("group members = %v, want the two rendered copies", groups[0].AssetIDs)
	}
	if len(groups[0].SuggestedKeepIDs) != 1 || groups[0].SuggestedKeepIDs[0] != originalID {
		t.Fatalf("suggested keep = %v, want the higher-resolution original %s",
			groups[0].SuggestedKeepIDs, originalID)
	}

	// A second run is idempotent: nothing new to hash, the same single group.
	if err := runFindDuplicates([]string{"--data-dir", dir}); err != nil {
		t.Fatalf("find-duplicates rerun: %v", err)
	}
	if again, err := st.DuplicateGroups(users[0].ID, 10); err != nil {
		t.Fatalf("DuplicateGroups rerun: %v", err)
	} else if len(again) != 1 || again[0].DuplicateID != groups[0].DuplicateID {
		t.Fatalf("rerun changed the groups: %+v then %+v", groups, again)
	}
}

// TestFindDuplicatesRejectsAnOutOfRangeThreshold: past seven bits the
// multi-index prefilter stops being exact, so the command refuses the value
// instead of quietly returning fewer duplicates.
func TestFindDuplicatesRejectsAnOutOfRangeThreshold(t *testing.T) {
	dir, _, _, _ := dupCmdFixture(t)
	if err := runFindDuplicates([]string{"--data-dir", dir, "--hamming", "9"}); err == nil {
		t.Fatal("find-duplicates accepted --hamming 9")
	}
	if err := runFindDuplicates([]string{"--data-dir", dir, "--clip-cosine", "1.5"}); err == nil {
		t.Fatal("find-duplicates accepted --clip-cosine 1.5")
	}
}
