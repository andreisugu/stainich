package api

// The media-thumb job path, end to end: the server queues a rendition it cannot
// render, a worker claims the job, uploads both JPEGs and completes, and the
// ordinary thumbnail routes then serve those bytes out of the cache. The negative
// cases are the security half: a rendition must never be stored by a caller who
// does not hold the active claim, and a body that is not a JPEG must never reach
// the cache, where every later reader trusts it to be an image.

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

// w5MediaThumbAsset creates a still with no readable original, so a thumbnail
// served for it can only have come from the worker's rendition: the Go decoders
// in this build have nothing to fall back to.
func w5MediaThumbAsset(t *testing.T, st *store.Store, ownerID, name, mime, davPath string) *store.Asset {
	t.Helper()
	now := time.Now().UTC()
	asset := &store.Asset{
		ID: store.NewUUIDv4(), OwnerID: ownerID, Type: "IMAGE",
		OriginalPath: davPath, OriginalFileName: name, OriginalMimeType: mime,
		Checksum: "checksum-" + name, SizeBytes: 1024,
		FileCreatedAt: now, FileModifiedAt: now, LocalDateTime: now,
		CreatedAt: now, UpdatedAt: now, UpdateID: store.NewUpdateID(), Visibility: "timeline",
	}
	if err := st.UpsertAsset(asset); err != nil {
		t.Fatalf("upsert asset %s: %v", name, err)
	}
	return asset
}

// w5MediaThumbJPEG is a real JPEG of the given size: the upload route decodes the
// header before it stores anything, so a fixture that is not an image cannot
// stand in for a rendition.
func w5MediaThumbJPEG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 0x40, A: 0xff})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 88}); err != nil {
		t.Fatalf("encode fixture jpeg: %v", err)
	}
	return buf.Bytes()
}

// w5MediaThumbDepth is how many media-thumb rows exist, in any state.
func w5MediaThumbDepth(t *testing.T, st *store.Store) (queued, claimed int) {
	t.Helper()
	depths, err := st.JobDepths("media-thumb")
	if err != nil {
		t.Fatalf("job depths: %v", err)
	}
	for _, d := range depths {
		if d.Type == "media-thumb" {
			return d.Queued, d.Claimed
		}
	}
	return 0, 0
}

// w5ClaimedJob claims one job of a type and returns its id and claim token.
func w5ClaimedJob(t *testing.T, base, key, workerID, jobType string) (id, claimToken string, job map[string]any) {
	t.Helper()
	resp, body := w5DoJSON(t, http.MethodPost, base+"/api/jobs/claim", key,
		map[string]any{"workerId": workerID, "types": []string{jobType}, "limit": 1, "leaseSeconds": 120}, nil)
	w5RequireStatus(t, "claim "+jobType, resp, http.StatusOK)
	jobs, _ := w5DecodeMap(t, body)["jobs"].([]any)
	if len(jobs) != 1 {
		t.Fatalf("claimed %s jobs = %d, want 1 (%s)", jobType, len(jobs), string(body))
	}
	job = jobs[0].(map[string]any)
	id, _ = job["id"].(string)
	claimToken, _ = job["claimToken"].(string)
	if id == "" || claimToken == "" {
		t.Fatalf("claim payload = %#v, want an id and a token", job)
	}
	return id, claimToken, job
}

