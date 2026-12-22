package api

import (
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

// TestV4ServerVersionAndFeatureRoutes pins the release and feature advertisement
// to the routes that are actually registered.
func TestV4ServerVersionAndFeatureRoutes(t *testing.T) {
	h := New(Deps{})
	version := getServerJSON(t, h, "/api/server/version")
	if version["major"] != float64(4) || version["minor"] != float64(0) || version["patch"] != float64(1) {
		t.Fatalf("version = %#v, want 4.0.1", version)
	}
	if version["featureLevel"] != float64(ServerFeatureLevelAlbumPinning) {
		t.Fatalf("featureLevel = %#v, want %d", version["featureLevel"], ServerFeatureLevelAlbumPinning)
	}
	if !h.mux.hasPattern("PATCH /api/albums/{id}") {
		t.Fatal("album pinning is advertised without PATCH /api/albums/{id}")
	}
}

// TestV4AlbumPinningAndSync covers the DTO and both sync album versions.
func TestV4AlbumPinningAndSync(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)

	first, err := st.CreateAlbum(userID, "First", "", nil)
	if err != nil {
		t.Fatalf("create first album: %v", err)
	}
	second, err := st.CreateAlbum(userID, "Second", "", nil)
	if err != nil {
		t.Fatalf("create second album: %v", err)
	}

	resp, body := w5DoJSON(t, http.MethodPatch, srv.URL+"/api/albums/"+first.ID, token,
		map[string]any{"isPinned": true}, nil)
	w5RequireStatus(t, "pin album", resp, http.StatusOK)
	pinned := w5DecodeMap(t, body)
	if pinned["isPinned"] != true {
		t.Fatalf("pinned album isPinned = %#v", pinned["isPinned"])
	}
	if _, _, _, err := st.GetAlbum(first.ID, false); err != nil {
		t.Fatalf("load pinned album: %v", err)
	}

	resp, body = w5Do(t, http.MethodGet, srv.URL+"/api/albums", token, nil, nil)
	w5RequireStatus(t, "list albums", resp, http.StatusOK)
	albums := w5DecodeArray(t, body)
	if len(albums) != 2 {
		t.Fatalf("list albums = %d, want 2", len(albums))
	}
	firstRow, _ := albums[0].(map[string]any)
	if firstRow["id"] != first.ID || firstRow["isPinned"] != true {
		t.Fatalf("pinned album is not first: %#v", albums)
	}

	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/sync/stream", token,
		map[string]any{"reset": true, "types": []string{"AlbumsV3"}}, nil)
	w5RequireStatus(t, "album v3 sync", resp, http.StatusOK)
	lines := w5ParseSync(t, body)
	albumLine := w5FindSync(lines, "AlbumV3", first.ID)
	if albumLine == nil || albumLine.Data["isPinned"] != true {
		t.Fatalf("AlbumV3 did not carry isPinned: %s", body)
	}
	if w5FindSync(lines, "AlbumV2", "") != nil {
		t.Fatalf("AlbumsV3 unexpectedly emitted AlbumV2: %s", body)
	}

	resp, body = w5DoJSON(t, http.MethodPatch, srv.URL+"/api/albums/"+first.ID, token,
		map[string]any{"isPinned": false}, nil)
	w5RequireStatus(t, "unpin album", resp, http.StatusOK)
	if w5DecodeMap(t, body)["isPinned"] != false {
		t.Fatalf("unpinned album isPinned = %#v", w5DecodeMap(t, body)["isPinned"])
	}
	if _, _, _, err := st.GetAlbum(second.ID, false); err != nil {
		t.Fatalf("load second album: %v", err)
	}
}

