package api

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// TestWorkerFacesEndpoint covers the worker-facing job API: only a scoped
// worker key may claim jobs, and the face-embed worker can read the detected
// faces (boxes + landmarks) for its job.
func TestWorkerFacesEndpoint(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()

	cfg := &config.Config{
		DataDir: dir, UploadPrefix: "immich/library",
		StreamBaseURL: "https://media.example.com/stream", StreamTTLSeconds: 21600,
	}
	secrets := config.Secrets{WebDAVUser: "stainich", WebDAVPass: "secret"}
	if err := cfg.SaveSecrets(secrets); err != nil {
		t.Fatalf("save secrets: %v", err)
	}
	mock := w5NewMockDAV()
	defer mock.close()
	dav, err := storage.NewClient(mock.srv.URL, secrets.WebDAVUser, secrets.WebDAVPass,
		cfg.StreamBaseURL, "test-stream-secret", 6*3600)
	if err != nil {
		t.Fatalf("webdav client: %v", err)
	}
	handler := New(Deps{Config: cfg, Secrets: &secrets, Store: st, Storage: dav,
		Thumbs: media.NewThumbCache(filepath.Join(dir, "thumbs"))})
	server := httptest.NewServer(handler)
	defer server.Close()

	u, err := st.CreateUser("owner@example.com", "Owner", "password123", true, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	workerKey, _, err := st.CreateAPIKey(u.ID, "face worker", []string{"worker.jobs"})
	if err != nil {
		t.Fatalf("create worker key: %v", err)
	}
	readKey, _, err := st.CreateAPIKey(u.ID, "read only", []string{"asset.read"})
	if err != nil {
		t.Fatalf("create read key: %v", err)
	}

	w, h := 1000, 1000
	asset := &store.Asset{
		ID: store.NewUUIDv4(), OwnerID: u.ID, Type: "IMAGE",
		OriginalPath: "immich/library/face.jpg", OriginalFileName: "face.jpg",
		OriginalMimeType: "image/jpeg", Checksum: "sum", SizeBytes: 10,
		FileCreatedAt: time.Now(), LocalDateTime: time.Now(),
		CreatedAt: time.Now(), UpdatedAt: time.Now(), UpdateID: store.NewUpdateID(),
		Width: &w, Height: &h, Visibility: "timeline",
	}
	if err := st.UpsertAsset(asset); err != nil {
		t.Fatalf("upsert asset: %v", err)
	}
	if err := st.EnqueueJob("face", asset.ID); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	// A non-worker key cannot claim.
	resp, _ := w5DoJSON(t, http.MethodPost, server.URL+"/api/jobs/claim", readKey,
		map[string]any{"workerId": "w1", "types": []string{"face"}, "limit": 1}, nil)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("read key claim status = %d, want 403", resp.StatusCode)
	}

	// The worker claims the detection job and posts boxes with landmarks.
	resp, body := w5DoJSON(t, http.MethodPost, server.URL+"/api/jobs/claim", workerKey,
		map[string]any{"workerId": "w1", "types": []string{"face"}, "limit": 1, "leaseSeconds": 120}, nil)
	w5RequireStatus(t, "claim", resp, http.StatusOK)
	claimed := w5DecodeMap(t, body)
	jobs, _ := claimed["jobs"].([]any)
	if len(jobs) != 1 {
		t.Fatalf("claimed jobs = %d, want 1 (%s)", len(jobs), string(body))
	}
	job := jobs[0].(map[string]any)
	jobID, _ := job["id"].(string)
	claimToken, _ := job["claimToken"].(string)
	result := `[{"x1":0.1,"y1":0.1,"x2":0.4,"y2":0.45,"score":0.93,` +
		`"landmarks":[[0.2,0.2],[0.3,0.2],[0.25,0.28],[0.21,0.35],[0.29,0.35]]}]`
	resp, _ = w5DoJSON(t, http.MethodPost, server.URL+"/api/jobs/"+jobID+"/result", workerKey,
		map[string]any{"workerId": "w1", "claimToken": claimToken, "result": result}, nil)
	w5RequireStatus(t, "result", resp, http.StatusOK)

	// The embed job exists, and its faces endpoint returns the detected face.
	resp, body = w5DoJSON(t, http.MethodPost, server.URL+"/api/jobs/claim", workerKey,
		map[string]any{"workerId": "w1", "types": []string{"face-embed"}, "limit": 10}, nil)
	w5RequireStatus(t, "claim embed", resp, http.StatusOK)
	claimed = w5DecodeMap(t, body)
	jobs, _ = claimed["jobs"].([]any)
	if len(jobs) != 1 {
		t.Fatalf("embed jobs = %d, want 1 (%s)", len(jobs), string(body))
	}
	embedID := jobs[0].(map[string]any)["id"].(string)

	resp, body = w5Do(t, http.MethodGet, server.URL+"/api/jobs/"+embedID+"/faces", workerKey, nil, nil)
	w5RequireStatus(t, "job faces", resp, http.StatusOK)
	faces, _ := w5DecodeMap(t, body)["faces"].([]any)
	if len(faces) != 1 {
		t.Fatalf("faces = %d, want 1 (%s)", len(faces), string(body))
	}
	face := faces[0].(map[string]any)
	if face["faceId"] == "" || face["faceId"] == nil {
		t.Fatalf("face has no id: %#v", face)
	}
	if lms, _ := face["landmarks"].([]any); len(lms) != 5 {
		t.Fatalf("landmarks = %d, want 5 (%#v)", len(lms), face["landmarks"])
	}
	if _, ok := face["x1"]; !ok {
		t.Fatalf("face has no normalized box: %#v", face)
	}
}

