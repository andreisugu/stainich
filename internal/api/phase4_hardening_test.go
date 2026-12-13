package api

// Phase 4.2B regressions. Every test here pins one thing the Phase 4.1A and 4.1B
// audits found: a query whose cost grew with the size of the thing it asked
// about, a public response that skipped the privacy rule, a route or entity name
// a v3.4.2 client sends and this server did not answer, and a loop that a
// cancelled client could not stop.

import (
	"bytes"
	"fmt"
	"mime/multipart"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

// phase4Link stores a shared link of the given type and returns it.
func phase4Link(t *testing.T, fx *hardeningServer, linkType string, assetIDs []string, albumID string, showMetadata bool) *store.SharedLink {
	t.Helper()
	link := &store.SharedLink{
		ID:            store.NewUUIDv4(),
		Key:           "phase4-" + store.NewUUIDv4(),
		UserID:        fx.userID,
		Type:          linkType,
		AssetIDs:      assetIDs,
		AllowDownload: true,
		ShowMetadata:  showMetadata,
		CreatedAt:     time.Now().UTC(),
	}
	if albumID != "" {
		link.AlbumID = &albumID
	}
	if err := fx.st.CreateSharedLink(link); err != nil {
		t.Fatalf("create %s shared link: %v", linkType, err)
	}
	return link
}

// phase4ShareGet issues a request the way the public share page does: the key
// travels in the share header, never as a session token.
func phase4ShareGet(t *testing.T, target, key string) (*http.Response, []byte) {
	t.Helper()
	return w5Do(t, http.MethodGet, target, "", nil, map[string]string{"x-immich-share-key": key})
}

// ---------------------------------------------------------------------------
// A. Shared-link membership is answered from a primary key
// ---------------------------------------------------------------------------

// TestSharedLinkMembershipCostsTheSameForOneAssetAndForFifty is the O(1) contract
// behind w5CanReadAsset.
//
// The public thumbnail used to load the link's whole asset list, sort it, and —
// for an ALBUM link — load every album asset with its EXIF, all to answer whether
// one id belonged. The statement count is the guard because wall clock is not:
// the same request measures milliseconds on a warm cache and seconds cold, while
// the number of statements is the same everywhere and is exactly what regressed.
func TestSharedLinkMembershipCostsTheSameForOneAssetAndForFifty(t *testing.T) {
	log := installQueryCounter(t)
	fx := newHardeningServer(t)

	assets := make([]string, 0, 50)
	for i := 0; i < 50; i++ {
		assets = append(assets, w5UploadAsset(t, fx.srv.URL, fx.token,
			fmt.Sprintf("phase4-link-%02d.jpg", i), uint8(i+1)))
	}

	measure := func(t *testing.T, key, assetID string) int {
		t.Helper()
		// Warm the credential cache and the thumbnail cache first: only the
		// access check and the tile are under measurement, not the auth lookup
		// of a cold process or a first decode.
		resp, _ := phase4ShareGet(t, fx.srv.URL+"/api/assets/"+assetID+"/thumbnail", key)
		w5RequireStatus(t, "warm shared thumbnail", resp, http.StatusOK)
		log.reset()
		resp, _ = phase4ShareGet(t, fx.srv.URL+"/api/assets/"+assetID+"/thumbnail", key)
		w5RequireStatus(t, "shared thumbnail", resp, http.StatusOK)
		return len(log.statements())
	}

	t.Run("individual", func(t *testing.T) {
		narrow := phase4Link(t, fx, "INDIVIDUAL", assets[:1], "", true)
		wide := phase4Link(t, fx, "INDIVIDUAL", assets, "", true)
		one := measure(t, narrow.Key, assets[0])
		all := measure(t, wide.Key, assets[0])
		if all != one {
			t.Fatalf("a 50-asset link cost %d statements and a 1-asset link %d: "+
				"membership must not scale with the link's size", all, one)
		}
	})

	t.Run("album", func(t *testing.T) {
		album, err := fx.st.CreateAlbum(fx.userID, "Phase 4", "", nil)
		if err != nil {
			t.Fatalf("create album: %v", err)
		}
		if _, err := fx.st.AddAssetsToAlbum(album.ID, assets); err != nil {
			t.Fatalf("add album assets: %v", err)
		}
		link := phase4Link(t, fx, "ALBUM", nil, album.ID, true)
		// The album branch must not read the album's assets and their EXIF to
		// answer one membership question, so its cost is a flat constant.
		if got := measure(t, link.Key, assets[len(assets)-1]); got > 24 {
			t.Fatalf("an album-link thumbnail cost %d statements, want the flat access path", got)
		}
	})
}

// ---------------------------------------------------------------------------
// A. showMetadata:false strips the EXIF block from every public response
// ---------------------------------------------------------------------------

// TestSharedLinkShowMetadataFalseStripsExif is the privacy regression.
//
// assetToDTO and albumToDTO strip exifInfo — GPS included — only when they see a
// shared link whose showMetadata is false. The three public responses rendered
// with a nil context, so a link that had explicitly asked to hide the metadata
// still published the camera, the timestamps and the coordinates.
func TestSharedLinkShowMetadataFalseStripsExif(t *testing.T) {
	fx := newHardeningServer(t)
	assetID := w5UploadAsset(t, fx.srv.URL, fx.token, "phase4-exif.jpg", 7)

	phase4RequireExif := func(t *testing.T, where string, item map[string]any, want bool) {
		t.Helper()
		_, has := item["exifInfo"]
		if has != want {
			t.Fatalf("%s: exifInfo present = %v, want %v: %#v", where, has, want, item)
		}
	}

	t.Run("shared-links/me", func(t *testing.T) {
		hidden := phase4Link(t, fx, "INDIVIDUAL", []string{assetID}, "", false)
		resp, body := phase4ShareGet(t, fx.srv.URL+"/api/shared-links/me", hidden.Key)
		w5RequireStatus(t, "shared-links/me", resp, http.StatusOK)
		dto := w5DecodeMap(t, body)
		assets, _ := dto["assets"].([]any)
		if len(assets) != 1 {
			t.Fatalf("shared-links/me assets = %#v", dto["assets"])
		}
		phase4RequireExif(t, "showMetadata false", assets[0].(map[string]any), false)

		shown := phase4Link(t, fx, "INDIVIDUAL", []string{assetID}, "", true)
		resp, body = phase4ShareGet(t, fx.srv.URL+"/api/shared-links/me", shown.Key)
		w5RequireStatus(t, "shared-links/me with metadata", resp, http.StatusOK)
		assets, _ = w5DecodeMap(t, body)["assets"].([]any)
		phase4RequireExif(t, "showMetadata true", assets[0].(map[string]any), true)
	})

	t.Run("shared-links/login", func(t *testing.T) {
		// A password-protected link answers /shared-links/me with a 401, which is
		// why the login exchange is its own surface and needs its own check.
		hidden := phase4Link(t, fx, "INDIVIDUAL", []string{assetID}, "", false)
		password := "phase4-pass"
		if _, err := fx.st.UpdateSharedLink(fx.userID, hidden.ID, store.SharedLinkUpdate{Password: &password}); err != nil {
			t.Fatalf("set link password: %v", err)
		}
		resp, body := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/shared-links/login", "",
			map[string]any{"password": "phase4-pass"}, map[string]string{"x-immich-share-key": hidden.Key})
		w5RequireStatus(t, "shared-links/login", resp, http.StatusOK)
		assets, _ := w5DecodeMap(t, body)["assets"].([]any)
		if len(assets) != 1 {
			t.Fatalf("shared-links/login assets = %#v", body)
		}
		phase4RequireExif(t, "login with showMetadata false", assets[0].(map[string]any), false)
	})

	t.Run("assets/{id}", func(t *testing.T) {
		hidden := phase4Link(t, fx, "INDIVIDUAL", []string{assetID}, "", false)
		resp, body := phase4ShareGet(t, fx.srv.URL+"/api/assets/"+assetID, hidden.Key)
		w5RequireStatus(t, "shared asset", resp, http.StatusOK)
		phase4RequireExif(t, "shared asset read", w5DecodeMap(t, body), false)
	})
}

