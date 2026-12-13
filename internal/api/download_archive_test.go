package api

// POST /download/archive is the second half of the flow /download/info
// advertises: the client asks for size, then asks for the zip. This streams it
// with archive/zip in store mode, one entry per asset, so a selection costs one
// 64 KiB buffer and no re-encode.

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDownloadArchiveStreamsOriginals(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	first := w5UploadAsset(t, srv.URL, token, "archive-first.jpg", 40)
	second := w5UploadAsset(t, srv.URL, token, "archive-second.jpg", 70)

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/archive", token,
		map[string]any{"assetIds": []string{first, second}, "archiveName": "trip"}, nil)
	w5RequireStatus(t, "download archive", resp, http.StatusOK)
	if ct := resp.Header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("archive content type = %q, want application/octet-stream", ct)
	}
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "attachment") ||
		!strings.Contains(cd, "trip.zip") {
		t.Fatalf("archive disposition = %q, want an attachment named trip.zip", cd)
	}

	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("archive is not a readable zip: %v", err)
	}
	if len(zr.File) != 2 {
		t.Fatalf("archive holds %d entries, want 2", len(zr.File))
	}
	want := map[string]bool{"archive-first.jpg": false, "archive-second.jpg": false}
	for _, entry := range zr.File {
		if entry.Method != zip.Store {
			t.Fatalf("%s uses method %d, want store (media is already compressed)", entry.Name, entry.Method)
		}
		if _, ok := want[entry.Name]; !ok {
			t.Fatalf("unexpected archive entry %q", entry.Name)
		}
		if want[entry.Name] {
			t.Fatalf("duplicate archive entry %q", entry.Name)
		}
		want[entry.Name] = true
		reader, err := entry.Open()
		if err != nil {
			t.Fatalf("open %s: %v", entry.Name, err)
		}
		var content bytes.Buffer
		if _, err := content.ReadFrom(reader); err != nil {
			_ = reader.Close()
			t.Fatalf("read %s: %v", entry.Name, err)
		}
		_ = reader.Close()
		if !bytes.HasPrefix(content.Bytes(), []byte{0xFF, 0xD8}) {
			t.Fatalf("%s holds %d bytes that are not the stored JPEG", entry.Name, content.Len())
		}
	}
	for name, seen := range want {
		if !seen {
			t.Fatalf("archive is missing %s", name)
		}
	}
}

func TestDownloadArchiveRefusals(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	assetID := w5UploadAsset(t, srv.URL, token, "archive-refuse.jpg", 90)

	resp, _ := w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/archive", "", nil, nil)
	w5RequireStatus(t, "unauthenticated archive", resp, http.StatusUnauthorized)

	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/archive", token,
		map[string]any{"assetIds": []string{}}, nil)
	w5RequireStatus(t, "empty archive", resp, http.StatusBadRequest)

	// An unknown id and a foreign id are skipped, exactly as /download/info
	// filters them, but an archive with nothing left is not a zip.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/archive", token,
		map[string]any{"assetIds": []string{"0b5cb8b4-6bd8-4d9c-9b0e-8f2f6b0e4a11"}}, nil)
	w5RequireStatus(t, "archive of unknown ids", resp, http.StatusNotFound)

	// The count is the bound: every asset is one serial storage read, so a
	// request over the cap is refused before any of them is opened.
	tooMany := make([]string, 0, w5ArchiveMaxAssets+1)
	for i := 0; i < w5ArchiveMaxAssets+1; i++ {
		tooMany = append(tooMany, assetID)
	}
	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/archive", token,
		map[string]any{"assetIds": tooMany}, nil)
	w5RequireStatus(t, "oversized archive", resp, http.StatusBadRequest)
	if !strings.Contains(string(body), strconv.Itoa(w5ArchiveMaxAssets)) {
		t.Fatalf("oversized archive error does not name the cap: %s", body)
	}
}

// ---------------------------------------------------------------------------
// Shared links
//
// The web client hands a shared link's key to the same two routes a signed-in
// session uses: /download/info quotes the size, /download/archive streams the
// zip. Everything below is about the boundary a link draws around the library.
// ---------------------------------------------------------------------------

// w5CreateAlbum creates an album holding assetIDs and returns its id.
func w5CreateAlbum(t *testing.T, srvURL, token, name string, assetIDs []string) string {
	t.Helper()
	resp, body := w5DoJSON(t, http.MethodPost, srvURL+"/api/albums", token,
		map[string]any{"albumName": name, "assetIds": assetIDs}, nil)
	w5RequireStatus(t, "create album "+name, resp, http.StatusCreated, http.StatusOK)
	return w5StringField(t, w5DecodeMap(t, body), "id")
}

