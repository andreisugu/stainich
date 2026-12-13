package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// TestSyncAckAcceptsLargeAckBody reproduces the mobile sync stall: the phone
// POSTs every ack it received, which for a 221k-asset library is ~11 MiB of
// JSON. readJSON capped bodies at 2 MiB, so the whole POST failed with 400,
// the session never stored a checkpoint, and every sync stream re-sent the
// entire library. The ack endpoint must stream the array instead.
func TestSyncAckAcceptsLargeAckBody(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		DataDir:          dir,
		UploadPrefix:     "immich/library",
		StreamBaseURL:    "https://media.example.com/stream",
		StreamTTLSeconds: 21600,
	}
	secrets := config.Secrets{WebDAVUser: "stainich", WebDAVPass: "secret"}
	if err := cfg.SaveSecrets(secrets); err != nil {
		t.Fatalf("save secrets: %v", err)
	}
	mock := w5NewMockDAV()
	defer mock.close()
	dav, err := storage.NewClient(mock.srv.URL, secrets.WebDAVUser, secrets.WebDAVPass,
		cfg.StreamBaseURL, "test-stream-secret", 6*3600)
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
	server := httptest.NewServer(handler)
	defer server.Close()

	resp, body := w5DoJSON(t, http.MethodPost, server.URL+"/api/auth/admin-sign-up", "",
		map[string]any{"email": "admin@example.com", "password": "password123", "name": "Admin"}, nil)
	w5RequireStatus(t, "admin sign up", resp, http.StatusCreated, http.StatusOK)
	resp, body = w5DoJSON(t, http.MethodPost, server.URL+"/api/auth/login", "",
		map[string]any{"email": "admin@example.com", "password": "password123"}, nil)
	w5RequireStatus(t, "login", resp, http.StatusCreated, http.StatusOK)
	token := w5StringField(t, w5DecodeMap(t, body), "accessToken")

	// >2 MiB of acks, as the phone sends after a full sync of a large library.
	var sb strings.Builder
	sb.WriteString(`{"acks":[`)
	const n = 100000
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		fmt.Fprintf(&sb, `"AssetV2|01a25c92-0000-7000-8000-%012d"`, i)
	}
	sb.WriteString(`]}`)
	raw := []byte(sb.String())
	if len(raw) <= 2<<20 {
		t.Fatalf("test body is only %d bytes, want > 2 MiB", len(raw))
	}
	t.Logf("ack body = %d bytes (%.1f MiB)", len(raw), float64(len(raw))/(1<<20))

	req, err := http.NewRequest(http.MethodPost, server.URL+"/api/sync/ack", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	w5RequireStatus(t, "large sync ack", resp, http.StatusNoContent, http.StatusOK)

	// The checkpoint must be stored; the last ack for a type wins.
	resp, body = w5Do(t, http.MethodGet, server.URL+"/api/sync/ack", token, nil, nil)
	w5RequireStatus(t, "read sync acks", resp, http.StatusOK)
	var cps []map[string]any
	if err := json.Unmarshal(body, &cps); err != nil {
		t.Fatalf("decode acks: %v (%s)", err, string(body))
	}
	want := fmt.Sprintf("AssetV2|01a25c92-0000-7000-8000-%012d", n-1)
	found := false
	for _, cp := range cps {
		if cp["type"] == "AssetV2" {
			found = true
			if cp["ack"] != want {
				t.Fatalf("AssetV2 ack = %v, want %q", cp["ack"], want)
			}
		}
	}
	if !found {
		t.Fatalf("no AssetV2 checkpoint stored: %s", string(body))
	}
}