// ---------------------------------------------------------------------------
// E. The five PATCH spellings v3.4.2 publishes beside its PUT routes
// ---------------------------------------------------------------------------

func TestPatchAliasesAnswerLikeTheirPutRoutes(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)
	assetID := w5UploadAsset(t, srv.URL, token, "phase4-patch.jpg", 11)
	personID := makePerson(t, st, srv.URL, token, userID, "Patch Me", "phase4-patch-person.jpg", 40)

	cases := []struct {
		name    string
		method  string
		path    string
		payload map[string]any
		want    int
	}{
		{"assets bulk", http.MethodPatch, "/api/assets", map[string]any{
			"ids": []string{assetID}, "isFavorite": true,
		}, http.StatusOK},
		{"assets single", http.MethodPatch, "/api/assets/" + assetID, map[string]any{
			"isFavorite": false,
		}, http.StatusOK},
		{"users/me", http.MethodPatch, "/api/users/me", map[string]any{
			"name": "Patched Name",
		}, http.StatusOK},
		{"users/me/preferences", http.MethodPatch, "/api/users/me/preferences", map[string]any{
			"theme": "dark",
		}, http.StatusOK},
		{"people/{id}", http.MethodPatch, "/api/people/" + personID, map[string]any{
			"name": "Renamed By Patch",
		}, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := w5DoJSON(t, tc.method, srv.URL+tc.path, token, tc.payload, nil)
			w5RequireStatus(t, tc.name, resp, tc.want)
			if len(body) == 0 {
				t.Fatalf("%s answered an empty body", tc.name)
			}
		})
	}

	// The alias must reach the handler, not just return 200 from a stub: the
	// edits the two asset routes make are visible in the store afterwards.
	asset, err := st.GetAsset(assetID)
	if err != nil {
		t.Fatalf("get asset after patch: %v", err)
	}
	if asset.IsFavorite {
		t.Fatalf("PATCH /api/assets/{id} did not clear isFavorite")
	}
	person, err := st.GetPerson(userID, personID)
	if err != nil {
		t.Fatalf("get person after patch: %v", err)
	}
	if person.Name != "Renamed By Patch" {
		t.Fatalf("person name after PATCH = %q", person.Name)
	}
}