// TestV4BulkTagOperations covers both new tag routes and their response shapes.
func TestV4BulkTagOperations(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)
	assetID := w5UploadAsset(t, srv.URL, token, "v4-tags.jpg", 17)
	tag, err := st.CreateTag(userID, "V4", "", nil)
	if err != nil {
		t.Fatalf("create tag: %v", err)
	}
	if _, err := st.TagAssets(userID, tag.ID, []string{assetID}); err != nil {
		t.Fatalf("tag asset: %v", err)
	}

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/tags/assets/search", token,
		map[string]any{"assetIds": []string{assetID}}, nil)
	w5RequireStatus(t, "tags for assets", resp, http.StatusOK)
	rows := w5DecodeArray(t, body)
	if len(rows) != 1 {
		t.Fatalf("tags for assets = %s, want one tag", body)
	}
	row, _ := rows[0].(map[string]any)
	if row["tagId"] != tag.ID {
		t.Fatalf("tag search row = %#v, want tag %s", row, tag.ID)
	}
	ids, _ := row["assetIds"].([]any)
	if len(ids) != 1 || ids[0] != assetID {
		t.Fatalf("tag search assetIds = %#v", row["assetIds"])
	}

	resp, body = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/tags/assets", token,
		map[string]any{"tagIds": []string{tag.ID}, "assetIds": []string{assetID}}, nil)
	w5RequireStatus(t, "bulk untag", resp, http.StatusOK)
	if got := w5DecodeMap(t, body)["count"]; got != float64(1) {
		t.Fatalf("bulk untag count = %#v, want 1", got)
	}
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/tags/assets", token,
		map[string]any{"tagIds": []string{"not-a-tag"}, "assetIds": []string{assetID}}, nil)
	w5RequireStatus(t, "bulk untag unknown tag", resp, http.StatusNotFound)
}

// TestV4TimelineHasCoordinates checks both timeline endpoints with each filter value.
func TestV4TimelineHasCoordinates(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)
	now := timeNowUTC()
	withGPS := &store.Asset{
		ID: store.NewUUIDv4(), OwnerID: userID, Type: "IMAGE", OriginalPath: "immich/library/v4-gps.jpg",
		OriginalFileName: "v4-gps.jpg", OriginalMimeType: "image/jpeg", Checksum: "v4-gps",
		FileCreatedAt: now, LocalDateTime: now, CreatedAt: now, UpdatedAt: now,
		UpdateID: store.NewUpdateID(), Visibility: "timeline",
	}
	withoutGPS := &store.Asset{
		ID: store.NewUUIDv4(), OwnerID: userID, Type: "IMAGE", OriginalPath: "immich/library/v4-plain.jpg",
		OriginalFileName: "v4-plain.jpg", OriginalMimeType: "image/jpeg", Checksum: "v4-plain",
		FileCreatedAt: now, LocalDateTime: now, CreatedAt: now, UpdatedAt: now,
		UpdateID: store.NewUpdateID(), Visibility: "timeline",
	}
	if err := st.UpsertAsset(withGPS); err != nil {
		t.Fatalf("upsert gps asset: %v", err)
	}
	if err := st.UpsertAsset(withoutGPS); err != nil {
		t.Fatalf("upsert plain asset: %v", err)
	}
	if err := st.UpsertAssetExif(&store.AssetExif{AssetID: withGPS.ID, Latitude: floatPtr(1.25), Longitude: floatPtr(2.5)}); err != nil {
		t.Fatalf("upsert exif: %v", err)
	}

	for _, endpoint := range []string{"/api/timeline/buckets", "/api/timeline/bucket?timeBucket=" + now.Format("2006-01")} {
		for _, tc := range []struct {
			value string
			want  int
		}{{"true", 1}, {"false", 1}} {
			separator := "?"
			if strings.Contains(endpoint, "?") {
				separator = "&"
			}
			resp, body := w5Do(t, http.MethodGet, srv.URL+endpoint+separator+"hasCoordinates="+tc.value, token, nil, nil)
			w5RequireStatus(t, "timeline "+tc.value, resp, http.StatusOK)
			if endpoint == "/api/timeline/buckets" {
				rows := w5DecodeArray(t, body)
				if len(rows) != tc.want {
					t.Fatalf("buckets hasCoordinates=%s = %s, want one bucket", tc.value, body)
				}
			} else {
				page := w5DecodeMap(t, body)
				ids, _ := page["id"].([]any)
				if len(ids) != tc.want {
					t.Fatalf("bucket hasCoordinates=%s ids = %#v, want one", tc.value, page["id"])
				}
			}
		}
	}
}

