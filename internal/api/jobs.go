package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/jpeg"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"

	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/store"
)

// requireWorker accepts only API-key callers explicitly scoped to worker jobs
// (or with full access). Session tokens and share links cannot claim jobs.
func (h *Handler) requireWorker(w http.ResponseWriter, r *http.Request) *AuthContext {
	auth := h.requireUser(w, r)
	if auth == nil {
		return nil
	}
	if auth.APIKey == nil {
		writeError(w, http.StatusForbidden, "worker API key required")
		return nil
	}
	perms := auth.APIKey.Permissions
	if !slices.Contains(perms, "worker.jobs") && !slices.Contains(perms, "all") {
		writeError(w, http.StatusForbidden, "worker.jobs permission required")
		return nil
	}
	return auth
}

func (h *Handler) handleClaimJobs(w http.ResponseWriter, r *http.Request) {
	auth := h.requireWorker(w, r)
	if auth == nil {
		return
	}
	var req struct {
		WorkerID     string   `json:"workerId"`
		Types        []string `json:"types"`
		Limit        int      `json:"limit"`
		LeaseSeconds int      `json:"leaseSeconds"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	workerID := strings.TrimSpace(req.WorkerID)
	if workerID == "" {
		writeError(w, http.StatusBadRequest, "workerId is required")
		return
	}
	jobs, err := h.st.ClaimJobs(workerID, req.Types, req.Limit, req.LeaseSeconds)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not claim jobs")
		return
	}
	out := make([]map[string]any, 0, len(jobs))
	for i := range jobs {
		j := &jobs[i]
		// The payload travels with the claim. Without it a worker that renders
		// renditions cannot tell a video from a still without a second request.
		var payload any = map[string]any{}
		if j.Payload != "" {
			_ = json.Unmarshal([]byte(j.Payload), &payload)
		}
		out = append(out, map[string]any{
			"id":         j.ID,
			"type":       j.Type,
			"assetId":    j.AssetID,
			"attempts":   j.Attempts,
			"claimToken": j.ClaimToken,
			"leaseUntil": j.LeaseUntil,
			"payload":    payload,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"jobs": out})
}

func (h *Handler) handleJobResult(w http.ResponseWriter, r *http.Request) {
	auth := h.requireWorker(w, r)
	if auth == nil {
		return
	}
	var req struct {
		WorkerID   string          `json:"workerId"`
		ClaimToken string          `json:"claimToken"`
		Result     json.RawMessage `json:"result"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	err := h.st.CompleteJob(r.PathValue("id"), strings.TrimSpace(req.WorkerID),
		strings.TrimSpace(req.ClaimToken), jobResultString(req.Result))
	if errors.Is(err, store.ErrClaimLost) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "Claim lost", "message": "another worker owns this job", "code": "claim_lost", "statusCode": 409,
		})
		return
	}
	if err != nil {
		// The generic 400 hid a real cause for a whole night: log it, so a
		// rejected result names its reason in the journal instead of only in
		// the worker's stderr.
		log.Printf("jobs: complete %s (%s) rejected: %v", r.PathValue("id"), req.WorkerID, err)
		writeError(w, http.StatusBadRequest, "could not complete job")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// jobResultString turns the request's `result` into the opaque string the store
// keeps. The ONNX workers send a JSON string (their payload is already
// serialised); a worker whose answer is a small object, like the media-thumb
// worker's {"sizes": [...]}, sends the object itself. Both name the same string,
// so both are accepted rather than making every worker encode its own envelope.
func jobResultString(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return ""
	}
	var quoted string
	if err := json.Unmarshal(raw, &quoted); err == nil {
		return quoted
	}
	return trimmed
}