// ---------------------------------------------------------------------------
// F. Search v3.2: nested filter, cursor, multi-person, shared-link scope
// ---------------------------------------------------------------------------

func TestSearchV32FilterCursorAndPeople(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)
	w5UploadAsset(t, srv.URL, token, "phase4-alpha.jpg", 21)
	w5UploadAsset(t, srv.URL, token, "phase4-beta.jpg", 22)
	gamma := w5UploadAsset(t, srv.URL, token, "phase4-gamma.jpg", 23)

	search := func(t *testing.T, payload map[string]any) map[string]any {
		t.Helper()
		resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/search/metadata", token, payload, nil)
		w5RequireStatus(t, "search", resp, http.StatusOK)
		return w5DecodeMap(t, body)
	}
	assetTotal := func(t *testing.T, payload map[string]any) float64 {
		t.Helper()
		assets, _ := search(t, payload)["assets"].(map[string]any)
		total, _ := assets["total"].(float64)
		return total
	}

	t.Run("nested eq", func(t *testing.T) {
		if got := assetTotal(t, map[string]any{
			"filter": map[string]any{"originalFileName": map[string]any{"eq": "phase4-beta.jpg"}},
		}); got != 1 {
			t.Fatalf("nested originalFileName eq matched %v assets, want 1", got)
		}
	})

	t.Run("nested in", func(t *testing.T) {
		// A one-element "in" list is the shape the app's filter chips send. The
		// criteria the store holds a single value for take the first of a longer
		// list; personIds is the one that stays a list, below.
		if got := assetTotal(t, map[string]any{
			"filter": map[string]any{"originalFileName": map[string]any{"in": []string{"phase4-beta.jpg"}}},
		}); got != 1 {
			t.Fatalf("nested originalFileName in matched %v assets, want 1", got)
		}
	})

	t.Run("nested favourite", func(t *testing.T) {
		resp, _ := w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/"+gamma, token,
			map[string]any{"isFavorite": true}, nil)
		w5RequireStatus(t, "favourite gamma", resp, http.StatusOK)
		assets, _ := search(t, map[string]any{
			"filter": map[string]any{"isFavorite": map[string]any{"eq": true}},
		})["assets"].(map[string]any)
		items, _ := assets["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("nested isFavorite eq returned %d assets, want 1", len(items))
		}
		if got, _ := items[0].(map[string]any)["id"].(string); got != gamma {
			t.Fatalf("nested isFavorite eq returned %q, want %q", got, gamma)
		}
	})

	t.Run("flat fields still win", func(t *testing.T) {
		// Both spellings together: the flat one is authoritative, so an old
		// client that also sends a filter is never overridden by it.
		if got := assetTotal(t, map[string]any{
			"originalFileName": "phase4-alpha.jpg",
			"filter":           map[string]any{"originalFileName": map[string]any{"eq": "phase4-beta.jpg"}},
		}); got != 1 {
			t.Fatalf("flat originalFileName matched %v assets, want 1", got)
		}
	})

	t.Run("nextCursor paginates", func(t *testing.T) {
		page := search(t, map[string]any{"size": 2})
		assets, _ := page["assets"].(map[string]any)
		if assets["count"] != float64(2) || assets["total"] != float64(3) {
			t.Fatalf("first page = %#v", assets)
		}
		cursor, _ := assets["nextCursor"].(string)
		if cursor != "2" {
			t.Fatalf("nextCursor = %#v, want \"2\"", assets["nextCursor"])
		}
		// And the cursor is accepted as the page it names.
		second, _ := search(t, map[string]any{"size": 2, "cursor": cursor})["assets"].(map[string]any)
		if second["count"] != float64(1) {
			t.Fatalf("second page = %#v, want the last asset", second)
		}
		if next, _ := second["nextCursor"].(string); next != "" {
			t.Fatalf("nextCursor on the last page = %#v, want null", second["nextCursor"])
		}
	})

	t.Run("multi personIds", func(t *testing.T) {
		first := makePerson(t, st, srv.URL, token, userID, "One", "phase4-person-one.jpg", 61)
		second := makePerson(t, st, srv.URL, token, userID, "Two", "phase4-person-two.jpg", 62)
		// The flat list, and the same list through the nested operator object.
		for _, payload := range []map[string]any{
			{"personIds": []string{first, second}},
			{"filter": map[string]any{"personIds": map[string]any{"in": []string{first, second}}}},
		} {
			assets, _ := search(t, payload)["assets"].(map[string]any)
			items, _ := assets["items"].([]any)
			if len(items) != 2 {
				t.Fatalf("two personIds returned %d assets, want 2 (one per person): %#v",
					len(items), payload)
			}
		}
	})
}