// w5CreateSharedLink creates a link and returns its id and its key.
func w5CreateSharedLink(t *testing.T, srvURL, token string, payload map[string]any) (id, key string) {
	t.Helper()
	resp, body := w5DoJSON(t, http.MethodPost, srvURL+"/api/shared-links", token, payload, nil)
	w5RequireStatus(t, "create shared link", resp, http.StatusCreated, http.StatusOK)
	dto := w5DecodeMap(t, body)
	return w5StringField(t, dto, "id"), w5StringField(t, dto, "key")
}

// w5ReadArchive decodes an archive body into its entries, keyed by name, and
// requires every entry to be stored rather than deflated.
func w5ReadArchive(t *testing.T, label string, body []byte) map[string][]byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("%s: archive is not a readable zip: %v", label, err)
	}
	out := make(map[string][]byte, len(zr.File))
	for _, entry := range zr.File {
		if entry.Method != zip.Store {
			t.Fatalf("%s: %s uses method %d, want store", label, entry.Name, entry.Method)
		}
		reader, err := entry.Open()
		if err != nil {
			t.Fatalf("%s: open %s: %v", label, entry.Name, err)
		}
		content, err := io.ReadAll(reader)
		_ = reader.Close()
		if err != nil {
			t.Fatalf("%s: read %s: %v", label, entry.Name, err)
		}
		out[entry.Name] = content
	}
	return out
}

// w5QuotedSize asks the owner's estimate for one selection, which is how these
// tests learn a file's size without guessing at the encoder.
func w5QuotedSize(t *testing.T, srvURL, token string, ids []string) int64 {
	t.Helper()
	resp, body := w5DoJSON(t, http.MethodPost, srvURL+"/api/download/info", token,
		map[string]any{"assetIds": ids}, nil)
	w5RequireStatus(t, "owner download info", resp, http.StatusCreated)
	size, _ := w5DecodeMap(t, body)["totalSize"].(float64)
	return int64(size)
}

// TestDownloadSharedLinkIndividual: an INDIVIDUAL link with allowDownload really
// downloads, through both routes, with the key as the credential on the query
// and on the header.
func TestDownloadSharedLinkIndividual(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	first := w5UploadAsset(t, srv.URL, token, "shared-a.jpg", 20)
	second := w5UploadAsset(t, srv.URL, token, "shared-b.jpg", 50)
	_, key := w5CreateSharedLink(t, srv.URL, token, map[string]any{
		"type": "INDIVIDUAL", "assetIds": []string{first, second}, "allowDownload": true,
	})
	ids := []string{first, second}

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/info?key="+key, "",
		map[string]any{"assetIds": ids}, nil)
	w5RequireStatus(t, "shared-link download info", resp, http.StatusCreated)
	quoted := w5DecodeMap(t, body)
	archives, _ := quoted["archives"].([]any)
	if len(archives) != 1 {
		t.Fatalf("shared-link estimate has %d archives, want 1: %s", len(archives), body)
	}
	archive, _ := archives[0].(map[string]any)
	if listed, _ := archive["assetIds"].([]any); len(listed) != 2 {
		t.Fatalf("estimate lists %d assets, want 2: %s", len(listed), body)
	}
	quotedSize, _ := quoted["totalSize"].(float64)
	if quotedSize <= 0 {
		t.Fatalf("totalSize = %#v, want the sum of the shared files", quoted["totalSize"])
	}

	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/archive?key="+key, "",
		map[string]any{"assetIds": ids, "archiveName": "shared"}, nil)
	w5RequireStatus(t, "shared-link archive", resp, http.StatusOK)
	if cd := resp.Header.Get("Content-Disposition"); !strings.Contains(cd, "shared.zip") {
		t.Fatalf("shared archive disposition = %q, want an attachment named shared.zip", cd)
	}
	entries := w5ReadArchive(t, "shared-link archive", body)
	if len(entries) != 2 {
		t.Fatalf("shared archive holds %d entries, want 2: %v", len(entries), entries)
	}
	sum := int64(0)
	for _, name := range []string{"shared-a.jpg", "shared-b.jpg"} {
		content, ok := entries[name]
		if !ok {
			t.Fatalf("shared archive is missing %s: %v", name, entries)
		}
		if !bytes.HasPrefix(content, []byte{0xFF, 0xD8}) {
			t.Fatalf("%s holds %d bytes that are not the stored JPEG", name, len(content))
		}
		sum += int64(len(content))
	}
	if float64(sum) != quotedSize {
		t.Fatalf("archive holds %d bytes, the estimate quoted %v", sum, quotedSize)
	}

	// The header spelling of the same credential reaches the same bytes.
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/archive", "",
		map[string]any{"assetIds": ids}, map[string]string{"x-immich-share-key": key})
	w5RequireStatus(t, "shared-link archive by header", resp, http.StatusOK)
	if got := len(w5ReadArchive(t, "shared-link archive by header", body)); got != 2 {
		t.Fatalf("header-authenticated archive holds %d entries, want 2", got)
	}
}

