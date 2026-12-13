package api

// XMP sidecar write-back: the half that puts a description, rating or location
// edit back on disk. The import half (sidecar_test.go) reads a packet on upload
// and must stay silent, so these tests also keep proving that an upload writes
// no .xmp.
//
// The costs the flag is gated on live in docs/release-todo.md: one idempotent PUT
// per changed edit, one DELETE per permanent delete, and zero requests of any
// kind with the flag off.

import (
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

type writeBackFixture struct {
	server string
	token  string
	st     *store.Store
	dav    *w5MockDAV
}

// newWriteBackFixture builds the same stack sidecar_test.go uses, with the
// write-back flag set the way the test wants it.
func newWriteBackFixture(t *testing.T, enabled bool) *writeBackFixture {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{
		DataDir:           dir,
		UploadPrefix:      "immich/library",
		StreamBaseURL:     "https://media.example.com/stream",
		StreamTTLSeconds:  21600,
		DefaultStreamMode: "auto",
		SidecarWriteBack:  enabled,
	}
	secrets := config.Secrets{WebDAVUser: "stainich", WebDAVPass: "secret"}
	if err := cfg.SaveSecrets(secrets); err != nil {
		t.Fatalf("save secrets: %v", err)
	}
	mock := w5NewMockDAV()
	t.Cleanup(mock.close)
	dav, err := storage.NewClient(mock.srv.URL, secrets.WebDAVUser, secrets.WebDAVPass,
		cfg.StreamBaseURL, "test-stream-secret", 6*time.Hour)
	if err != nil {
		t.Fatalf("new webdav client: %v", err)
	}
	handler := New(Deps{
		Config:  cfg,
		Secrets: &secrets,
		Store:   st,
		Storage: dav,
		Thumbs:  media.NewThumbCache(filepath.Join(dir, "thumbs")),
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	token, _ := signUpAdmin(t, srv.URL)
	return &writeBackFixture{server: srv.URL, token: token, st: st, dav: mock}
}

// upload a plain JPEG with no sidecar part and return the asset id.
func (f *writeBackFixture) upload(t *testing.T, name string, rgb uint8) string {
	t.Helper()
	resp, body := w5UploadSidecar(t, f.server+"/api/assets", f.token, name,
		time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), w5JPEG(t, rgb, rgb+1, rgb+2), nil)
	w5RequireStatus(t, "upload "+name, resp, http.StatusCreated)
	return w5StringField(t, w5DecodeMap(t, body), "id")
}

// originalPath reads the stored path, which is what the packet path derives from.
func (f *writeBackFixture) originalPath(t *testing.T, id string) string {
	t.Helper()
	asset, err := f.st.GetAsset(id)
	if err != nil {
		t.Fatalf("get asset %s: %v", id, err)
	}
	return asset.OriginalPath
}

func (f *writeBackFixture) edit(t *testing.T, id string, payload any) map[string]any {
	t.Helper()
	resp, body := w5DoJSON(t, http.MethodPut, f.server+"/api/assets/"+id, f.token, payload, nil)
	w5RequireStatus(t, "edit "+id, resp, http.StatusOK)
	return w5DecodeMap(t, body)
}

// A changed edit writes exactly one packet, to the derived path, and the packet
// reads back as the fields the edit stored.
func TestEditWritesOnePacketForARealChange(t *testing.T) {
	f := newWriteBackFixture(t, true)
	id := f.upload(t, "WRITE_0001.jpg", 10)
	original := f.originalPath(t, id)
	if got := f.dav.countCalls("PUT", ".xmp"); got != 0 {
		t.Fatalf("the upload made %d packet PUTs, want 0", got)
	}

	asset := f.edit(t, id, map[string]any{
		"description": `Ridge & "dawn" <mist> 霧`,
		"rating":      4,
		"latitude":    48.858333,
		"longitude":   2.350000,
	})

	// The response carries the edit regardless of the packet write.
	info, _ := asset["exifInfo"].(map[string]any)
	if info == nil || info["description"] != `Ridge & "dawn" <mist> 霧` {
		t.Fatalf("response lost the description: %#v", asset["exifInfo"])
	}
	if rating, _ := info["rating"].(float64); rating != 4 {
		t.Fatalf("response rating = %#v, want 4", info["rating"])
	}

	if got := f.dav.countCalls("PUT", ".xmp"); got != 1 {
		t.Fatalf("edit made %d packet PUTs, want exactly 1", got)
	}
	derived := "/" + original + ".xmp"
	body, ok := f.dav.file(derived)
	if !ok {
		t.Fatalf("no packet at %q after the edit", derived)
	}
	for _, call := range f.dav.w5Calls() {
		if call.Method == "PUT" && call.Path != derived && filepath.Ext(call.Path) == ".xmp" {
			t.Fatalf("packet written to %q, want %q", call.Path, derived)
		}
	}
	packet, err := media.ParseSidecarXMP(body)
	if err != nil {
		t.Fatalf("the packet we wrote does not parse: %v", err)
	}
	if packet.Description != `Ridge & "dawn" <mist> 霧` {
		t.Fatalf("packet description = %q", packet.Description)
	}
	if packet.Rating == nil || *packet.Rating != 4 {
		t.Fatalf("packet rating = %v, want 4", packet.Rating)
	}
	if packet.Latitude == nil || math.Abs(*packet.Latitude-48.858333) > 0.0000005 {
		t.Fatalf("packet latitude = %v, want 48.858333", packet.Latitude)
	}
	if packet.Longitude == nil || math.Abs(*packet.Longitude-2.35) > 0.0000005 {
		t.Fatalf("packet longitude = %v, want 2.35", packet.Longitude)
	}
}

// The packet write costs exactly one request. A MKCOL per path segment would be
// pure overhead: the packet's directory is the original's, and that exists
// because the original is in it.
func TestEditWritesPacketInOneRequest(t *testing.T) {
	f := newWriteBackFixture(t, true)
	id := f.upload(t, "WRITE_0003.jpg", 30)
	original := f.originalPath(t, id)

	before := len(f.dav.w5Calls())
	f.edit(t, id, map[string]any{"description": "one request"})
	calls := f.dav.w5Calls()[before:]

	if len(calls) != 1 {
		t.Fatalf("a changed edit made %d storage requests, want 1: %v", len(calls), calls)
	}
	if calls[0].Method != "PUT" || calls[0].Path != "/"+original+".xmp" {
		t.Fatalf("the one request was %s %s, want PUT /%s.xmp", calls[0].Method, calls[0].Path, original)
	}
}

// Re-sending the same values is not a change, and it must not cost a request:
// the same PUT with the same body would be pure noise on the storage host.
func TestEditWritesNoPacketWithoutAChange(t *testing.T) {
	f := newWriteBackFixture(t, true)
	id := f.upload(t, "WRITE_0002.jpg", 20)
	payload := map[string]any{"description": "Kiosk", "rating": 2}
	f.edit(t, id, payload)
	before := f.dav.countCalls("PUT", ".xmp")
	if before != 1 {
		t.Fatalf("first edit made %d packet PUTs, want 1", before)
	}

	f.edit(t, id, payload)
	if got := f.dav.countCalls("PUT", ".xmp"); got != before {
		t.Fatalf("an unchanged edit made %d more packet PUTs", got-before)
	}

	// An edit that only touches fields the packet does not carry is silent too.
	f.edit(t, id, map[string]any{"isFavorite": true, "visibility": "archive"})
	if got := f.dav.countCalls("PUT", ".xmp"); got != before {
		t.Fatalf("a favorite/visibility edit made %d packet PUTs, want 0", got-before)
	}
}

// With the flag off an edit must cost no WebDAV request at all, and the edit
// itself must behave exactly as before.
func TestEditWritesNoPacketWithTheFlagOff(t *testing.T) {
	f := newWriteBackFixture(t, false)
	id := f.upload(t, "WRITE_0003.jpg", 30)
	original := f.originalPath(t, id)
	f.edit(t, id, map[string]any{
		"description": "Nobody should see this on disk",
		"rating":      5,
		"latitude":    -33.8688,
		"longitude":   151.2093,
	})

	for _, call := range f.dav.w5Calls() {
		if filepath.Ext(call.Path) == ".xmp" {
			t.Fatalf("flag off, but the edit sent %s %s", call.Method, call.Path)
		}
	}
	if _, ok := f.dav.file("/" + original + ".xmp"); ok {
		t.Fatalf("flag off, but a packet exists beside %q", original)
	}

	resp, body := w5Do(t, http.MethodGet, f.server+"/api/assets/"+id, f.token, nil, nil)
	w5RequireStatus(t, "get edited asset", resp, http.StatusOK)
	info, _ := w5DecodeMap(t, body)["exifInfo"].(map[string]any)
	if info["description"] != "Nobody should see this on disk" {
		t.Fatalf("description = %#v, want the edit", info["description"])
	}
}

// A permanent delete takes the packet with it in one request, tolerates the 404
// a missing packet answers, and still removes the asset.
func TestPurgeDeletesThePacket(t *testing.T) {
	f := newWriteBackFixture(t, true)
	id := f.upload(t, "WRITE_0004.jpg", 40)
	original := f.originalPath(t, id)
	derived := "/" + original + ".xmp"

	resp, _ := w5DoJSON(t, http.MethodDelete, f.server+"/api/assets", f.token,
		map[string]any{"ids": []string{id}, "force": true}, nil)
	w5RequireStatus(t, "force delete", resp, http.StatusNoContent)

	if got := f.dav.countCalls("DELETE", derived); got != 1 {
		t.Fatalf("purge made %d DELETEs of %q, want exactly 1", got, derived)
	}
	for _, call := range f.dav.w5Calls() {
		if call.Method == "DELETE" && call.Path == derived && call.Status != http.StatusNotFound {
			t.Fatalf("packet DELETE answered %d; the test needs a 404 to prove it is tolerated", call.Status)
		}
	}
	resp, _ = w5Do(t, http.MethodGet, f.server+"/api/assets/"+id, f.token, nil, nil)
	w5RequireStatus(t, "purged asset", resp, http.StatusNotFound)
}

// The packet the purge removes must be the one the edit wrote: write, read back,
// delete, and nothing of either object remains.
func TestPurgeRemovesThePacketAnEditWrote(t *testing.T) {
	f := newWriteBackFixture(t, true)
	id := f.upload(t, "WRITE_0005.jpg", 50)
	original := f.originalPath(t, id)
	derived := "/" + original + ".xmp"
	f.edit(t, id, map[string]any{"description": "Gone tomorrow"})
	if _, ok := f.dav.file(derived); !ok {
		t.Fatalf("no packet at %q after the edit", derived)
	}

	resp, _ := w5DoJSON(t, http.MethodDelete, f.server+"/api/assets", f.token,
		map[string]any{"ids": []string{id}, "force": true}, nil)
	w5RequireStatus(t, "force delete", resp, http.StatusNoContent)

	if _, ok := f.dav.file(derived); ok {
		t.Fatalf("packet at %q outlived its asset", derived)
	}
	if _, ok := f.dav.file("/" + original); ok {
		t.Fatalf("original at %q outlived its asset", original)
	}
	if got := f.dav.countCalls("DELETE", derived); got != 1 {
		t.Fatalf("purge made %d DELETEs of the packet, want 1", got)
	}
}