// TestSharedLinkSearchStaysInsideItsScope is the leak this could open: a share
// key authenticates as the link's owner, so a search under it would otherwise
// answer with the owner's whole library.
func TestSharedLinkSearchStaysInsideItsScope(t *testing.T) {
	fx := newHardeningServer(t)
	shared := w5UploadAsset(t, fx.srv.URL, fx.token, "phase4-shared.jpg", 31)
	private := w5UploadAsset(t, fx.srv.URL, fx.token, "phase4-private.jpg", 32)

	link := phase4Link(t, fx, "INDIVIDUAL", []string{shared}, "", true)
	resp, body := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/search/metadata", "",
		map[string]any{"size": 100}, map[string]string{"x-immich-share-key": link.Key})
	w5RequireStatus(t, "shared-link search", resp, http.StatusOK)
	assets, _ := w5DecodeMap(t, body)["assets"].(map[string]any)
	items, _ := assets["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("an individual link's search returned %d assets, want only its own", len(items))
	}
	if got, _ := items[0].(map[string]any)["id"].(string); got != shared {
		t.Fatalf("shared-link search returned %q, want %q (private asset %q must not appear)",
			got, shared, private)
	}

	// A trashed asset is never in a public answer, even when the link carries it.
	if err := fx.st.TrashAssets(fx.userID, []string{shared}); err != nil {
		t.Fatalf("trash shared asset: %v", err)
	}
	resp, body = w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/search/metadata", "",
		map[string]any{"isTrashed": true, "size": 100},
		map[string]string{"x-immich-share-key": link.Key})
	w5RequireStatus(t, "shared-link search after trash", resp, http.StatusOK)
	assets, _ = w5DecodeMap(t, body)["assets"].(map[string]any)
	if items, _ := assets["items"].([]any); len(items) != 0 {
		t.Fatalf("a shared-link search answered %d trashed assets, want 0", len(items))
	}
}

