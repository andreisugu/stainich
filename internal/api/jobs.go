package api

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"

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
		out = append(out, map[string]any{
			"id":         j.ID,
			"type":       j.Type,
			"assetId":    j.AssetID,
			"attempts":   j.Attempts,
			"claimToken": j.ClaimToken,
			"leaseUntil": j.LeaseUntil,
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
		WorkerID   string `json:"workerId"`
		ClaimToken string `json:"claimToken"`
		Result     string `json:"result"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	err := h.st.CompleteJob(r.PathValue("id"), strings.TrimSpace(req.WorkerID),
		strings.TrimSpace(req.ClaimToken), req.Result)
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
	queued := 0
	for _, id := range req.AssetIDs {
		a, err := h.st.GetAsset(id)
		if err != nil || a == nil {
			continue
		}
		if err := h.st.EnqueueJob(jobType, id); err == nil {
			queued++
		}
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
	h.w5ServeThumbnail(w, r, asset, w5NormalizeThumbSize(size))
}
