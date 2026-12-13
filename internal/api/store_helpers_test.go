package api

// Statement-count guards for the Wave 1A store helpers wired into the API. The
// counts, not the clock, are what these endpoints have to keep: a warm thumbnail
// grid, a person card and a device sync each run on a box where the same query
// takes a hundred milliseconds.

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

func countStatements(queries []string, substr string) int {
	n := 0
	for _, query := range queries {
		if strings.Contains(query, substr) {
			n++
		}
	}
	return n
}

// warmCaller resolves the session once so the measured request carries only the
// work under test; the credential cache is filled by this call.
func warmCaller(t *testing.T, fx *hardeningServer) {
	t.Helper()
	resp, _ := w5Do(t, http.MethodGet, fx.srv.URL+"/api/auth/status", fx.token, nil, nil)
	w5RequireStatus(t, "warm caller", resp, http.StatusOK)
}

// TestThumbnailCacheHitSkipsTheExifQuery is the whole point of GetAssetForThumb:
// a warm grid must read one asset row per tile, not that row plus its exif row.
func TestThumbnailCacheHitSkipsTheExifQuery(t *testing.T) {
	log := installQueryCounter(t)
	fx := newHardeningServer(t)
	assetID := w5UploadAsset(t, fx.srv.URL, fx.token, "thumb-hit.jpg", 57)
	warmCaller(t, fx)

	thumbnail := func(label string) int {
		t.Helper()
		resp, _ := w5Do(t, http.MethodGet, fx.srv.URL+"/api/assets/"+assetID+"/thumbnail", fx.token, nil, nil)
		return resp.StatusCode
	}
	// The first request is a miss: it renders the tile and fills the cache.
	if code := thumbnail("first thumbnail"); code != http.StatusOK {
		t.Fatalf("first thumbnail = %d, want 200", code)
	}

	log.reset()
	if code := thumbnail("cached thumbnail"); code != http.StatusOK {
		t.Fatalf("cached thumbnail = %d, want 200", code)
	}
	queries := log.statements()
	if exif := countStatements(queries, "asset_exif"); exif != 0 {
		t.Fatalf("a thumbnail cache hit issued %d asset_exif statements, want 0: %v", exif, queries)
	}
	if assets := countStatements(queries, "FROM assets a"); assets != 1 {
		t.Fatalf("a thumbnail cache hit issued %d asset statements, want 1: %v", assets, queries)
	}
}

// TestPersonStatisticsCountsInOneQuery: the statistics endpoint answered by
// listing the person's assets and calling len(), which loaded every row and its
// exif. It has to be one count.
func TestPersonStatisticsCountsInOneQuery(t *testing.T) {
	log := installQueryCounter(t)
	fx := newHardeningServer(t)
	warmCaller(t, fx)

	resp, body := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/people", fx.token,
		map[string]any{"name": "Counted"}, nil)
	w5RequireStatus(t, "create person", resp, http.StatusCreated)
	personID := w5StringField(t, w5DecodeMap(t, body), "id")

	log.reset()
	resp, body = w5Do(t, http.MethodGet, fx.srv.URL+"/api/people/"+personID+"/statistics", fx.token, nil, nil)
	w5RequireStatus(t, "person statistics", resp, http.StatusOK)
	answer := w5DecodeMap(t, body)
	if assets, ok := answer["assets"].(float64); !ok || assets != 0 {
		t.Fatalf("statistics assets = %#v, want 0 for a person with no faces", answer["assets"])
	}

	queries := log.statements()
	if counts := countStatements(queries, "COUNT(DISTINCT"); counts != 1 {
		t.Fatalf("statistics issued %d count statements, want 1: %v", counts, queries)
	}
	if exif := countStatements(queries, "asset_exif"); exif != 0 {
		t.Fatalf("statistics loaded exif rows just to count: %v", queries)
	}
	for _, query := range queries {
		if strings.Contains(query, "JOIN asset_faces") && !strings.Contains(query, "COUNT(") {
			t.Fatalf("statistics listed the person's assets instead of counting them: %v", queries)
		}
	}
}

// TestDeviceAssetIDsUsesOneQuery: the app calls this on every sync, and it used
// to read one asset row per uploaded file after the id query.
func TestDeviceAssetIDsUsesOneQuery(t *testing.T) {
	log := installQueryCounter(t)
	fx := newHardeningServer(t)
	w5UploadAsset(t, fx.srv.URL, fx.token, "device-a.jpg", 71)
	w5UploadAsset(t, fx.srv.URL, fx.token, "device-b.jpg", 73)
	warmCaller(t, fx)

	log.reset()
	resp, body := w5Do(t, http.MethodGet, fx.srv.URL+"/api/assets/device/device-1", fx.token, nil, nil)
	w5RequireStatus(t, "device assets", resp, http.StatusOK)
	ids := w5DecodeArray(t, body)
	if len(ids) != 2 {
		t.Fatalf("device assets = %v, want the two uploaded ids", ids)
	}
	seen := map[string]bool{}
	for _, id := range ids {
		seen[id.(string)] = true
	}
	for _, want := range []string{"device-asset-device-a.jpg", "device-asset-device-b.jpg"} {
		if !seen[want] {
			t.Fatalf("device assets = %v, want the phone's deviceAssetId %q", ids, want)
		}
	}

	queries := log.statements()
	if len(queries) != 1 {
		t.Fatalf("device assets issued %d statements, want 1: %v", len(queries), queries)
	}
	if !strings.Contains(queries[0], "COALESCE") {
		t.Fatalf("device assets statement = %q, want the single COALESCE id query", queries[0])
	}
}

