package api

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/andreisugu/stainich/internal/store"
)

// The legacy job surface and the licence/onboarding endpoints. None of them touch
// new storage: licences and onboarding are meta keys, and the job commands map
// onto the queue controls that already exist.

func (h *Handler) w5LegacyQueue(jobType string) map[string]any {
	stats, err := h.st.QueueStatistics(jobType)
	if err != nil {
		stats = store.QueueStats{}
	}
	return w5LegacyQueueDTO(stats, h.st.IsQueuePaused(jobType))
}

// w5LegacyQueueDTO renders one queue from counts the caller already has, so a
// multi-queue answer does not query per queue.
func w5LegacyQueueDTO(stats store.QueueStats, paused bool) map[string]any {
	status := "active"
	if paused {
		status = "paused"
		stats.Paused = stats.Waiting
	}
	return map[string]any{
		"queueStatus": status,
		"jobCounts":   w5JobCountsDTO(stats),
	}
}

func (h *Handler) handleListJobsLegacy(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	// One scan of jobs answers every queue, and one meta query answers every
	// pause flag: the loop this replaced issued a count and two pause lookups
	// per queue, and the live library measured that at 62 s.
	counts, err := h.st.QueueCounts()
	if err != nil {
		counts = nil
	}
	paused := w5PausedTypes(h.st.QueuePausedNames())
	out := make(map[string]any, len(w5QueueTypes))
	for name, jobType := range w5QueueTypes {
		out[name] = w5LegacyQueueDTO(counts[jobType], paused[jobType])
	}
	writeJSON(w, http.StatusOK, out)
}

// handleCreateJob runs one of the bounded cleanup jobs. Queue-all names are
// refused: they would enqueue work for the whole library, which is the kind of
// bulk write this server leaves to an explicit backfill.
func (h *Handler) handleCreateJob(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	if _, err := h.st.RunNamedJob(auth.User.ID, name); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleQueueCommandLegacy(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	name := r.PathValue("name")
	jobType, ok := w5QueueTypes[name]
	if !ok {
		writeError(w, http.StatusNotFound, "queue not found")
		return
	}
	var req struct {
		Command string `json:"command"`
		Force   bool   `json:"force"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	switch strings.TrimSpace(req.Command) {
	case "pause":
		if err := h.st.SetQueuePaused(jobType, true); err != nil {
			writeError(w, http.StatusInternalServerError, "could not pause queue")
			return
		}
	case "resume", "start":
		if err := h.st.SetQueuePaused(jobType, false); err != nil {
			writeError(w, http.StatusInternalServerError, "could not resume queue")
			return
		}
	case "empty":
		if _, err := h.st.DeleteJobsForType(jobType, false); err != nil {
			writeError(w, http.StatusInternalServerError, "could not empty queue")
			return
		}
	case "clear-failed":
		if _, err := h.st.DeleteJobsForType(jobType, true); err != nil {
			writeError(w, http.StatusInternalServerError, "could not clear failed jobs")
			return
		}
	default:
		writeError(w, http.StatusBadRequest, "unknown queue command")
		return
	}
	writeJSON(w, http.StatusOK, h.w5LegacyQueue(jobType))
}

// ---- licences ----

// licenseMetaKey stores a key the client pasted, per user. This server neither
// sells nor validates licences, so the key is echoed back rather than honoured.
func licenseMetaKey(userID string) string { return "license:" + userID }

func (h *Handler) w5License(userID string) (map[string]any, bool) {
	raw, err := h.st.GetMeta(licenseMetaKey(userID))
	if err != nil || strings.TrimSpace(raw) == "" {
		return nil, false
	}
	return map[string]any{
		"licenseKey":    raw,
		"activationKey": nil,
		"activatedAt":   nil,
	}, true
}

func strOrNilValue(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func (h *Handler) handleGetLicense(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	licence, ok := h.w5License(auth.User.ID)
	if !ok {
		writeError(w, http.StatusNotFound, "No license is set")
		return
	}
	writeJSON(w, http.StatusOK, licence)
}

func (h *Handler) handleSetLicense(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		LicenseKey    string `json:"licenseKey"`
		ActivationKey string `json:"activationKey"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	key := strings.TrimSpace(req.LicenseKey)
	if key == "" {
		key = strings.TrimSpace(req.ActivationKey)
	}
	if key == "" {
		writeError(w, http.StatusBadRequest, "a licence key is required")
		return
	}
	if err := h.st.SetMeta(licenseMetaKey(auth.User.ID), key); err != nil {
		writeError(w, http.StatusInternalServerError, "could not store licence key")
		return
	}
	licence, _ := h.w5License(auth.User.ID)
	writeJSON(w, http.StatusOK, licence)
}

func (h *Handler) handleDeleteLicense(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	if err := h.st.SetMeta(licenseMetaKey(auth.User.ID), ""); err != nil {
		writeError(w, http.StatusInternalServerError, "could not clear licence key")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- onboarding ----

// handleDismissOnboarding answers the DELETE form the app uses to stop showing
// the tour, which is the same state stored as true.
func (h *Handler) handleDismissOnboarding(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	encoded, _ := json.Marshal(map[string]any{"isOnboarded": true})
	if err := h.st.SetMeta(onboardingMetaKey(auth.User.ID), string(encoded)); err != nil {
		writeError(w, http.StatusInternalServerError, "could not store onboarding state")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
