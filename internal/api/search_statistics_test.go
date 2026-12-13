package api

// Search statistics and suggestions, after wiring the store's count and
// suggestion helpers into the API.
//
// The statistics endpoint used to answer through QueryAssets with no page, which
// built an Asset for every match and then loaded their EXIF structs to throw them
// away: on the live library that is 221,315 assets plus EXIF into Go memory for
// one integer, and it is what made the endpoint the most expensive call in the
// app. These tests count statements rather than seconds, because a statement
// count is the same on an empty test database and on the real one.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

// assetStatements returns the recorded statements that read an asset table, which
// is what the statistics endpoint must keep to one: the session and settings
// reads around it are not its cost.
func assetStatements(log *queryLog) []string {
	var out []string
	for _, statement := range log.statements() {
		if strings.Contains(statement, "FROM assets") ||
			strings.Contains(statement, "FROM asset_exif") ||
			strings.Contains(statement, "asset_usage_counts") {
			out = append(out, statement)
		}
	}
	return out
}

// seedStatisticsFixture writes three Berlin images, one Berlin video and one
// archived image for the signed-in user.
func seedStatisticsFixture(t *testing.T, st *store.Store, ownerID string) {
	t.Helper()
	base := time.Date(2024, time.March, 1, 12, 0, 0, 0, time.UTC)
	add := func(name, assetType, visibility string, size int64, offset time.Duration) {
		t.Helper()
		a := &store.Asset{
			OwnerID:          ownerID,
			DeviceAssetID:    "dev-" + name,
			DeviceID:         "device-1",
			Type:             assetType,
			Visibility:       visibility,
			OriginalPath:     "immich/library/" + name,
			OriginalFileName: name,
			OriginalMimeType: "image/jpeg",
			Checksum:         "c-" + name,
			SizeBytes:        size,
			FileCreatedAt:    base.Add(offset),
			FileModifiedAt:   base.Add(offset),
			Exif: &store.AssetExif{
				City:        "Berlin",
				Country:     "Germany",
				Make:        "Canon",
				Model:       "R6",
				Description: "trip photo",
			},
		}
		if err := st.UpsertAsset(a); err != nil {
			t.Fatalf("upsert %s: %v", name, err)
		}
	}
	add("stats-a.jpg", "IMAGE", "timeline", 1024, 0)
	add("stats-b.jpg", "IMAGE", "timeline", 1024, time.Hour)
	add("stats-c.jpg", "IMAGE", "timeline", 1024, 2*time.Hour)
	add("stats-clip.mp4", "VIDEO", "timeline", 4096, 3*time.Hour)
	add("stats-archive.jpg", "IMAGE", "archive", 1024, 4*time.Hour)
}

// TestSearchStatisticsCountsInOneStatement proves the count is exact and that the
// endpoint no longer materialises assets or their EXIF to answer it. The first
// case is a filter the aggregate answers; the second has a clause it cannot
// carry, so it must fall back to a single COUNT over assets and still refuse to
// load EXIF rows.
func TestSearchStatisticsCountsInOneStatement(t *testing.T) {
	log := installQueryCounter(t)
	handler, st, token, userID := newSyncTestHandler(t)
	seedStatisticsFixture(t, st, userID)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	cases := []struct {
		name          string
		body          map[string]any
		wantTotal     float64
		wantTable     string
		wantAggregate bool
	}{
		{
			name:          "type only, answered by the aggregate",
			body:          map[string]any{"type": "IMAGE"},
			wantTotal:     4,
			wantTable:     "asset_usage_counts",
			wantAggregate: true,
		},
		{
			name:      "city, answered by one count over assets",
			body:      map[string]any{"city": "Berlin"},
			wantTotal: 5,
			wantTable: "FROM assets",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			log.reset()
			resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/search/statistics", token, tc.body, nil)
			w5RequireStatus(t, "search statistics", resp, http.StatusOK)
			total, _ := w5DecodeMap(t, body)["total"].(float64)
			if total != tc.wantTotal {
				t.Fatalf("total = %v, want %v: %s", total, tc.wantTotal, body)
			}

			statements := assetStatements(log)
			if len(statements) != 1 {
				t.Fatalf("statistics issued %d asset statements, want 1: %v", len(statements), statements)
			}
			if !strings.Contains(statements[0], tc.wantTable) {
				t.Fatalf("statistics did not use %q: %s", tc.wantTable, statements[0])
			}
			for _, statement := range statements {
				// The attachExif round trip is the one shape that loads EXIF rows:
				// a chunked SELECT ... WHERE asset_id IN (...). Counting must never
				// need it, on either path.
				if strings.Contains(statement, "asset_exif e WHERE e.asset_id IN (") {
					t.Fatalf("statistics loaded EXIF rows to count: %s", statement)
				}
				if tc.wantAggregate && strings.Contains(statement, "asset_exif") {
					t.Fatalf("an aggregate count touched EXIF: %s", statement)
				}
			}
		})
	}
}

