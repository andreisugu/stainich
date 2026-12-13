package api

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// readOnlyFixture wires a store + mock WebDAV + handler where one library is
// declared read_only.
type readOnlyFixture struct {
	server *httptest.Server
	token  string
	userID string
	st     *store.Store
	dav    *w5MockDAV
}

func newReadOnlyFixture(t *testing.T) *readOnlyFixture {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	user, err := st.CreateUser("readonly@example.com", "Read Only", "pw-for-tests", true, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	token, _, err := st.CreateSession(user.ID, "web", "linux", "test")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	cfg := &config.Config{
		DataDir:           dir,
		UploadPrefix:      "external/uploads",
		StreamBaseURL:     "https://media.example.com/stream",
		StreamTTLSeconds:  21600,
		DefaultStreamMode: "auto",
		Libraries: []config.LibraryConfig{
			{Name: "External", Prefix: "external", IsExternal: true, ReadOnly: true},
			{Name: "Immich", Prefix: "immich/library"},
		},
	}

	mock := w5NewMockDAV()
	t.Cleanup(mock.close)
	dav, err := storage.NewClient(mock.srv.URL, "stainich", "secret", cfg.StreamBaseURL, "", 6*time.Hour)
	if err != nil {
		t.Fatalf("new webdav client: %v", err)
	}
	handler := New(Deps{
		Config:  cfg,
		Store:   st,
		Storage: dav,
		Thumbs:  media.NewThumbCache(filepath.Join(dir, "thumbs")),
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &readOnlyFixture{server: server, token: token, userID: user.ID, st: st, dav: mock}
}

// TestUploadToReadOnlyLibraryIsRefused is defect 4: read_only: true must stop
// writes reaching the WebDAV host, with an error that says why.
func TestUploadToReadOnlyLibraryIsRefused(t *testing.T) {
	f := newReadOnlyFixture(t)
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	photo := streamTestJPEG(t)

	resp, body := w5MultipartUpload(t, f.server.URL+"/api/assets", f.token, "photo.jpg", created, photo, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("upload into read_only library = %d (%s), want 403", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "read-only") {
		t.Fatalf("error body = %s, want it to say the library is read-only", body)
	}
	if got := f.dav.countSuffix("photo.jpg"); got != 0 {
		t.Fatalf("read_only upload wrote %d files to WebDAV, want 0", got)
	}
}

// TestHardDeleteInReadOnlyLibraryIsRefused: the original must survive and the
// catalogue row must stay, otherwise the next scan re-adds a phantom asset.
func TestHardDeleteInReadOnlyLibraryIsRefused(t *testing.T) {
	f := newReadOnlyFixture(t)
	st := f.st

	photo := streamTestJPEG(t)
	f.dav.mu.Lock()
	f.dav.files["/external/2020/keep.jpg"] = photo
	f.dav.types["/external/2020/keep.jpg"] = "image/jpeg"
	f.dav.mu.Unlock()

	now := time.Now().UTC()
	asset := &store.Asset{
		OwnerID:          f.userID,
		DeviceAssetID:    "keep.jpg",
		DeviceID:         "stainich-scanner",
		Type:             "IMAGE",
		OriginalPath:     "external/2020/keep.jpg",
		OriginalFileName: "keep.jpg",
		OriginalMimeType: "image/jpeg",
		Checksum:         "readonly-keep",
		FileCreatedAt:    now,
		FileModifiedAt:   now,
		IsExternal:       true,
	}
	if err := st.UpsertAsset(asset); err != nil {
		t.Fatalf("upsert asset: %v", err)
	}

	resp, body := w5DoJSON(t, http.MethodDelete, f.server.URL+"/api/assets", f.token,
		map[string]any{"ids": []string{asset.ID}, "force": true}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("force delete in read_only library = %d (%s), want 403", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "read-only") {
		t.Fatalf("error body = %s, want it to say the library is read-only", body)
	}
	if _, err := st.GetAsset(asset.ID); err != nil {
		t.Fatalf("asset row was removed despite the refusal: %v", err)
	}
	f.dav.mu.Lock()
	_, onHost := f.dav.files["/external/2020/keep.jpg"]
	f.dav.mu.Unlock()
	if !onHost {
		t.Fatal("original was deleted from the read_only library")
	}
}

// TestTrashEmptyInReadOnlyLibraryIsRefused covers the other hard-delete path.
func TestTrashEmptyInReadOnlyLibraryIsRefused(t *testing.T) {
	f := newReadOnlyFixture(t)
	st := f.st

	now := time.Now().UTC()
	asset := &store.Asset{
		OwnerID:          f.userID,
		DeviceAssetID:    "trashed.jpg",
		DeviceID:         "stainich-scanner",
		Type:             "IMAGE",
		OriginalPath:     "external/2021/trashed.jpg",
		OriginalFileName: "trashed.jpg",
		OriginalMimeType: "image/jpeg",
		Checksum:         "readonly-trashed",
		FileCreatedAt:    now,
		FileModifiedAt:   now,
		IsExternal:       true,
	}
	if err := st.UpsertAsset(asset); err != nil {
		t.Fatalf("upsert asset: %v", err)
	}
	if err := st.TrashAssets(f.userID, []string{asset.ID}); err != nil {
		t.Fatalf("trash asset: %v", err)
	}

	resp, body := w5Do(t, http.MethodPost, f.server.URL+"/api/trash/empty", f.token, nil, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("trash empty with a read_only asset = %d (%s), want 403", resp.StatusCode, body)
	}
	if _, err := st.GetAsset(asset.ID); err != nil {
		t.Fatalf("trashed asset row was removed despite the refusal: %v", err)
	}
}

// TestWritableLibraryStillAcceptsUploads guards against over-blocking: only
// paths inside a read_only prefix are refused.
func TestWritableLibraryStillAcceptsUploads(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.CreateUser("writer@example.com", "Writer", "pw-for-tests", true, ""); err != nil {
		t.Fatalf("create user: %v", err)
	}
	user, err := st.GetUserByEmail("writer@example.com")
	if err != nil {
		t.Fatalf("get user: %v", err)
	}
	token, _, err := st.CreateSession(user.ID, "web", "linux", "test")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	cfg := &config.Config{
		DataDir:      dir,
		UploadPrefix: "immich/library",
		Libraries: []config.LibraryConfig{
			{Name: "External", Prefix: "external", IsExternal: true, ReadOnly: true},
			{Name: "Immich", Prefix: "immich/library"},
		},
	}
	mock := w5NewMockDAV()
	t.Cleanup(mock.close)
	dav, err := storage.NewClient(mock.srv.URL, "stainich", "secret", "", "", time.Hour)
	if err != nil {
		t.Fatalf("new webdav client: %v", err)
	}
	server := httptest.NewServer(New(Deps{
		Config:  cfg,
		Store:   st,
		Storage: dav,
		Thumbs:  media.NewThumbCache(filepath.Join(dir, "thumbs")),
	}))
	t.Cleanup(server.Close)

	resp, body := w5MultipartUpload(t, server.URL+"/api/assets", token, "ok.jpg",
		time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), streamTestJPEG(t), nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload into writable library = %d (%s), want 201", resp.StatusCode, body)
	}
	if got := mock.countSuffix("ok.jpg"); got != 1 {
		t.Fatalf("writable upload wrote %d files, want 1", got)
	}
	if !bytes.Contains(body, []byte(`"status":"created"`)) {
		t.Fatalf("upload body = %s", body)
	}
}
