package api

// Sync stream cancellation, buffering and wire shape.
//
// The stream walks the whole library, so it has to notice when the client is
// gone: a SIGTERM cancels every request context, and before this the handler
// kept encoding pages to a socket nobody read until the shutdown deadline
// expired. These tests pin the stop, the buffered writer that makes the walk
// affordable, and the exact JSON the typed DTOs must keep producing.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// newSyncTestHandler builds the full API stack without an HTTP server, so a test
// can drive ServeHTTP with a ResponseWriter of its own — which is how the
// cancellation test watches the stream while the handler is still running.
func newSyncTestHandler(t *testing.T) (*Handler, *store.Store, string, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	user, err := st.CreateUser("sync-cancel@example.com", "Sync", "pw-for-tests", true, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	token, _, err := st.CreateSession(user.ID, "web", "linux", "test")
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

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
	return handler, st, token, user.ID
}

// cancelOnFlush cancels the request context the first time the stream hands
// bytes to the transport. That is the moment a real disconnect lands: the write
// succeeded, the client is gone, and the next entity is where the handler has to
// notice.
//
// The header flush at the top of handleSyncStream carries no bytes, so it is not
// that moment: a client that dies before the first entity receives an empty
// stream either way, and firing there would stop the walk before it started
// instead of mid-page, which is the case worth testing.
type cancelOnFlush struct {
	http.ResponseWriter
	cancel context.CancelFunc
	mu     sync.Mutex
	wrote  bool
	fired  bool
}

func (c *cancelOnFlush) Write(p []byte) (int, error) {
	n, err := c.ResponseWriter.Write(p)
	c.mu.Lock()
	if n > 0 {
		c.wrote = true
	}
	c.mu.Unlock()
	return n, err
}

func (c *cancelOnFlush) Flush() {
	c.mu.Lock()
	if c.wrote && !c.fired {
		c.fired = true
		c.cancel()
	}
	c.mu.Unlock()
	if flusher, ok := c.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (c *cancelOnFlush) cancelled() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fired
}

// TestSyncCancelStopsStream proves a cancelled request stops the walk instead of
// finishing the library, and that a stopped stream does not tell the client the
// sync completed.
func TestSyncCancelStopsStream(t *testing.T) {
	handler, st, token, userID := newSyncTestHandler(t)
	const total = 200
	for i := 0; i < total; i++ {
		if err := st.UpsertPerson(&store.Person{
			OwnerID: userID,
			Name:    fmt.Sprintf("Sync Person %03d", i),
		}); err != nil {
			t.Fatalf("upsert person %d: %v", i, err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := httptest.NewRecorder()
	writer := &cancelOnFlush{ResponseWriter: rec, cancel: cancel}

	req := httptest.NewRequest(http.MethodPost, "/api/sync/stream",
		strings.NewReader(`{"reset":true,"types":["PeopleV1"]}`))
	req = req.WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+token)

	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(writer, req)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("handleSyncStream did not return after the request context was cancelled")
	}

	if !writer.cancelled() {
		t.Fatalf("the stream never flushed, so cancellation was not exercised")
	}
	lines := w5ParseSync(t, rec.Body.Bytes())
	people := 0
	for _, line := range lines {
		switch line.Type {
		case "PersonV1":
			people++
		case "SyncCompleteV1":
			t.Fatalf("cancelled stream still reported SyncCompleteV1: %s", rec.Body.String())
		}
	}
	if people == 0 {
		t.Fatalf("cancelled stream emitted no people at all: %s", rec.Body.String())
	}
	if people >= total {
		t.Fatalf("cancelled stream emitted all %d people, so it never checked the context", people)
	}
}

// TestSyncCancelNDJSONDecodesWithAndWithoutGzip keeps the middleware and the
// stream honest about each other: the same request decodes to the same lines
// whether the transport compressed them or not.
func TestSyncCancelNDJSONDecodesWithAndWithoutGzip(t *testing.T) {
	handler, st, token, userID := newSyncTestHandler(t)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	assetID := w5UploadAsset(t, srv.URL, token, "sync-stream.jpg", 12)
	if err := st.UpsertPerson(&store.Person{OwnerID: userID, Name: "Streamed Person"}); err != nil {
		t.Fatalf("upsert person: %v", err)
	}
	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/memories", token, map[string]any{
		"type":     "ON_THIS_DAY",
		"data":     map[string]any{"year": 2019},
		"memoryAt": "2019-07-04T00:00:00.000Z",
		"assetIds": []string{assetID},
	}, nil)
	w5RequireStatus(t, "create memory", resp, http.StatusCreated)
	memoryID := w5StringField(t, w5DecodeMap(t, body), "id")

	streamRequest := map[string]any{
		"reset": true,
		"types": []string{"PeopleV1", "MemoriesV1", "MemoryToAssetsV1"},
	}

	// An explicit Accept-Encoding stops the client from negotiating its own, so
	// the test sees the bytes on the wire rather than a decoded body.
	plainResp, plainBody := w5DoJSON(t, http.MethodPost, srv.URL+"/api/sync/stream", token,
		streamRequest, map[string]string{"Accept-Encoding": "identity"})
	w5RequireStatus(t, "plain sync stream", plainResp, http.StatusOK)
	if got := plainResp.Header.Get("Content-Encoding"); got != "" {
		t.Fatalf("plain stream Content-Encoding = %q, want none", got)
	}

	gzipResp, gzipBody := w5DoJSON(t, http.MethodPost, srv.URL+"/api/sync/stream", token,
		streamRequest, map[string]string{"Accept-Encoding": "gzip"})
	w5RequireStatus(t, "gzipped sync stream", gzipResp, http.StatusOK)
	if got := gzipResp.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("gzipped stream Content-Encoding = %q, want gzip", got)
	}
	decoded := gunzip(t, bytes.NewReader(gzipBody))
	if len(gzipBody) >= len(plainBody) {
		t.Fatalf("gzipped stream is %d bytes, plain stream is %d", len(gzipBody), len(plainBody))
	}

	// The two responses cannot be byte-identical: the completion line carries a
	// fresh update id per request. Everything else must match, line for line.
	plainLines := w5ParseSync(t, plainBody)
	lines := w5ParseSync(t, decoded)
	if len(plainLines) != len(lines) {
		t.Fatalf("gzipped stream has %d lines, plain stream has %d", len(lines), len(plainLines))
	}
	for i := range plainLines {
		if plainLines[i].Type != lines[i].Type {
			t.Fatalf("line %d is %s when gzipped, %s when plain", i, lines[i].Type, plainLines[i].Type)
		}
		plainData, err := json.Marshal(plainLines[i].Data)
		if err != nil {
			t.Fatalf("marshal plain line %d: %v", i, err)
		}
		gzipData, err := json.Marshal(lines[i].Data)
		if err != nil {
			t.Fatalf("marshal gzipped line %d: %v", i, err)
		}
		if !bytes.Equal(plainData, gzipData) {
			t.Fatalf("line %d (%s) differs: gzipped %s, plain %s",
				i, lines[i].Type, gzipData, plainData)
		}
	}
	for _, want := range []string{"PersonV1", "MemoryV1", "MemoryToAssetV1", "SyncCompleteV1"} {
		if w5FindSync(lines, want, "") == nil {
			t.Fatalf("stream missing %s: %s", want, decoded)
		}
	}
	if line := w5FindSync(lines, "MemoryV1", memoryID); line == nil {
		t.Fatalf("streamed memory %s missing: %s", memoryID, decoded)
	}
	for _, line := range lines {
		if line.Type == "" || line.Ack == "" || !strings.HasPrefix(line.Ack, line.Type+"|") {
			t.Fatalf("malformed sync line %#v", line)
		}
	}
}

