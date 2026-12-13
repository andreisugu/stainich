package api

// Memories writes: create, read, edit, delete, the total count, and asset
// membership. The list endpoint already synthesised on-this-day groups, so this
// covers the memories the app actually stores.

import (
	"fmt"
	"net/http"
	"testing"
)

func TestMemoryWriteEndpoints(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	first := w5UploadAsset(t, srv.URL, token, "memory-a.jpg", 12)
	second := w5UploadAsset(t, srv.URL, token, "memory-b.jpg", 46)

	// ---- create ----------------------------------------------------------
	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/memories", token, map[string]any{
		"type":     "ON_THIS_DAY",
		"data":     map[string]any{"year": 2019},
		"memoryAt": "2019-07-04T00:00:00.000Z",
		"assetIds": []string{first, second},
		"isSaved":  true,
	}, nil)
	w5RequireStatus(t, "create memory", resp, http.StatusCreated)
	created := w5DecodeMap(t, body)
	memoryID := w5StringField(t, created, "id")
	if created["type"] != "ON_THIS_DAY" {
		t.Fatalf("type = %#v", created["type"])
	}
	if created["isSaved"] != true {
		t.Fatalf("isSaved = %#v, want true", created["isSaved"])
	}
	if got := len(created["assets"].([]any)); got != 2 {
		t.Fatalf("created memory has %d assets, want 2", got)
	}
	if data, _ := created["data"].(map[string]any); data["year"] != float64(2019) {
		t.Fatalf("data = %#v, want the object that was sent", created["data"])
	}

	// The memory it was created from shows up in the list the screen loads.
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/memories", token, nil, nil)
	w5RequireStatus(t, "list memories", resp, http.StatusOK)
	found := false
	for _, row := range w5DecodeArray(t, body) {
		if entry, _ := row.(map[string]any); entry["id"] == memoryID {
			found = true
		}
	}
	if !found {
		t.Fatalf("created memory %s missing from GET /api/memories", memoryID)
	}

	// ---- statistics and read --------------------------------------------
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/memories/statistics", token, nil, nil)
	w5RequireStatus(t, "memory statistics", resp, http.StatusOK)
	if got, _ := w5DecodeMap(t, body)["total"].(float64); got != 1 {
		t.Fatalf("total = %v, want 1", got)
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/memories/"+memoryID, token, nil, nil)
	w5RequireStatus(t, "get memory", resp, http.StatusOK)
	if got := w5StringField(t, w5DecodeMap(t, body), "id"); got != memoryID {
		t.Fatalf("read back id = %q, want %q", got, memoryID)
	}

	// ---- update ----------------------------------------------------------
	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/memories/"+memoryID, token,
		map[string]any{"isSaved": false}, nil)
	w5RequireStatus(t, "update memory", resp, http.StatusOK)
	if got := w5DecodeMap(t, body)["isSaved"]; got != false {
		t.Fatalf("isSaved after update = %#v, want false", got)
	}

	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/memories/"+memoryID, token,
		map[string]any{}, nil)
	w5RequireStatus(t, "update with no fields", resp, http.StatusBadRequest)

	// ---- asset membership ------------------------------------------------
	resp, body = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/memories/"+memoryID+"/assets", token,
		map[string]any{"assetIds": []string{first}}, nil)
	w5RequireStatus(t, "remove memory assets", resp, http.StatusOK)
	if got := len(w5DecodeMap(t, body)["assets"].([]any)); got != 1 {
		t.Fatalf("memory has %d assets after removal, want 1", got)
	}

	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/memories/"+memoryID+"/assets", token,
		map[string]any{"assetIds": []string{first}}, nil)
	w5RequireStatus(t, "add memory assets", resp, http.StatusOK)
	if got := len(w5DecodeMap(t, body)["assets"].([]any)); got != 2 {
		t.Fatalf("memory has %d assets after adding back, want 2", got)
	}

	// ---- birthday validation and unknown memory --------------------------
	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/memories", token,
		map[string]any{"type": "BIRTHDAY", "data": map[string]any{"year": 1990}}, nil)
	w5RequireStatus(t, "birthday without a person", resp, http.StatusBadRequest)

	unknown := "00000000-0000-4000-8000-000000000000"
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/memories/"+unknown, token, nil, nil)
	w5RequireStatus(t, "get unknown memory", resp, http.StatusNotFound)
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/memories/"+unknown, token,
		map[string]any{"isSaved": true}, nil)
	w5RequireStatus(t, "update unknown memory", resp, http.StatusNotFound)

	// ---- delete ----------------------------------------------------------
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/memories/"+memoryID, token, nil, nil)
	w5RequireStatus(t, "delete memory", resp, http.StatusNoContent)
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/memories/"+memoryID, token, nil, nil)
	w5RequireStatus(t, "get deleted memory", resp, http.StatusNotFound)
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/memories/statistics", token, nil, nil)
	w5RequireStatus(t, "statistics after delete", resp, http.StatusOK)
	if got, _ := w5DecodeMap(t, body)["total"].(float64); got != 0 {
		t.Fatalf("total after delete = %v, want 0", got)
	}

	// ---- authentication --------------------------------------------------
	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/memories/statistics", "", nil, nil)
	w5RequireStatus(t, "unauthenticated statistics", resp, http.StatusUnauthorized)
}

