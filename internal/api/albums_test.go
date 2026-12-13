package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/store"
)

type albumsListResponse struct {
	ID                    string  `json:"id"`
	AlbumName             string  `json:"albumName"`
	OwnerID               string  `json:"ownerId"`
	AssetCount            int     `json:"assetCount"`
	Shared                bool    `json:"shared"`
	AlbumThumbnailAssetID *string `json:"albumThumbnailAssetId"`
	AlbumUsers            []struct {
		Role string `json:"role"`
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	} `json:"albumUsers"`
}

// albumsTestAsset inserts one image asset for ownerID and returns it.
func albumsTestAsset(t *testing.T, st *store.Store, ownerID, path, visibility string) *store.Asset {
	t.Helper()
	now := time.Now().UTC()
	a := &store.Asset{
		OwnerID:          ownerID,
		DeviceAssetID:    path,
		DeviceID:         "stainich-scanner",
		Type:             "IMAGE",
		OriginalPath:     path,
		OriginalFileName: "photo.jpg",
		OriginalMimeType: "image/jpeg",
		Checksum:         "checksum:" + path,
		FileCreatedAt:    now,
		FileModifiedAt:   now,
		Visibility:       visibility,
	}
	if err := st.UpsertAsset(a); err != nil {
		t.Fatalf("UpsertAsset(%q): %v", path, err)
	}
	return a
}

// albumsTestHandler serves one handler over a fresh database with the fixture
// the album tests share: four albums covering counts, sharing, trash and a
// locked cover.
type albumsTestFixture struct {
	handler http.Handler
	st      *store.Store
	token   string
	user    *store.User
	albumA  *store.Album // two live assets, live cover
	albumB  *store.Album // one asset, since trashed
	albumC  *store.Album // owned by someone else, shared with the caller
	albumD  *store.Album // locked cover
	asset1  *store.Asset
	assetX  *store.Asset // locked
}

func newAlbumsTestFixture(t *testing.T) *albumsTestFixture {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "stainich.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	owner, err := st.CreateUser("albums@example.com", "Album Owner", "pw-for-tests", true, "")
	if err != nil {
		t.Fatalf("CreateUser(owner): %v", err)
	}
	other, err := st.CreateUser("other@example.com", "Other User", "pw-for-tests", false, "")
	if err != nil {
		t.Fatalf("CreateUser(other): %v", err)
	}
	token, _, err := st.CreateSession(owner.ID, "web", "linux", "test")
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	asset1 := albumsTestAsset(t, st, owner.ID, "library/2026/a.jpg", "timeline")
	asset2 := albumsTestAsset(t, st, owner.ID, "library/2026/b.jpg", "timeline")
	trashed := albumsTestAsset(t, st, owner.ID, "library/2026/c.jpg", "timeline")
	sharedOnly := albumsTestAsset(t, st, other.ID, "library/2026/d.jpg", "timeline")
	locked := albumsTestAsset(t, st, owner.ID, "library/2026/e.jpg", "locked")

	albumA, err := st.CreateAlbum(owner.ID, "Alpha", "", []string{asset1.ID, asset2.ID})
	if err != nil {
		t.Fatalf("CreateAlbum(Alpha): %v", err)
	}
	cover := asset1.ID
	if _, err := st.UpdateAlbum(owner.ID, albumA.ID, nil, nil, &cover, nil, nil); err != nil {
		t.Fatalf("UpdateAlbum(Alpha cover): %v", err)
	}

	albumB, err := st.CreateAlbum(owner.ID, "Beta", "", []string{trashed.ID})
	if err != nil {
		t.Fatalf("CreateAlbum(Beta): %v", err)
	}
	if err := st.TrashAssets(owner.ID, []string{trashed.ID}); err != nil {
		t.Fatalf("TrashAssets: %v", err)
	}

	albumC, err := st.CreateAlbum(other.ID, "Shared With Me", "", []string{sharedOnly.ID})
	if err != nil {
		t.Fatalf("CreateAlbum(Shared): %v", err)
	}
	if err := st.AddAlbumUsers(albumC.ID, []store.AlbumUser{
		{AlbumID: albumC.ID, UserID: owner.ID, Role: "editor"},
	}); err != nil {
		t.Fatalf("AddAlbumUsers: %v", err)
	}

	albumD, err := st.CreateAlbum(owner.ID, "Locked Cover", "", nil)
	if err != nil {
		t.Fatalf("CreateAlbum(Locked): %v", err)
	}
	lockedCover := locked.ID
	if _, err := st.UpdateAlbum(owner.ID, albumD.ID, nil, nil, &lockedCover, nil, nil); err != nil {
		t.Fatalf("UpdateAlbum(Locked cover): %v", err)
	}

	cfg := &config.Config{DataDir: t.TempDir()}
	return &albumsTestFixture{
		handler: New(Deps{Config: cfg, Store: st}),
		st:      st,
		token:   token,
		user:    owner,
		albumA:  albumA,
		albumB:  albumB,
		albumC:  albumC,
		albumD:  albumD,
		asset1:  asset1,
		assetX:  locked,
	}
}