// TestSearchSuggestionsReturnAList pins the wire shape: an array of strings that
// is empty rather than null when nothing matches, and one that leaves out the
// locked and trashed assets every other browse query hides.
func TestSearchSuggestionsReturnAList(t *testing.T) {
	handler, st, token, userID := newSyncTestHandler(t)
	seedStatisticsFixture(t, st, userID)

	locked := &store.Asset{
		OwnerID:          userID,
		DeviceAssetID:    "dev-stats-locked.jpg",
		DeviceID:         "device-1",
		Type:             "IMAGE",
		Visibility:       "locked",
		OriginalPath:     "immich/library/stats-locked.jpg",
		OriginalFileName: "stats-locked.jpg",
		Checksum:         "c-stats-locked",
		SizeBytes:        1024,
		FileCreatedAt:    time.Date(2024, time.March, 1, 13, 0, 0, 0, time.UTC),
		Exif:             &store.AssetExif{City: "Rome", Make: "Nikon", Model: "Z6"},
	}
	if err := st.UpsertAsset(locked); err != nil {
		t.Fatalf("upsert locked asset: %v", err)
	}
	trashed := &store.Asset{
		OwnerID:          userID,
		DeviceAssetID:    "dev-stats-trashed.jpg",
		DeviceID:         "device-1",
		Type:             "IMAGE",
		Visibility:       "timeline",
		OriginalPath:     "immich/library/stats-trashed.jpg",
		OriginalFileName: "stats-trashed.jpg",
		Checksum:         "c-stats-trashed",
		SizeBytes:        1024,
		FileCreatedAt:    time.Date(2024, time.March, 1, 14, 0, 0, 0, time.UTC),
		Exif:             &store.AssetExif{City: "Paris", Make: "Sony", Model: "A7"},
	}
	if err := st.UpsertAsset(trashed); err != nil {
		t.Fatalf("upsert trashed asset: %v", err)
	}
	if err := st.TrashAssets(userID, []string{trashed.ID}); err != nil {
		t.Fatalf("trash asset: %v", err)
	}

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	resp, body := w5Do(t, http.MethodGet, srv.URL+"/api/search/suggestions?query=Be", token, nil, nil)
	w5RequireStatus(t, "search suggestions", resp, http.StatusOK)
	suggestions := w5DecodeArray(t, body)
	if len(suggestions) == 0 {
		t.Fatalf("suggestions = %s, want the Berlin entry", body)
	}
	found := false
	for _, raw := range suggestions {
		value, ok := raw.(string)
		if !ok {
			t.Fatalf("suggestion %#v is not a string: %s", raw, body)
		}
		if value == "Berlin" {
			found = true
		}
	}
	if !found {
		t.Fatalf("suggestions = %s, want Berlin", body)
	}

	// Locked and trashed places contribute nothing, as in every browse query.
	for _, hidden := range []string{"Rome", "Paris"} {
		resp, body = w5Do(t, http.MethodGet, srv.URL+"/api/search/suggestions?query="+hidden, token, nil, nil)
		w5RequireStatus(t, "search suggestions for "+hidden, resp, http.StatusOK)
		if got := w5DecodeArray(t, body); len(got) != 0 {
			t.Fatalf("suggestions for %s = %s, want none", hidden, body)
		}
		if strings.Contains(string(body), "null") {
			t.Fatalf("empty suggestions are null, not an empty array: %s", body)
		}
	}
}