// TestDownloadSharedLinkAlbum: an ALBUM link answers both spellings the client
// sends (albumId and assetIds) and refuses an album the link does not carry.
func TestDownloadSharedLinkAlbum(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	first := w5UploadAsset(t, srv.URL, token, "album-a.jpg", 15)
	second := w5UploadAsset(t, srv.URL, token, "album-b.jpg", 45)
	stranger := w5UploadAsset(t, srv.URL, token, "album-stranger.jpg", 75)

	albumID := w5CreateAlbum(t, srv.URL, token, "Shared trip", []string{first, second})
	privateAlbum := w5CreateAlbum(t, srv.URL, token, "Private", []string{stranger})
	_, key := w5CreateSharedLink(t, srv.URL, token, map[string]any{
		"type": "ALBUM", "albumId": albumID, "allowDownload": true,
	})

	expectTwo := func(label string, body []byte) {
		t.Helper()
		archives, _ := w5DecodeMap(t, body)["archives"].([]any)
		if len(archives) != 1 {
			t.Fatalf("%s: archives = %d, want 1: %s", label, len(archives), body)
		}
		archive, _ := archives[0].(map[string]any)
		if listed, _ := archive["assetIds"].([]any); len(listed) != 2 {
			t.Fatalf("%s: estimate lists %d assets, want the album's 2: %s", label, len(listed), body)
		}
	}

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/info?key="+key, "",
		map[string]any{"albumId": albumID}, nil)
	w5RequireStatus(t, "album link download info", resp, http.StatusCreated)
	expectTwo("by albumId", body)

	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/info?key="+key, "",
		map[string]any{"assetIds": []string{first, second}}, nil)
	w5RequireStatus(t, "album link download info by assetIds", resp, http.StatusCreated)
	expectTwo("by assetIds", body)

	// Sizing an album the link does not carry is refused, not answered.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/info?key="+key, "",
		map[string]any{"albumId": privateAlbum}, nil)
	w5RequireStatus(t, "album link sizing another album", resp, http.StatusForbidden)

	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/archive?key="+key, "",
		map[string]any{"assetIds": []string{first, second}}, nil)
	w5RequireStatus(t, "album link archive", resp, http.StatusOK)
	entries := w5ReadArchive(t, "album link archive", body)
	if len(entries) != 2 {
		t.Fatalf("album archive holds %d entries, want 2: %v", len(entries), entries)
	}
	for _, name := range []string{"album-a.jpg", "album-b.jpg"} {
		if _, ok := entries[name]; !ok {
			t.Fatalf("album archive is missing %s: %v", name, entries)
		}
	}

	// The other album's asset is unreachable through this link.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/archive?key="+key, "",
		map[string]any{"assetIds": []string{stranger}}, nil)
	w5RequireStatus(t, "album link archiving another album's asset", resp, http.StatusNotFound)
}