func (f *albumsTestFixture) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Authorization", "Bearer "+f.token)
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

func (f *albumsTestFixture) listAlbums(t *testing.T, query string) map[string]albumsListResponse {
	t.Helper()
	rec := f.get(t, "/api/albums"+query)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/albums%s status = %d, body = %s", query, rec.Code, rec.Body.String())
	}
	var rows []albumsListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &rows); err != nil {
		t.Fatalf("decode albums: %v (body %s)", err, rec.Body.String())
	}
	byID := make(map[string]albumsListResponse, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}
	return byID
}

// TestListAlbumsBatchesMetadata exercises GET /api/albums over a real database:
// counts must come from the grouped query (live rows only), membership and
// owner must be resolved for every album, and a locked cover must be withheld.
func TestListAlbumsBatchesMetadata(t *testing.T) {
	f := newAlbumsTestFixture(t)
	albums := f.listAlbums(t, "")

	if len(albums) != 4 {
		t.Fatalf("albums visible = %d, want 4 (got %+v)", len(albums), albums)
	}

	alpha, ok := albums[f.albumA.ID]
	if !ok {
		t.Fatalf("Alpha missing from list: %+v", albums)
	}
	if alpha.AssetCount != 2 {
		t.Fatalf("Alpha assetCount = %d, want 2", alpha.AssetCount)
	}
	if alpha.OwnerID != f.user.ID {
		t.Fatalf("Alpha ownerId = %q, want %q", alpha.OwnerID, f.user.ID)
	}
	if alpha.AlbumThumbnailAssetID == nil || *alpha.AlbumThumbnailAssetID != f.asset1.ID {
		t.Fatalf("Alpha cover = %v, want %q", alpha.AlbumThumbnailAssetID, f.asset1.ID)
	}
	if alpha.Shared {
		t.Fatalf("Alpha reported shared, want not shared")
	}
	if len(alpha.AlbumUsers) != 1 || alpha.AlbumUsers[0].Role != "owner" || alpha.AlbumUsers[0].User.ID != f.user.ID {
		t.Fatalf("Alpha albumUsers = %+v, want the owner only", alpha.AlbumUsers)
	}

	beta, ok := albums[f.albumB.ID]
	if !ok {
		t.Fatalf("Beta missing from list: %+v", albums)
	}
	if beta.AssetCount != 0 {
		t.Fatalf("Beta assetCount = %d, want 0 (asset trashed)", beta.AssetCount)
	}

	shared, ok := albums[f.albumC.ID]
	if !ok {
		t.Fatalf("shared album missing from list: %+v", albums)
	}
	if !shared.Shared {
		t.Fatalf("shared album reported not shared: %+v", shared)
	}
	if shared.OwnerID == f.user.ID {
		t.Fatalf("shared album ownerId = %q, want another user", shared.OwnerID)
	}
	roles := map[string]string{}
	for _, member := range shared.AlbumUsers {
		roles[member.User.ID] = member.Role
	}
	if roles[f.user.ID] != "editor" {
		t.Fatalf("shared album roles = %+v, want caller as editor", roles)
	}

	lockedCover, ok := albums[f.albumD.ID]
	if !ok {
		t.Fatalf("locked-cover album missing from list: %+v", albums)
	}
	if lockedCover.AlbumThumbnailAssetID != nil {
		t.Fatalf("locked cover leaked: %v", *lockedCover.AlbumThumbnailAssetID)
	}
}

// TestListAlbumsFilters covers the assetId and shared filters, which used to
// load every album's assets and rebuild each DTO to answer.
func TestListAlbumsFilters(t *testing.T) {
	f := newAlbumsTestFixture(t)

	if got := f.listAlbums(t, "?assetId="+f.asset1.ID); len(got) != 1 {
		t.Fatalf("assetId filter returned %d albums, want 1 (%+v)", len(got), got)
	} else if _, ok := got[f.albumA.ID]; !ok {
		t.Fatalf("assetId filter dropped the album holding the asset: %+v", got)
	}

	onlyShared := f.listAlbums(t, "?isShared=true")
	if len(onlyShared) != 1 {
		t.Fatalf("isShared=true returned %d albums, want 1 (%+v)", len(onlyShared), onlyShared)
	}
	if _, ok := onlyShared[f.albumC.ID]; !ok {
		t.Fatalf("isShared=true dropped the shared album: %+v", onlyShared)
	}

	notShared := f.listAlbums(t, "?isShared=false")
	if len(notShared) != 3 {
		t.Fatalf("isShared=false returned %d albums, want 3 (%+v)", len(notShared), notShared)
	}
	if _, ok := notShared[f.albumC.ID]; ok {
		t.Fatalf("isShared=false kept the shared album: %+v", notShared)
	}
}

