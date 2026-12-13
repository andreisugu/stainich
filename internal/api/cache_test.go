package api

// Tests for the caches that keep a thumbnail burst off SQLite and off the
// WebDAV host: the credential cache, the permanent video failure cache and the
// cached square face crops. They assert behaviour a user can notice — a revoked
// token stops working at once, a second People-tab load does no decoding, an
// HEVC clip is downloaded once instead of per tile — rather than the internals
// of each map.

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
	"github.com/andreisugu/stainich/internal/vthumb"
)

// w5CacheTestServer is a full HTTP stack whose mock storage and thumbnail cache
// the test can inspect, which the shared helpers do not expose.
type w5CacheTestServer struct {
	srv     *httptest.Server
	st      *store.Store
	mock    *w5MockDAV
	thumbs  *media.ThumbCache
	handler *Handler
}

func newCacheTestServer(t *testing.T) *w5CacheTestServer {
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
	thumbs := media.NewThumbCache(filepath.Join(dir, "thumbs"))
	handler := New(Deps{
		Config:  cfg,
		Secrets: &secrets,
		Store:   st,
		Storage: dav,
		Thumbs:  thumbs,
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return &w5CacheTestServer{srv: srv, st: st, mock: mock, thumbs: thumbs, handler: handler}
}

// putFile places an object on the mock WebDAV host under the same path a real
// upload would use.
func (m *w5MockDAV) putFile(path string, body []byte) {
	m.mu.Lock()
	m.files[path] = body
	m.types[path] = "application/octet-stream"
	m.mu.Unlock()
}

// ---------------------------------------------------------------------------
// Credential cache
// ---------------------------------------------------------------------------

func TestAuthCacheIsBoundedAndExpires(t *testing.T) {
	var cache authCacheMap
	if got := cache.get("never-seen"); got != nil {
		t.Fatalf("get on an empty cache = %v, want nil", got)
	}

	auth := &AuthContext{RawToken: "token"}
	cache.put("token", auth)
	if got := cache.get("token"); got != auth {
		t.Fatalf("get after put = %v, want the stored caller", got)
	}

	// An entry past its TTL is a miss, otherwise a revoked session would keep
	// working for as long as the process runs.
	cache.mu.Lock()
	cache.entries[sha256.Sum256([]byte("token"))] = authCacheEntry{auth: auth, at: time.Now().Add(-authCacheTTL - time.Second)}
	cache.mu.Unlock()
	if got := cache.get("token"); got != nil {
		t.Fatalf("get on an expired entry = %v, want nil", got)
	}

	// The cache cannot grow with the number of credentials presented.
	for i := 0; i < 4*authCacheMaxEntries; i++ {
		cache.put(fmt.Sprintf("credential-%d", i), &AuthContext{})
	}
	if entries := cache.len(); entries > authCacheMaxEntries {
		t.Fatalf("cache holds %d entries, want at most %d", entries, authCacheMaxEntries)
	}

	cache.clear()
	if entries := cache.len(); entries != 0 {
		t.Fatalf("cache holds %d entries after clear, want 0", entries)
	}
	if got := cache.get("token"); got != nil {
		t.Fatalf("get after clear = %v, want nil", got)
	}
}

func TestAuthCacheStopsServingRevokedCredentials(t *testing.T) {
	ts := newCacheTestServer(t)
	token, _ := signUpAdmin(t, ts.srv.URL)

	getMe := func(label string) int {
		t.Helper()
		resp, _ := w5Do(t, http.MethodGet, ts.srv.URL+"/api/users/me", token, nil, nil)
		return resp.StatusCode
	}
	// The first call fills the cache; the second proves the cache is in use.
	if code := getMe("warm caller"); code != http.StatusOK {
		t.Fatalf("users/me = %d, want 200", code)
	}
	if code := getMe("cached caller"); code != http.StatusOK {
		t.Fatalf("cached users/me = %d, want 200", code)
	}

	// Logging out deletes the session, and the cached caller must go with it.
	resp, _ := w5DoJSON(t, http.MethodPost, ts.srv.URL+"/api/auth/logout", token, nil, nil)
	w5RequireStatus(t, "logout", resp, http.StatusOK)
	if code := getMe("after logout"); code != http.StatusUnauthorized {
		t.Fatalf("users/me after logout = %d, want 401", code)
	}

	// The same holds for a session deleted from the session list.
	resp, body := w5DoJSON(t, http.MethodPost, ts.srv.URL+"/api/auth/login", "",
		map[string]any{"email": "search@example.com", "password": "password123"}, nil)
	w5RequireStatus(t, "login again", resp, http.StatusCreated, http.StatusOK)
	token = w5StringField(t, w5DecodeMap(t, body), "accessToken")
	if code := getMe("second session"); code != http.StatusOK {
		t.Fatalf("users/me with a second token = %d, want 200", code)
	}
	resp, body = w5Do(t, http.MethodGet, ts.srv.URL+"/api/sessions", token, nil, nil)
	w5RequireStatus(t, "list sessions", resp, http.StatusOK)
	sessionID := ""
	for _, raw := range w5DecodeArray(t, body) {
		session, ok := raw.(map[string]any)
		if !ok || session["current"] != true {
			continue
		}
		sessionID, _ = session["id"].(string)
	}
	if sessionID == "" {
		t.Fatalf("no current session in %s", string(body))
	}
	resp, _ = w5Do(t, http.MethodDelete, ts.srv.URL+"/api/sessions/"+sessionID, token, nil, nil)
	w5RequireStatus(t, "delete session", resp, http.StatusNoContent)
	if code := getMe("after session delete"); code != http.StatusUnauthorized {
		t.Fatalf("users/me after the session was deleted = %d, want 401", code)
	}
}

func TestAuthCacheSkipsTheSessionLookupOnABurst(t *testing.T) {
	log := installQueryCounter(t)
	ts := newCacheTestServer(t)
	token, _ := signUpAdmin(t, ts.srv.URL)

	sessionLookups := func(label string) int {
		t.Helper()
		log.reset()
		resp, _ := w5Do(t, http.MethodGet, ts.srv.URL+"/api/users/me", token, nil, nil)
		w5RequireStatus(t, label, resp, http.StatusOK)
		lookups := 0
		for _, query := range log.statements() {
			if strings.Contains(query, "FROM sessions") {
				lookups++
			}
		}
		return lookups
	}

	if lookups := sessionLookups("first request"); lookups != 1 {
		t.Fatalf("first request made %d session lookups, want 1: %v", lookups, log.statements())
	}
	for i := 0; i < 5; i++ {
		if lookups := sessionLookups(fmt.Sprintf("burst request %d", i+1)); lookups != 0 {
			t.Fatalf("burst request made %d session lookups, want 0: %v", lookups, log.statements())
		}
	}
}

// ---------------------------------------------------------------------------
// Facility helpers for the thumbnail tests
// ---------------------------------------------------------------------------

// w5VideoAsset stores a video row with no thumbnail, so a request for one goes
// through the frame decoder.
func w5VideoAsset(t *testing.T, st *store.Store, ownerID, name, mime, davPath string) *store.Asset {
	t.Helper()
	now := time.Now().UTC()
	asset := &store.Asset{
		ID: store.NewUUIDv4(), OwnerID: ownerID, Type: "VIDEO",
		OriginalPath: davPath, OriginalFileName: name, OriginalMimeType: mime,
		Checksum: "checksum-" + name, SizeBytes: 1024,
		FileCreatedAt: now, FileModifiedAt: now, LocalDateTime: now,
		CreatedAt: now, UpdatedAt: now, UpdateID: store.NewUpdateID(), Visibility: "timeline",
	}
	if err := st.UpsertAsset(asset); err != nil {
		t.Fatalf("upsert video asset %s: %v", name, err)
	}
	return asset
}

// w5FLVHEVC builds the smallest FLV the demuxer opens with an HEVC video track,
// mirroring the fixture the vthumb package tests itself with: one sequence
// header and one keyframe are enough to reach the codec guard.
func w5FLVHEVC() []byte {
	tag := func(data []byte) []byte {
		header := []byte{9, byte(len(data) >> 16), byte(len(data) >> 8), byte(len(data)), 0, 0, 0, 0, 0, 0, 0}
		header = append(header, data...)
		total := uint32(len(data) + 11)
		return append(header, byte(total>>24), byte(total>>16), byte(total>>8), byte(total))
	}
	const hevc = 12 // flv.VideoHEVC
	sequence := append([]byte{0x10 | hevc, 0, 0, 0, 0}, []byte("hvcC-config")...)
	keyframe := []byte{0x10 | hevc, 1, 0, 0, 0, 0, 0, 0, 1, 0x65}
	return append([]byte{'F', 'L', 'V', 1, 5, 0, 0, 0, 9, 0, 0, 0, 0},
		append(tag(sequence), tag(keyframe)...)...)
}

// ---------------------------------------------------------------------------
// Permanent video failures
// ---------------------------------------------------------------------------

func TestVideoPlaceholderRemembersPermanentFailures(t *testing.T) {
	ts := newCacheTestServer(t)
	token, userID := signUpAdmin(t, ts.srv.URL)

	thumbnail := func(t *testing.T, assetID string) []byte {
		t.Helper()
		resp, body := w5Do(t, http.MethodGet, ts.srv.URL+"/api/assets/"+assetID+"/thumbnail", token, nil, nil)
		w5RequireStatus(t, "video thumbnail", resp, http.StatusOK)
		if contentType := resp.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "image/jpeg") {
			t.Fatalf("video thumbnail content-type = %q, want image/jpeg", contentType)
		}
		if cache := resp.Header.Get("Cache-Control"); !strings.Contains(cache, "no-store") {
			t.Fatalf("placeholder cache-control = %q, want no-store", cache)
		}
		return body
	}

	t.Run("unsupported container", func(t *testing.T) {
		asset := w5VideoAsset(t, ts.st, userID, "clip.avi", "video/x-msvideo", "immich/library/clip.avi")
		ts.mock.putFile("/immich/library/clip.avi", []byte("RIFF....AVI LIST"))
		first := thumbnail(t, asset.ID)
		if !ts.handler.videoFailures.get(asset.ID) {
			t.Fatalf("an AVI is a permanent failure and was not remembered")
		}
		if calls := ts.mock.countCalls("GET", "/clip.avi"); calls != 0 {
			t.Fatalf("an unreadable container cost %d original reads, want 0", calls)
		}
		second := thumbnail(t, asset.ID)
		if !bytes.Equal(first, second) {
			t.Fatalf("the placeholder changed between requests")
		}
	})

	t.Run("unsupported codec", func(t *testing.T) {
		if !vthumb.Enabled() {
			t.Skip("this build has no video decoder, so no codec failure to remember")
		}
		asset := w5VideoAsset(t, ts.st, userID, "clip.flv", "video/x-flv", "immich/library/clip.flv")
		ts.mock.putFile("/immich/library/clip.flv", w5FLVHEVC())
		first := thumbnail(t, asset.ID)
		reads := ts.mock.countCalls("GET", "/clip.flv")
		if reads == 0 {
			t.Fatalf("the first request never read the original, so nothing was decoded")
		}
		if !ts.handler.videoFailures.get(asset.ID) {
			t.Fatalf("an unsupported codec is a permanent failure and was not remembered")
		}
		second := thumbnail(t, asset.ID)
		if again := ts.mock.countCalls("GET", "/clip.flv"); again != reads {
			t.Fatalf("a repeat request re-read the original: %d reads, want %d", again, reads)
		}
		if !bytes.Equal(first, second) {
			t.Fatalf("the placeholder changed between requests")
		}
	})

	t.Run("transient failure is not remembered", func(t *testing.T) {
		if !vthumb.Enabled() {
			t.Skip("this build has no video decoder, so the original is never fetched")
		}
		asset := w5VideoAsset(t, ts.st, userID, "missing.flv", "video/x-flv", "immich/library/missing.flv")
		thumbnail(t, asset.ID)
		if ts.handler.videoFailures.get(asset.ID) {
			t.Fatalf("a missing original was remembered as a permanent failure, so recovery could never happen")
		}
		// Once the file is there the frame path is tried again.
		ts.mock.putFile("/immich/library/missing.flv", w5FLVHEVC())
		thumbnail(t, asset.ID)
		if calls := ts.mock.countCalls("GET", "/missing.flv"); calls == 0 {
			t.Fatalf("the recovered video was never read again")
		}
	})
}

// ---------------------------------------------------------------------------
// Upload dedup and decode slot
// ---------------------------------------------------------------------------

// w5SHA1Header formats a payload's SHA-1 the way x-immich-checksum carries it.
func w5SHA1Header(data []byte) string {
	sum := sha1.Sum(data)
	return hex.EncodeToString(sum[:])
}

func TestUploadHeaderChecksumDeduplicatesBeforeSpooling(t *testing.T) {
	ts := newCacheTestServer(t)
	token, _ := signUpAdmin(t, ts.srv.URL)

	photo := w5JPEG(t, 40, 90, 160)
	resp, body := w5MultipartUpload(t, ts.srv.URL+"/api/assets", token, "photo.jpg", time.Now().UTC(), photo, nil)
	w5RequireStatus(t, "upload", resp, http.StatusCreated)
	assetID := w5StringField(t, w5DecodeMap(t, body), "id")

	resp, body = w5Do(t, http.MethodPost, ts.srv.URL+"/api/assets", token, nil,
		map[string]string{"x-immich-checksum": w5SHA1Header(photo)})
	w5RequireStatus(t, "duplicate upload", resp, http.StatusOK)
	duplicate := w5DecodeMap(t, body)
	if duplicate["status"] != "duplicate" || duplicate["id"] != assetID {
		t.Fatalf("duplicate response = %#v, want the stored asset", duplicate)
	}
	// The request carried no body at all: one copy on WebDAV proves the answer
	// came from the header, before the upload was spooled.
	if copies := ts.mock.countSuffix("photo.jpg"); copies != 1 {
		t.Fatalf("the duplicate upload wrote the original again: %d copies", copies)
	}

	// A checksum the server does not know is not a duplicate, and an upload with
	// no multipart body is still refused.
	resp, _ = w5Do(t, http.MethodPost, ts.srv.URL+"/api/assets", token, nil,
		map[string]string{"x-immich-checksum": w5SHA1Header([]byte("a file the server has never seen"))})
	w5RequireStatus(t, "unknown checksum without a body", resp, http.StatusBadRequest)
}

// TestUploadDoesNotWaitForTheDecodeSlot is the 60 s upload timeout, pinned. A
// phone backing up a first batch posts four photos at once while the grid and the
// OCR workers hold the one process-wide decode slot; the upload used to queue for
// that slot to render a tile inline, so the request died at the client's 60 s
// timeout with the CPU quota shared by everything else. The upload now answers
// without decoding, and the tile is rendered on its first request — still one
// decode at a time, which is the half of the contract that has to survive.
func TestUploadDoesNotWaitForTheDecodeSlot(t *testing.T) {
	ts := newCacheTestServer(t)
	token, _ := signUpAdmin(t, ts.srv.URL)

	// Hold the only decode slot, the way a grid thumbnail does while it renders.
	w5DecodeSlots <- struct{}{}
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		<-w5DecodeSlots
	}
	defer release()

	var payload bytes.Buffer
	writer := multipart.NewWriter(&payload)
	if err := writer.WriteField("deviceAssetId", "device-asset-slot.jpg"); err != nil {
		t.Fatalf("write field: %v", err)
	}
	if err := writer.WriteField("filename", "slot.jpg"); err != nil {
		t.Fatalf("write field: %v", err)
	}
	part, err := writer.CreateFormFile("assetData", "slot.jpg")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := part.Write(w5JPEG(t, 200, 30, 60)); err != nil {
		t.Fatalf("write file part: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}

	// The upload does not decode, so it answers 201 with the slot still held. The
	// client timeout is what makes a regression fail fast instead of hanging.
	client := &http.Client{Timeout: 15 * time.Second}
	req, err := http.NewRequest(http.MethodPost, ts.srv.URL+"/api/assets", bytes.NewReader(payload.Bytes()))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("upload with the decode slot held: %v", err)
	}
	uploaded, readErr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if readErr != nil {
		t.Fatalf("read the upload response: %v", readErr)
	}
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload with the decode slot held = %d, want 201 (%s)", resp.StatusCode, uploaded)
	}
	assetID := w5StringField(t, w5DecodeMap(t, uploaded), "id")
	if _, ok := ts.thumbs.Exists(assetID, "thumbnail"); ok {
		t.Fatalf("the upload rendered a thumbnail, want the tile deferred to its first request")
	}

	// The tile still waits for the slot, then renders.
	status := make(chan int, 1)
	go func() {
		target := ts.srv.URL + "/api/assets/" + assetID + "/thumbnail"
		req, err := http.NewRequest(http.MethodGet, target, nil)
		if err != nil {
			status <- 0
			return
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			status <- 0
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		status <- resp.StatusCode
	}()
	select {
	case code := <-status:
		t.Fatalf("the thumbnail answered %d while the decode slot was held", code)
	case <-time.After(500 * time.Millisecond):
	}
	release()
	select {
	case code := <-status:
		if code != http.StatusOK {
			t.Fatalf("thumbnail after the slot was released = %d, want 200", code)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the thumbnail never finished after the decode slot was released")
	}
}

// ---------------------------------------------------------------------------
// Face crops
// ---------------------------------------------------------------------------

// TestPersonThumbnailServesTheCachedFaceCrop proves the People tab stops
// decoding: the second request is answered from the cache after the source
// thumbnail has been deleted, so no decode or crop can have happened.
func TestPersonThumbnailServesTheCachedFaceCrop(t *testing.T) {
	ts := newCacheTestServer(t)
	token, userID := signUpAdmin(t, ts.srv.URL)

	photo := w5JPEG(t, 90, 40, 20)
	resp, body := w5MultipartUpload(t, ts.srv.URL+"/api/assets", token, "face.jpg", time.Now().UTC(), photo, nil)
	w5RequireStatus(t, "upload", resp, http.StatusCreated)
	assetID := w5StringField(t, w5DecodeMap(t, body), "id")

	personID := store.NewUUIDv4()
	if err := ts.st.UpsertPerson(&store.Person{ID: personID, OwnerID: userID, Name: "Alice"}); err != nil {
		t.Fatalf("upsert person: %v", err)
	}
	if err := ts.st.UpsertAssetFace(&store.AssetFace{
		AssetID: assetID, PersonID: &personID, OwnerID: userID,
		ImageWidth: 96, ImageHeight: 64,
		BoundingBoxX1: 10, BoundingBoxY1: 10, BoundingBoxX2: 40, BoundingBoxY2: 40,
		SourceType: "machine-learning", IsVisible: true,
	}); err != nil {
		t.Fatalf("upsert face: %v", err)
	}
	face, err := ts.st.GetFaceForPerson(userID, personID, "")
	if err != nil || face == nil {
		t.Fatalf("GetFaceForPerson: %v (%v)", err, face)
	}

	crop := func(label string) []byte {
		t.Helper()
		resp, body := w5Do(t, http.MethodGet, ts.srv.URL+"/api/people/"+personID+"/thumbnail", token, nil, nil)
		w5RequireStatus(t, label+" person thumbnail", resp, http.StatusOK)
		if contentType := resp.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "image/jpeg") {
			t.Fatalf("%s person thumbnail content-type = %q, want image/jpeg", label, contentType)
		}
		if len(body) < 2 || body[0] != 0xFF || body[1] != 0xD8 {
			t.Fatalf("%s person thumbnail is not a JPEG", label)
		}
		return body
	}

	first := crop("first")
	if _, ok := ts.thumbs.Exists(face.ID, "face"); !ok {
		t.Fatalf("the face crop was not written to the thumbnail cache")
	}

	// With the source thumbnail gone, only the cached crop can answer.
	if err := os.Remove(ts.thumbs.PathFor(assetID, "thumbnail")); err != nil {
		t.Fatalf("remove cached thumbnail: %v", err)
	}
	second := crop("second")
	if !bytes.Equal(first, second) {
		t.Fatalf("the cached crop differs from the first response (%d vs %d bytes)", len(second), len(first))
	}
}

// TestPersonThumbnailCachedCropSkipsTheExifQuery: the avatar path used to load
// the asset with its exif row only to serve a static file, so a People-tab load
// cost two statements per face. The statement count is the guard, not the clock:
// a cached hit may read the asset row (it owns and types the response) but must
// not touch asset_exif. The uncropped fallback still answers, which is where the
// orientation is actually needed.
func TestPersonThumbnailCachedCropSkipsTheExifQuery(t *testing.T) {
	log := installQueryCounter(t)
	ts := newCacheTestServer(t)
	token, userID := signUpAdmin(t, ts.srv.URL)

	photo := w5JPEG(t, 90, 40, 20)
	resp, body := w5MultipartUpload(t, ts.srv.URL+"/api/assets", token, "exif.jpg", time.Now().UTC(), photo, nil)
	w5RequireStatus(t, "upload", resp, http.StatusCreated)
	assetID := w5StringField(t, w5DecodeMap(t, body), "id")

	personID := store.NewUUIDv4()
	if err := ts.st.UpsertPerson(&store.Person{ID: personID, OwnerID: userID, Name: "Bob"}); err != nil {
		t.Fatalf("upsert person: %v", err)
	}
	if err := ts.st.UpsertAssetFace(&store.AssetFace{
		AssetID: assetID, PersonID: &personID, OwnerID: userID,
		ImageWidth: 96, ImageHeight: 64,
		BoundingBoxX1: 10, BoundingBoxY1: 10, BoundingBoxX2: 40, BoundingBoxY2: 40,
		SourceType: "machine-learning", IsVisible: true,
	}); err != nil {
		t.Fatalf("upsert face: %v", err)
	}
	face, err := ts.st.GetFaceForPerson(userID, personID, "")
	if err != nil || face == nil {
		t.Fatalf("GetFaceForPerson: %v (%v)", err, face)
	}

	avatar := func(label string) {
		t.Helper()
		resp, body := w5Do(t, http.MethodGet, ts.srv.URL+"/api/people/"+personID+"/thumbnail", token, nil, nil)
		w5RequireStatus(t, label+" person thumbnail", resp, http.StatusOK)
		if len(body) < 2 || body[0] != 0xFF || body[1] != 0xD8 {
			t.Fatalf("%s person thumbnail is not a JPEG", label)
		}
	}
	exifQueries := func() []string {
		var hits []string
		for _, query := range log.statements() {
			if strings.Contains(query, "asset_exif") {
				hits = append(hits, query)
			}
		}
		return hits
	}

	// A miss builds and caches the crop; it may read anything it needs.
	avatar("first")
	if _, ok := ts.thumbs.Exists(face.ID, "face"); !ok {
		t.Fatalf("the face crop was not written to the thumbnail cache")
	}
	log.reset()
	avatar("cached")
	if hits := exifQueries(); len(hits) != 0 {
		t.Fatalf("a cached avatar issued %d asset_exif statements: %v", len(hits), hits)
	}

	// The uncropped fallback: with the crop and the source thumbnail gone, the
	// only answer left is the rendered thumbnail, which is where the exif row is
	// fetched again.
	if err := os.Remove(ts.thumbs.PathFor(face.ID, "face")); err != nil {
		t.Fatalf("remove cached crop: %v", err)
	}
	if err := os.Remove(ts.thumbs.PathFor(assetID, "thumbnail")); err != nil {
		t.Fatalf("remove cached thumbnail: %v", err)
	}
	log.reset()
	avatar("uncropped")
}
