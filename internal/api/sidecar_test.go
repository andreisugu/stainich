package api

// XMP sidecars: the mobile app sends an .xmp packet beside the original when
// /api/server/media-types advertises .xmp. Before this, that part was read as a
// text field and dropped, so a curated description, rating or location never
// reached the server. The packet is now read and its display fields become the
// asset's. The packet itself is not copied into the library: nothing reads it
// back yet, and an extra object per upload would only litter the tree.

import (
	"bytes"
	"math"
	"mime/multipart"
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

type sidecarFixture struct {
	server *httptest.Server
	token  string
	st     *store.Store
	dav    *w5MockDAV
}

func newSidecarFixture(t *testing.T) *sidecarFixture {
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
	return &sidecarFixture{server: srv, token: token, st: st, dav: mock}
}

// w5UploadSidecar posts one assetData part plus an optional sidecarData part.
func w5UploadSidecar(t *testing.T, target, token, filename string, created time.Time, data, sidecar []byte) (*http.Response, []byte) {
	t.Helper()
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	for name, value := range map[string]string{
		"deviceAssetId":  "device-asset-" + filename,
		"deviceId":       "device-1",
		"fileCreatedAt":  created.Format(time.RFC3339),
		"fileModifiedAt": created.Format(time.RFC3339),
		"filename":       filename,
	} {
		if err := writer.WriteField(name, value); err != nil {
			t.Fatalf("write field %s: %v", name, err)
		}
	}
	part, err := writer.CreateFormFile("assetData", filename)
	if err != nil {
		t.Fatalf("create asset part: %v", err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatalf("write asset part: %v", err)
	}
	if sidecar != nil {
		sidecarPart, err := writer.CreateFormFile("sidecarData", filename+".xmp")
		if err != nil {
			t.Fatalf("create sidecar part: %v", err)
		}
		if _, err := sidecarPart.Write(sidecar); err != nil {
			t.Fatalf("write sidecar part: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	return w5Do(t, http.MethodPost, target, token, bytes.NewReader(buf.Bytes()),
		map[string]string{"Content-Type": writer.FormDataContentType()})
}

func TestUploadAdoptsSidecarFields(t *testing.T) {
	f := newSidecarFixture(t)
	packet := []byte(`<x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF ` +
		`xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">` +
		`<rdf:Description xmlns:xmp="http://ns.adobe.com/xap/1.0/" ` +
		`xmlns:exif="http://ns.adobe.com/exif/1.0/" xmp:Rating="5" ` +
		`exif:GPSLatitude="48,51.500N" exif:GPSLongitude="2,21.000E">` +
		`<dc:description xmlns:dc="http://purl.org/dc/elements/1.1/">` +
		`<rdf:Alt><rdf:li xml:lang="x-default">Ridge at dawn</rdf:li></rdf:Alt>` +
		`</dc:description></rdf:Description></rdf:RDF></x:xmpmeta>`)

	resp, body := w5UploadSidecar(t, f.server.URL+"/api/assets", f.token, "IMG_0001.jpg",
		time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), w5JPEG(t, 10, 20, 30), packet)
	w5RequireStatus(t, "upload with sidecar", resp, http.StatusCreated)
	assetID := w5StringField(t, w5DecodeMap(t, body), "id")

	if got := f.dav.countSuffix(".xmp"); got != 0 {
		t.Fatalf("sidecar was copied into the library %d times, want 0", got)
	}

	resp, body = w5Do(t, http.MethodGet, f.server.URL+"/api/assets/"+assetID, f.token, nil, nil)
	w5RequireStatus(t, "get asset", resp, http.StatusOK)
	asset := w5DecodeMap(t, body)
	info, _ := asset["exifInfo"].(map[string]any)
	if info == nil {
		t.Fatalf("asset has no exifInfo: %#v", asset)
	}
	if info["description"] != "Ridge at dawn" {
		t.Fatalf("description = %#v, want the sidecar caption", info["description"])
	}
	if rating, _ := info["rating"].(float64); rating != 5 {
		t.Fatalf("rating = %#v, want 5", info["rating"])
	}
	if lat, _ := info["latitude"].(float64); math.Abs(lat-48.8583) > 0.0002 {
		t.Fatalf("latitude = %#v, want 48.8583", info["latitude"])
	}
	if lon, _ := info["longitude"].(float64); math.Abs(lon-2.35) > 0.0002 {
		t.Fatalf("longitude = %#v, want 2.35", info["longitude"])
	}
}

// An upload without a sidecar must not gain fields or fail.
func TestUploadWithoutSidecarKeepsEmbeddedExif(t *testing.T) {
	f := newSidecarFixture(t)
	resp, _ := w5UploadSidecar(t, f.server.URL+"/api/assets", f.token, "IMG_0002.jpg",
		time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), w5JPEG(t, 40, 50, 60), nil)
	w5RequireStatus(t, "plain upload", resp, http.StatusCreated)
	if got := f.dav.countSuffix(".xmp"); got != 0 {
		t.Fatalf("WebDAV holds %d sidecars, want 0", got)
	}
}

// A sidecar is metadata, so a bad packet is skipped and the photo still lands.
// Failing the upload instead would make the phone retry that photo forever.
func TestUploadSkipsBadSidecar(t *testing.T) {
	f := newSidecarFixture(t)
	created := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

	huge := append([]byte(`<x:xmpmeta xmlns:x="adobe:ns:meta/">`),
		bytes.Repeat([]byte("A"), media.MaxSidecarBytes)...)
	resp, body := w5UploadSidecar(t, f.server.URL+"/api/assets", f.token, "IMG_0003.jpg", created, w5JPEG(t, 1, 2, 3), huge)
	w5RequireStatus(t, "oversized sidecar", resp, http.StatusCreated)
	oversized := w5StringField(t, w5DecodeMap(t, body), "id")

	resp, body = w5UploadSidecar(t, f.server.URL+"/api/assets", f.token, "IMG_0004.jpg", created,
		w5JPEG(t, 4, 5, 6), []byte(`<html><body>not a sidecar</body></html>`))
	w5RequireStatus(t, "non-XMP sidecar", resp, http.StatusCreated)
	notXMP := w5StringField(t, w5DecodeMap(t, body), "id")

	for what, id := range map[string]string{"oversized": oversized, "non-XMP": notXMP} {
		resp, body = w5Do(t, http.MethodGet, f.server.URL+"/api/assets/"+id, f.token, nil, nil)
		w5RequireStatus(t, "get "+what+" asset", resp, http.StatusOK)
		info, _ := w5DecodeMap(t, body)["exifInfo"].(map[string]any)
		if info == nil {
			t.Fatalf("%s asset has no exifInfo", what)
		}
		if info["description"] != nil || info["rating"] != nil {
			t.Fatalf("%s sidecar leaked fields: description=%#v rating=%#v",
				what, info["description"], info["rating"])
		}
	}
	if got := f.dav.countSuffix(".xmp"); got != 0 {
		t.Fatalf("a refused sidecar still wrote %d objects to WebDAV", got)
	}
}

// The feature flag and the media-types advert must agree with the handler: the
// app sends a sidecar only when features.sidecar is true.
func TestSidecarIsAdvertisedAsImplemented(t *testing.T) {
	f := newSidecarFixture(t)
	resp, body := w5Do(t, http.MethodGet, f.server.URL+"/api/server/features", "", nil, nil)
	w5RequireStatus(t, "features", resp, http.StatusOK)
	if features := w5DecodeMap(t, body); features["sidecar"] != true {
		t.Fatalf("features.sidecar = %#v, want true", features["sidecar"])
	}
	resp, body = w5Do(t, http.MethodGet, f.server.URL+"/api/server/media-types", "", nil, nil)
	w5RequireStatus(t, "media types", resp, http.StatusOK)
	sidecars, _ := w5DecodeMap(t, body)["sidecar"].([]any)
	if len(sidecars) == 0 || sidecars[0] != ".xmp" {
		t.Fatalf("media-types sidecar = %#v, want .xmp", sidecars)
	}
}
