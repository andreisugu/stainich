package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

// TestBucketDurationKeepsTheDtoShape pins the two paths the timeline takes: the
// shared constant for a still, and the formatted string for a video.
func TestBucketDurationKeepsTheDtoShape(t *testing.T) {
	zero := int64(0)
	negative := int64(-5)
	for _, testCase := range []struct {
		name string
		ms   *int64
		want string
	}{
		{"nil", nil, "0:00:00.00000"},
		{"zero", &zero, "0:00:00.00000"},
		{"negative", &negative, "0:00:00.00000"},
	} {
		if got := bucketDuration(testCase.ms); got != testCase.want {
			t.Fatalf("bucketDuration(%s) = %q, want %q", testCase.name, got, testCase.want)
		}
		if got := bucketDuration(testCase.ms); got != w5ZeroDuration {
			t.Fatalf("bucketDuration(%s) = %q, want the shared constant", testCase.name, got)
		}
	}

	for _, testCase := range []struct {
		ms   int64
		want string
	}{
		{1500, "0:00:01.50000"},
		{65_000, "0:01:05.00000"},
		{3_723_456, "1:02:03.45600"},
	} {
		ms := testCase.ms
		if got := bucketDuration(&ms); got != testCase.want {
			t.Fatalf("bucketDuration(%d) = %q, want %q", testCase.ms, got, testCase.want)
		}
	}
}

// bucketFixture writes the month the wire test reads: an image with a place, an
// image with a thumbhash, and a video with a duration. The two without EXIF rows
// are the ones that must arrive as explicit nulls rather than as empty strings or
// as missing entries.
func bucketFixture(t *testing.T, st *store.Store, ownerID string) (first, second, third string) {
	t.Helper()
	add := func(asset *store.Asset) string {
		t.Helper()
		asset.OwnerID = ownerID
		asset.DeviceID = "device-1"
		asset.DeviceAssetID = "dev-" + asset.OriginalFileName
		asset.Checksum = "c-" + asset.OriginalFileName
		asset.OriginalPath = "immich/library/" + asset.OriginalFileName
		asset.FileModifiedAt = asset.FileCreatedAt
		if err := st.UpsertAsset(asset); err != nil {
			t.Fatalf("upsert %s: %v", asset.OriginalFileName, err)
		}
		return asset.ID
	}

	place := add(&store.Asset{
		Type:             "IMAGE",
		OriginalFileName: "bucket-place.jpg",
		OriginalMimeType: "image/jpeg",
		SizeBytes:        1024,
		FileCreatedAt:    time.Date(2024, time.October, 2, 12, 0, 0, 0, time.UTC),
		Exif: &store.AssetExif{
			City:           "Berlin",
			Country:        "Germany",
			ProjectionType: "EQUIRECTANGULAR",
		},
	})
	hashed := add(&store.Asset{
		Type:             "IMAGE",
		OriginalFileName: "bucket-hash.jpg",
		OriginalMimeType: "image/jpeg",
		SizeBytes:        1024,
		Thumbhash:        "1QcSHQRnh493V4dIh4eXh1h4kJUI",
		FileCreatedAt:    time.Date(2024, time.October, 1, 22, 0, 0, 0, time.UTC),
	})
	duration := int64(4200)
	clip := add(&store.Asset{
		Type:             "VIDEO",
		OriginalFileName: "bucket-clip.mp4",
		OriginalMimeType: "video/mp4",
		SizeBytes:        8192,
		DurationMs:       &duration,
		FileCreatedAt:    time.Date(2024, time.October, 1, 21, 0, 0, 0, time.UTC),
	})
	return place, hashed, clip
}

