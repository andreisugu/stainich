package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/store"
)

type librariesResponse struct {
	ID          string   `json:"id"`
	OwnerID     string   `json:"ownerId"`
	Name        string   `json:"name"`
	AssetCount  int      `json:"assetCount"`
	ImportPaths []string `json:"importPaths"`
}

func libraryTestAsset(t *testing.T, st *store.Store, ownerID, originalPath string) *store.Asset {
	t.Helper()
	now := time.Now().UTC()
	a := &store.Asset{
		OwnerID:          ownerID,
		DeviceAssetID:    originalPath,
		DeviceID:         "stainich-scanner",
		Type:             "IMAGE",
		OriginalPath:     originalPath,
		OriginalFileName: "photo.jpg",
		OriginalMimeType: "image/jpeg",
		Checksum:         "checksum:" + originalPath,
		FileCreatedAt:    now,
		FileModifiedAt:   now,
	}
	if err := st.UpsertAsset(a); err != nil {
		t.Fatalf("UpsertAsset(%q): %v", originalPath, err)
	}
	return a
}

// TestLibrariesReportsPersistedAssetCounts exercises GET /api/libraries over a
// real SQLite database: counts must reflect live asset rows under each
// configured prefix, exclude trashed rows, and never count one asset twice.
func TestLibrariesReportsPersistedAssetCounts(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "stainich.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	user, err := st.CreateUser("libs@example.com", "Libraries", "pw-for-tests", true, "")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	token, _, err := st.CreateSession(user.ID, "web", "linux", "test")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	cfg := &config.Config{
		DataDir: t.TempDir(),
		Libraries: []config.LibraryConfig{
			{Name: "Immich", Prefix: "immich/library"},
			{Name: "External", Prefix: "external", IsExternal: true},
		},
	}

	trashed := libraryTestAsset(t, st, user.ID, "immich/library/u/2026/trashed.jpg")
	libraryTestAsset(t, st, user.ID, "immich/library/u/2026/one.jpg")
	libraryTestAsset(t, st, user.ID, "immich/library/u/2026/two.jpg")
	libraryTestAsset(t, st, user.ID, "external/2020/three.jpg")
	libraryTestAsset(t, st, user.ID, "other/four.jpg")
	if err := st.TrashAssets(user.ID, []string{trashed.ID}); err != nil {
		t.Fatalf("TrashAssets: %v", err)
	}

	h := New(Deps{Config: cfg, Store: st})

	get := func(auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/libraries", nil)
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	if rec := get(""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
	}

	rec := get(token)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/libraries status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var libs []librariesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &libs); err != nil {
		t.Fatalf("decode libraries: %v (body %s)", err, rec.Body.String())
	}
	if len(libs) != 2 {
		t.Fatalf("libraries = %d, want 2 (%s)", len(libs), rec.Body.String())
	}
	counts := map[string]int{}
	for _, lib := range libs {
		counts[lib.Name] = lib.AssetCount
		if lib.ID == "" || lib.OwnerID != user.ID {
			t.Fatalf("library %q missing id/owner: %+v", lib.Name, lib)
		}
		if len(lib.ImportPaths) != 1 {
			t.Fatalf("library %q importPaths = %v", lib.Name, lib.ImportPaths)
		}
	}
	t.Logf("GET /api/libraries counts: %v", counts)
	if counts["Immich"] != 2 {
		t.Fatalf("Immich assetCount = %d, want 2 (trashed excluded)", counts["Immich"])
	}
	if counts["External"] != 1 {
		t.Fatalf("External assetCount = %d, want 1", counts["External"])
	}

	// A second request must be stable, not accumulate or drift.
	again := get(token)
	var second []librariesResponse
	if err := json.Unmarshal(again.Body.Bytes(), &second); err != nil {
		t.Fatalf("decode second response: %v", err)
	}
	for i := range second {
		if second[i].ID != libs[i].ID || second[i].AssetCount != libs[i].AssetCount {
			t.Fatalf("library %d changed between reads: %+v vs %+v", i, libs[i], second[i])
		}
	}
}