// TestV4AuthCodeExchange covers session-only code creation and one-time PKCE exchange.
func TestV4AuthCodeExchange(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	verifier := base64.RawURLEncoding.EncodeToString([]byte("a-verifier-with-at-least-forty-three-characters"))
	challengeBytes := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(challengeBytes[:])

	resp, _ := w5DoJSON(t, http.MethodPost, srv.URL+"/api/auth/code", "",
		map[string]any{"codeChallenge": challenge}, nil)
	w5RequireStatus(t, "unauthenticated auth code", resp, http.StatusUnauthorized)

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/auth/code", token,
		map[string]any{"codeChallenge": challenge}, nil)
	w5RequireStatus(t, "create auth code", resp, http.StatusCreated)
	code := w5StringField(t, w5DecodeMap(t, body), "code")
	if code == "" {
		t.Fatalf("auth code response = %s", body)
	}

	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/auth/exchange", "",
		map[string]any{"code": code, "codeVerifier": "wrong"}, nil)
	w5RequireStatus(t, "wrong verifier", resp, http.StatusUnauthorized)

	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/auth/exchange", "",
		map[string]any{"code": code, "codeVerifier": verifier}, nil)
	w5RequireStatus(t, "exchange auth code", resp, http.StatusCreated)
	login := w5DecodeMap(t, body)
	newToken := w5StringField(t, login, "accessToken")
	if newToken == "" {
		t.Fatalf("exchange response = %s", body)
	}
	resp, _ = w5Do(t, http.MethodGet, srv.URL+"/api/auth/status", newToken, nil, nil)
	w5RequireStatus(t, "exchanged session token", resp, http.StatusOK)

	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/auth/exchange", "",
		map[string]any{"code": code, "codeVerifier": verifier}, nil)
	w5RequireStatus(t, "replayed auth code", resp, http.StatusUnauthorized)
}

// TestV4RequiredConfigAndPreferenceFields checks the additive v4 DTO surface.
func TestV4RequiredConfigAndPreferenceFields(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	resp, body := w5Do(t, http.MethodGet, srv.URL+"/api/users/me/preferences", token, nil, nil)
	w5RequireStatus(t, "preferences", resp, http.StatusOK)
	prefs := w5DecodeMap(t, body)
	apprise, _ := prefs["appriseNotifications"].(map[string]any)
	if apprise == nil || apprise["enabled"] != false {
		t.Fatalf("appriseNotifications = %#v", prefs["appriseNotifications"])
	}
	if tags, ok := apprise["tags"].([]any); !ok || len(tags) != 0 {
		t.Fatalf("appriseNotifications.tags = %#v", apprise["tags"])
	}

	resp, body = w5Do(t, http.MethodGet, srv.URL+"/api/notifications/apprise/tags", token, nil, nil)
	w5RequireStatus(t, "apprise tags", resp, http.StatusOK)
	tags := w5DecodeMap(t, body)
	if tags["enabled"] != false || len(tags["tags"].([]any)) != 0 {
		t.Fatalf("apprise tags = %#v", tags)
	}

	resp, body = w5Do(t, http.MethodGet, srv.URL+"/api/config", token, nil, nil)
	w5RequireStatus(t, "user config", resp, http.StatusOK)
	userCfg := w5DecodeMap(t, body)
	notifications, _ := userCfg["notifications"].(map[string]any)
	userApprise, _ := notifications["apprise"].(map[string]any)
	if userApprise == nil || userApprise["enabled"] != false {
		t.Fatalf("user notifications.apprise = %#v", notifications["apprise"])
	}

	resp, body = w5Do(t, http.MethodGet, srv.URL+"/api/system-config", token, nil, nil)
	w5RequireStatus(t, "admin config", resp, http.StatusOK)
	adminCfg := w5DecodeMap(t, body)
	upload, _ := adminCfg["upload"].(map[string]any)
	if upload == nil || upload["enabled"] != false || upload["maxSize"] != float64(0) {
		t.Fatalf("admin upload = %#v", adminCfg["upload"])
	}
	adminNotifications, _ := adminCfg["notifications"].(map[string]any)
	adminApprise, _ := adminNotifications["apprise"].(map[string]any)
	if adminApprise == nil || adminApprise["enabled"] != false || adminApprise["url"] != "" {
		t.Fatalf("admin notifications.apprise = %#v", adminNotifications["apprise"])
	}
	nightly, _ := adminCfg["nightlyTasks"].(map[string]any)
	if nightly["removeStaleUploads"] != false {
		t.Fatalf("nightlyTasks.removeStaleUploads = %#v", nightly["removeStaleUploads"])
	}
	image, _ := adminCfg["image"].(map[string]any)
	for _, section := range []string{"fullsize", "preview", "thumbnail"} {
		sub, _ := image[section].(map[string]any)
		if sub == nil || sub["effort"] != float64(0) {
			t.Fatalf("image.%s.effort = %#v", section, sub["effort"])
		}
	}
}