// TestMemoryAssetsBatchOneQuery keeps a memory's asset list at a fixed number of
// statements as the memory grows. The DTO used to call GetAsset per asset, which
// cost a row query plus an exif query each: a birthday memory holding a whole
// party issued hundreds of statements to render one entry of the list.
func TestMemoryAssetsBatchOneQuery(t *testing.T) {
	log := installQueryCounter(t)
	fx := newHardeningServer(t)
	warmCaller(t, fx)

	upload := func(seed int) string {
		t.Helper()
		return w5UploadAsset(t, fx.srv.URL, fx.token, fmt.Sprintf("memory-batch-%d.jpg", seed), uint8(seed*7+3))
	}
	create := func(name string, assetIDs []string) string {
		t.Helper()
		resp, body := w5DoJSON(t, http.MethodPost, fx.srv.URL+"/api/memories", fx.token, map[string]any{
			"type":     "ON_THIS_DAY",
			"data":     map[string]any{"year": 2018},
			"memoryAt": "2018-07-04T00:00:00.000Z",
			"assetIds": assetIDs,
		}, nil)
		w5RequireStatus(t, "create "+name, resp, http.StatusCreated)
		dto := w5DecodeMap(t, body)
		if rendered, _ := dto["assets"].([]any); len(rendered) != len(assetIDs) {
			t.Fatalf("%s rendered %d assets, want %d", name, len(rendered), len(assetIDs))
		}
		return w5StringField(t, dto, "id")
	}
	measure := func(memoryID string, want []string) (assetStatements, exifStatements int) {
		t.Helper()
		log.reset()
		resp, body := w5Do(t, http.MethodGet, fx.srv.URL+"/api/memories/"+memoryID, fx.token, nil, nil)
		w5RequireStatus(t, "get memory", resp, http.StatusOK)
		dto := w5DecodeMap(t, body)
		assets, _ := dto["assets"].([]any)
		if len(assets) != len(want) {
			t.Fatalf("memory %s rendered %d assets, want %d", memoryID, len(assets), len(want))
		}
		seen := make(map[string]bool, len(assets))
		for _, raw := range assets {
			row, _ := raw.(map[string]any)
			id, _ := row["id"].(string)
			if id == "" {
				t.Fatalf("memory asset is not an asset: %#v", row)
			}
			if _, ok := row["originalFileName"]; !ok {
				t.Fatalf("memory asset %s is not rendered as an asset: %#v", id, row)
			}
			seen[id] = true
		}
		for _, id := range want {
			if !seen[id] {
				t.Fatalf("memory %s dropped asset %s", memoryID, id)
			}
		}
		queries := log.statements()
		return countStatements(queries, "FROM assets a"), countStatements(queries, "asset_exif")
	}

	small := []string{upload(1), upload(2)}
	large := make([]string, 0, 6)
	for i := 3; i < 9; i++ {
		large = append(large, upload(i))
	}
	smallID := create("small memory", small)
	largeID := create("large memory", large)

	smallAssets, smallExif := measure(smallID, small)
	largeAssets, largeExif := measure(largeID, large)

	if smallAssets != 1 || smallExif != 1 {
		t.Fatalf("a two-asset memory issued %d asset and %d exif statements, want 1 and 1", smallAssets, smallExif)
	}
	if smallAssets != largeAssets || smallExif != largeExif {
		t.Fatalf("six assets cost %d asset and %d exif statements, two cost %d and %d: the read is not batched",
			largeAssets, largeExif, smallAssets, smallExif)
	}
}
