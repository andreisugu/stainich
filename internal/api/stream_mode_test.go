package api

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// streamFixture builds one authenticated asset whose bytes live on the mock
// WebDAV server, so redirect and proxy delivery can both be observed.
type streamFixture struct {
	handler http.Handler
	server  *httptest.Server
	token   string
	assetID string
	photo   []byte
	dav     *w5MockDAV
}

func newStreamFixture(t *testing.T, cfg *config.Config) *streamFixture {
	t.Helper()
	return newStreamFixtureAt(t, cfg, "gallery/photo.jpg")
}

func newStreamFixtureAt(t *testing.T, cfg *config.Config, relPath string) *streamFixture {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if cfg.DataDir == "" {
		cfg.DataDir = dir
	}
	if cfg.StreamTTLSeconds == 0 {
		cfg.StreamTTLSeconds = 21600
	}
	user, err := st.CreateUser("stream@example.com", "Stream", "pw-for-tests", true, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	token, _, err := st.CreateSession(user.ID, "web", "linux", "test")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	mock := w5NewMockDAV()
	t.Cleanup(mock.close)

	photo := streamTestJPEG(t)
	mock.mu.Lock()
	mock.files["/"+relPath] = photo
	mock.types["/"+relPath] = "image/jpeg"
	mock.mu.Unlock()

	now := time.Now().UTC()
	asset := &store.Asset{
		OwnerID:          user.ID,
		DeviceAssetID:    "stream-photo.jpg",
		DeviceID:         "device-1",
		Type:             "IMAGE",
		OriginalPath:     relPath,
		OriginalFileName: filepath.Base(relPath),
		OriginalMimeType: "image/jpeg",
		Checksum:         "stream-checksum",
		FileCreatedAt:    now,
		FileModifiedAt:   now,
	}
	if err := st.UpsertAsset(asset); err != nil {
		t.Fatalf("upsert asset: %v", err)
	}

	dav, err := storage.NewClient(mock.srv.URL, "stainich", "secret",
		cfg.StreamBaseURL, streamTestSecret(cfg), 6*time.Hour)
	if err != nil {
		t.Fatalf("new webdav client: %v", err)
	}
	if err := dav.SetStreamSignPath(cfg.GetStreamSignPath()); err != nil {
		t.Fatalf("set stream sign path: %v", err)
	}
	thumbs := media.NewThumbCache(filepath.Join(dir, "thumbs"))
	handler := New(Deps{
		Config:  cfg,
		Store:   st,
		Storage: dav,
		Thumbs:  thumbs,
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	return &streamFixture{
		handler: handler,
		server:  server,
		token:   token,
		assetID: asset.ID,
		photo:   photo,
		dav:     mock,
	}
}

// streamTestSecret keeps signing enabled unless the test explicitly clears the
// stream base URL to model a host with no /stream endpoint.
func streamTestSecret(cfg *config.Config) string {
	if cfg.StreamBaseURL == "" {
		return ""
	}
	return "test-stream-secret"
}

func streamTestJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func (f *streamFixture) get(t *testing.T, path string) (*http.Response, []byte) {
	t.Helper()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, err := http.NewRequest(http.MethodGet, f.server.URL+path, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+f.token)
	req.Header.Set("X-Forwarded-For", "10.0.0.5")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return resp, body
}

func streamConfig(mode string) *config.Config {
	return &config.Config{
		UploadPrefix:      "immich/library",
		StreamBaseURL:     "https://media.example.com/stream",
		LANStreamBaseURL:  "https://lan.media.example.com/stream",
		TrustedProxies:    []string{"127.0.0.1/32"},
		StreamTTLSeconds:  21600,
		DefaultStreamMode: mode,
	}
}

// TestDefaultStreamModeAppliesToOriginals is defect 1: the configured
// default_stream_mode must decide redirect vs proxy for /original with no
// query string at all.
func TestDefaultStreamModeAppliesToOriginals(t *testing.T) {
	cases := []struct {
		mode     string
		wantCode int
	}{
		{mode: "auto", wantCode: http.StatusFound},
		{mode: "redirect", wantCode: http.StatusFound},
		{mode: "proxy", wantCode: http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			f := newStreamFixture(t, streamConfig(tc.mode))
			resp, body := f.get(t, "/api/assets/"+f.assetID+"/original")
			if resp.StatusCode != tc.wantCode {
				t.Fatalf("original status = %d, want %d (mode %q)", resp.StatusCode, tc.wantCode, tc.mode)
			}
			if tc.wantCode == http.StatusOK {
				if !bytes.Equal(body, f.photo) {
					t.Fatalf("proxied original = %d bytes, want %d", len(body), len(f.photo))
				}
			} else if loc := resp.Header.Get("Location"); loc == "" {
				t.Fatal("redirect without a Location header")
			}
		})
	}
}

// TestDefaultStreamModeAppliesToVideoPlayback keeps video delivery on the same
// switch as originals.
func TestDefaultStreamModeAppliesToVideoPlayback(t *testing.T) {
	for _, tc := range []struct {
		mode     string
		wantCode int
	}{
		{mode: "proxy", wantCode: http.StatusOK},
		{mode: "redirect", wantCode: http.StatusFound},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f := newStreamFixture(t, streamConfig(tc.mode))
			resp, body := f.get(t, "/api/assets/"+f.assetID+"/video/playback")
			if resp.StatusCode != tc.wantCode {
				t.Fatalf("video status = %d, want %d (mode %q)", resp.StatusCode, tc.wantCode, tc.mode)
			}
			if tc.wantCode == http.StatusOK && !bytes.Equal(body, f.photo) {
				t.Fatalf("proxied video = %d bytes, want %d", len(body), len(f.photo))
			}
		})
	}
}