// TestV4RejectsMalformedPersonBirthDate and empty admin passwords.
func TestV4RejectsMalformedPersonBirthDate(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch} {
		path := "/api/people"
		if method != http.MethodPost {
			path += "/" + store.NewUUIDv4()
		}
		resp, _ := w5DoJSON(t, method, srv.URL+path, token,
			map[string]any{"birthDate": "05/06/1940"}, nil)
		w5RequireStatus(t, "malformed birthDate "+method, resp, http.StatusBadRequest)
	}
	resp, _ := w5DoJSON(t, http.MethodPatch, srv.URL+"/api/admin/users/"+userID, token,
		map[string]any{"password": ""}, nil)
	w5RequireStatus(t, "empty admin password", resp, http.StatusBadRequest)
}

// TestV4PatchTwins exercises every v4 PATCH twin against a real resource. The
// existing PUT routes remain covered by their original tests.
func TestV4PatchTwins(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)

	_, apiKey, err := st.CreateAPIKey(userID, "before-key", nil)
	if err != nil {
		t.Fatalf("create API key: %v", err)
	}
	library := &store.Library{OwnerID: userID, Name: "before-library", ImportPaths: []string{"/before"}}
	if err := st.CreateLibrary(library); err != nil {
		t.Fatalf("create library: %v", err)
	}
	firstAsset := w5UploadAsset(t, srv.URL, token, "patch-first.jpg", 31)
	secondAsset := w5UploadAsset(t, srv.URL, token, "patch-second.jpg", 32)
	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/memories", token, map[string]any{
		"type": "ON_THIS_DAY", "data": map[string]any{"year": 2020},
	}, nil)
	w5RequireStatus(t, "create memory for PATCH", resp, http.StatusCreated)
	memoryID := w5StringField(t, w5DecodeMap(t, body), "id")
	stack, err := st.CreateStack(userID, []string{firstAsset, secondAsset})
	if err != nil {
		t.Fatalf("create stack: %v", err)
	}
	tag, err := st.CreateTag(userID, "before-tag", "", nil)
	if err != nil {
		t.Fatalf("create tag: %v", err)
	}
	sessions, err := st.ListSessions(userID)
	if err != nil || len(sessions) == 0 {
		t.Fatalf("list sessions: %v (%d)", err, len(sessions))
	}

	tests := []struct {
		name    string
		path    string
		body    map[string]any
		wantKey string
		want    any
	}{
		{"api key", "/api/api-keys/" + apiKey.ID, map[string]any{"name": "after-key"}, "name", "after-key"},
		{"library", "/api/libraries/" + library.ID, map[string]any{"name": "after-library"}, "name", "after-library"},
		{"memory", "/api/memories/" + memoryID, map[string]any{"isSaved": true}, "isSaved", true},
		{"session", "/api/sessions/" + sessions[0].ID, map[string]any{"isPendingSyncReset": true}, "isPendingSyncReset", true},
		{"stack", "/api/stacks/" + stack.ID, map[string]any{"primaryAssetId": secondAsset}, "primaryAssetId", secondAsset},
		{"tag", "/api/tags/" + tag.ID, map[string]any{"name": "after-tag"}, "name", "after-tag"},
		{"admin preferences", "/api/admin/users/" + userID + "/preferences", map[string]any{"memories": map[string]any{"duration": 7}}, "memories", nil},
		{"admin user", "/api/admin/users/" + userID, map[string]any{"name": "Patched Admin"}, "name", "Patched Admin"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := w5DoJSON(t, http.MethodPatch, srv.URL+tc.path, token, tc.body, nil)
			w5RequireStatus(t, "PATCH "+tc.name, resp, http.StatusOK)
			got := w5DecodeMap(t, body)
			value, ok := got[tc.wantKey]
			if !ok {
				t.Fatalf("PATCH response missing %q: %#v", tc.wantKey, got)
			}
			if tc.want != nil && value != tc.want {
				t.Fatalf("PATCH %s %s = %#v, want %#v", tc.name, tc.wantKey, value, tc.want)
			}
		})
	}
}

