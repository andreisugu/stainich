package api

// The two halves of what a phone asks for and used to get wrong.
//
// ?size=original and ?size=fullsize are the "show me the real picture" sizes, so
// they must answer with the original's bytes: a 1440px re-encode of a 50MP photo
// is both slower and worse than the file itself. A container the browser cannot
// decode is the one exception, and it still has to answer.
//
// Avatars are the other half: the mobile client uploads a HEIC selfie, which the
// old http.DetectContentType gate refused with a 400 the user saw as "upload
// failed", and it fetches the avatar back with a cache-busting query that the old
// response answered with "immutable" whether it was versioned or not.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// ---------------------------------------------------------------------------
// Fixture
// ---------------------------------------------------------------------------

// w5ProfileServer is a full HTTP stack whose data directory the test can inspect,
// which is where an uploaded avatar lands. No stream base URL is configured, so
// w5ServeStream answers auto mode with the proxy: an original arrives as bytes on
// this origin instead of a 302 to a signed URL the test cannot follow.
type w5ProfileServer struct {
	server  *httptest.Server
	handler *Handler
	st      *store.Store
	dav     *w5MockDAV
	token   string
	userID  string
	dataDir string
}

func newProfileServer(t *testing.T) *w5ProfileServer {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{DataDir: dir, StreamTTLSeconds: 21600}
	user, err := st.CreateUser("avatar@example.com", "Avatar", "pw-for-tests", true, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	token, _, err := st.CreateSession(user.ID, "web", "linux", "test")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	mock := w5NewMockDAV()
	t.Cleanup(mock.close)
	dav, err := storage.NewClient(mock.srv.URL, "stainich", "secret", "", "", 6*time.Hour)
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
	return &w5ProfileServer{
		server: server, handler: handler, st: st, dav: mock,
		token: token, userID: user.ID, dataDir: dir,
	}
}

// addAsset places one original on the mock storage host and the row that names
// it, which is all a thumbnail or a stream request needs.
func (s *w5ProfileServer) addAsset(t *testing.T, relPath, name string, data []byte, assetType, mimeType string) string {
	t.Helper()
	s.dav.mu.Lock()
	s.dav.files["/"+relPath] = data
	s.dav.types["/"+relPath] = mimeType
	s.dav.mu.Unlock()

	now := time.Now().UTC()
	asset := &store.Asset{
		OwnerID:          s.userID,
		DeviceAssetID:    name,
		DeviceID:         "device-1",
		Type:             assetType,
		OriginalPath:     relPath,
		OriginalFileName: name,
		OriginalMimeType: mimeType,
		Checksum:         "checksum-" + name,
		FileCreatedAt:    now,
		FileModifiedAt:   now,
		SizeBytes:        int64(len(data)),
	}
	if err := s.st.UpsertAsset(asset); err != nil {
		t.Fatalf("upsert asset %q: %v", name, err)
	}
	return asset.ID
}

// get issues one authenticated request against the fixture server, with the
// caller's own headers layered on top.
func (s *w5ProfileServer) get(t *testing.T, target, token string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	return w5Do(t, http.MethodGet, s.server.URL+target, token, nil, headers)
}

// w5ProfileUploadBody builds the multipart body a phone posts for an avatar. The
// part's Content-Type is a parameter because the client sometimes sends
// application/octet-stream for a JPEG, which the server must not believe.
func w5ProfileUploadBody(t *testing.T, field, filename, partType string, data []byte) (io.Reader, string) {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition",
		fmt.Sprintf(`form-data; name=%q; filename=%q`, field, filename))
	if partType != "" {
		header.Set("Content-Type", partType)
	}
	part, err := writer.CreatePart(header)
	if err != nil {
		t.Fatalf("create part: %v", err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatalf("write part: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	return bytes.NewReader(buf.Bytes()), writer.FormDataContentType()
}

// upload posts one avatar and returns the response and its body.
func (s *w5ProfileServer) upload(t *testing.T, field, filename, partType string, data []byte) (*http.Response, []byte) {
	t.Helper()
	body, contentType := w5ProfileUploadBody(t, field, filename, partType, data)
	return w5Do(t, http.MethodPost, s.server.URL+"/api/users/profile-image", s.token,
		body, map[string]string{"Content-Type": contentType})
}

// ---------------------------------------------------------------------------
// Synthetic phone images
// ---------------------------------------------------------------------------

// w5FTYPImage builds the ISO base media header a HEIC, an AVIF or a JPEG XL file
// starts with: the box size, "ftyp", the major brand and the compatible brands.
func w5FTYPImage(major string, compatible ...string) []byte {
	payload := []byte(major)
	payload = append(payload, 0, 0, 0, 0) // minor version
	for _, brand := range compatible {
		payload = append(payload, brand...)
	}
	out := make([]byte, 8, 8+len(payload))
	binary.BigEndian.PutUint32(out, uint32(8+len(payload)))
	copy(out[4:], "ftyp")
	out = append(out, payload...)
	// The mdat a real file carries, so the bytes are not a bare header.
	mdat := make([]byte, 8)
	binary.BigEndian.PutUint32(mdat, 16)
	copy(mdat[4:], "mdat")
	return append(out, append(mdat, bytes.Repeat([]byte{0x11}, 8)...)...)
}

// w5PNG returns a real, decodable PNG.
func w5PNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.Set(x, y, color.RGBA{R: 20, G: 140, B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

// w5WebP returns a RIFF/WEBP container. The server never decodes an avatar, so a
// header is all the retrieval path needs.
func w5WebP() []byte {
	out := []byte("RIFF")
	size := make([]byte, 4)
	binary.LittleEndian.PutUint32(size, 12)
	out = append(out, size...)
	out = append(out, []byte("WEBPVP8 ")...)
	return append(out, bytes.Repeat([]byte{0x22}, 8)...)
}

// w5GIF returns a one-pixel GIF89a.
func w5GIF() []byte {
	return []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff" +
		"!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;")
}

// w5BMP returns a minimal BMP header.
func w5BMP() []byte {
	return append([]byte("BM"), bytes.Repeat([]byte{0x33}, 40)...)
}

// ---------------------------------------------------------------------------
// The avatar sniffer
// ---------------------------------------------------------------------------

func TestDetectProfileImageFormat(t *testing.T) {
	cases := []struct {
		name string
		head []byte
		ext  string
		mime string
		ok   bool
	}{
		{"png", append([]byte("\x89PNG\r\n\x1a\n"), 0, 0, 0, 0), ".png", "image/png", true},
		{"jpeg", []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10}, ".jpg", "image/jpeg", true},
		{"webp", w5WebP(), ".webp", "image/webp", true},
		{"gif87", []byte("GIF87a\x01\x00\x01\x00"), ".gif", "image/gif", true},
		{"gif89", w5GIF(), ".gif", "image/gif", true},
		{"bmp", w5BMP(), ".bmp", "image/bmp", true},
		{"jxl codestream", []byte{0xff, 0x0a, 0x08, 0x00}, ".jxl", "image/jxl", true},
		{"heic", w5FTYPImage("heic", "mif1", "heic"), ".heic", "image/heic", true},
		{"heif mif1 with heic compatible", w5FTYPImage("mif1", "heic"), ".heic", "image/heic", true},
		{"avif", w5FTYPImage("avif", "mif1", "miaf"), ".avif", "image/avif", true},
		{"avif behind a generic major brand", w5FTYPImage("mif1", "miaf", "avif"), ".avif", "image/avif", true},
		{"jxl container", w5FTYPImage("jxl ", "jxs "), ".jxl", "image/jxl", true},
		{"mp4 is not an image", w5FTYPImage("isom", "mp42"), "", "", false},
		{"text", []byte("<html>not an image</html>"), "", "", false},
		{"empty", nil, "", "", false},
		{"truncated ftyp", []byte{0, 0, 0, 16, 'f', 't', 'y', 'p', 'h'}, "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ext, mimeType, ok := detectProfileImageFormat(tc.head)
			if ok != tc.ok || ext != tc.ext || mimeType != tc.mime {
				t.Fatalf("detectProfileImageFormat(%q) = %q, %q, %v; want %q, %q, %v",
					tc.name, ext, mimeType, ok, tc.ext, tc.mime, tc.ok)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Avatar upload and retrieval
// ---------------------------------------------------------------------------

// TestProfileImageRoundTripsPhoneFormats is the mobile report in one test: a HEIC
// or an AVIF selfie is a legitimate avatar, a JPEG posted as
// application/octet-stream is still a JPEG, and every accepted format comes back
// byte for byte with the type the format actually is.
func TestProfileImageRoundTripsPhoneFormats(t *testing.T) {
	ts := newProfileServer(t)

	cases := []struct {
		name     string
		filename string
		partType string
		field    string
		data     []byte
		wantMime string
	}{
		{"jpeg as file", "avatar.jpg", "image/jpeg", "file", w5JPEG(t, 10, 20, 30), "image/jpeg"},
		{"jpeg sent as octet-stream", "avatar.jpg", "application/octet-stream", "file", w5JPEG(t, 40, 50, 60), "image/jpeg"},
		{"jpeg under another field name", "avatar.jpg", "image/jpeg", "photo", w5JPEG(t, 60, 70, 80), "image/jpeg"},
		{"png", "avatar.png", "image/png", "file", w5PNG(t), "image/png"},
		{"webp", "avatar.webp", "image/webp", "file", w5WebP(), "image/webp"},
		{"gif", "avatar.gif", "image/gif", "file", w5GIF(), "image/gif"},
		{"bmp", "avatar.bmp", "image/bmp", "file", w5BMP(), "image/bmp"},
		{"heic", "IMG_0001.HEIC", "", "file", w5FTYPImage("heic", "mif1", "heic"), "image/heic"},
		{"avif", "IMG_0002.avif", "", "file", w5FTYPImage("avif", "mif1", "miaf"), "image/avif"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := ts.upload(t, tc.field, tc.filename, tc.partType, tc.data)
			w5RequireStatus(t, "upload", resp, http.StatusCreated)
			created := w5DecodeMap(t, body)
			stored := w5StringField(t, created, "profileImagePath")
			if _, err := os.Stat(stored); err != nil {
				t.Fatalf("the upload did not write %q: %v", stored, err)
			}

			got, fetched := ts.get(t, "/api/users/"+ts.userID+"/profile-image", ts.token, nil)
			w5RequireStatus(t, "retrieve", got, http.StatusOK)
			if !bytes.Equal(fetched, tc.data) {
				t.Fatalf("retrieved %d bytes, want the %d uploaded", len(fetched), len(tc.data))
			}
			if contentType := got.Header.Get("Content-Type"); contentType != tc.wantMime {
				t.Fatalf("content-type = %q, want %q", contentType, tc.wantMime)
			}
			// Unversioned: a day, so a replaced avatar shows up on its own.
			if cache := got.Header.Get("Cache-Control"); cache != profileImageCacheControl {
				t.Fatalf("unversioned cache-control = %q, want %q", cache, profileImageCacheControl)
			}
			if modified := got.Header.Get("Last-Modified"); modified == "" {
				t.Fatal("an unversioned avatar must carry Last-Modified so a client can revalidate")
			}

			// Versioned: the URL names one exact avatar, so it never changes.
			changedAt, _ := created["profileChangedAt"].(string)
			if changedAt == "" {
				t.Fatalf("upload payload carried no profileChangedAt: %#v", created)
			}
			versioned, again := ts.get(t,
				"/api/users/"+ts.userID+"/profile-image?updatedAt="+changedAt, ts.token, nil)
			w5RequireStatus(t, "retrieve versioned", versioned, http.StatusOK)
			if !bytes.Equal(again, tc.data) {
				t.Fatal("the versioned URL answered with different bytes")
			}
			if cache := versioned.Header.Get("Cache-Control"); cache != "private, max-age=31536000, immutable" {
				t.Fatalf("versioned cache-control = %q, want immutable", cache)
			}
		})
	}
}

// TestProfileImageUploadRejectsOversizedBody pins the 32 MiB ceiling and its own
// status code: a client that sends a 40MP original has to be told the body was
// too large, not that the image was unsupported.
func TestProfileImageUploadRejectsOversizedBody(t *testing.T) {
	ts := newProfileServer(t)

	body, contentType := w5OversizedProfileBody(t)
	resp, _ := w5Do(t, http.MethodPost, ts.server.URL+"/api/users/profile-image", ts.token,
		body, map[string]string{"Content-Type": contentType})
	w5RequireStatus(t, "oversized upload", resp, http.StatusRequestEntityTooLarge)

	// Nothing may be left behind: a rejected upload has no file to orphan.
	if leftovers := w5AvatarFiles(t, ts.dataDir, ts.userID); len(leftovers) != 0 {
		t.Fatalf("a rejected upload left %d files behind: %v", len(leftovers), leftovers)
	}
}

// TestProfileImageUploadRejectsNonImage keeps the sniffer honest in the other
// direction: a body that is not an image at all is still a 400.
func TestProfileImageUploadRejectsNonImage(t *testing.T) {
	ts := newProfileServer(t)
	resp, body := ts.upload(t, "file", "notes.txt", "text/plain",
		[]byte("this is not a photograph, it is a text file pretending to be one"))
	w5RequireStatus(t, "non-image upload", resp, http.StatusBadRequest)
	if !bytes.Contains(bytes.ToLower(body), []byte("unsupported")) {
		t.Fatalf("rejection body = %s, want an unsupported-type message", string(body))
	}
}

// TestProfileImageRequiresAuth covers both halves of the auth change: an
// anonymous request is refused, and a shared-link viewer - who is not the owner -
// can still render the owner's avatar.
func TestProfileImageRequiresAuth(t *testing.T) {
	ts := newProfileServer(t)
	if resp, _ := ts.upload(t, "file", "avatar.jpg", "image/jpeg", w5JPEG(t, 1, 2, 3)); resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload status = %d, want 201", resp.StatusCode)
	}

	anonymous, _ := ts.get(t, "/api/users/"+ts.userID+"/profile-image", "", nil)
	w5RequireStatus(t, "anonymous retrieve", anonymous, http.StatusUnauthorized)

	anonymousUpload, _ := w5Do(t, http.MethodPost, ts.server.URL+"/api/users/profile-image",
		"", nil, nil)
	w5RequireStatus(t, "anonymous upload", anonymousUpload, http.StatusUnauthorized)

	link := &store.SharedLink{
		ID:     store.NewUUIDv4(),
		Key:    "share-key-" + store.NewUUIDv4(),
		UserID: ts.userID,
		Type:   "INDIVIDUAL",
	}
	if err := ts.st.CreateSharedLink(link); err != nil {
		t.Fatalf("create shared link: %v", err)
	}
	shared, body := ts.get(t, "/api/users/"+ts.userID+"/profile-image", "",
		map[string]string{"x-immich-share-key": link.Key})
	w5RequireStatus(t, "shared-link retrieve", shared, http.StatusOK)
	if len(body) == 0 {
		t.Fatal("a shared-link viewer got no avatar bytes")
	}
}

// TestProfileImageDeleteClearsTheFileAndThePath walks the whole lifecycle: the
// delete is a 204, the file is gone from disk, the URL is a 404, and
// /api/users/me no longer advertises an image whose bytes do not exist.
func TestProfileImageDeleteClearsTheFileAndThePath(t *testing.T) {
	ts := newProfileServer(t)

	resp, body := ts.upload(t, "file", "avatar.jpg", "image/jpeg", w5JPEG(t, 9, 9, 9))
	w5RequireStatus(t, "upload", resp, http.StatusCreated)
	stored := w5StringField(t, w5DecodeMap(t, body), "profileImagePath")

	me, meBody := ts.get(t, "/api/users/me", ts.token, nil)
	w5RequireStatus(t, "GET /api/users/me", me, http.StatusOK)
	if path, _ := w5DecodeMap(t, meBody)["profileImagePath"].(string); path != stored {
		t.Fatalf("profileImagePath = %q, want the stored path %q", path, stored)
	}

	del, _ := w5Do(t, http.MethodDelete, ts.server.URL+"/api/users/profile-image", ts.token, nil, nil)
	w5RequireStatus(t, "DELETE /api/users/profile-image", del, http.StatusNoContent)

	if _, err := os.Stat(stored); !os.IsNotExist(err) {
		t.Fatalf("the avatar file survived the delete: err = %v", err)
	}
	gone, _ := ts.get(t, "/api/users/"+ts.userID+"/profile-image", ts.token, nil)
	w5RequireStatus(t, "retrieve after delete", gone, http.StatusNotFound)

	me, meBody = ts.get(t, "/api/users/me", ts.token, nil)
	w5RequireStatus(t, "GET /api/users/me after delete", me, http.StatusOK)
	if path, _ := w5DecodeMap(t, meBody)["profileImagePath"].(string); path != "" {
		t.Fatalf("profileImagePath after delete = %q, want empty", path)
	}
	if leftovers := w5AvatarFiles(t, ts.dataDir, ts.userID); len(leftovers) != 0 {
		t.Fatalf("the delete left %d files behind: %v", len(leftovers), leftovers)
	}
}

// w5AvatarFiles lists what an avatar directory holds, which is how a test proves
// an upload or a delete cleaned up completely rather than only updating a row.
func w5AvatarFiles(t *testing.T, dataDir, userID string) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dataDir, "avatars", userID))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read avatar directory: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	return names
}

// w5FillerReader is an endless body of JPEG-ish bytes, so an oversized upload
// costs no allocation of its own size.
type w5FillerReader struct{}

func (w5FillerReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = 0xff
	}
	return len(p), nil
}

// w5OversizedProfileBody streams one multipart part past the 32 MiB ceiling
// without ever holding it in memory. It starts with a JPEG header, so the request
// is refused for its size and not by the sniffer: a body that is not an image is
// a 400, and this test is about the 413.
func w5OversizedProfileBody(t *testing.T) (io.Reader, string) {
	t.Helper()
	const boundary = "----stainich-oversized-profile"
	head := fmt.Sprintf("--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"huge.jpg\"\r\n"+
		"Content-Type: image/jpeg\r\n\r\n", boundary)
	tail := fmt.Sprintf("\r\n--%s--\r\n", boundary)
	body := io.MultiReader(
		strings.NewReader(head+"\xff\xd8\xff\xe0"),
		io.LimitReader(w5FillerReader{}, int64(profileImageMaxBytes)+1),
		strings.NewReader(tail),
	)
	return body, "multipart/form-data; boundary=" + boundary
}

// ---------------------------------------------------------------------------
// ?size=original and ?size=fullsize
// ---------------------------------------------------------------------------

// TestThumbnailOriginalAndFullsizeStreamTheOriginalBytes is the point of the
// first fix: both sizes answer with the file that was uploaded, byte for byte, and
// mark it immutable. A resized re-encode fails every one of these assertions.
func TestThumbnailOriginalAndFullsizeStreamTheOriginalBytes(t *testing.T) {
	ts := newProfileServer(t)
	photo := w5SolidJPEG(t, 800, 600)
	assetID := ts.addAsset(t, "immich/library/big.jpg", "big.jpg", photo, "IMAGE", "image/jpeg")

	for _, size := range []string{"original", "fullsize", "full"} {
		t.Run(size, func(t *testing.T) {
			resp, body := ts.get(t, "/api/assets/"+assetID+"/thumbnail?size="+size, ts.token, nil)
			w5RequireStatus(t, "thumbnail?size="+size, resp, http.StatusOK)
			if !bytes.Equal(body, photo) {
				t.Fatalf("?size=%s answered %d bytes, want the %d uploaded bytes unmodified",
					size, len(body), len(photo))
			}
			if contentType := resp.Header.Get("Content-Type"); contentType != "image/jpeg" {
				t.Fatalf("content-type = %q, want image/jpeg", contentType)
			}
			if cache := resp.Header.Get("Cache-Control"); cache != "private, max-age=31536000, immutable" {
				t.Fatalf("cache-control = %q, want immutable", cache)
			}
		})
	}

	// The tile the grid draws is still a 250px re-encode, so the fix did not turn
	// every thumbnail request into a full-size download.
	resp, tile := ts.get(t, "/api/assets/"+assetID+"/thumbnail?size=thumbnail", ts.token, nil)
	w5RequireStatus(t, "thumbnail?size=thumbnail", resp, http.StatusOK)
	dims, err := jpeg.DecodeConfig(bytes.NewReader(tile))
	if err != nil {
		t.Fatalf("the tile is not a decodable JPEG: %v", err)
	}
	if dims.Width != 250 {
		t.Fatalf("tile width = %d, want 250", dims.Width)
	}
	if bytes.Equal(tile, photo) {
		t.Fatal("?size=thumbnail answered with the original")
	}
}

// TestThumbnailFullsizeRAWFallsBackToThePreview: a RAW is not something a browser
// can draw, so the full-size request gets the camera's JPEG preview instead - and
// gets it fast, because the preview is a byte range of the original.
func TestThumbnailFullsizeRAWFallsBackToThePreview(t *testing.T) {
	ts := newProfileServer(t)
	preview := w5SolidJPEG(t, 1600, 1200)
	raw := w5DNG(t, preview, 8<<10, 64<<10)
	assetID := ts.addAsset(t, "immich/library/shot.dng", "shot.dng", raw, "IMAGE", "image/x-adobe-dng")

	resp, body := ts.get(t, "/api/assets/"+assetID+"/thumbnail?size=fullsize", ts.token, nil)
	w5RequireStatus(t, "RAW fullsize", resp, http.StatusOK)
	if contentType := resp.Header.Get("Content-Type"); contentType != "image/jpeg" {
		t.Fatalf("RAW fullsize content-type = %q, want image/jpeg", contentType)
	}
	if len(body) < 2 || body[0] != 0xFF || body[1] != 0xD8 {
		t.Fatalf("RAW fullsize answered %d bytes that are not a JPEG", len(body))
	}
	if bytes.Equal(body, raw) {
		t.Fatal("a RAW container was streamed to a browser that cannot decode it")
	}

	// ?size=original has no fallback: the client asked for the file itself.
	resp, original := ts.get(t, "/api/assets/"+assetID+"/thumbnail?size=original", ts.token, nil)
	w5RequireStatus(t, "RAW original", resp, http.StatusOK)
	if !bytes.Equal(original, raw) {
		t.Fatalf("?size=original answered %d bytes, want the %d uploaded bytes", len(original), len(raw))
	}
}

// TestOriginalStreamIsCacheable pins the header the mobile client needs to stop
// re-downloading what it has already viewed.
func TestOriginalStreamIsCacheable(t *testing.T) {
	ts := newProfileServer(t)
	photo := w5SolidJPEG(t, 640, 480)
	assetID := ts.addAsset(t, "immich/library/cached.jpg", "cached.jpg", photo, "IMAGE", "image/jpeg")

	resp, body := ts.get(t, "/api/assets/"+assetID+"/original", ts.token, nil)
	w5RequireStatus(t, "GET /api/assets/{id}/original", resp, http.StatusOK)
	if !bytes.Equal(body, photo) {
		t.Fatalf("original answered %d bytes, want %d", len(body), len(photo))
	}
	if cache := resp.Header.Get("Cache-Control"); cache != "private, max-age=31536000, immutable" {
		t.Fatalf("original cache-control = %q, want private, max-age=31536000, immutable", cache)
	}
	if ranges := resp.Header.Get("Accept-Ranges"); ranges != "bytes" {
		t.Fatalf("accept-ranges = %q, want bytes", ranges)
	}

	// A range read is still a 206 and carries the same policy.
	ranged, head := ts.get(t, "/api/assets/"+assetID+"/original", ts.token,
		map[string]string{"Range": "bytes=0-63"})
	w5RequireStatus(t, "range GET", ranged, http.StatusPartialContent)
	if !bytes.Equal(head, photo[:64]) {
		t.Fatal("the ranged read did not answer with the head of the original")
	}
	if cache := ranged.Header.Get("Cache-Control"); cache != "private, max-age=31536000, immutable" {
		t.Fatalf("ranged cache-control = %q, want immutable", cache)
	}
}

// TestPersonThumbnailCacheControl pins the People-tab policy: a week when the URL
// has no version, a year when it has one, and Last-Modified on the unversioned
// answer so the week can end in a 304 instead of a re-render.
func TestPersonThumbnailCacheControl(t *testing.T) {
	ts := newProfileServer(t)
	photo := w5SolidJPEG(t, 800, 600)
	assetID := ts.addAsset(t, "immich/library/face.jpg", "face.jpg", photo, "IMAGE", "image/jpeg")

	personID := store.NewUUIDv4()
	if err := ts.st.UpsertPerson(&store.Person{ID: personID, OwnerID: ts.userID, Name: "Alice"}); err != nil {
		t.Fatalf("upsert person: %v", err)
	}
	if err := ts.st.UpsertAssetFace(&store.AssetFace{
		AssetID: assetID, PersonID: &personID, OwnerID: ts.userID,
		ImageWidth: 800, ImageHeight: 600,
		BoundingBoxX1: 100, BoundingBoxY1: 100, BoundingBoxX2: 400, BoundingBoxY2: 400,
		SourceType: "machine-learning", IsVisible: true,
	}); err != nil {
		t.Fatalf("upsert face: %v", err)
	}

	plain, body := ts.get(t, "/api/people/"+personID+"/thumbnail", ts.token, nil)
	w5RequireStatus(t, "person thumbnail", plain, http.StatusOK)
	if len(body) < 2 || body[0] != 0xFF || body[1] != 0xD8 {
		t.Fatalf("person thumbnail is not a JPEG: %d bytes", len(body))
	}
	if cache := plain.Header.Get("Cache-Control"); cache != personThumbCacheControl {
		t.Fatalf("unversioned cache-control = %q, want %q", cache, personThumbCacheControl)
	}
	if modified := plain.Header.Get("Last-Modified"); modified == "" {
		t.Fatal("an unversioned avatar must carry Last-Modified so a client can revalidate")
	}

	versioned, _ := ts.get(t, "/api/people/"+personID+"/thumbnail?updatedAt=2026-01-01T00:00:00.000Z",
		ts.token, nil)
	w5RequireStatus(t, "versioned person thumbnail", versioned, http.StatusOK)
	if cache := versioned.Header.Get("Cache-Control"); cache != "private, max-age=31536000, immutable" {
		t.Fatalf("versioned cache-control = %q, want immutable", cache)
	}
}
