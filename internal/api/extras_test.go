package api

// The last cheap tier: large-asset search, album map markers, the download
// estimate, the calendar heatmap and the queue controls (including the pause
// actually stopping claims).

import (
	"net/http"
	"testing"

	"github.com/andreisugu/stainich/internal/store"
)

func TestLargeAssetsEndpoint(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	w5UploadAsset(t, srv.URL, token, "small.jpg", 15)

	// A freshly uploaded JPEG is far below the 100 MiB the app calls large, so
	// the answer is an empty list rather than an error.
	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/search/large-assets", token, nil, nil)
	w5RequireStatus(t, "large assets", resp, http.StatusOK)
	if got := len(w5DecodeArray(t, body)); got != 0 {
		t.Fatalf("large assets returned %d rows, want 0 for a small library", got)
	}

	resp, _ = w5DoJSON(t, http.MethodPost, srv.URL+"/api/search/large-assets", "", nil, nil)
	w5RequireStatus(t, "unauthenticated large assets", resp, http.StatusUnauthorized)
}

func TestAlbumMapMarkersAndHeatmap(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	assetID := w5UploadAsset(t, srv.URL, token, "geo.jpg", 25)

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/albums", token,
		map[string]any{"albumName": "Trip", "assetIds": []string{assetID}}, nil)
	w5RequireStatus(t, "create album", resp, http.StatusCreated, http.StatusOK)
	albumID := w5StringField(t, w5DecodeMap(t, body), "id")

	lat, lon := 41.15, -8.61
	if err := st.UpsertAssetExif(&store.AssetExif{
		AssetID: assetID, Latitude: &lat, Longitude: &lon, City: "Porto", Country: "Portugal",
	}); err != nil {
		t.Fatalf("store exif: %v", err)
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/albums/"+albumID+"/map-markers", token, nil, nil)
	w5RequireStatus(t, "album map markers", resp, http.StatusOK)
	markers := w5DecodeArray(t, body)
	if len(markers) != 1 {
		t.Fatalf("map markers = %d, want 1: %s", len(markers), body)
	}
	marker, _ := markers[0].(map[string]any)
	if marker["id"] != assetID {
		t.Fatalf("marker id = %#v", marker["id"])
	}
	if got, _ := marker["lat"].(float64); got != lat {
		t.Fatalf("marker lat = %v, want %v", marker["lat"], lat)
	}

	// An album of assets without coordinates has no markers at all.
	plainID := w5UploadAsset(t, srv.URL, token, "plain.jpg", 45)
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/albums", token,
		map[string]any{"albumName": "Plain", "assetIds": []string{plainID}}, nil)
	w5RequireStatus(t, "create plain album", resp, http.StatusCreated, http.StatusOK)
	plainAlbum := w5StringField(t, w5DecodeMap(t, body), "id")
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/albums/"+plainAlbum+"/map-markers", token, nil, nil)
	w5RequireStatus(t, "plain album markers", resp, http.StatusOK)
	if got := len(w5DecodeArray(t, body)); got != 0 {
		t.Fatalf("plain album returned %d markers, want 0", got)
	}

	// ---- heatmap ---------------------------------------------------------
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/users/me/calendar-heatmap", token, nil, nil)
	w5RequireStatus(t, "calendar heatmap", resp, http.StatusOK)
	heat := w5DecodeMap(t, body)
	if w5StringField(t, heat, "from") == "" || w5StringField(t, heat, "to") == "" {
		t.Fatalf("heatmap window missing: %#v", heat)
	}
	series, _ := heat["series"].([]any)
	if len(series) < 300 {
		t.Fatalf("heatmap series has %d days, want a full year", len(series))
	}
	total := 0
	for _, row := range series {
		if entry, _ := row.(map[string]any); entry != nil {
			if n, ok := entry["count"].(float64); ok {
				total += int(n)
			}
		}
	}
	if total < 2 {
		t.Fatalf("heatmap counted %d assets, want at least the 2 uploaded", total)
	}
}