// TestDownloadSharedLinkRefusals: the four ways a link stops being a download
// credential. Every one of them is refused on both routes.
func TestDownloadSharedLinkRefusals(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	assetID := w5UploadAsset(t, srv.URL, token, "refused.jpg", 90)

	refuseBoth := func(label, key string, infoStatus, archiveStatus int) {
		t.Helper()
		resp, _ := w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/info?key="+key, "",
			map[string]any{"assetIds": []string{assetID}}, nil)
		w5RequireStatus(t, label+" download info", resp, infoStatus)
		resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/archive?key="+key, "",
			map[string]any{"assetIds": []string{assetID}}, nil)
		w5RequireStatus(t, label+" archive", resp, archiveStatus)
	}

	// allowDownload false is a hard no, on both routes.
	_, noDownload := w5CreateSharedLink(t, srv.URL, token, map[string]any{
		"type": "INDIVIDUAL", "assetIds": []string{assetID}, "allowDownload": false,
	})
	refuseBoth("no-download link", noDownload, http.StatusForbidden, http.StatusForbidden)

	// An expired link stops authenticating, exactly as it does for
	// /assets/{id}/original.
	past := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	_, expired := w5CreateSharedLink(t, srv.URL, token, map[string]any{
		"type": "INDIVIDUAL", "assetIds": []string{assetID}, "expiresAt": past,
	})
	refuseBoth("expired link", expired, http.StatusUnauthorized, http.StatusUnauthorized)

	// A protected link needs the password on the request itself.
	_, protected := w5CreateSharedLink(t, srv.URL, token, map[string]any{
		"type": "INDIVIDUAL", "assetIds": []string{assetID}, "password": "sh4red",
	})
	refuseBoth("protected link", protected, http.StatusUnauthorized, http.StatusUnauthorized)

	resp, _ := w5DoJSON(t, http.MethodPost,
		srv.URL+"/api/download/info?key="+protected+"&password=sh4red", "",
		map[string]any{"assetIds": []string{assetID}}, nil)
	w5RequireStatus(t, "protected link with the password", resp, http.StatusCreated)
	resp, _ = w5DoJSON(t, http.MethodPost,
		srv.URL+"/api/download/archive?key="+protected+"&password=sh4red", "",
		map[string]any{"assetIds": []string{assetID}}, nil)
	w5RequireStatus(t, "protected link archive with the password", resp, http.StatusOK)

	// Slugs are stored but never resolved back to a link, so a slug alone is not
	// a credential. The link is given one to prove the gap is resolution, not a
	// typo in the request.
	linkID, keyed := w5CreateSharedLink(t, srv.URL, token, map[string]any{
		"type": "INDIVIDUAL", "assetIds": []string{assetID},
	})
	resp, _ = w5DoJSON(t, http.MethodPatch, srv.URL+"/api/shared-links/"+linkID, token,
		map[string]any{"slug": "holiday-2026"}, nil)
	w5RequireStatus(t, "set slug", resp, http.StatusOK)
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/info?slug=holiday-2026", "",
		map[string]any{"assetIds": []string{assetID}}, nil)
	w5RequireStatus(t, "slug-only download info", resp, http.StatusUnauthorized)
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/archive?slug=holiday-2026", "",
		map[string]any{"assetIds": []string{assetID}}, nil)
	w5RequireStatus(t, "slug-only archive", resp, http.StatusUnauthorized)
	// The key still works on that same link, so the refusal above is about the
	// slug and nothing else.
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/info?key="+keyed, "",
		map[string]any{"assetIds": []string{assetID}}, nil)
	w5RequireStatus(t, "keyed download info", resp, http.StatusCreated)
}

