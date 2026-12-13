package api

// Perceptual dedupe, end to end through the HTTP API: two uploads of the same
// picture at different JPEG qualities have different checksums, so nothing but a
// perceptual screen can call them duplicates. Rendering a tile hashes it, the
// grouping run stores the group, GET /duplicates lists it, and resolving it
// clears it.

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"math/rand"
	"net/http"
	"testing"
	"time"
)

// dedupAPIPicture renders a smooth pseudo-random picture, the content a
// perceptual hash is stable on: low-frequency detail survives a resize and a
// re-encode, which is exactly what these fixtures have to survive.
func dedupAPIPicture(t *testing.T, w, h int, seed uint32) image.Image {
	t.Helper()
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

// dedupAPIJPEG encodes a frame at a quality, which is where two copies of one
// picture stop being byte-identical.
func dedupAPIJPEG(t *testing.T, img image.Image, quality int) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

// dedupAPIResize averages a frame down to w x h.
func dedupAPIResize(t *testing.T, src image.Image, w, h int) *image.RGBA {
	t.Helper()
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

// dedupUpload posts one JPEG and returns the asset ID.
func dedupUpload(t *testing.T, srvURL, token, name string, at time.Time, data []byte) string {
	t.Helper()
	resp, body := w5MultipartUpload(t, srvURL+"/api/assets", token, name, at, data, nil)
	w5RequireStatus(t, "upload "+name, resp, http.StatusCreated)
	return w5StringField(t, w5DecodeMap(t, body), "id")
}

// dedupRenderTiles asks for each asset's tile, which is where the perceptual
// hash is recorded now that an upload no longer decodes the original: the
// upload answers immediately and the grid then asks for the tile it displays.
// A test that wants hashes has to take the same two steps the app takes.
func dedupRenderTiles(t *testing.T, srvURL, token string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		resp, body := w5Do(t, http.MethodGet, srvURL+"/api/assets/"+id+"/thumbnail", token, nil, nil)
		w5RequireStatus(t, "tile "+id, resp, http.StatusOK)
		if len(body) < 2 || body[0] != 0xFF || body[1] != 0xD8 {
			t.Fatalf("tile of %s is not a JPEG: %d bytes", id, len(body))
		}
	}
}

// TestPerceptualDuplicatesThroughTheAPI is the whole feature in one pass: upload
// two qualities of one picture, group them, list them, and resolve them away.
func TestPerceptualDuplicatesThroughTheAPI(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)
	now := time.Now().UTC()

	picture := dedupAPIPicture(t, 320, 240, 5)
	// The original keeps its pixels; the copy is a quarter of the size at a low
	// quality, so it has different bytes and a different checksum.
	originalID := dedupUpload(t, srv.URL, token, "dedupe-original.jpg", now,
		dedupAPIJPEG(t, picture, 92))
	copyID := dedupUpload(t, srv.URL, token, "dedupe-copy.jpg", now.Add(time.Minute),
		dedupAPIJPEG(t, dedupAPIResize(t, picture, 160, 120), 55))
	otherID := dedupUpload(t, srv.URL, token, "dedupe-other.jpg", now,
		dedupAPIJPEG(t, dedupAPIPicture(t, 320, 240, 77), 92))

	// Every tile was rendered, and rendering it is what hashes the asset: the
	// pixels are on disk and no original is read. Nothing is left for a backfill
	// to do and the grouping run has something to compare.
	dedupRenderTiles(t, srv.URL, token, originalID, copyID, otherID)
	if unhashed, err := st.ListUnhashedAssetIDs(userID, "", 100); err != nil {
		t.Fatalf("ListUnhashedAssetIDs: %v", err)
	} else if len(unhashed) != 0 {
		t.Fatalf("rendered tiles left %d assets unhashed, want every one hashed: %v",
			len(unhashed), unhashed)
	}

	groups, assets, err := st.ComputeDuplicateGroups(userID, 0, 0)
	if err != nil {
		t.Fatalf("ComputeDuplicateGroups: %v", err)
	}
	if groups != 1 || assets != 2 {
		t.Fatalf("ComputeDuplicateGroups = %d groups / %d assets, want 1 / 2", groups, assets)
	}

	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/duplicates", token, nil, nil)
	w5RequireStatus(t, "list duplicates", resp, http.StatusOK)
	list := w5DecodeArray(t, body)
	if len(list) != 1 {
		t.Fatalf("GET /api/duplicates = %d groups, want 1: %s", len(list), body)
	}
	group, _ := list[0].(map[string]any)
	duplicateID, _ := group["duplicateId"].(string)
	if duplicateID == "" {
		t.Fatalf("group has no duplicateId: %s", body)
	}
	members := map[string]bool{}
	groupAssets, _ := group["assets"].([]any)
	for _, entry := range groupAssets {
		asset, _ := entry.(map[string]any)
		if id, ok := asset["id"].(string); ok {
			members[id] = true
		}
	}
	if !members[originalID] || !members[copyID] || members[otherID] {
		t.Fatalf("group members = %v, want the two copies only", members)
	}
	suggested, _ := group["suggestedKeepAssetIds"].([]any)
	if len(suggested) != 1 || suggested[0] != originalID {
		t.Fatalf("suggestedKeepAssetIds = %v, want [%s] (the higher-resolution copy)",
			suggested, originalID)
	}

	// Resolving with the smaller copy as the trash empties the list, because the
	// group is dismissed as well as resolved: one live member is no group.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/duplicates/resolve", token,
		map[string]any{"groups": []any{map[string]any{
			"duplicateId":   duplicateID,
			"keepAssetIds":  []string{originalID},
			"trashAssetIds": []string{copyID},
		}}}, nil)
	w5RequireStatus(t, "resolve duplicates", resp, http.StatusOK)

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/duplicates", token, nil, nil)
	w5RequireStatus(t, "list duplicates after resolve", resp, http.StatusOK)
	if got := len(w5DecodeArray(t, body)); got != 0 {
		t.Fatalf("GET /api/duplicates after resolving = %d groups, want 0: %s", got, body)
	}
	// The copy is in the trash, not deleted, so the resolve is reversible.
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+copyID, token, nil, nil)
	w5RequireStatus(t, "the trashed copy still exists", resp, http.StatusOK)
	if trashed, _ := w5DecodeMap(t, body)["isTrashed"].(bool); !trashed {
		t.Fatalf("the smaller copy was not trashed")
	}

	// A rerun must not resurrect the group the user just answered for.
	if found, _, err := st.ComputeDuplicateGroups(userID, 0, 0); err != nil || found != 0 {
		t.Fatalf("rerun after resolve = %d groups (%v), want 0", found, err)
	}
}