// TestAlbumStatisticsCounts pins GET /api/albums/statistics to the same view of
// sharing the list endpoint reports.
func TestAlbumStatisticsCounts(t *testing.T) {
	f := newAlbumsTestFixture(t)
	rec := f.get(t, "/api/albums/statistics")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/albums/statistics status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var stats struct {
		Owned     int `json:"owned"`
		Shared    int `json:"shared"`
		NotShared int `json:"notShared"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &stats); err != nil {
		t.Fatalf("decode statistics: %v (body %s)", err, rec.Body.String())
	}
	if stats.Owned != 3 {
		t.Fatalf("owned = %d, want 3", stats.Owned)
	}
	if stats.Shared != 1 {
		t.Fatalf("shared = %d, want 1", stats.Shared)
	}
	if stats.NotShared != 3 {
		t.Fatalf("notShared = %d, want 3", stats.NotShared)
	}
}

// TestAlbumByIDBatchesOwnerAndMembers keeps the album page at a fixed number of
// statements however many people it is shared with. The owner and every member
// used to cost one GetUserByID each, and the cover cost a full asset read plus
// its exif row just to answer "is the cover locked".
func TestAlbumByIDBatchesOwnerAndMembers(t *testing.T) {
	log := installQueryCounter(t)
	f := newAlbumsTestFixture(t)

	// A crowd: the album with the most members is the one the old loop paid for.
	crowd := make([]store.AlbumUser, 0, 5)
	for i := 0; i < 5; i++ {
		member, err := f.st.CreateUser(fmt.Sprintf("member-%d@example.com", i), "Member", "pw-for-tests", false, "")
		if err != nil {
			t.Fatalf("CreateUser(member %d): %v", i, err)
		}
		crowd = append(crowd, store.AlbumUser{UserID: member.ID, Role: "editor"})
	}
	crowded, err := f.st.CreateAlbum(f.user.ID, "Crowded", "", nil)
	if err != nil {
		t.Fatalf("CreateAlbum(Crowded): %v", err)
	}
	if err := f.st.AddAlbumUsers(crowded.ID, crowd); err != nil {
		t.Fatalf("AddAlbumUsers(Crowded): %v", err)
	}

	// Warm the credential cache, so a measured call carries only album work.
	if rec := f.get(t, "/api/albums/"+f.albumA.ID+"?withoutAssets=true"); rec.Code != http.StatusOK {
		t.Fatalf("warm album read = %d: %s", rec.Code, rec.Body.String())
	}

	cases := []struct {
		name       string
		albumID    string
		albumUsers int
		covers     int
	}{
		{"owner only", f.albumA.ID, 1, 1},
		{"one member", f.albumC.ID, 2, 1},
		{"five members", crowded.ID, 6, 0},
	}
	for _, c := range cases {
		log.reset()
		rec := f.get(t, "/api/albums/"+c.albumID+"?withoutAssets=true")
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: GET album = %d: %s", c.name, rec.Code, rec.Body.String())
		}
		var dto struct {
			AlbumUsers []struct {
				Role string `json:"role"`
				User struct {
					ID string `json:"id"`
				} `json:"user"`
			} `json:"albumUsers"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &dto); err != nil {
			t.Fatalf("%s: decode album: %v (%s)", c.name, err, rec.Body.String())
		}
		if len(dto.AlbumUsers) != c.albumUsers {
			t.Fatalf("%s: albumUsers = %d, want %d: %s", c.name, len(dto.AlbumUsers), c.albumUsers, rec.Body.String())
		}
		for _, member := range dto.AlbumUsers {
			if member.User.ID == "" {
				t.Fatalf("%s: album user rendered without an id: %s", c.name, rec.Body.String())
			}
			if member.Role == "" {
				t.Fatalf("%s: album user rendered without a role: %s", c.name, rec.Body.String())
			}
		}

		queries := log.statements()
		if got := countStatements(queries, "asset_exif"); got != 0 {
			t.Fatalf("%s: album read issued %d asset_exif statements, want 0: %v", c.name, got, queries)
		}
		if got := countStatements(queries, "FROM users u"); got != 1 {
			t.Fatalf("%s: album read issued %d user statements, want 1: %v", c.name, got, queries)
		}
		if got := countStatements(queries, "FROM assets a"); got != c.covers {
			t.Fatalf("%s: album read issued %d asset statements, want %d: %v", c.name, got, c.covers, queries)
		}
	}
}
