package api

// End-to-end coverage for the two container tricks P3-6 brought in: the JPEG
// preview embedded in a RAW and the MP4 appended to a motion photo.
//
// Both are served from a byte range of the original rather than from a second
// copy, so the tests assert on what the storage host was actually asked for: a
// RAW thumbnail must not pull the padding that stands in for a sensor frame, and
// a motion photo playback must answer a range request with exactly the requested
// bytes of the appended video.

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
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

// w5AssetFixture is one authenticated asset whose bytes live on the mock WebDAV
// host, so a subresource request exercises routing, auth, storage and the
// renderer together.
type w5AssetFixture struct {
	server  *httptest.Server
	token   string
	assetID string
	dav     *w5MockDAV
}

// w5RawMotionServer builds one authenticated handler over a temp SQLite database
// and the mock WebDAV host, which is everything a subresource request needs.
func w5RawMotionServer(t *testing.T) (*httptest.Server, string, string, *w5MockDAV, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{DataDir: dir, StreamTTLSeconds: 21600}
	user, err := st.CreateUser("raw@example.com", "RAW", "pw-for-tests", true, "")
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
	return server, token, user.ID, mock, st
}

func newW5AssetFixture(t *testing.T, relPath, filename string, data []byte, assetType, mimeType string) *w5AssetFixture {
	t.Helper()
	server, token, userID, mock, st := w5RawMotionServer(t)

	mock.mu.Lock()
	mock.files["/"+relPath] = data
	mock.types["/"+relPath] = mimeType
	mock.mu.Unlock()

	now := time.Now().UTC()
	asset := &store.Asset{
		OwnerID:          userID,
		DeviceAssetID:    filename,
		DeviceID:         "device-1",
		Type:             assetType,
		OriginalPath:     relPath,
		OriginalFileName: filename,
		OriginalMimeType: mimeType,
		Checksum:         "checksum-" + filename,
		FileCreatedAt:    now,
		FileModifiedAt:   now,
		SizeBytes:        int64(len(data)),
	}
	if err := st.UpsertAsset(asset); err != nil {
		t.Fatalf("upsert asset: %v", err)
	}
	return &w5AssetFixture{server: server, token: token, assetID: asset.ID, dav: mock}
}

// get issues an authenticated GET against one subresource of the fixture asset.
func (f *w5AssetFixture) get(t *testing.T, subresource string, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	return w5Do(t, http.MethodGet, f.server.URL+"/api/assets/"+f.assetID+"/"+subresource,
		f.token, nil, headers)
}

// ---------------------------------------------------------------------------
// Synthetic containers
// ---------------------------------------------------------------------------

// w5SolidJPEG encodes a single-colour JPEG, which is all the renderer needs to
// produce a tile.
func w5SolidJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 200, G: 120, B: 40, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

// w5DNG lays out a TIFF-based RAW the way a DNG does: IFD0 holds the camera
// tags and points at IFD1, IFD1 names the embedded JPEG by absolute offset and
// length, and the preview sits deep in a run of padding that stands in for a
// sensor frame. Reading the preview must not read the padding.
func w5DNG(t *testing.T, preview []byte, previewOffset, fileSize int) []byte {
	t.Helper()
	if previewOffset+len(preview) > fileSize {
		t.Fatalf("preview of %d bytes at %d does not fit in %d", len(preview), previewOffset, fileSize)
	}
	buf := make([]byte, fileSize)
	copy(buf[0:], []byte{'I', 'I'})
	binary.LittleEndian.PutUint16(buf[2:], 42)
	binary.LittleEndian.PutUint32(buf[4:], 8)

	// IFD0 at 8: Make (inline, 4 bytes) and Orientation 6, then the IFD1 link.
	const ifd0, ifd1 = 8, 38
	binary.LittleEndian.PutUint16(buf[ifd0:], 2)
	e := ifd0 + 2
	binary.LittleEndian.PutUint16(buf[e:], 0x010F) // Make
	binary.LittleEndian.PutUint16(buf[e+2:], 2)    // ASCII
	binary.LittleEndian.PutUint32(buf[e+4:], 4)    // count
	copy(buf[e+8:], "DN\x00\x00")                  // inline value
	e += 12
	binary.LittleEndian.PutUint16(buf[e:], 0x0112) // Orientation
	binary.LittleEndian.PutUint16(buf[e+2:], 3)    // SHORT
	binary.LittleEndian.PutUint32(buf[e+4:], 1)    // count
	binary.LittleEndian.PutUint16(buf[e+8:], 6)    // rotate 90 CW
	binary.LittleEndian.PutUint32(buf[ifd0+2+24:], ifd1)

	// IFD1: JPEGInterchangeFormat / Length, the offsets a preview lives at.
	binary.LittleEndian.PutUint16(buf[ifd1:], 2)
	e = ifd1 + 2
	binary.LittleEndian.PutUint16(buf[e:], 0x0201) // JPEGInterchangeFormat
	binary.LittleEndian.PutUint16(buf[e+2:], 4)    // LONG
	binary.LittleEndian.PutUint32(buf[e+4:], 1)
	binary.LittleEndian.PutUint32(buf[e+8:], uint32(previewOffset))
	e += 12
	binary.LittleEndian.PutUint16(buf[e:], 0x0202) // JPEGInterchangeFormatLength
	binary.LittleEndian.PutUint16(buf[e+2:], 4)
	binary.LittleEndian.PutUint32(buf[e+4:], 1)
	binary.LittleEndian.PutUint32(buf[e+8:], uint32(len(preview)))

	copy(buf[previewOffset:], preview)
	return buf
}