func TestMediaThumbJobEndToEnd(t *testing.T) {
	ts := newCacheTestServer(t)
	session, userID := signUpAdmin(t, ts.srv.URL)
	workerKey, _, err := ts.st.CreateAPIKey(userID, "thumb worker", []string{"worker.jobs"})
	if err != nil {
		t.Fatalf("create worker key: %v", err)
	}

	// A HEIC this build cannot decode: the only way it ever gets a thumbnail is
	// the offloaded worker.
	asset := w5MediaThumbAsset(t, ts.st, userID, "IMG_0001.HEIC", "image/heic",
		"immich/library/IMG_0001.HEIC")
	payload := `{"type":"IMAGE","originalFileName":"IMG_0001.HEIC"}`
	if err := ts.st.EnqueueJobWithPayload("media-thumb", asset.ID, payload); err != nil {
		t.Fatalf("enqueue media-thumb: %v", err)
	}

	jobID, claimToken, job := w5ClaimedJob(t, ts.srv.URL, workerKey, "thumb-1", "media-thumb")
	// The payload has to ride along with the claim: a worker that only gets an
	// asset id cannot tell a video from a still without a second request.
	gotPayload, _ := job["payload"].(map[string]any)
	if gotPayload["type"] != "IMAGE" || gotPayload["originalFileName"] != "IMG_0001.HEIC" {
		t.Fatalf("claim payload = %#v, want the job's media type and file name", job["payload"])
	}

	thumbnail := w5MediaThumbJPEG(t, 250, 188)
	preview := w5MediaThumbJPEG(t, 1440, 1080)
	// One rendition travels in the query string, the other in headers: both are
	// documented ways to carry a claim on a route whose body is the JPEG.
	resp, body := w5Do(t, http.MethodPost,
		ts.srv.URL+"/api/jobs/"+jobID+"/thumbnail?size=thumbnail&workerId=thumb-1&claimToken="+claimToken,
		workerKey, bytes.NewReader(thumbnail), map[string]string{"Content-Type": "image/jpeg"})
	w5RequireStatus(t, "upload thumbnail", resp, http.StatusOK)
	stored := w5DecodeMap(t, body)
	if stored["stored"] != true || stored["size"] != "thumbnail" || stored["bytes"] != float64(len(thumbnail)) {
		t.Fatalf("upload response = %#v, want stored/size/bytes", stored)
	}

	resp, body = w5Do(t, http.MethodPost, ts.srv.URL+"/api/jobs/"+jobID+"/thumbnail?size=preview",
		workerKey, bytes.NewReader(preview), map[string]string{
			"Content-Type":  "image/jpeg",
			"X-Worker-Id":   "thumb-1",
			"X-Claim-Token": claimToken,
		})
	w5RequireStatus(t, "upload preview", resp, http.StatusOK)
	if stored := w5DecodeMap(t, body); stored["size"] != "preview" {
		t.Fatalf("preview upload response = %#v, want size=preview", stored)
	}

	// The renditions are in the cache before the job is completed, which is what
	// a grid request landing mid-job sees.
	if _, ok := ts.thumbs.Exists(asset.ID, "thumbnail"); !ok {
		t.Fatalf("the thumbnail upload did not land in the cache")
	}

	// An object-shaped result is what the thumb worker sends; the ONNX workers
	// send a JSON string. Both name the same answer.
	resp, _ = w5DoJSON(t, http.MethodPost, ts.srv.URL+"/api/jobs/"+jobID+"/result", workerKey,
		map[string]any{"workerId": "thumb-1", "claimToken": claimToken,
			"result": map[string]any{"sizes": []string{"thumbnail", "preview"}}}, nil)
	w5RequireStatus(t, "complete media-thumb", resp, http.StatusOK)

	storedJob, err := ts.st.GetJob(jobID)
	if err != nil || storedJob == nil {
		t.Fatalf("get completed job: %v", err)
	}
	if storedJob.Status != "done" {
		t.Fatalf("job status = %q, want done", storedJob.Status)
	}
	// A rendition job's answer is the file in the cache, so its receipt must not
	// be kept in jobs.result.
	if storedJob.Result != "" {
		t.Fatalf("jobs.result = %q for a media-thumb job, want it dropped", storedJob.Result)
	}
	// The ordinary thumbnail routes now serve the worker's bytes, from the cache:
	// the mock storage holds no original at all, so a miss could only be an error.
	for _, tc := range []struct {
		size string
		want []byte
	}{{"thumbnail", thumbnail}, {"preview", preview}} {
		resp, body := w5Do(t, http.MethodGet,
			ts.srv.URL+"/api/assets/"+asset.ID+"/thumbnail?size="+tc.size, session, nil, nil)
		w5RequireStatus(t, "serve "+tc.size, resp, http.StatusOK)
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "image/jpeg") {
			t.Fatalf("%s content-type = %q, want image/jpeg", tc.size, ct)
		}
		if !bytes.Equal(body, tc.want) {
			t.Fatalf("%s served %d bytes, want the %d the worker uploaded", tc.size, len(body), len(tc.want))
		}
	}
	if reads := ts.mock.countCalls("GET", "/IMG_0001.HEIC"); reads != 0 {
		t.Fatalf("serving cached renditions read the original %d times, want 0", reads)
	}

	// The rendition also filled in the missing ThumbHash, so the grid has a
	// blurred placeholder to show before the tile arrives.
	storedAsset, err := ts.st.GetAsset(asset.ID)
	if err != nil || storedAsset == nil {
		t.Fatalf("get asset: %v", err)
	}
	if storedAsset.Thumbhash == "" {
		t.Fatalf("the worker's thumbnail did not fill in the asset thumbhash")
	}
}