// TestV4PendingResetSync covers full session resets, the no-op partial-reset
// request type, and the ack form emitted by Immich v4 clients.
func TestV4PendingResetSync(t *testing.T) {
	t.Run("without pending session", func(t *testing.T) {
		srv, _ := newSearchTestServer(t)
		token, _ := signUpAdmin(t, srv.URL)

		// PendingResetV1 is a clean no-op without a pending session reset and
		// the stream still reaches its normal completion line.
		resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/sync/stream", token,
			map[string]any{"types": []string{"PendingResetV1"}}, nil)
		w5RequireStatus(t, "v4 pending reset without pending session", resp, http.StatusOK)
		lines := w5ParseSync(t, body)
		if w5FindSync(lines, "SyncCompleteV1", "") == nil {
			t.Fatalf("PendingResetV1 without a reset did not complete: %s", body)
		}
		if w5FindSync(lines, "SyncPendingResetV1", "") != nil {
			t.Fatalf("PendingResetV1 without a reset emitted a partial reset: %s", body)
		}
	})

	t.Run("pending session and ack", func(t *testing.T) {
		srv, st := newSearchTestServer(t)
		token, userID := signUpAdmin(t, srv.URL)
		sessions, err := st.ListSessions(userID)
		if err != nil || len(sessions) == 0 {
			t.Fatalf("list sessions: %v (%d)", err, len(sessions))
		}
		if err := st.SetSessionPendingSyncReset(sessions[0].ID, true); err != nil {
			t.Fatalf("mark pending reset: %v", err)
		}

		// A pending session always takes the full-reset path, even when the v4
		// request type is present. It must never emit an empty partial-reset event.
		resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/sync/stream", token,
			map[string]any{"types": []string{"PendingResetV1", "AlbumsV3"}}, nil)
		w5RequireStatus(t, "v4 pending session reset", resp, http.StatusOK)
		lines := w5ParseSync(t, body)
		reset := w5FindSync(lines, "SyncResetV1", "")
		if reset == nil || reset.Ack != "SyncResetV1|reset" || len(reset.Data) != 0 {
			t.Fatalf("full reset line = %#v, want SyncResetV1|reset with empty data: %s", reset, body)
		}
		if w5FindSync(lines, "SyncPendingResetV1", "") != nil {
			t.Fatalf("full session reset emitted SyncPendingResetV1: %s", body)
		}

		// Immich v4 clients can echo this ack. It is accepted without creating a
		// checkpoint for a type Stainich does not stream.
		resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/sync/ack", token,
			map[string]any{"acks": []string{"SyncPendingResetV1|AlbumsV3"}}, nil)
		w5RequireStatus(t, "v4 pending reset ack", resp, http.StatusNoContent)
		resp, body = w5Do(t, http.MethodGet, srv.URL+"/api/sync/ack", token, nil, nil)
		w5RequireStatus(t, "checkpoints after v4 pending reset ack", resp, http.StatusOK)
		for _, row := range w5DecodeArray(t, body) {
			checkpoint, _ := row.(map[string]any)
			if checkpoint["type"] == "SyncPendingResetV1" {
				t.Fatalf("SyncPendingResetV1 was stored as a checkpoint: %s", body)
			}
		}

		// The legacy request shape retains the same full-reset handshake.
		resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/sync/stream", token,
			map[string]any{"types": []string{"UsersV1"}}, nil)
		w5RequireStatus(t, "legacy pending reset", resp, http.StatusOK)
		lines = w5ParseSync(t, body)
		if w5FindSync(lines, "SyncResetV1", "") == nil {
			t.Fatalf("legacy request did not emit SyncResetV1: %s", body)
		}
		if w5FindSync(lines, "SyncPendingResetV1", "") != nil {
			t.Fatalf("legacy request unexpectedly emitted v4 reset: %s", body)
		}
	})
}