// TestTimelineBucketPreservesWireJSON is the contract test for the typed DTO: the
// sixteen columns keep their names, their order matches the assets on the page,
// and every optional field is an explicit null where the store had nothing.
func TestTimelineBucketPreservesWireJSON(t *testing.T) {
	handler, st, token, userID := newSyncTestHandler(t)
	place, hashed, clip := bucketFixture(t, st, userID)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	resp, body := w5Do(t, http.MethodGet,
		srv.URL+"/api/timeline/bucket?timeBucket=2024-10-01T00:00:00.000Z", token, nil, nil)
	w5RequireStatus(t, "timeline bucket", resp, http.StatusOK)

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode bucket: %v: %s", err, body)
	}
	columns := []string{
		"id", "city", "country", "duration", "fileCreatedAt", "isFavorite", "isImage",
		"isTrashed", "livePhotoVideoId", "localOffsetHours", "ownerId", "projectionType",
		"ratio", "stack", "thumbhash", "visibility",
	}
	if len(payload) != len(columns) {
		t.Fatalf("bucket has %d columns, want %d: %s", len(payload), len(columns), body)
	}
	for _, column := range columns {
		raw, ok := payload[column]
		if !ok {
			t.Fatalf("bucket is missing the %q column: %s", column, body)
		}
		var values []any
		if err := json.Unmarshal(raw, &values); err != nil {
			t.Fatalf("column %q is not an array: %s", column, raw)
		}
		if len(values) != 3 {
			t.Fatalf("column %q has %d entries, want 3: %s", column, len(values), raw)
		}
	}

	// Newest first, as every browse query orders.
	ids := decodeStrings(t, payload["id"])
	if want := []string{place, hashed, clip}; ids[0] != want[0] || ids[1] != want[1] || ids[2] != want[2] {
		t.Fatalf("bucket ids = %v, want %v", ids, want)
	}

	checkColumn := func(column string, want ...any) {
		t.Helper()
		var got []any
		if err := json.Unmarshal(payload[column], &got); err != nil {
			t.Fatalf("decode column %q: %v", column, err)
		}
		if len(got) != len(want) {
			t.Fatalf("column %q = %v, want %v", column, got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("column %q = %v, want %v (element %d)", column, got, want, i)
			}
		}
	}

	checkColumn("city", "Berlin", nil, nil)
	checkColumn("country", "Germany", nil, nil)
	checkColumn("projectionType", "EQUIRECTANGULAR", nil, nil)
	checkColumn("thumbhash", nil, "1QcSHQRnh493V4dIh4eXh1h4kJUI", nil)
	checkColumn("livePhotoVideoId", nil, nil, nil)
	checkColumn("stack", nil, nil, nil)
	checkColumn("duration", w5ZeroDuration, w5ZeroDuration, "0:00:04.20000")
	checkColumn("isImage", true, true, false)
	checkColumn("isFavorite", false, false, false)
	checkColumn("isTrashed", false, false, false)
	checkColumn("localOffsetHours", float64(0), float64(0), float64(0))
	checkColumn("ratio", float64(1), float64(1), float64(1))
	checkColumn("visibility", "timeline", "timeline", "timeline")
	checkColumn("ownerId", userID, userID, userID)

	// The nulls have to be null on the wire, not the string "null" in an array of
	// empty strings: the app indexes these columns by asset.
	for _, column := range []string{"city", "country", "projectionType", "livePhotoVideoId", "stack", "thumbhash"} {
		if !strings.Contains(string(payload[column]), "null") {
			t.Fatalf("column %q has no explicit null: %s", column, payload[column])
		}
	}
}

// TestTimelineBucketIsOneStatement is why the bucket moved to GetTimeBucketRows:
// a month page used to load an Asset per row and then fetch their EXIF in
// 200-id chunks, so 500 assets cost sixteen round trips. One statement now covers
// the page, and it carries the three EXIF columns the page renders.
func TestTimelineBucketIsOneStatement(t *testing.T) {
	log := installQueryCounter(t)
	handler, st, token, userID := newSyncTestHandler(t)
	bucketFixture(t, st, userID)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	log.reset()
	resp, body := w5Do(t, http.MethodGet,
		srv.URL+"/api/timeline/bucket?timeBucket=2024-10-01T00:00:00.000Z", token, nil, nil)
	w5RequireStatus(t, "timeline bucket", resp, http.StatusOK)
	if !strings.Contains(string(body), "Berlin") {
		t.Fatalf("bucket lost the EXIF place: %s", body)
	}

	statements := assetStatements(log)
	if len(statements) != 1 {
		t.Fatalf("bucket issued %d asset statements, want 1: %v", len(statements), statements)
	}
	if !strings.Contains(statements[0], "LEFT JOIN asset_exif") {
		t.Fatalf("bucket statement does not carry the EXIF columns: %s", statements[0])
	}
	if strings.Contains(statements[0], "asset_exif e WHERE e.asset_id IN (") {
		t.Fatalf("bucket still runs an attachExif round trip: %s", statements[0])
	}
}

// TestTimelineBucketEmptyMonthIsEmptyArrays keeps the no-assets answer an array of
// arrays: the app maps over these columns, so null would break the page.
func TestTimelineBucketEmptyMonthIsEmptyArrays(t *testing.T) {
	handler, st, token, userID := newSyncTestHandler(t)
	bucketFixture(t, st, userID)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	resp, body := w5Do(t, http.MethodGet,
		srv.URL+"/api/timeline/bucket?timeBucket=2023-01-01T00:00:00.000Z", token, nil, nil)
	w5RequireStatus(t, "empty timeline bucket", resp, http.StatusOK)
	if strings.Contains(string(body), "null") {
		t.Fatalf("empty bucket has null columns: %s", body)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode empty bucket: %v: %s", err, body)
	}
	for column, raw := range payload {
		if strings.TrimSpace(string(raw)) != "[]" {
			t.Fatalf("empty bucket column %q = %s, want []", column, raw)
		}
	}
}

func decodeStrings(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode strings: %v: %s", err, raw)
	}
	return out
}