// w5MotionPhoto appends an MP4 to a still and describes it in the still's XMP the
// way Google Camera does: an Item with Semantic="MotionPhoto" whose Length counts
// backwards from the end of the file.
func w5MotionPhoto(t *testing.T, still, video []byte) []byte {
	t.Helper()
	packet := fmt.Sprintf(`<?xpacket begin="" id="W5M0MpCehiHzreSzNTczkc9d"?>
<x:xmpmeta xmlns:x="adobe:ns:meta/">
 <rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">
  <rdf:Description rdf:about=""
    xmlns:Container="http://ns.google.com/photos/1.0/container/"
    xmlns:Item="http://ns.google.com/photos/1.0/container/item/">
   <Container:Directory>
    <rdf:Seq>
     <rdf:li rdf:parseType="Resource">
      <Container:Item Item:Mime="image/jpeg" Item:Semantic="Primary" Item:Length="0"/>
     </rdf:li>
     <rdf:li rdf:parseType="Resource">
      <Container:Item Item:Mime="video/mp4" Item:Semantic="MotionPhoto" Item:Length="%d"/>
     </rdf:li>
    </rdf:Seq>
   </Container:Directory>
  </rdf:Description>
 </rdf:RDF>
</x:xmpmeta>
<?xpacket end="w"?>`, len(video))
	body := append([]byte("http://ns.adobe.com/xap/1.0/\x00"), packet...)
	out := []byte{0xFF, 0xD8, 0xFF, 0xE1}
	n := len(body) + 2
	out = append(out, byte(n>>8), byte(n))
	out = append(out, body...)
	out = append(out, still[2:]...)
	return append(out, video...)
}

// w5MP4Box builds one ISO-BMFF box, which is all the slicer's ftyp check needs.
func w5MP4Box(kind string, payload []byte) []byte {
	out := make([]byte, 8, 8+len(payload))
	binary.BigEndian.PutUint32(out, uint32(8+len(payload)))
	copy(out[4:], kind)
	return append(out, payload...)
}

// ---------------------------------------------------------------------------
// RAW previews
// ---------------------------------------------------------------------------

// TestRAWThumbnailReadsOnlyThePreviewRange is the point of the RAW wiring: a
// 250px tile and a full-size preview both come out of the embedded JPEG, and the
// 14 MiB of padding that stands in for the sensor frame never crosses the wire.
func TestRAWThumbnailReadsOnlyThePreviewRange(t *testing.T) {
	const fileSize = 16 << 20
	preview := w5SolidJPEG(t, 1600, 1200)
	raw := w5DNG(t, preview, 2<<20, fileSize)
	if len(raw) != fileSize {
		t.Fatalf("synthetic RAW is %d bytes, want %d", len(raw), fileSize)
	}

	f := newW5AssetFixture(t, "immich/library/IMG_0001.dng", "IMG_0001.dng", raw,
		"IMAGE", "image/x-adobe-dng")

	for _, size := range []string{"thumbnail", "preview"} {
		t.Run(size, func(t *testing.T) {
			before := f.dav.bytesServed()
			resp, body := f.get(t, "thumbnail?size="+size, nil)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, want 200", resp.StatusCode)
			}
			if got := resp.Header.Get("Content-Type"); got != "image/jpeg" {
				t.Fatalf("content-type = %q, want image/jpeg", got)
			}
			if len(body) < 4 || body[0] != 0xFF || body[1] != 0xD8 {
				t.Fatalf("body is not a JPEG: %d bytes", len(body))
			}
			served := f.dav.bytesServed() - before
			t.Logf("storage served %d bytes of a %d byte RAW for size=%s", served, fileSize, size)
			// Five 256 KiB range blocks is the whole budget: the 1 MiB header
			// window the directory walk reads and the block the preview sits in.
			// Anything near the file size means the padding was downloaded.
			if served > 1536<<10 {
				t.Fatalf("read %d bytes from storage for a %d byte RAW, want under 1.5 MiB", served, fileSize)
			}
			if served == 0 {
				t.Fatal("storage served nothing, so the preview cannot have come from the original")
			}
		})
	}
}