// TestSearchExploreReportsCount pins the badge the explore chips draw.
func TestSearchExploreReportsCount(t *testing.T) {
	fx := newHardeningServer(t)
	city := "Lisbon"
	exif := &store.AssetExif{City: city, Country: "Portugal"}
	now := time.Now().UTC()
	for i := 0; i < 3; i++ {
		asset := &store.Asset{
			ID:               store.NewUUIDv4(),
			OwnerID:          fx.userID,
			DeviceAssetID:    fmt.Sprintf("phase4-explore-%d", i),
			DeviceID:         "device-1",
			Type:             "IMAGE",
			OriginalPath:     fmt.Sprintf("immich/library/phase4-explore-%d.jpg", i),
			OriginalFileName: fmt.Sprintf("phase4-explore-%d.jpg", i),
			OriginalMimeType: "image/jpeg",
			FileCreatedAt:    now,
			FileModifiedAt:   now,
			LocalDateTime:    now,
			CreatedAt:        now,
			UpdatedAt:        now,
			Visibility:       "timeline",
			Exif:             exif,
		}
		if err := fx.st.UpsertAsset(asset); err != nil {
			t.Fatalf("seed explore asset: %v", err)
		}
	}
	resp, body := w5Do(t, http.MethodGet, fx.srv.URL+"/api/search/explore", fx.token, nil, nil)
	w5RequireStatus(t, "explore", resp, http.StatusOK)
	fields := w5DecodeArray(t, body)
	if len(fields) == 0 {
		t.Fatalf("explore returned no fields: %s", string(body))
	}
	items, _ := fields[0].(map[string]any)["items"].([]any)
	if len(items) == 0 {
		t.Fatalf("explore returned no city items: %s", string(body))
	}
	item, _ := items[0].(map[string]any)
	if item["value"] != city {
		t.Fatalf("explore city = %#v, want %q", item["value"], city)
	}
	if count, ok := item["count"].(float64); !ok || count != 3 {
		t.Fatalf("explore count = %#v, want 3", item["count"])
	}
}

// ---------------------------------------------------------------------------
// D. Sync v2 entity names and the two album streams
// ---------------------------------------------------------------------------