// TestKeepingBothDismissesTheGroup: the app's "keep all" answer sends the group
// back with nothing to trash. The list must still go quiet, or the same question
// reappears on every reload.
func TestKeepingBothDismissesTheGroup(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)
	now := time.Now().UTC()

	picture := dedupAPIPicture(t, 280, 210, 21)
	firstID := dedupUpload(t, srv.URL, token, "keepboth-a.jpg", now,
		dedupAPIJPEG(t, picture, 90))
	secondID := dedupUpload(t, srv.URL, token, "keepboth-b.jpg", now.Add(time.Minute),
		dedupAPIJPEG(t, dedupAPIResize(t, picture, 140, 105), 60))
	dedupRenderTiles(t, srv.URL, token, firstID, secondID)

	if _, _, err := st.ComputeDuplicateGroups(userID, 0, 0); err != nil {
		t.Fatalf("ComputeDuplicateGroups: %v", err)
	}
	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/duplicates", token, nil, nil)
	w5RequireStatus(t, "list duplicates", resp, http.StatusOK)
	list := w5DecodeArray(t, body)
	if len(list) != 1 {
		t.Fatalf("GET /api/duplicates = %d groups, want 1: %s", len(list), body)
	}
	group, _ := list[0].(map[string]any)
	duplicateID, _ := group["duplicateId"].(string)

	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/duplicates/resolve", token,
		map[string]any{"groups": []any{map[string]any{
			"duplicateId":   duplicateID,
			"keepAssetIds":  []string{firstID, secondID},
			"trashAssetIds": []string{},
		}}}, nil)
	w5RequireStatus(t, "keep both copies", resp, http.StatusOK)

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/duplicates", token, nil, nil)
	w5RequireStatus(t, "list after keeping both", resp, http.StatusOK)
	if got := len(w5DecodeArray(t, body)); got != 0 {
		t.Fatalf("GET /api/duplicates after keeping both = %d groups, want 0: %s", got, body)
	}
	// Both photos survive: keeping them means exactly that.
	for _, id := range []string{firstID, secondID} {
		resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+id, token, nil, nil)
		w5RequireStatus(t, "kept asset "+id, resp, http.StatusOK)
		if trashed, _ := w5DecodeMap(t, body)["isTrashed"].(bool); trashed {
			t.Fatalf("keeping both trashed %s", id)
		}
	}
	// And a rerun of the grouping leaves the dismissed group alone.
	if found, _, err := st.ComputeDuplicateGroups(userID, 0, 0); err != nil || found != 0 {
		t.Fatalf("rerun after keep-both = %d groups (%v), want 0", found, err)
	}
}