// TestV4AuthCodeStoreBounds pins the lazy cache's size and expiry limits.
func TestV4AuthCodeStoreBounds(t *testing.T) {
	now := time.Now().UTC()
	codes := authCodeStore{now: func() time.Time { return now }}
	if codes.entries != nil {
		t.Fatal("auth code store allocated its map while idle")
	}
	verifier := base64.RawURLEncoding.EncodeToString([]byte("a-verifier-with-at-least-forty-three-characters"))
	digest := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(digest[:])
	issued := make([]string, 0, authCodeMaxEntries+1)
	for i := 0; i < authCodeMaxEntries+1; i++ {
		code, err := codes.issue("user-1", challenge)
		if err != nil {
			t.Fatalf("issue code %d: %v", i, err)
		}
		issued = append(issued, code)
	}
	if len(codes.entries) != authCodeMaxEntries {
		t.Fatalf("auth code entries = %d, want %d", len(codes.entries), authCodeMaxEntries)
	}
	if _, ok := codes.consume(issued[0], verifier); ok {
		t.Fatal("oldest code survived the 64-entry bound")
	}
	if userID, ok := codes.consume(issued[len(issued)-1], verifier); !ok || userID != "user-1" {
		t.Fatalf("newest code did not exchange: userID=%q ok=%t", userID, ok)
	}
	now = now.Add(authCodeTTL)
	if _, ok := codes.consume(issued[len(issued)-2], verifier); ok {
		t.Fatal("expired code exchanged")
	}
}