// TestDownloadArchiveBatchesAssetLookups: a two-hundred asset download resolved
// each id with GetAsset, i.e. two statements per id. It has to be one batched
// read plus the one batched exif read.
func TestDownloadArchiveBatchesAssetLookups(t *testing.T) {
	log := installQueryCounter(t)
	fx := newHardeningServer(t)
	ids := []string{
		w5UploadAsset(t, fx.srv.URL, fx.token, "archive-a.jpg", 81),
		w5UploadAsset(t, fx.srv.URL, fx.token, "archive-b.jpg", 83),
		w5UploadAsset(t, fx.srv.URL, fx.token, "archive-c.jpg", 87),
	}
	warmCaller(t, fx)

	log.reset()
	resp, body := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/download/archive", fx.token,
		map[string]any{"archiveName": "batch", "assetIds": ids}, nil)
	w5RequireStatus(t, "download archive", resp, http.StatusOK)
	if len(body) == 0 {
		t.Fatalf("archive body is empty")
	}

	queries := log.statements()
	if perID := countStatements(queries, "a.id = ?"); perID != 0 {
		t.Fatalf("archive resolved ids one at a time: %v", queries)
	}
	if batched := countStatements(queries, "a.id IN ("); batched != 1 {
		t.Fatalf("archive issued %d batched asset statements, want 1: %v", batched, queries)
	}
	if exif := countStatements(queries, "asset_exif"); exif != 1 {
		t.Fatalf("archive issued %d asset_exif statements, want the single batched read: %v", exif, queries)
	}
}

// TestDownloadArchiveDropsForeignAndTrashedIDs keeps the filtering the batched
// read replaced: the store filters owner and trash, and the handler still has to
// refuse a locked asset for a session that is not elevated.
func TestDownloadArchiveDropsForeignAndTrashedIDs(t *testing.T) {
	fx := newHardeningServer(t)
	now := time.Now().UTC()
	owned := w5UploadAsset(t, fx.srv.URL, fx.token, "keep-me.jpg", 91)

	trashed := &store.Asset{
		ID: store.NewUUIDv4(), OwnerID: fx.userID, Type: "IMAGE",
		OriginalPath: "immich/library/trashed.jpg", OriginalFileName: "trashed.jpg",
		OriginalMimeType: "image/jpeg", Checksum: "trashed-sum", SizeBytes: 4,
		FileCreatedAt: now, LocalDateTime: now, CreatedAt: now, UpdatedAt: now,
		UpdateID: store.NewUpdateID(), Visibility: "timeline",
	}
	if err := fx.st.UpsertAsset(trashed); err != nil {
		t.Fatalf("upsert trashed asset: %v", err)
	}
	if err := fx.st.TrashAssets(fx.userID, []string{trashed.ID}); err != nil {
		t.Fatalf("trash asset: %v", err)
	}

	locked := &store.Asset{
		ID: store.NewUUIDv4(), OwnerID: fx.userID, Type: "IMAGE",
		OriginalPath: "immich/library/locked.jpg", OriginalFileName: "locked.jpg",
		OriginalMimeType: "image/jpeg", Checksum: "locked-sum", SizeBytes: 4,
		FileCreatedAt: now, LocalDateTime: now, CreatedAt: now, UpdatedAt: now,
		UpdateID: store.NewUpdateID(), Visibility: "locked",
	}
	if err := fx.st.UpsertAsset(locked); err != nil {
		t.Fatalf("upsert locked asset: %v", err)
	}

	resp, _ := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/download/archive", fx.token,
		map[string]any{"archiveName": "filtered", "assetIds": []string{owned, trashed.ID, locked.ID}}, nil)
	w5RequireStatus(t, "filtered archive", resp, http.StatusOK)

	// Only the owned, visible asset is left: asking for nothing but the other
	// two is a 404 rather than an empty archive.
	resp, _ = w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/download/archive", fx.token,
		map[string]any{"archiveName": "empty", "assetIds": []string{trashed.ID, locked.ID}}, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("archive of a trashed and a locked asset = %d, want 404", resp.StatusCode)
	}
}