// TestJobDepthEndpoint covers the polling endpoint an on-demand trigger uses:
// worker key required, per-type counts, oldest-wait age present.
func TestJobDepthEndpoint(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer st.Close()
	cfg := &config.Config{DataDir: dir, UploadPrefix: "immich/library",
		StreamBaseURL: "https://media.example.com/stream", StreamTTLSeconds: 21600}
	secrets := config.Secrets{WebDAVUser: "stainich", WebDAVPass: "secret"}
	if err := cfg.SaveSecrets(secrets); err != nil {
		t.Fatalf("save secrets: %v", err)
	}
	mock := w5NewMockDAV()
	defer mock.close()
	dav, err := storage.NewClient(mock.srv.URL, secrets.WebDAVUser, secrets.WebDAVPass,
		cfg.StreamBaseURL, "test-stream-secret", 6*3600)
	if err != nil {
		t.Fatalf("webdav client: %v", err)
	}
	handler := New(Deps{Config: cfg, Secrets: &secrets, Store: st, Storage: dav,
		Thumbs: media.NewThumbCache(filepath.Join(dir, "thumbs"))})
	server := httptest.NewServer(handler)
	defer server.Close()

	u, err := st.CreateUser("depth@example.com", "Depth", "password123", true, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	workerKey, _, err := st.CreateAPIKey(u.ID, "on-demand", []string{"worker.jobs"})
	if err != nil {
		t.Fatalf("api key: %v", err)
	}
	w, h := 100, 100
	asset := &store.Asset{ID: store.NewUUIDv4(), OwnerID: u.ID, Type: "IMAGE",
		OriginalPath: "immich/library/d.jpg", OriginalFileName: "d.jpg",
		OriginalMimeType: "image/jpeg", Checksum: "s", SizeBytes: 1,
		FileCreatedAt: time.Now(), LocalDateTime: time.Now(),
		CreatedAt: time.Now(), UpdatedAt: time.Now(), UpdateID: store.NewUpdateID(),
		Width: &w, Height: &h, Visibility: "timeline"}
	if err := st.UpsertAsset(asset); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := st.EnqueueJob("ocr", asset.ID); err != nil {
			t.Fatalf("enqueue ocr: %v", err)
		}
	}

	// No key: refused (the trigger must hold a worker key).
	resp, _ := w5Do(t, http.MethodGet, server.URL+"/api/jobs/depth?type=ocr", "", nil, nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated depth status = %d, want 401", resp.StatusCode)
	}

	resp, body := w5Do(t, http.MethodGet, server.URL+"/api/jobs/depth?type=ocr", workerKey, nil, nil)
	w5RequireStatus(t, "depth", resp, http.StatusOK)
	types, _ := w5DecodeMap(t, body)["types"].([]any)
	if len(types) != 1 {
		t.Fatalf("depth types = %d, want 1 (%s)", len(types), string(body))
	}
	row := types[0].(map[string]any)
	if row["type"] != "ocr" || row["queued"] != float64(1) {
		t.Fatalf("depth row = %#v, want type=ocr queued=1 (enqueue dedupes per asset)", row)
	}
	if _, ok := row["oldestQueuedSeconds"]; !ok {
		t.Fatalf("depth row missing oldestQueuedSeconds: %#v", row)
	}
}