// TestDeleteDuplicateGroupKeepsTheSuggestedCopy: DELETE /duplicates/{id} must
// trash everything but the highest-resolution copy. The member order is by
// capture time, so the second member is not necessarily the worse one.
func TestDeleteDuplicateGroupKeepsTheSuggestedCopy(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)
	now := time.Now().UTC()

	picture := dedupAPIPicture(t, 300, 225, 33)
	// The small copy is uploaded first, so it is first in capture order: a
	// "keep the first, trash the rest" rule would keep the wrong one.
	smallID := dedupUpload(t, srv.URL, token, "group-small.jpg", now,
		dedupAPIJPEG(t, dedupAPIResize(t, picture, 150, 113), 58))
	bigID := dedupUpload(t, srv.URL, token, "group-big.jpg", now.Add(time.Minute),
		dedupAPIJPEG(t, picture, 92))
	dedupRenderTiles(t, srv.URL, token, smallID, bigID)

	if _, _, err := st.ComputeDuplicateGroups(userID, 0, 0); err != nil {
		t.Fatalf("ComputeDuplicateGroups: %v", err)
	}
	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/duplicates", token, nil, nil)
	w5RequireStatus(t, "list duplicates", resp, http.StatusOK)
	list := w5DecodeArray(t, body)
	if len(list) != 1 {
		t.Fatalf("GET /api/duplicates = %d groups, want 1: %s", len(list), body)
	}
	group, _ := list[0].(map[string]any)
	duplicateID, _ := group["duplicateId"].(string)
	suggested, _ := group["suggestedKeepAssetIds"].([]any)
	if len(suggested) != 1 || suggested[0] != bigID {
		t.Fatalf("suggestedKeepAssetIds = %v, want [%s]", suggested, bigID)
	}

	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/duplicates/"+duplicateID, token, nil, nil)
	w5RequireStatus(t, "delete the group", resp, http.StatusNoContent)

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+bigID, token, nil, nil)
	w5RequireStatus(t, "the big copy", resp, http.StatusOK)
	if trashed, _ := w5DecodeMap(t, body)["isTrashed"].(bool); trashed {
		t.Fatalf("the suggested copy was trashed instead of kept")
	}
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/assets/"+smallID, token, nil, nil)
	w5RequireStatus(t, "the small copy", resp, http.StatusOK)
	if trashed, _ := w5DecodeMap(t, body)["isTrashed"].(bool); !trashed {
		t.Fatalf("the lower-resolution copy survived the group delete")
	}
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/duplicates", token, nil, nil)
	w5RequireStatus(t, "list after delete", resp, http.StatusOK)
	if got := len(w5DecodeArray(t, body)); got != 0 {
		t.Fatalf("GET /api/duplicates after the delete = %d groups, want 0: %s", got, body)
	}
}