func TestDownloadInfoEndpoint(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	first := w5UploadAsset(t, srv.URL, token, "dl-a.jpg", 33)
	second := w5UploadAsset(t, srv.URL, token, "dl-b.jpg", 63)

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/info", token,
		map[string]any{"assetIds": []string{first, second}}, nil)
	w5RequireStatus(t, "download info", resp, http.StatusCreated)
	info := w5DecodeMap(t, body)
	archives, _ := info["archives"].([]any)
	if len(archives) != 1 {
		t.Fatalf("archives = %d, want 1", len(archives))
	}
	archive, _ := archives[0].(map[string]any)
	if ids, _ := archive["assetIds"].([]any); len(ids) != 2 {
		t.Fatalf("archive holds %d assets, want 2", len(ids))
	}
	size, _ := info["totalSize"].(float64)
	if size <= 0 {
		t.Fatalf("totalSize = %v, want the sum of both files", info["totalSize"])
	}

	// An unknown id is simply not counted, rather than failing the estimate.
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/download/info", token,
		map[string]any{"assetIds": []string{first, "00000000-0000-4000-8000-000000000000"}}, nil)
	w5RequireStatus(t, "download info with a stray id", resp, http.StatusCreated)
	strayArchives, _ := w5DecodeMap(t, body)["archives"].([]any)
	if len(strayArchives) != 1 {
		t.Fatalf("archives with a stray id = %d, want 1", len(strayArchives))
	}
	strayArchive, _ := strayArchives[0].(map[string]any)
	strayIDs, _ := strayArchive["assetIds"].([]any)
	if len(strayIDs) != 1 {
		t.Fatalf("stray id was counted: %#v", strayArchive)
	}
}

func TestQueueEndpoints(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	// Uploading queues a face job, which is what these controls act on.
	w5UploadAsset(t, srv.URL, token, "queue.jpg", 73)

	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/queues", token, nil, nil)
	w5RequireStatus(t, "list queues", resp, http.StatusOK)
	queues := w5DecodeArray(t, body)
	if len(queues) != 3 {
		t.Fatalf("queues = %d, want 3", len(queues))
	}

	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/queues/faceDetection", token, nil, nil)
	w5RequireStatus(t, "get queue", resp, http.StatusOK)
	face := w5DecodeMap(t, body)
	if face["name"] != "faceDetection" || face["isPaused"] != false {
		t.Fatalf("queue = %#v", face)
	}

	resp, _ = w5DoJSON(t, http.MethodGet, srv.URL+"/api/queues/nonsense", token, nil, nil)
	w5RequireStatus(t, "unknown queue", resp, http.StatusNotFound)

	// ---- pausing must stop claims, not just report a flag ----------------
	resp, body = w5DoJSON(t, http.MethodPut, srv.URL+"/api/queues/faceDetection", token,
		map[string]any{"isPaused": true}, nil)
	w5RequireStatus(t, "pause queue", resp, http.StatusOK)
	if w5DecodeMap(t, body)["isPaused"] != true {
		t.Fatalf("queue did not report itself paused")
	}
	claimed, err := st.ClaimJobs("worker-test", []string{"face"}, 5, 60)
	if err != nil {
		t.Fatalf("claim while paused: %v", err)
	}
	if len(claimed) != 0 {
		t.Fatalf("paused queue handed out %d jobs", len(claimed))
	}

	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/queues/faceDetection", token,
		map[string]any{"isPaused": false}, nil)
	w5RequireStatus(t, "resume queue", resp, http.StatusOK)
	claimed, err = st.ClaimJobs("worker-test", []string{"face"}, 5, 60)
	if err != nil || len(claimed) == 0 {
		t.Fatalf("resumed queue handed out %d jobs (%v)", len(claimed), err)
	}

	// ---- jobs list and emptying -----------------------------------------
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/queues/faceDetection/jobs", token, nil, nil)
	w5RequireStatus(t, "queue jobs", resp, http.StatusOK)
	jobs := w5DecodeArray(t, body)
	if len(jobs) == 0 {
		t.Fatalf("queue jobs empty after a claim")
	}
	entry, _ := jobs[0].(map[string]any)
	if entry["name"] != "faceDetection" {
		t.Fatalf("queue job name = %#v", entry["name"])
	}
	if _, ok := entry["timestamp"].(float64); !ok {
		t.Fatalf("queue job timestamp = %#v", entry["timestamp"])
	}

	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/queues/faceDetection/jobs", token,
		map[string]any{"failed": true}, nil)
	w5RequireStatus(t, "empty queue", resp, http.StatusNoContent)

	// Emptying removes waiting work; the job this test already claimed stays
	// active, which is what the queue contract asks for.
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/queues/faceDetection", token, nil, nil)
	w5RequireStatus(t, "queue after emptying", resp, http.StatusOK)
	stats, _ := w5DecodeMap(t, body)["statistics"].(map[string]any)
	if waiting, _ := stats["waiting"].(float64); waiting != 0 {
		t.Fatalf("queue still waits on %v jobs after emptying", stats["waiting"])
	}
}