// TestProxyQueryOverridesDefaultStreamMode keeps the per-request switch
// authoritative in both directions.
func TestProxyQueryOverridesDefaultStreamMode(t *testing.T) {
	t.Run("proxy mode can be forced to redirect", func(t *testing.T) {
		f := newStreamFixture(t, streamConfig("proxy"))
		resp, _ := f.get(t, "/api/assets/"+f.assetID+"/original?proxy=0")
		if resp.StatusCode != http.StatusFound {
			t.Fatalf("?proxy=0 under mode proxy = %d, want 302", resp.StatusCode)
		}
	})
	t.Run("redirect mode can be forced to proxy", func(t *testing.T) {
		f := newStreamFixture(t, streamConfig("redirect"))
		resp, body := f.get(t, "/api/assets/"+f.assetID+"/original?proxy=1")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("?proxy=1 under mode redirect = %d, want 200", resp.StatusCode)
		}
		if !bytes.Equal(body, f.photo) {
			t.Fatalf("forced proxy body = %d bytes, want %d", len(body), len(f.photo))
		}
	})
	t.Run("auto still proxies on request", func(t *testing.T) {
		f := newStreamFixture(t, streamConfig("auto"))
		resp, _ := f.get(t, "/api/assets/"+f.assetID+"/original?proxy=1")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("?proxy=1 under mode auto = %d, want 200", resp.StatusCode)
		}
	})
}

// TestProxyModeNeedsNoSigning: proxy is the fallback that always works.
func TestProxyModeNeedsNoSigning(t *testing.T) {
	cfg := streamConfig("proxy")
	cfg.StreamBaseURL = ""
	cfg.LANStreamBaseURL = ""
	f := newStreamFixture(t, cfg)
	resp, body := f.get(t, "/api/assets/"+f.assetID+"/original")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxy without signing = %d, want 200", resp.StatusCode)
	}
	if !bytes.Equal(body, f.photo) {
		t.Fatalf("proxied body = %d bytes, want %d", len(body), len(f.photo))
	}
}

// TestRedirectModeWithoutSigningFailsLoudly: a mode that cannot be honoured
// must say so instead of silently degrading.
func TestRedirectModeWithoutSigningFailsLoudly(t *testing.T) {
	cfg := streamConfig("redirect")
	cfg.StreamBaseURL = ""
	cfg.LANStreamBaseURL = ""
	f := newStreamFixture(t, cfg)
	resp, body := f.get(t, "/api/assets/"+f.assetID+"/original")
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("redirect without signing = %d, want 503", resp.StatusCode)
	}
	if !bytes.Contains(body, []byte("redirect")) {
		t.Fatalf("error body = %s, want it to explain the redirect mode", body)
	}
}

