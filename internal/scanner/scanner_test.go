package scanner

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"fmt"
	"image"
	"image/jpeg"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

type mockStore struct {
	mu        sync.Mutex
	users     []store.User
	existing  map[string]store.PathMeta
	assets    []*store.Asset
	encoded   map[string]string
	upsertErr error
}

func (m *mockStore) ListUsers() ([]store.User, error) { return m.users, nil }

func (m *mockStore) PathSizesInDir(dir string) (map[string]int64, error) {
	out := map[string]int64{}
	prefix := strings.Trim(dir, "/") + "/"
	for p, meta := range m.existing {
		if strings.HasPrefix(p, prefix) && !strings.Contains(strings.TrimPrefix(p, prefix), "/") {
			out[p] = meta.SizeBytes
		}
	}
	return out, nil
}

func (m *mockStore) GetPathMeta(origPath string) (store.PathMeta, error) {
	if meta, ok := m.existing[origPath]; ok {
		return meta, nil
	}
	return store.PathMeta{}, store.ErrNotFound
}

func (m *mockStore) UpsertAsset(a *store.Asset) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.upsertErr != nil {
		return m.upsertErr
	}
	m.assets = append(m.assets, a)
	return nil
}

func (m *mockStore) UpdateEncodedVideoPath(assetID, encPath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.encoded == nil {
		m.encoded = map[string]string{}
	}
	m.encoded[assetID] = encPath
	return nil
}

type mockDAV struct {
	dirs      map[string][]storage.Entry
	files     map[string][]byte
	listCalls []string
}

func (m *mockDAV) ListDir(_ context.Context, relDir string) ([]storage.Entry, error) {
	m.listCalls = append(m.listCalls, relDir)
	entries, ok := m.dirs[relDir]
	if !ok {
		return nil, fmt.Errorf("%w: mock webdav: no such directory %q", storage.ErrNotFound, relDir)
	}
	return entries, nil
}

func (m *mockDAV) ListDirFunc(ctx context.Context, relDir string, fn func(storage.Entry) error) error {
	entries, err := m.ListDir(ctx, relDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := fn(entry); err != nil {
			return err
		}
	}
	return nil
}

func (m *mockDAV) ReadRange(_ context.Context, relPath string, offset, length int64) ([]byte, int64, error) {
	data, ok := m.files[relPath]
	if !ok {
		return nil, 0, fmt.Errorf("mock webdav: no such file %q", relPath)
	}
	if offset >= int64(len(data)) {
		return nil, int64(len(data)), nil
	}
	end := offset + length
	if end > int64(len(data)) {
		end = int64(len(data))
	}
	return data[offset:end], int64(len(data)), nil
}

func testConfig(prefix string) *config.Config {
	return &config.Config{
		UploadPrefix:  prefix,
		EncodedPrefix: "immich/encoded-video",
		Libraries: []config.LibraryConfig{
			{Name: "Immich", Prefix: prefix},
		},
	}
}

func testUsers() []store.User {
	return []store.User{
		{ID: "user-admin", Email: "admin@example.com", IsAdmin: true},
		{ID: "user-alice", Email: "alice@example.com", StorageLabel: "alice"},
	}
}

func tinyJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestScanIncrementalSkip(t *testing.T) {
	root := "immich/library"
	rel := root + "/alice/2023/photo.jpg"
	existing := map[string]store.PathMeta{
		rel: {ID: "asset-existing", SizeBytes: 1234, FileModifiedAt: time.Now()},
	}
	dav := &mockDAV{
		dirs: map[string][]storage.Entry{
			root: {{Name: "alice", IsDir: true}},
			root + "/alice": {
				{Name: "2023", IsDir: true},
			},
			root + "/alice/2023": {
				{Name: "photo.jpg", Size: 1234},
			},
		},
	}
	st := &mockStore{users: testUsers(), existing: existing}
	s := New(st, dav, testConfig(root))

	if err := s.ScanSync(context.Background(), false); err != nil {
		t.Fatalf("ScanSync: %v", err)
	}
	status := s.Status()
	if status.ScannedFiles != 1 || status.SkippedUnchanged != 1 || status.AddedAssets != 0 {
		t.Fatalf("unexpected status: %+v", status)
	}
	if len(st.assets) != 0 {
		t.Fatalf("expected no upserts, got %d", len(st.assets))
	}
}

