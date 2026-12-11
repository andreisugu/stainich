package api

// POST /download/archive is the second half of the flow /download/info
// advertises: the client asks for size, then asks for the zip. This streams it
// with archive/zip in store mode, one entry per asset, so a selection costs one
// 64 KiB buffer and no re-encode.

import (
	"archive/zip"
	"bytes"
	"net/http"
	"strconv"
	"strings"
	"testing"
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