// TestAutoModeFallsBackToProxyWhenSigningIsUnavailable: auto must keep working
// on a host with no /stream endpoint, which is the Proxmox/unprivileged case.
func TestAutoModeFallsBackToProxyWhenSigningIsUnavailable(t *testing.T) {
	cfg := streamConfig("auto")
	cfg.StreamBaseURL = ""
	cfg.LANStreamBaseURL = ""
	f := newStreamFixture(t, cfg)
	resp, body := f.get(t, "/api/assets/"+f.assetID+"/original")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("auto without signing = %d, want 200 proxy fallback", resp.StatusCode)
	}
	if !bytes.Equal(body, f.photo) {
		t.Fatalf("proxied body = %d bytes, want %d", len(body), len(f.photo))
	}
}

// TestSignPathDrivesRedirectURLAndMessage proves the configured prefix is used
// for both halves of the contract: the URL the client is sent to and the string
// the signature covers. A verifier needs only the same prefix and secret.
func TestSignPathDrivesRedirectURLAndMessage(t *testing.T) {
	cfg := streamConfig("redirect")
	cfg.StreamBaseURL = "https://media.example.com"
	cfg.LANStreamBaseURL = ""
	cfg.StreamSignPath = "/stainich-stream/"
	f := newStreamFixture(t, cfg)

	resp, _ := f.get(t, "/api/assets/"+f.assetID+"/original")
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("original status = %d, want 302", resp.StatusCode)
	}
	location := resp.Header.Get("Location")
	signed, err := url.Parse(location)
	if err != nil {
		t.Fatalf("parse signed url %q: %v", location, err)
	}
	if signed.Host != "media.example.com" {
		t.Fatalf("signed url host = %q, want media.example.com", signed.Host)
	}
	if !strings.HasPrefix(signed.EscapedPath(), "/stainich-stream/") {
		t.Fatalf("signed url path = %q, want the configured prefix", signed.EscapedPath())
	}
	if !strings.HasSuffix(signed.EscapedPath(), "/gallery/photo.jpg") {
		t.Fatalf("signed url path = %q, want the escaped asset path", signed.EscapedPath())
	}

	exp := signed.Query().Get("exp")
	if exp == "" {
		t.Fatal("signed url has no exp")
	}
	mac := hmac.New(sha256.New, []byte("test-stream-secret"))
	mac.Write([]byte(signed.EscapedPath() + "|" + exp))
	want := hex.EncodeToString(mac.Sum(nil))
	if got := signed.Query().Get("sig"); got != want {
		t.Fatalf("signature = %q, want %q for message %q", got, want, signed.EscapedPath()+"|"+exp)
	}

	// The same asset still serves through the built-in proxy when asked.
	proxied, body := f.get(t, "/api/assets/"+f.assetID+"/original?proxy=1")
	if proxied.StatusCode != http.StatusOK || !bytes.Equal(body, f.photo) {
		t.Fatalf("proxy fallback = %d (%d bytes), want 200 with the original", proxied.StatusCode, len(body))
	}
}

// TestAutoModeProxiesPathTheVerifierRejects: a filename containing ".." (a
// trailing ellipsis is common in downloaded clips) cannot be signed because the
// router verifier refuses it. Auto mode must proxy those bytes instead of
// redirecting to a guaranteed 403.
func TestAutoModeProxiesPathTheVerifierRejects(t *testing.T) {
	f := newStreamFixtureAt(t, streamConfig("auto"), "gallery/clip... [1].jpg")
	resp, body := f.get(t, "/api/assets/"+f.assetID+"/original")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("auto mode for an unsignable path = %d, want 200 proxy fallback", resp.StatusCode)
	}
	if !bytes.Equal(body, f.photo) {
		t.Fatalf("proxied body = %d bytes, want %d", len(body), len(f.photo))
	}
}