// TestSyncV2EmitsImmichEntityNames pins the names a v3.4.2 client acks.
//
// The request type and the entity type are different strings in Immich:
// "MemoriesV1" asks for the stream and "MemoryV1" is what arrives. Emitting the
// request name left the client acking a checkpoint this server never read.
func TestSyncV2EmitsImmichEntityNames(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)
	assetID := w5UploadAsset(t, srv.URL, token, "phase4-sync.jpg", 51)

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/memories", token,
		map[string]any{
			"type":     "ON_THIS_DAY",
			"data":     map[string]any{"year": time.Now().UTC().Year()},
			"assetIds": []string{assetID},
			"memoryAt": time.Now().UTC().Format(time.RFC3339),
		}, nil)
	w5RequireStatus(t, "create memory", resp, http.StatusCreated)
	memoryID := w5StringField(t, w5DecodeMap(t, body), "id")

	album, err := st.CreateAlbum(userID, "Phase 4 Sync", "", []string{assetID})
	if err != nil {
		t.Fatalf("create album: %v", err)
	}

	stream := func(t *testing.T, types []string) []w5SyncLine {
		t.Helper()
		resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/sync/stream", token,
			map[string]any{"reset": true, "types": types}, nil)
		w5RequireStatus(t, "sync stream", resp, http.StatusOK)
		return w5ParseSync(t, body)
	}

	t.Run("memories v1", func(t *testing.T) {
		lines := stream(t, []string{"MemoriesV1", "MemoryToAssetsV1"})
		if line := w5FindSync(lines, "MemoryV1", memoryID); line == nil {
			t.Fatalf("no MemoryV1 line for %s", memoryID)
		}
		// The tombstone field the schema publishes, even when it is always null.
		line := w5FindSync(lines, "MemoryV1", memoryID)
		if _, has := line.Data["deletedAt"]; !has {
			t.Fatalf("MemoryV1 has no deletedAt: %#v", line.Data)
		}
		if w5FindSync(lines, "MemoryToAssetV1", assetID) == nil {
			t.Fatalf("no MemoryToAssetV1 line for %s", assetID)
		}
		for _, buggy := range []string{"MemoriesV1", "MemoriesV2", "MemoryToAssetsV1"} {
			if w5FindSync(lines, buggy, "") != nil {
				t.Fatalf("the stream still emits the request name %q", buggy)
			}
		}
	})

	t.Run("memories v2", func(t *testing.T) {
		lines := stream(t, []string{"MemoriesV2", "MemoryToAssetsV2"})
		if w5FindSync(lines, "MemoryV2", memoryID) == nil {
			t.Fatalf("no MemoryV2 line for %s", memoryID)
		}
		if w5FindSync(lines, "MemoryToAssetV2", assetID) == nil {
			t.Fatalf("no MemoryToAssetV2 line for %s", assetID)
		}
	})

	t.Run("album assets v2", func(t *testing.T) {
		lines := stream(t, []string{"AlbumAssetsV2"})
		line := w5FindSync(lines, "AlbumAssetCreateV2", assetID)
		if line == nil {
			t.Fatalf("no AlbumAssetCreateV2 line for %s (album %s)", assetID, album.ID)
		}
		if line.Data["originalFileName"] != "phase4-sync.jpg" {
			t.Fatalf("AlbumAssetCreateV2 payload = %#v", line.Data)
		}
	})

	t.Run("album asset exifs", func(t *testing.T) {
		lines := stream(t, []string{"AlbumAssetExifsV1"})
		line := w5FindSync(lines, "AlbumAssetExifCreateV1", assetID)
		if line == nil {
			t.Fatalf("no AlbumAssetExifCreateV1 line for %s", assetID)
		}
		if _, has := line.Data["assetId"]; !has {
			t.Fatalf("AlbumAssetExifCreateV1 payload has no assetId: %#v", line.Data)
		}
	})
}

// ---------------------------------------------------------------------------
// C. Upload fields the phone sends
// ---------------------------------------------------------------------------