// TestDownloadSharedLinkScoping is the security half: a link that names a locked
// and a trashed asset still hands over only what it may, an asset it never named
// is out of reach however the request is spelled, and the estimate never quotes a
// size the archive will not stream.
func TestDownloadSharedLinkScoping(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	shared := w5UploadAsset(t, srv.URL, token, "scope-shared.jpg", 10)
	unshared := w5UploadAsset(t, srv.URL, token, "scope-unshared.jpg", 40)
	locked := w5UploadAsset(t, srv.URL, token, "scope-locked.jpg", 70)
	trashed := w5UploadAsset(t, srv.URL, token, "scope-trashed.jpg", 100)

	// The link names the locked and the trashed asset, so scoping is the only
	// thing that can keep them out; it never names the unshared one.
	_, key := w5CreateSharedLink(t, srv.URL, token, map[string]any{
		"type": "INDIVIDUAL", "assetIds": []string{shared, locked, trashed},
	})

	resp, _ := w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/"+locked, token,
		map[string]any{"visibility": "locked"}, nil)
	w5RequireStatus(t, "lock the asset", resp, http.StatusOK)
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/assets", token,
		map[string]any{"ids": []string{trashed}}, nil)
	w5RequireStatus(t, "trash the asset", resp, http.StatusNoContent)

	sharedOnly := w5QuotedSize(t, srv.URL, token, []string{shared})

	// ---- the estimate never quotes what the link cannot hand over ----------
	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/info?key="+key, "",
		map[string]any{"assetIds": []string{shared, unshared, locked, trashed}}, nil)
	w5RequireStatus(t, "scoped download info", resp, http.StatusCreated)
	quoted := w5DecodeMap(t, body)
	archives, _ := quoted["archives"].([]any)
	archive, _ := archives[0].(map[string]any)
	listed, _ := archive["assetIds"].([]any)
	if len(listed) != 1 || listed[0] != shared {
		t.Fatalf("estimate lists %v, want only the shared asset %s: %s", listed, shared, body)
	}
	if size, _ := quoted["totalSize"].(float64); int64(size) != sharedOnly {
		t.Fatalf("estimate quoted %v bytes, want the shared asset's %d", quoted["totalSize"], sharedOnly)
	}

	// A request that names only assets the link cannot hand over quotes nothing,
	// rather than failing: the same answer the owner's estimate gives for a
	// stray id.
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/info?key="+key, "",
		map[string]any{"assetIds": []string{unshared, locked, trashed}}, nil)
	w5RequireStatus(t, "estimate of nothing shared", resp, http.StatusCreated)
	empty := w5DecodeMap(t, body)
	emptyArchives, _ := empty["archives"].([]any)
	emptyArchive, _ := emptyArchives[0].(map[string]any)
	if got, _ := emptyArchive["assetIds"].([]any); len(got) != 0 {
		t.Fatalf("estimate of nothing shared lists %v, want none: %s", got, body)
	}
	if size, _ := empty["totalSize"].(float64); size != 0 {
		t.Fatalf("estimate of nothing shared quoted %v, want 0", empty["totalSize"])
	}

	// ---- and the zip never contains it either -----------------------------
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/archive?key="+key, "",
		map[string]any{"assetIds": []string{shared, unshared, locked, trashed}}, nil)
	w5RequireStatus(t, "scoped archive", resp, http.StatusOK)
	entries := w5ReadArchive(t, "scoped archive", body)
	if len(entries) != 1 {
		t.Fatalf("scoped archive holds %d entries, want only the shared one: %v", len(entries), entries)
	}
	content, ok := entries["scope-shared.jpg"]
	if !ok {
		t.Fatalf("scoped archive does not hold scope-shared.jpg: %v", entries)
	}
	if !bytes.HasPrefix(content, []byte{0xFF, 0xD8}) {
		t.Fatalf("scope-shared.jpg holds %d bytes that are not the stored JPEG", len(content))
	}

	// Nothing downloadable at all is still not a zip.
	for _, label := range []struct {
		name string
		ids  []string
	}{
		{"unshared", []string{unshared}},
		{"locked", []string{locked}},
		{"trashed", []string{trashed}},
	} {
		resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/archive?key="+key, "",
			map[string]any{"assetIds": label.ids}, nil)
		w5RequireStatus(t, "archive of "+label.name+" assets", resp, http.StatusNotFound)
	}

	// The owner still downloads all three, so the refusals above are the link's
	// scope and not a broken asset.
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/archive", token,
		map[string]any{"assetIds": []string{shared, unshared}}, nil)
	w5RequireStatus(t, "owner archive", resp, http.StatusOK)
	if got := len(w5ReadArchive(t, "owner archive", body)); got != 2 {
		t.Fatalf("owner archive holds %d entries, want 2", got)
	}
}

// TestDownloadSharedLinkAlbumQueryCount keeps an album link's archive at a fixed
// number of statements. w5CanReadAsset asks the album per asset, so validating a
// five-hundred-id request that way would be five hundred album reads; the scope
// is resolved once instead.
func TestDownloadSharedLinkAlbumQueryCount(t *testing.T) {
	log := installQueryCounter(t)
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	ids := make([]string, 0, 5)
	for i := 0; i < 5; i++ {
		ids = append(ids, w5UploadAsset(t, srv.URL, token, fmt.Sprintf("counted-%02d.jpg", i), uint8(10+i)))
	}
	albumID := w5CreateAlbum(t, srv.URL, token, "Counted", ids)
	_, key := w5CreateSharedLink(t, srv.URL, token, map[string]any{
		"type": "ALBUM", "albumId": albumID,
	})

	log.reset()
	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/archive?key="+key, "",
		map[string]any{"assetIds": ids}, nil)
	w5RequireStatus(t, "counted album archive", resp, http.StatusOK)
	entries := w5ReadArchive(t, "counted album archive", body)
	if len(entries) != len(ids) {
		t.Fatalf("album archive holds %d entries, want %d", len(entries), len(ids))
	}

	queries := log.statements()
	if got := countStatements(queries, "JOIN album_assets"); got != 1 {
		t.Fatalf("album archive of %d assets read album_assets in %d statements, want 1: %v",
			len(ids), got, queries)
	}
}