// syncLineData encodes one DTO the way the stream does and returns its data
// object, so a test can assert the exact wire shape.
func syncLineData(t *testing.T, entityType string, data any) map[string]any {
	t.Helper()
	line := encodeSyncLine(t, entityType, "01a25c2e-ccbb-7104-a8f1-a73fa95e3aa8", data)
	var envelope map[string]any
	if err := json.Unmarshal(line, &envelope); err != nil {
		t.Fatalf("decode %s line %q: %v", entityType, line, err)
	}
	out, _ := envelope["data"].(map[string]any)
	if out == nil {
		t.Fatalf("%s line has no data object: %s", entityType, line)
	}
	return out
}

// requireSyncKeys asserts the data object carries exactly these keys: a missing
// key breaks the client, and an extra one means a field was renamed rather than
// kept.
func requireSyncKeys(t *testing.T, entityType string, data map[string]any, want ...string) {
	t.Helper()
	got := make([]string, 0, len(data))
	for key := range data {
		got = append(got, key)
	}
	sort.Strings(got)
	sorted := append([]string(nil), want...)
	sort.Strings(sorted)
	if strings.Join(got, ",") != strings.Join(sorted, ",") {
		t.Fatalf("%s keys = %v, want %v", entityType, got, sorted)
	}
}