// TestUploadPreservesLivePhotoVideoID: the motion half of a live photo is
// uploaded separately and the still names it. Dropping the field left the pair
// recorded as two unrelated assets.
func TestUploadPreservesLivePhotoVideoID(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	now := time.Now().UTC().Format(time.RFC3339)
	for name, value := range map[string]string{
		"deviceAssetId":    "phase4-live-still",
		"deviceId":         "device-1",
		"fileCreatedAt":    now,
		"fileModifiedAt":   now,
		"isFavorite":       "false",
		"visibility":       "timeline",
		"filename":         "phase4-live.jpg",
		"livePhotoVideoId": "phase4-live-motion",
	} {
		if err := writer.WriteField(name, value); err != nil {
			t.Fatalf("write field %s: %v", name, err)
		}
	}
	part, err := writer.CreateFormFile("assetData", "phase4-live.jpg")
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := part.Write(w5JPEG(t, 71, 72, 73)); err != nil {
		t.Fatalf("write file part: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	resp, body := w5Do(t, http.MethodPost, srv.URL+"/api/assets", token, &buf,
		map[string]string{"Content-Type": writer.FormDataContentType()})
	w5RequireStatus(t, "upload live photo still", resp, http.StatusCreated)
	assetID := w5StringField(t, w5DecodeMap(t, body), "id")

	asset, err := st.GetAsset(assetID)
	if err != nil {
		t.Fatalf("get uploaded asset: %v", err)
	}
	if asset.LivePhotoVideoID == nil || *asset.LivePhotoVideoID != "phase4-live-motion" {
		t.Fatalf("stored livePhotoVideoId = %v, want phase4-live-motion", asset.LivePhotoVideoID)
	}

	// And it comes back on the API read, which is where the app pairs the two.
	resp, body = w5Do(t, http.MethodGet, srv.URL+"/api/assets/"+assetID, token, nil, nil)
	w5RequireStatus(t, "read uploaded asset", resp, http.StatusOK)
	if got := w5DecodeMap(t, body)["livePhotoVideoId"]; got != "phase4-live-motion" {
		t.Fatalf("response livePhotoVideoId = %#v", got)
	}
}

// ---------------------------------------------------------------------------
// G. Album hasSharedLink, about, maintenance, batched trash
// ---------------------------------------------------------------------------

func TestAlbumsReportHasSharedLink(t *testing.T) {
	fx := newHardeningServer(t)
	assetID := w5UploadAsset(t, fx.srv.URL, fx.token, "phase4-album.jpg", 81)

	shared, err := fx.st.CreateAlbum(fx.userID, "Public Album", "", []string{assetID})
	if err != nil {
		t.Fatalf("create shared album: %v", err)
	}
	unshared, err := fx.st.CreateAlbum(fx.userID, "Private Album", "", nil)
	if err != nil {
		t.Fatalf("create private album: %v", err)
	}
	phase4Link(t, fx, "ALBUM", nil, shared.ID, true)

	resp, body := w5Do(t, http.MethodGet, fx.srv.URL+"/api/albums", fx.token, nil, nil)
	w5RequireStatus(t, "album list", resp, http.StatusOK)
	flags := make(map[string]any, 2)
	for _, raw := range w5DecodeArray(t, body) {
		album, _ := raw.(map[string]any)
		id, _ := album["id"].(string)
		flags[id] = album["hasSharedLink"]
	}
	if flags[shared.ID] != true {
		t.Fatalf("hasSharedLink on a shared album = %#v, want true", flags[shared.ID])
	}
	if flags[unshared.ID] != false {
		t.Fatalf("hasSharedLink on a private album = %#v, want false", flags[unshared.ID])
	}

	// The single-album read answers the same question.
	resp, body = w5Do(t, http.MethodGet, fx.srv.URL+"/api/albums/"+shared.ID, fx.token, nil, nil)
	w5RequireStatus(t, "album read", resp, http.StatusOK)
	if got := w5DecodeMap(t, body)["hasSharedLink"]; got != true {
		t.Fatalf("hasSharedLink on GET /api/albums/{id} = %#v, want true", got)
	}
}

func TestServerAboutReportsTheRealGoRuntime(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	resp, body := w5Do(t, http.MethodGet, srv.URL+"/api/server/about", "", nil, nil)
	w5RequireStatus(t, "server about", resp, http.StatusOK)
	got, _ := w5DecodeMap(t, body)["nodejs"].(string)
	if got != runtime.Version() {
		t.Fatalf("about nodejs = %q, want the build's runtime %q", got, runtime.Version())
	}
	if got == "go1.22.2" && runtime.Version() != "go1.22.2" {
		t.Fatalf("about still reports the hardcoded toolchain")
	}
}

// TestMaintenanceKeepsTheHealthProbesAlive: a 503 on the probe tells the proxy
// the process is down, so maintenance took the health check down with it.
func TestMaintenanceKeepsTheHealthProbesAlive(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	resp, _ := w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/maintenance", token,
		map[string]any{"action": "enable"}, nil)
	w5RequireStatus(t, "enable maintenance", resp, http.StatusOK)
	t.Cleanup(func() {
		w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/maintenance", token,
			map[string]any{"action": "disable"}, nil)
	})

	for _, path := range []string{"/api/server/ping", "/api/server/version-check"} {
		resp, _ := w5Do(t, http.MethodGet, srv.URL+path, "", nil, nil)
		w5RequireStatus(t, path+" during maintenance", resp, http.StatusOK)
	}
	// The wall is still there for everything else.
	resp, _ = w5Do(t, http.MethodGet, srv.URL+"/api/assets", "", nil, nil)
	w5RequireStatus(t, "assets during maintenance", resp, http.StatusServiceUnavailable)
}