// TestRAWThumbnailWithoutRangeSupportRefusesCleanly keeps a host that does not
// answer byte ranges from turning a RAW tile into a 500: the preview offsets
// cannot be trusted without ranges, so the request reports the original as
// unavailable instead of decoding the container as an image.
func TestRAWThumbnailWithoutRangeSupportRefusesCleanly(t *testing.T) {
	raw := w5DNG(t, w5SolidJPEG(t, 320, 240), 2<<10, 8<<10)
	f := newW5AssetFixture(t, "immich/library/IMG_0002.nef", "IMG_0002.nef", raw,
		"IMAGE", "image/x-nikon-nef")
	f.dav.mu.Lock()
	f.dav.noRanges = true
	f.dav.mu.Unlock()

	resp, _ := f.get(t, "thumbnail?size=thumbnail", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// Motion photos
// ---------------------------------------------------------------------------

// TestMotionPhotoPlaybackServesEmbeddedMP4 covers the whole playback route: the
// full body is the appended video, and a range request is answered from the same
// bytes without re-encoding anything.
func TestMotionPhotoPlaybackServesEmbeddedMP4(t *testing.T) {
	video := w5MP4Box("ftyp", append([]byte("isom\x00\x00\x00\x00"), []byte("isommp42")...))
	video = append(video, w5MP4Box("mdat", bytes.Repeat([]byte{0x5A}, 4096))...)
	file := w5MotionPhoto(t, w5SolidJPEG(t, 64, 48), video)

	mp, ok := media.DetectMotionPhoto(bytes.NewReader(file), int64(len(file)))
	if !ok {
		t.Fatal("fixture is not detected as a motion photo")
	}
	if mp.VideoOffset != int64(len(file)-len(video)) || mp.VideoLength != int64(len(video)) {
		t.Fatalf("detected range %d+%d, want %d+%d",
			mp.VideoOffset, mp.VideoLength, len(file)-len(video), len(video))
	}

	f := newW5AssetFixture(t, "immich/upload/MVIMG_0001.jpg", "MVIMG_0001.jpg", file,
		"IMAGE", "image/jpeg")

	t.Run("full body", func(t *testing.T) {
		resp, body := f.get(t, "video/playback", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if got := resp.Header.Get("Content-Type"); got != "video/mp4" {
			t.Fatalf("content-type = %q, want video/mp4", got)
		}
		if len(body) != len(video) {
			t.Fatalf("body is %d bytes, want the %d byte video", len(body), len(video))
		}
		if !bytes.Equal(body, video) {
			t.Fatal("body is not the appended video")
		}
		if string(body[4:8]) != "ftyp" {
			t.Fatalf("body does not start with an ftyp box: % x", body[:8])
		}
	})

	t.Run("range", func(t *testing.T) {
		resp, body := f.get(t, "video/playback", map[string]string{"Range": "bytes=0-15"})
		if resp.StatusCode != http.StatusPartialContent {
			t.Fatalf("status = %d, want 206", resp.StatusCode)
		}
		if got, want := resp.Header.Get("Content-Range"),
			fmt.Sprintf("bytes 0-15/%d", len(video)); got != want {
			t.Fatalf("content-range = %q, want %q", got, want)
		}
		if !bytes.Equal(body, video[:16]) {
			t.Fatalf("range body = % x, want % x", body, video[:16])
		}
	})
}

// TestVideoPlaybackKeepsTheStillFallback pins what a still without an appended
// video still gets: the ordinary delivery path, unchanged. The Immich client asks
// this route for every live photo it knows about, so a refusal here would turn a
// plain photo into an error card.
func TestVideoPlaybackKeepsTheStillFallback(t *testing.T) {
	still := w5SolidJPEG(t, 64, 48)
	f := newW5AssetFixture(t, "immich/upload/IMG_0003.jpg", "IMG_0003.jpg", still,
		"IMAGE", "image/jpeg")

	if _, ok := media.DetectMotionPhoto(bytes.NewReader(still), int64(len(still))); ok {
		t.Fatal("plain still detected as a motion photo")
	}
	resp, body := f.get(t, "video/playback", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if !bytes.Equal(body, still) {
		t.Fatalf("body is %d bytes, want the %d byte still", len(body), len(still))
	}
}

// ---------------------------------------------------------------------------
// Upload
// ---------------------------------------------------------------------------

// TestUploadRAWIsAnImageWithAPreviewTile covers the upload half: the phone's RAW
// is stored as an IMAGE with its own MIME type, and its first tile is rendered
// from the embedded preview rather than from a decode the binary cannot do. The
// upload itself does not decode, so the tile is rendered on its first request —
// and that request must still be a preview read, not a download of the file.
func TestUploadRAWIsAnImageWithAPreviewTile(t *testing.T) {
	server, token, _, mock, _ := w5RawMotionServer(t)
	raw := w5DNG(t, w5SolidJPEG(t, 800, 600), 2<<10, 64<<10)

	resp, body := w5MultipartUpload(t, server.URL+"/api/assets", token,
		"DSC_0007.dng", time.Now().UTC(), raw, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload status = %d, want 201 (%s)", resp.StatusCode, body)
	}
	id := w5StringField(t, w5DecodeMap(t, body), "id")

	resp, body = w5Do(t, http.MethodGet, server.URL+"/api/assets/"+id, token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("asset status = %d, want 200", resp.StatusCode)
	}
	asset := w5DecodeMap(t, body)
	if asset["type"] != "IMAGE" {
		t.Fatalf("type = %#v, want IMAGE", asset["type"])
	}
	if asset["originalMimeType"] != "image/x-adobe-dng" {
		t.Fatalf("originalMimeType = %#v, want image/x-adobe-dng", asset["originalMimeType"])
	}
	if mock.countSuffix(".dng") != 1 {
		t.Fatalf("stored %d objects for one RAW, want exactly the original", mock.countSuffix(".dng"))
	}

	// The first tile is a miss: it renders from the embedded preview, so it reads
	// the original. (This fixture is one range block, so "how much" is pinned by
	// TestRAWThumbnailReadsOnlyThePreviewBlock, not here.)
	before := mock.bytesServed()
	resp, body = w5Do(t, http.MethodGet,
		server.URL+"/api/assets/"+id+"/thumbnail?size=thumbnail", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("thumbnail status = %d, want 200", resp.StatusCode)
	}
	if len(body) < 2 || body[0] != 0xFF || body[1] != 0xD8 {
		t.Fatalf("thumbnail body is not a JPEG: %d bytes", len(body))
	}
	if served := mock.bytesServed() - before; served == 0 {
		t.Fatal("the first tile read nothing, so it cannot have come from the original")
	}

	// The second tile is a hit and reads nothing back from storage.
	before = mock.bytesServed()
	resp, body = w5Do(t, http.MethodGet,
		server.URL+"/api/assets/"+id+"/thumbnail?size=thumbnail", token, nil, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cached thumbnail status = %d, want 200", resp.StatusCode)
	}
	if len(body) < 2 || body[0] != 0xFF || body[1] != 0xD8 {
		t.Fatalf("cached thumbnail body is not a JPEG: %d bytes", len(body))
	}
	if served := mock.bytesServed() - before; served != 0 {
		t.Fatalf("the cached tile re-read %d bytes, want a cache hit", served)
	}
}

// ---------------------------------------------------------------------------
// Classification
// ---------------------------------------------------------------------------

// TestClassifyExtAdmitsRAW is the scanner contract: every RAW container the
// media package can pull a preview out of has to be an IMAGE with its own MIME
// type, or the walk skips the file and no asset row is ever written.
func TestClassifyExtAdmitsRAW(t *testing.T) {
	for ext, wantMime := range map[string]string{
		".dng": "image/x-adobe-dng",
		".cr2": "image/x-canon-cr2",
		".cr3": "image/x-canon-cr3",
		".nef": "image/x-nikon-nef",
		".arw": "image/x-sony-arw",
		".rw2": "image/x-panasonic-rw2",
		".orf": "image/x-olympus-orf",
		".raf": "image/x-fuji-raf",
		".pef": "image/x-pentax-pef",
		".srw": "image/x-samsung-srw",
	} {
		t.Run(ext, func(t *testing.T) {
			if !media.IsRAWExtension(ext) {
				t.Fatalf("%s is not a RAW extension", ext)
			}
			// The walk sees the uppercase name the camera wrote.
			name := "IMG_0001" + strings.ToUpper(ext)
			assetType, mimeType, supported := media.ClassifyExt(name)
			if !supported {
				t.Fatalf("ClassifyExt(%q) is unsupported", name)
			}
			if assetType != "IMAGE" {
				t.Fatalf("ClassifyExt(%q) type = %q, want IMAGE", name, assetType)
			}
			if mimeType != wantMime {
				t.Fatalf("ClassifyExt(%q) mime = %q, want %q", name, mimeType, wantMime)
			}
		})
	}
}