// requireExplicitNulls asserts nullable fields stayed present as null instead of
// disappearing behind an omitempty.
func requireExplicitNulls(t *testing.T, entityType string, data map[string]any, keys ...string) {
	t.Helper()
	for _, key := range keys {
		value, present := data[key]
		if !present {
			t.Fatalf("%s dropped nullable field %q: %v", entityType, key, data)
		}
		if value != nil {
			t.Fatalf("%s field %q = %#v, want explicit null", entityType, key, value)
		}
	}
}

// TestSyncCancelWireShape pins the JSON of every DTO the buffered stream gained,
// including the explicit nulls the Immich conformance test asserts.
func TestSyncCancelWireShape(t *testing.T) {
	person := syncLineData(t, "PersonV1", syncPersonV1Data(&store.Person{
		ID: "person-1", OwnerID: "user-1", Name: "Ana",
	}))
	requireSyncKeys(t, "PersonV1", person,
		"id", "createdAt", "updatedAt", "ownerId", "name", "birthDate",
		"isHidden", "isFavorite", "color", "faceAssetId")
	requireExplicitNulls(t, "PersonV1", person, "birthDate", "color", "faceAssetId")
	if person["name"] != "Ana" || person["ownerId"] != "user-1" {
		t.Fatalf("PersonV1 data = %v", person)
	}

	albumV1 := syncLineData(t, "AlbumV1", syncAlbumV1Data(&store.Album{
		ID: "album-1", OwnerID: "user-1", Name: "Trip",
	}))
	requireSyncKeys(t, "AlbumV1", albumV1,
		"id", "name", "description", "createdAt", "updatedAt", "thumbnailAssetId",
		"isActivityEnabled", "order", "ownerId")
	requireExplicitNulls(t, "AlbumV1", albumV1, "thumbnailAssetId")
	if albumV1["order"] != "desc" || albumV1["ownerId"] != "user-1" {
		t.Fatalf("AlbumV1 data = %v", albumV1)
	}

	// AlbumV2 is the same shape without the owner: the app resolves that from
	// the album users it already has.
	albumV2 := syncLineData(t, "AlbumV2", syncAlbumV2Data(&store.Album{
		ID: "album-1", OwnerID: "user-1", Name: "Trip",
	}))
	requireSyncKeys(t, "AlbumV2", albumV2,
		"id", "name", "description", "createdAt", "updatedAt", "thumbnailAssetId",
		"isActivityEnabled", "order")
	requireExplicitNulls(t, "AlbumV2", albumV2, "thumbnailAssetId")

	albumUser := syncLineData(t, "AlbumUserV1", albumUserV1DTO{
		AlbumID: "album-1", UserID: "user-2", Role: "editor",
	})
	requireSyncKeys(t, "AlbumUserV1", albumUser, "albumId", "userId", "role")
	if albumUser["role"] != "editor" {
		t.Fatalf("AlbumUserV1 data = %v", albumUser)
	}

	albumToAsset := syncLineData(t, "AlbumToAssetV1", albumToAssetV1DTO{
		AlbumID: "album-1", AssetID: "asset-1",
	})
	requireSyncKeys(t, "AlbumToAssetV1", albumToAsset, "albumId", "assetId")

	memory := syncLineData(t, "MemoryV1", syncMemoryV1Data(&store.Memory{
		ID:       "memory-1",
		OwnerID:  "user-1",
		Type:     "ON_THIS_DAY",
		Data:     json.RawMessage(`{"year":2019}`),
		MemoryAt: time.Date(2019, 7, 4, 0, 0, 0, 0, time.UTC),
	}))
	requireSyncKeys(t, "MemoryV1", memory,
		"id", "ownerId", "type", "data", "memoryAt", "seenAt", "showAt",
		"hideAt", "isSaved", "createdAt", "updatedAt", "deletedAt")
	requireExplicitNulls(t, "MemoryV1", memory, "seenAt", "showAt", "hideAt", "deletedAt")
	if year, _ := memory["data"].(map[string]any)["year"]; year != float64(2019) {
		t.Fatalf("MemoryV1 data = %v", memory["data"])
	}

	memoryToAsset := syncLineData(t, "MemoryToAssetV1", memoryToAssetV1DTO{
		MemoryID: "memory-1", AssetID: "asset-1",
	})
	requireSyncKeys(t, "MemoryToAssetV1", memoryToAsset, "memoryId", "assetId")

	metadata := syncLineData(t, "AssetMetadataV1", assetMetadataV1DTO{
		AssetID: "asset-1", Key: "album", Value: json.RawMessage(`{"name":"Summer"}`),
	})
	requireSyncKeys(t, "AssetMetadataV1", metadata, "assetId", "key", "value")
	if name, _ := metadata["value"].(map[string]any)["name"]; name != "Summer" {
		t.Fatalf("AssetMetadataV1 value = %v", metadata["value"])
	}

	// The tombstones name only the ids the client has to forget, so their key
	// sets are the smallest on the wire and the easiest to break by a rename.
	tombstones := []struct {
		entityType string
		data       any
		keys       []string
	}{
		{"UserDeleteV1", userDeleteV1DTO{UserID: "user-1"}, []string{"userId"}},
		{"AssetDeleteV1", assetDeleteV1DTO{AssetID: "asset-1"}, []string{"assetId"}},
		{"AlbumDeleteV1", albumDeleteV1DTO{AlbumID: "album-1"}, []string{"albumId"}},
		{"AlbumUserDeleteV1", albumUserDeleteV1DTO{AlbumID: "album-1", UserID: "user-2"}, []string{"albumId", "userId"}},
		{"AlbumToAssetDeleteV1", albumToAssetDeleteV1DTO{AlbumID: "album-1", AssetID: "asset-1"}, []string{"albumId", "assetId"}},
		{"PersonDeleteV1", personDeleteV1DTO{PersonID: "person-1"}, []string{"personId"}},
		{"AssetFaceDeleteV1", assetFaceDeleteV1DTO{AssetFaceID: "face-1"}, []string{"assetFaceId"}},
		{"AssetMetadataDeleteV1", assetMetadataDeleteV1DTO{AssetID: "asset-1", Key: "album"}, []string{"assetId", "key"}},
		{"MemoryDeleteV1", memoryDeleteV1DTO{MemoryID: "memory-1"}, []string{"memoryId"}},
	}
	for _, tombstone := range tombstones {
		data := syncLineData(t, tombstone.entityType, tombstone.data)
		requireSyncKeys(t, tombstone.entityType, data, tombstone.keys...)
	}
}

