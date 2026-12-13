package api

// A full stack for the proxy-readiness, rate-limit and store-helper tests:
// SQLite on disk, the in-memory WebDAV host, and a live thumbnail cache. The
// user and its session are seeded through the store, not through /api/auth/login,
// so a test that counts login attempts starts from a full bucket and a test that
// counts statements does not pay for a sign-up first.

import (
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

type hardeningServer struct {
	srv     *httptest.Server
	st      *store.Store
	mock    *w5MockDAV
	handler *Handler
	thumbs  *media.ThumbCache
	cfg     *config.Config
	token   string
	userID  string
}

func newHardeningServer(t *testing.T) *hardeningServer {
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
		// The httptest server connects from loopback, which is exactly the peer
		// a tunnel in front of Stainich presents.
		TrustedProxies: []string{"127.0.0.1/32"},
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

	user, err := st.CreateUser("hardening@example.com", "Hardening", "password123", true, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	token, _, err := st.CreateSession(user.ID, "web", "linux", "test")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	return &hardeningServer{
		srv: srv, st: st, mock: mock, handler: handler,
		thumbs: thumbs, cfg: cfg, token: token, userID: user.ID,
	}
}

// sharedLinkForTest stores a password-protected individual link owned by the
// fixture user.
func sharedLinkForTest(t *testing.T, fx *hardeningServer, password string) *store.SharedLink {
	t.Helper()
	link := &store.SharedLink{
		ID:            store.NewUUIDv4(),
		Key:           "share-key-" + store.NewUUIDv4(),
		UserID:        fx.userID,
		Type:          "INDIVIDUAL",
		Password:      password,
		AllowDownload: true,
		CreatedAt:     time.Now().UTC(),
	}
	if err := fx.st.CreateSharedLink(link); err != nil {
		t.Fatalf("create shared link: %v", err)
	}
	return link
}