// TestV401AlbumContributions covers the Immich v4.0.1
// GET /api/albums/{id}/contributions endpoint: per-owner asset counts with
// locked and trashed assets excluded, member read access, and the 404/401
// rejections for non-members and shared-link-only callers.
func TestV401AlbumContributions(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, userID := signUpAdmin(t, srv.URL)

	member, err := st.CreateUser("v401-member@example.com", "V401 Member", "pw-for-tests", false, "")
	if err != nil {
		t.Fatalf("create member: %v", err)
	}
	memberToken, _, err := st.CreateSession(member.ID, "web", "linux", "test")
	if err != nil {
		t.Fatalf("member session: %v", err)
	}
	stranger, err := st.CreateUser("v401-stranger@example.com", "V401 Stranger", "pw-for-tests", false, "")
	if err != nil {
		t.Fatalf("create stranger: %v", err)
	}
	strangerToken, _, err := st.CreateSession(stranger.ID, "web", "linux", "test")
	if err != nil {
		t.Fatalf("stranger session: %v", err)
	}

	// Empty album returns 200 with a bare [] array, never null.
	emptyAlbum, err := st.CreateAlbum(userID, "v401-empty", "", nil)
	if err != nil {
		t.Fatalf("create empty album: %v", err)
	}
	resp, body := w5Do(t, http.MethodGet, srv.URL+"/api/albums/"+emptyAlbum.ID+"/contributions", token, nil, nil)
	w5RequireStatus(t, "empty album contributions", resp, http.StatusOK)
	if rows := w5DecodeArray(t, body); len(rows) != 0 {
		t.Fatalf("empty album contributions = %s, want []", body)
	}
	if trimmed := strings.TrimSpace(string(body)); trimmed != "[]" {
		t.Fatalf("empty album contributions body = %q, want []", trimmed)
	}

	// Multi-user shared album: admin owns 2 assets, member owns 3.
	adminAsset1 := w5UploadAsset(t, srv.URL, token, "v401-admin-1.jpg", 41)
	adminAsset2 := w5UploadAsset(t, srv.URL, token, "v401-admin-2.jpg", 42)
	memberAsset1 := w5UploadAsset(t, srv.URL, memberToken, "v401-member-1.jpg", 43)
	memberAsset2 := w5UploadAsset(t, srv.URL, memberToken, "v401-member-2.jpg", 44)
	memberAsset3 := w5UploadAsset(t, srv.URL, memberToken, "v401-member-3.jpg", 45)

	album, err := st.CreateAlbum(userID, "v401-shared", "", []string{adminAsset1, adminAsset2})
	if err != nil {
		t.Fatalf("create shared album: %v", err)
	}
	if err := st.AddAlbumUsers(album.ID, []store.AlbumUser{
		{AlbumID: album.ID, UserID: member.ID, Role: "editor"},
	}); err != nil {
		t.Fatalf("add album member: %v", err)
	}
	if _, err := st.AddAssetsToAlbum(album.ID, []string{memberAsset1, memberAsset2, memberAsset3}); err != nil {
		t.Fatalf("add member assets: %v", err)
	}

	// Lock one member asset and trash one admin asset; neither may count.
	locked := "locked"
	if _, err := st.UpdateAssetFields(member.ID, memberAsset3, nil, &locked, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("lock member asset: %v", err)
	}
	if err := st.TrashAssets(userID, []string{adminAsset2}); err != nil {
		t.Fatalf("trash admin asset: %v", err)
	}

	// Owner sees member=2 (3 minus 1 locked) first, then admin=1 (2 minus 1
	// trashed), sorted by count descending.
	resp, body = w5Do(t, http.MethodGet, srv.URL+"/api/albums/"+album.ID+"/contributions", token, nil, nil)
	w5RequireStatus(t, "shared album contributions", resp, http.StatusOK)
	rows := w5DecodeArray(t, body)
	if len(rows) != 2 {
		t.Fatalf("contributions = %s, want 2 rows", body)
	}
	first, _ := rows[0].(map[string]any)
	second, _ := rows[1].(map[string]any)
	if first["userId"] != member.ID || first["assetCount"] != float64(2) {
		t.Fatalf("first contribution = %#v, want member %s with 2", first, member.ID)
	}
	if second["userId"] != userID || second["assetCount"] != float64(1) {
		t.Fatalf("second contribution = %#v, want admin %s with 1", second, userID)
	}

	// A member has read access too.
	resp, body = w5Do(t, http.MethodGet, srv.URL+"/api/albums/"+album.ID+"/contributions", memberToken, nil, nil)
	w5RequireStatus(t, "member read contributions", resp, http.StatusOK)
	if rows := w5DecodeArray(t, body); len(rows) != 2 {
		t.Fatalf("member contributions = %s, want 2 rows", body)
	}

	// A non-member gets 404, same as handleGetAlbum.
	resp, _ = w5Do(t, http.MethodGet, srv.URL+"/api/albums/"+album.ID+"/contributions", strangerToken, nil, nil)
	w5RequireStatus(t, "non-member contributions", resp, http.StatusNotFound)

	// A shared-link key is not a user session: requireUser rejects it with 401.
	_, linkKey := w5CreateSharedLink(t, srv.URL, token, map[string]any{
		"type": "ALBUM", "albumId": album.ID,
	})
	resp, _ = w5Do(t, http.MethodGet, srv.URL+"/api/albums/"+album.ID+"/contributions", linkKey, nil, nil)
	w5RequireStatus(t, "shared-link contributions", resp, http.StatusUnauthorized)

	// The version endpoint advertises 4.0.1 with featureLevel 4.
	resp, body = w5Do(t, http.MethodGet, srv.URL+"/api/server/version", token, nil, nil)
	w5RequireStatus(t, "server version", resp, http.StatusOK)
	version := w5DecodeMap(t, body)
	if version["major"] != float64(4) || version["minor"] != float64(0) ||
		version["patch"] != float64(1) || version["featureLevel"] != float64(4) {
		t.Fatalf("version = %#v, want 4.0.1 featureLevel 4", version)
	}
}

func timeNowUTC() (t time.Time)   { return time.Now().UTC() }
func floatPtr(v float64) *float64 { return &v }