// TestSyncPeopleStreamPaginates keeps the people stream in step with the asset
// and face streams. It used to ask for every person in one statement, so a library
// with a few thousand named people built the whole slice and then encoded it while
// the client waited on the first byte. Each page now stops at syncPageSize, checks
// the request context, and advances the cursor to the last update_id it sent.
func TestSyncPeopleStreamPaginates(t *testing.T) {
	log := installQueryCounter(t)
	handler, st, token, userID := newSyncTestHandler(t)

	const total = 2*syncPageSize + 7
	for i := 0; i < total; i++ {
		if err := st.UpsertPerson(&store.Person{
			OwnerID: userID,
			Name:    fmt.Sprintf("Paged Person %04d", i),
		}); err != nil {
			t.Fatalf("upsert person %d: %v", i, err)
		}
	}

	log.reset()
	req := httptest.NewRequest(http.MethodPost, "/api/sync/stream",
		strings.NewReader(`{"reset":true,"types":["PeopleV1"]}`))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync stream status = %d, want 200: %s", rec.Code, rec.Body.String())
	}

	seen := make(map[string]bool, total)
	people := 0
	complete := false
	for _, line := range w5ParseSync(t, rec.Body.Bytes()) {
		switch line.Type {
		case "PersonV1":
			people++
			id, _ := line.Data["id"].(string)
			if id == "" {
				t.Fatalf("PersonV1 line has no id: %+v", line.Data)
			}
			if seen[id] {
				t.Fatalf("PersonV1 sent %s twice, so the cursor did not advance", id)
			}
			seen[id] = true
		case "SyncCompleteV1":
			complete = true
		}
	}
	if people != total {
		t.Fatalf("stream sent %d people, want %d", people, total)
	}
	if !complete {
		t.Fatal("the stream never reported SyncCompleteV1")
	}

	pages := 0
	for _, statement := range log.statements() {
		if strings.Contains(statement, "FROM people p") && strings.Contains(statement, "update_id") {
			pages++
		}
	}
	wantPages := (total + syncPageSize - 1) / syncPageSize
	if pages != wantPages {
		t.Fatalf("people stream issued %d page statements, want %d: %v", pages, wantPages, log.statements())
	}
}