func TestMediaThumbUploadRejectsBadCallers(t *testing.T) {
	ts := newCacheTestServer(t)
	session, userID := signUpAdmin(t, ts.srv.URL)
	workerKey, _, err := ts.st.CreateAPIKey(userID, "thumb worker", []string{"worker.jobs"})
	if err != nil {
		t.Fatalf("create worker key: %v", err)
	}
	readKey, _, err := ts.st.CreateAPIKey(userID, "read only", []string{"asset.read"})
	if err != nil {
		t.Fatalf("create read key: %v", err)
	}

	asset := w5MediaThumbAsset(t, ts.st, userID, "IMG_0002.HEIC", "image/heic",
		"immich/library/IMG_0002.HEIC")
	if err := ts.st.EnqueueJob("media-thumb", asset.ID); err != nil {
		t.Fatalf("enqueue media-thumb: %v", err)
	}
	jobID, claimToken, _ := w5ClaimedJob(t, ts.srv.URL, workerKey, "thumb-1", "media-thumb")

	image := w5MediaThumbJPEG(t, 64, 48)
	jpegHeaders := map[string]string{"Content-Type": "image/jpeg"}
	claimURL := func(size, token string) string {
		return ts.srv.URL + "/api/jobs/" + jobID + "/thumbnail?size=" + size +
			"&workerId=thumb-1&claimToken=" + token
	}

	t.Run("a session token cannot upload", func(t *testing.T) {
		resp, _ := w5Do(t, http.MethodPost, claimURL("thumbnail", claimToken), session,
			bytes.NewReader(image), jpegHeaders)
		w5RequireStatus(t, "session upload", resp, http.StatusUnauthorized, http.StatusForbidden)
	})
	t.Run("a key without worker.jobs cannot upload", func(t *testing.T) {
		resp, _ := w5Do(t, http.MethodPost, claimURL("thumbnail", claimToken), readKey,
			bytes.NewReader(image), jpegHeaders)
		w5RequireStatus(t, "read-key upload", resp, http.StatusForbidden)
	})
	t.Run("a stale claim token is refused", func(t *testing.T) {
		resp, body := w5Do(t, http.MethodPost, claimURL("thumbnail", "not-the-token"), workerKey,
			bytes.NewReader(image), jpegHeaders)
		w5RequireStatus(t, "stale token upload", resp, http.StatusConflict)
		if code, _ := w5DecodeMap(t, body)["code"].(string); code != "claim_lost" {
			t.Fatalf("stale token code = %q, want claim_lost", code)
		}
	})
	t.Run("a missing claim is refused", func(t *testing.T) {
		resp, _ := w5Do(t, http.MethodPost,
			ts.srv.URL+"/api/jobs/"+jobID+"/thumbnail?size=thumbnail", workerKey,
			bytes.NewReader(image), jpegHeaders)
		w5RequireStatus(t, "claimless upload", resp, http.StatusConflict)
	})
	t.Run("an unknown size is refused", func(t *testing.T) {
		resp, _ := w5Do(t, http.MethodPost, claimURL("fullsize", claimToken), workerKey,
			bytes.NewReader(image), jpegHeaders)
		w5RequireStatus(t, "bad size upload", resp, http.StatusBadRequest)
	})
	t.Run("an empty body is refused", func(t *testing.T) {
		resp, _ := w5Do(t, http.MethodPost, claimURL("thumbnail", claimToken), workerKey, nil, jpegHeaders)
		w5RequireStatus(t, "empty upload", resp, http.StatusBadRequest)
	})
	t.Run("a body that is not a JPEG is refused", func(t *testing.T) {
		resp, _ := w5Do(t, http.MethodPost, claimURL("thumbnail", claimToken), workerKey,
			bytes.NewReader([]byte("<html>not an image</html>")), jpegHeaders)
		w5RequireStatus(t, "garbage upload", resp, http.StatusBadRequest)
	})
	t.Run("a body over 4 MiB is refused", func(t *testing.T) {
		oversized := bytes.Repeat([]byte{0xff}, mediaThumbMaxBytes+1)
		resp, _ := w5Do(t, http.MethodPost, claimURL("thumbnail", claimToken), workerKey,
			bytes.NewReader(oversized), jpegHeaders)
		w5RequireStatus(t, "oversized upload", resp, http.StatusRequestEntityTooLarge)
	})
	t.Run("an unknown job is a 404", func(t *testing.T) {
		resp, _ := w5Do(t, http.MethodPost,
			ts.srv.URL+"/api/jobs/"+store.NewUUIDv4()+"/thumbnail?size=thumbnail&workerId=thumb-1&claimToken="+claimToken,
			workerKey, bytes.NewReader(image), jpegHeaders)
		w5RequireStatus(t, "unknown job upload", resp, http.StatusNotFound)
	})
	t.Run("another job type is refused", func(t *testing.T) {
		if err := ts.st.EnqueueJob("face", asset.ID); err != nil {
			t.Fatalf("enqueue face: %v", err)
		}
		faceID, faceToken, _ := w5ClaimedJob(t, ts.srv.URL, workerKey, "face-1", "face")
		resp, _ := w5Do(t, http.MethodPost,
			ts.srv.URL+"/api/jobs/"+faceID+"/thumbnail?size=thumbnail&workerId=face-1&claimToken="+faceToken,
			workerKey, bytes.NewReader(image), jpegHeaders)
		w5RequireStatus(t, "face job upload", resp, http.StatusBadRequest)
	})

	// None of the refused uploads may have left a file behind for the grid to
	// serve, and the claim they were aimed at is still usable.
	if _, ok := ts.thumbs.Exists(asset.ID, "thumbnail"); ok {
		t.Fatalf("a rejected upload still wrote a thumbnail into the cache")
	}
	resp, _ := w5Do(t, http.MethodPost, claimURL("thumbnail", claimToken), workerKey,
		bytes.NewReader(image), jpegHeaders)
	w5RequireStatus(t, "the claim still works", resp, http.StatusOK)
}