func TestScanProbesNewJPEG(t *testing.T) {
	root := "immich/library"
	rel := root + "/alice/2023/IMG_20230102_030405.jpg"
	data := tinyJPEG(t)
	dav := &mockDAV{
		dirs: map[string][]storage.Entry{
			root:                 {{Name: "alice", IsDir: true}},
			root + "/alice":      {{Name: "2023", IsDir: true}},
			root + "/alice/2023": {{Name: "IMG_20230102_030405.jpg", Size: int64(len(data))}},
		},
		files: map[string][]byte{rel: data},
	}
	st := &mockStore{users: testUsers()}
	s := New(st, dav, testConfig(root))

	if err := s.ScanSync(context.Background(), false); err != nil {
		t.Fatalf("ScanSync: %v", err)
	}
	status := s.Status()
	if status.AddedAssets != 1 || status.ScannedFiles != 1 || status.Errors != 0 {
		t.Fatalf("unexpected status: %+v", status)
	}
	if len(st.assets) != 1 {
		t.Fatalf("expected 1 asset, got %d", len(st.assets))
	}
	asset := st.assets[0]
	if asset.Type != "IMAGE" {
		t.Errorf("Type = %q, want IMAGE", asset.Type)
	}
	if asset.OriginalPath != rel {
		t.Errorf("OriginalPath = %q, want %q", asset.OriginalPath, rel)
	}
	if asset.OwnerID != "user-alice" {
		t.Errorf("OwnerID = %q, want user-alice", asset.OwnerID)
	}
	sum := sha1.Sum([]byte("path:" + rel))
	wantChecksum := base64.StdEncoding.EncodeToString(sum[:])
	if asset.Checksum != wantChecksum {
		t.Errorf("Checksum = %q, want %q", asset.Checksum, wantChecksum)
	}
	if asset.SizeBytes != int64(len(data)) {
		t.Errorf("SizeBytes = %d, want %d", asset.SizeBytes, len(data))
	}
	if asset.LocalDateTime.IsZero() {
		t.Error("LocalDateTime is zero")
	}
	if asset.Exif == nil || asset.Exif.AssetID != asset.ID {
		t.Fatalf("Exif not populated: %+v", asset.Exif)
	}
	if asset.Exif.FileSizeInByte == nil || *asset.Exif.FileSizeInByte != int64(len(data)) {
		t.Errorf("Exif.FileSizeInByte = %v, want %d", asset.Exif.FileSizeInByte, len(data))
	}
}

func TestScanSkipsJunkDirs(t *testing.T) {
	root := "immich/library"
	dav := &mockDAV{
		dirs: map[string][]storage.Entry{
			root: {
				{Name: ".hidden", IsDir: true},
				{Name: "@eaDir", IsDir: true},
				{Name: "#recycle", IsDir: true},
				{Name: "thumbs", IsDir: true},
				{Name: "backups", IsDir: true},
				{Name: "keep.jpg", Size: 100},
			},
		},
		files: map[string][]byte{root + "/keep.jpg": tinyJPEG(t)},
	}
	st := &mockStore{users: testUsers()}
	s := New(st, dav, testConfig(root))

	if err := s.ScanSync(context.Background(), false); err != nil {
		t.Fatalf("ScanSync: %v", err)
	}
	if len(dav.listCalls) == 0 || dav.listCalls[0] != root {
		t.Fatalf("library root was not listed first: %v", dav.listCalls)
	}
	for _, call := range dav.listCalls {
		if strings.HasPrefix(call, root+"/") {
			t.Fatalf("junk directory was walked: %v", dav.listCalls)
		}
	}
	if len(st.assets) != 1 {
		t.Fatalf("expected 1 asset, got %d", len(st.assets))
	}
}