func (h *Handler) handleJobFail(w http.ResponseWriter, r *http.Request) {
	auth := h.requireWorker(w, r)
	if auth == nil {
		return
	}
	var req struct {
		WorkerID   string `json:"workerId"`
		ClaimToken string `json:"claimToken"`
		Error      string `json:"error"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	err := h.st.FailJob(r.PathValue("id"), strings.TrimSpace(req.WorkerID),
		strings.TrimSpace(req.ClaimToken), req.Error)
	if errors.Is(err, store.ErrClaimLost) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "Claim lost", "message": "another worker owns this job", "code": "claim_lost", "statusCode": 409,
		})
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not fail job")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Handler) handleJobHeartbeat(w http.ResponseWriter, r *http.Request) {
	auth := h.requireWorker(w, r)
	if auth == nil {
		return
	}
	var req struct {
		WorkerID     string `json:"workerId"`
		LeaseSeconds int    `json:"leaseSeconds"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	owned, err := h.st.RenewJobLeases(strings.TrimSpace(req.WorkerID), req.LeaseSeconds)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not renew leases")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "renewed": len(owned), "owned": owned})
}

// handleEnqueueJobs is an admin endpoint used to (re)queue work for existing
// assets, e.g. face detection for uploads that predate the worker.
func (h *Handler) handleEnqueueJobs(w http.ResponseWriter, r *http.Request) {
	auth := h.requireAdmin(w, r)
	if auth == nil {
		return
	}
	var req struct {
		Type     string   `json:"type"`
		AssetIDs []string `json:"assetIds"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	jobType := strings.TrimSpace(req.Type)
	if jobType == "" || len(req.AssetIDs) == 0 || len(req.AssetIDs) > 1000 {
		writeError(w, http.StatusBadRequest, "type and 1-1000 assetIds are required")
		return
	}
	// The store resolves the live ids in chunked reads and queues the whole set in
	// one commit. The per-id loop this replaces paid a read and a writer
	// transaction each, so a thousand-asset requeue was a thousand fsyncs.
	queued, err := h.st.EnqueueJobsForExistingAssets(auth.User.ID, jobType, req.AssetIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not queue jobs")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"queued": queued})
}

// handleJobBackfill queues a worker type for every asset that has no result
// yet, in bounded batches so one call can never lock the writer for minutes.
func (h *Handler) handleJobBackfill(w http.ResponseWriter, r *http.Request) {
	if h.requireAdmin(w, r) == nil {
		return
	}
	var req struct {
		Type  string `json:"type"`
		Limit int    `json:"limit"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	jobType := strings.TrimSpace(req.Type)
	if jobType == "" {
		writeError(w, http.StatusBadRequest, "type is required")
		return
	}
	queued, remaining, err := h.st.BackfillJobs(jobType, req.Limit)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not backfill")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"queued": queued, "remaining": remaining})
}

// handleJobDepth reports per-type queue depth. It is the polling endpoint an
// on-demand trigger uses to decide whether waking a GPU worker is worth it.
func (h *Handler) handleJobDepth(w http.ResponseWriter, r *http.Request) {
	if h.requireWorker(w, r) == nil {
		return
	}
	depths, err := h.st.JobDepths(strings.TrimSpace(r.URL.Query().Get("type")))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read queue depth")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"types": depths})
}

func (h *Handler) handleJobStatus(w http.ResponseWriter, r *http.Request) {
	if h.requireAdmin(w, r) == nil {
		return
	}
	writeJSON(w, http.StatusOK, h.st.JobStatus())
}

// handleJobStats is an alias used by the lightweight worker CLI for a quick
// queue depth check; it accepts any scoped worker key.
func (h *Handler) handleJobStats(w http.ResponseWriter, r *http.Request) {
	if h.requireWorker(w, r) == nil {
		return
	}
	writeJSON(w, http.StatusOK, h.st.JobStatus())
}

// handleJobDetail returns one job's type, asset and payload for the worker
// holding it (clip-text jobs carry their query in the payload).
func (h *Handler) handleJobDetail(w http.ResponseWriter, r *http.Request) {
	if h.requireWorker(w, r) == nil {
		return
	}
	job, err := h.st.GetJob(r.PathValue("id"))
	if err != nil || job == nil {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	var payload any = map[string]any{}
	if job.Payload != "" {
		_ = json.Unmarshal([]byte(job.Payload), &payload)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": job.ID, "type": job.Type, "assetId": job.AssetID,
		"status": job.Status, "attempts": job.Attempts, "payload": payload,
	})
}

// handleJobFaces returns the faces (with normalized boxes and landmarks) that a
// face-embed job must process.
func (h *Handler) handleJobFaces(w http.ResponseWriter, r *http.Request) {
	if h.requireWorker(w, r) == nil {
		return
	}
	job, err := h.st.GetJob(r.PathValue("id"))
	if err != nil || job == nil {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	if job.Type != "face-embed" {
		writeError(w, http.StatusBadRequest, "job is not a face-embed job")
		return
	}
	faces, err := h.st.ListFacesForAsset(job.AssetID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load faces")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"assetId": job.AssetID, "faces": faces})
}

// handleJobImage serves a small image for worker inference. It reuses the
// existing thumbnail path but clears cache headers so workers always see the
// current bytes; it is just a thin wrapper around the normal thumbnail route.
func (h *Handler) handleJobImage(w http.ResponseWriter, r *http.Request) {
	auth := h.requireWorker(w, r)
	if auth == nil {
		return
	}
	job, err := h.st.GetJob(r.PathValue("id"))
	if err != nil || job == nil {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	asset, err := h.st.GetAsset(job.AssetID)
	if err != nil || asset == nil {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	if !h.w5CanReadAsset(auth, asset) {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	size := r.URL.Query().Get("size")
	if size == "" {
		size = "preview"
	}
	// The worker lane, not the interactive one: a cached preview costs no decode
	// at all, and a miss must not queue an inference request behind the user's
	// grid.
	h.w5ServeThumbnailSlot(w, r, asset, w5NormalizeThumbSize(size), w5WorkerDecodeSlots)
}

// mediaThumbMaxBytes bounds one uploaded rendition. Both renditions are JPEGs
// whose long edge is at most 1440 px, so 4 MiB is generous; the cap is what
// keeps a hostile body from filling the thumbnail cache in one request.
const mediaThumbMaxBytes = 4 << 20

// mediaThumbSizes are the variants the cache stores and every thumbnail route
// serves. Anything else would be written to a file nothing reads back.
var mediaThumbSizes = map[string]struct{}{"thumbnail": {}, "preview": {}}

// jobClaimCredentials reads the claim a worker presents to a route that uploads
// a body rather than a JSON result: the thumbnail route carries raw JPEG bytes,
// so the claim travels in the query string or in headers.
func jobClaimCredentials(r *http.Request) (workerID, claimToken string) {
	query := r.URL.Query()
	workerID = strings.TrimSpace(query.Get("workerId"))
	if workerID == "" {
		workerID = strings.TrimSpace(r.Header.Get("X-Worker-Id"))
	}
	claimToken = strings.TrimSpace(query.Get("claimToken"))
	if claimToken == "" {
		claimToken = strings.TrimSpace(r.Header.Get("X-Claim-Token"))
	}
	return workerID, claimToken
}

// handleJobThumbnail accepts one rendition a media-thumb worker rendered. The
// bytes are the job's answer, so they land in the thumbnail cache where every
// thumbnail route already looks, and the asset's remembered permanent failure is
// dropped: the next grid request finds this file instead of the placeholder.
//
// The body is a raw JPEG rather than JSON because it is already a JPEG: a base64
// envelope would cost a third more of the worker's uplink for no gain.
func (h *Handler) handleJobThumbnail(w http.ResponseWriter, r *http.Request) {
	auth := h.requireWorker(w, r)
	if auth == nil {
		return
	}
	size := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("size")))
	if size == "" {
		size = "thumbnail"
	}
	if _, ok := mediaThumbSizes[size]; !ok {
		writeError(w, http.StatusBadRequest, `size must be "thumbnail" or "preview"`)
		return
	}
	jobID := r.PathValue("id")
	job, err := h.st.GetJob(jobID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && job == nil) {
		writeError(w, http.StatusNotFound, "job not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load job")
		return
	}
	if job.Type != "media-thumb" {
		writeError(w, http.StatusBadRequest, "job is not a media-thumb job")
		return
	}
	// A rendition stored under a claim that has been reclaimed would overwrite
	// the new owner's work with the stale worker's, so the claim is checked
	// before a byte is buffered.
	workerID, claimToken := jobClaimCredentials(r)
	if err := h.st.VerifyJobClaim(jobID, workerID, claimToken); err != nil {
		if errors.Is(err, store.ErrClaimLost) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error": "Claim lost", "message": "another worker owns this job", "code": "claim_lost", "statusCode": 409,
			})
			return
		}
		writeError(w, http.StatusInternalServerError, "could not verify claim")
		return
	}
	if h.thumbs == nil {
		writeError(w, http.StatusInternalServerError, "thumbnail cache not available")
		return
	}
	// One byte over the limit is read on purpose: a body of exactly the limit has
	// to be accepted, and a longer one has to be recognised as longer rather than
	// silently truncated into a valid JPEG.
	body, err := io.ReadAll(io.LimitReader(r.Body, mediaThumbMaxBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read thumbnail body")
		return
	}
	if len(body) == 0 {
		writeError(w, http.StatusBadRequest, "empty thumbnail body")
		return
	}
	if len(body) > mediaThumbMaxBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "thumbnail is larger than 4 MiB")
		return
	}
	// A real JPEG, not merely bytes claiming to be one: the file lands in the
	// cache, where every later reader trusts it to be an image.
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(body))
	if err != nil {
		writeError(w, http.StatusBadRequest, "body is not a JPEG image")
		return
	}
	if _, err := h.thumbs.WriteRendition(job.AssetID, size, body); err != nil {
		log.Printf("jobs: store %s rendition for %s: %v", size, job.AssetID, err)
		writeError(w, http.StatusInternalServerError, "could not store thumbnail")
		return
	}
	h.videoFailures.delete(job.AssetID)
	if size == "thumbnail" {
		h.w5StoreWorkerThumbhash(job.AssetID, body, cfg.Width, cfg.Height)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"stored": true, "size": size, "bytes": len(body),
	})
}

// w5StoreWorkerThumbhash fills in an asset's ThumbHash from a rendition a worker
// rendered, and only when the asset has none. It is best effort: the blurred
// placeholder a grid shows while a tile loads is worth having, but a failure here
// must never turn a stored thumbnail into an error the worker would retry.
func (h *Handler) w5StoreWorkerThumbhash(assetID string, body []byte, width, height int) {
	if width <= 0 || height <= 0 {
		return
	}
	asset, err := h.st.GetAsset(assetID)
	if err != nil || asset == nil || asset.Thumbhash != "" {
		return
	}
	// One more decode, on the worker lane: it is this worker's own request, and
	// it must not take the slot a user's tile is waiting for.
	release, ok := w5AcquireWorkerDecode(context.Background())
	if !ok {
		return
	}
	img, err := jpeg.Decode(bytes.NewReader(body))
	release()
	if err != nil {
		return
	}
	hash := media.EncodeThumbHashBase64(img)
	if hash == "" {
		return
	}
	if err := h.st.UpdateThumbhash(assetID, hash); err != nil {
		log.Printf("jobs: store thumbhash for %s: %v", assetID, err)
	}
}