func TestPermanentVideoFailureQueuesOneMediaThumbJob(t *testing.T) {
	ts := newCacheTestServer(t)
	session, userID := signUpAdmin(t, ts.srv.URL)

	// An AVI: the demuxer refuses the container outright, in every build.
	asset := w5VideoAsset(t, ts.st, userID, "clip.avi", "video/x-msvideo", "immich/library/clip.avi")
	ts.mock.putFile("/immich/library/clip.avi", []byte("RIFF....AVI LIST"))

	thumbnail := func(t *testing.T) {
		t.Helper()
		resp, body := w5Do(t, http.MethodGet, ts.srv.URL+"/api/assets/"+asset.ID+"/thumbnail",
			session, nil, nil)
		w5RequireStatus(t, "video thumbnail", resp, http.StatusOK)
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "image/jpeg") {
			t.Fatalf("placeholder content-type = %q, want image/jpeg", ct)
		}
		if len(body) == 0 {
			t.Fatalf("the placeholder was empty")
		}
	}

	thumbnail(t)
	queued, claimed := w5MediaThumbDepth(t, ts.st)
	if queued != 1 || claimed != 0 {
		t.Fatalf("media-thumb queue after one unrenderable clip = %d queued, %d claimed; want 1 and 0", queued, claimed)
	}

	// Browsing the same clip again, and an explicit re-enqueue, must not stack up
	// work: the queue keeps one row per (type, asset).
	thumbnail(t)
	if err := ts.st.EnqueueJob("media-thumb", asset.ID); err != nil {
		t.Fatalf("re-enqueue: %v", err)
	}
	queued, claimed = w5MediaThumbDepth(t, ts.st)
	if queued+claimed != 1 {
		t.Fatalf("media-thumb rows = %d, want the single deduplicated job", queued+claimed)
	}

	// The queued job names the media type, so the worker knows to use ffmpeg
	// rather than Pillow.
	workerKey, _, err := ts.st.CreateAPIKey(userID, "thumb worker", []string{"worker.jobs"})
	if err != nil {
		t.Fatalf("create worker key: %v", err)
	}
	_, _, job := w5ClaimedJob(t, ts.srv.URL, workerKey, "thumb-1", "media-thumb")
	payload, _ := job["payload"].(map[string]any)
	if payload["type"] != "VIDEO" || payload["originalFileName"] != "clip.avi" {
		t.Fatalf("queued payload = %#v, want type VIDEO and the file name", job["payload"])
	}
	if job["assetId"] != asset.ID {
		t.Fatalf("queued job assetId = %v, want %s", job["assetId"], asset.ID)
	}
}