func TestEncodedVideoUUIDMapping(t *testing.T) {
	root := "immich/encoded-video"
	uuid := "3f2a1b4c-5d6e-7f80-9a1b-2c3d4e5f6071"
	rel := root + "/ab/cd/" + uuid + ".mp4"
	dav := &mockDAV{
		dirs: map[string][]storage.Entry{
			root:         {{Name: "ab", IsDir: true}},
			root + "/ab": {{Name: "cd", IsDir: true}},
			root + "/ab/cd": {
				{Name: uuid + ".mp4", Size: 99},
				{Name: "no-uuid-here.mp4", Size: 98},
			},
		},
	}
	st := &mockStore{users: testUsers()}
	cfg := &config.Config{EncodedPrefix: root}
	s := New(st, dav, cfg)

	if err := s.ScanSync(context.Background(), false); err != nil {
		t.Fatalf("ScanSync: %v", err)
	}
	if got := st.encoded[uuid]; got != rel {
		t.Fatalf("encoded[%s] = %q, want %q", uuid, got, rel)
	}
	if len(st.encoded) != 1 {
		t.Fatalf("expected 1 encoded mapping, got %v", st.encoded)
	}
	if status := s.Status(); status.EncodedMapped != 1 {
		t.Fatalf("EncodedMapped = %d, want 1", status.EncodedMapped)
	}
}

func TestForceRescanReusesAssetID(t *testing.T) {
	root := "immich/library"
	rel := root + "/alice/photo.jpg"
	existing := map[string]store.PathMeta{
		rel: {ID: "asset-existing", SizeBytes: 1},
	}
	data := tinyJPEG(t)
	dav := &mockDAV{
		dirs: map[string][]storage.Entry{
			root:            {{Name: "alice", IsDir: true}},
			root + "/alice": {{Name: "photo.jpg", Size: int64(len(data))}},
		},
		files: map[string][]byte{rel: data},
	}
	st := &mockStore{users: testUsers(), existing: existing}
	s := New(st, dav, testConfig(root))

	if err := s.ScanSync(context.Background(), true); err != nil {
		t.Fatalf("ScanSync: %v", err)
	}
	if len(st.assets) != 1 || st.assets[0].ID != "asset-existing" {
		t.Fatalf("expected upsert reusing asset-existing, got %+v", st.assets)
	}
}

type blockingDAV struct {
	reached chan struct{}
	release chan struct{}
}

func (m *blockingDAV) ListDir(context.Context, string) ([]storage.Entry, error) {
	select {
	case m.reached <- struct{}{}:
	default:
	}
	<-m.release
	return nil, nil
}

func (m *blockingDAV) ListDirFunc(ctx context.Context, relDir string, fn func(storage.Entry) error) error {
	entries, err := m.ListDir(ctx, relDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := fn(entry); err != nil {
			return err
		}
	}
	return nil
}

func (m *blockingDAV) ReadRange(context.Context, string, int64, int64) ([]byte, int64, error) {
	return nil, 0, fmt.Errorf("blocking webdav: no files")
}

func TestTriggerAsyncSingleFlight(t *testing.T) {
	root := "immich/library"
	dav := &blockingDAV{reached: make(chan struct{}, 1), release: make(chan struct{})}
	st := &mockStore{users: testUsers()}
	s := New(st, dav, testConfig(root))

	if !s.TriggerAsync(false) {
		t.Fatal("first TriggerAsync returned false")
	}
	select {
	case <-dav.reached:
	case <-time.After(5 * time.Second):
		t.Fatal("background scan never reached WebDAV")
	}
	if s.TriggerAsync(false) {
		t.Fatal("second TriggerAsync returned true while running")
	}
	close(dav.release)

	deadline := time.Now().Add(5 * time.Second)
	for s.Status().Running {
		if time.Now().After(deadline) {
			t.Fatal("scan did not finish")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