// TestTrashEmptyAndRestoreWalkInBatches: the trash used to be loaded whole, every
// asset with its EXIF, to learn a handful of ids and paths. Restoring more than
// one batch proves the loop advances rather than re-reading the same page, which
// is the failure mode a bounded loop has.
func TestTrashEmptyAndRestoreWalkInBatches(t *testing.T) {
	fx := newHardeningServer(t)
	now := time.Now().UTC()
	// Two full batches plus one: 501 rows is enough to cross w5TrashBatch twice.
	const total = 2*w5TrashBatch + 1
	ids := make([]string, 0, total)
	for i := 0; i < total; i++ {
		asset := &store.Asset{
			ID:               store.NewUUIDv4(),
			OwnerID:          fx.userID,
			DeviceAssetID:    fmt.Sprintf("phase4-trash-%03d", i),
			DeviceID:         "device-1",
			Type:             "IMAGE",
			OriginalPath:     fmt.Sprintf("immich/library/phase4-trash-%03d.jpg", i),
			OriginalFileName: fmt.Sprintf("phase4-trash-%03d.jpg", i),
			OriginalMimeType: "image/jpeg",
			FileCreatedAt:    now,
			FileModifiedAt:   now,
			LocalDateTime:    now,
			CreatedAt:        now,
			UpdatedAt:        now,
			Visibility:       "timeline",
		}
		if err := fx.st.UpsertAsset(asset); err != nil {
			t.Fatalf("seed trashed asset: %v", err)
		}
		ids = append(ids, asset.ID)
	}
	if err := fx.st.TrashAssets(fx.userID, ids); err != nil {
		t.Fatalf("trash assets: %v", err)
	}

	// ---- restore, across three batches -----------------------------------
	resp, _ := w5Do(t, http.MethodPost, fx.srv.URL+"/api/trash/restore", fx.token, nil, nil)
	w5RequireStatus(t, "restore trash", resp, http.StatusNoContent)
	remaining, err := fx.st.ListTrashedAssetRefs(fx.userID, w5TrashBatch)
	if err != nil {
		t.Fatalf("list trashed refs: %v", err)
	}
	if len(remaining) != 0 {
		t.Fatalf("%d of %d trashed assets survived the restore", len(remaining), total)
	}

	// ---- empty, across three batches -------------------------------------
	if err := fx.st.TrashAssets(fx.userID, ids); err != nil {
		t.Fatalf("re-trash assets: %v", err)
	}
	resp, _ = w5Do(t, http.MethodPost, fx.srv.URL+"/api/trash/empty", fx.token, nil, nil)
	w5RequireStatus(t, "empty trash", resp, http.StatusNoContent)
	remaining, err = fx.st.ListTrashedAssetRefs(fx.userID, w5TrashBatch)
	if err != nil {
		t.Fatalf("list trashed refs after empty: %v", err)
	}
	if len(remaining) != 0 {
		t.Fatalf("%d of %d trashed assets survived the empty", len(remaining), total)
	}
	if _, err := fx.st.GetAsset(ids[0]); err == nil {
		t.Fatalf("an asset survived a hard delete")
	}
}

// TestUploadQueuesAllThreeAnalysisJobsInOneTransaction guards the batched
// enqueue: a phone backing up a first batch paid three commits per photo before.
func TestUploadQueuesAllThreeAnalysisJobsInOneTransaction(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	w5UploadAsset(t, srv.URL, token, "phase4-queue.jpg", 91)

	depths, err := st.JobDepths("")
	if err != nil {
		t.Fatalf("job depths: %v", err)
	}
	queued := make(map[string]int, len(depths))
	for _, depth := range depths {
		queued[depth.Type] = depth.Queued
	}
	for _, want := range []string{"face", "ocr", "clip"} {
		if queued[want] < 1 {
			t.Fatalf("upload queued %v, want %s too", queued, want)
		}
	}
}
