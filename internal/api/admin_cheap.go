package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"chaonius/piclite/internal/store"
)

// Admin reads over tables that already exist, plus the two maintenance endpoints
// and the asset copy. Nothing here starts a background job.

func (h *Handler) w5AdminUser(id string) (*store.User, error) {
	user, err := h.st.GetUserByID(id)
	if err != nil {
		return nil, err
	}
	return user, nil
}

func (h *Handler) handleAdminGetUser(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	user, err := h.w5AdminUser(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	writeJSON(w, http.StatusOK, userAdminToDTO(user, h.userUsageBytes(user.ID)))
}

func (h *Handler) handleAdminUserHeatmap(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	user, err := h.w5AdminUser(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	to := time.Now().UTC()
	from := to.AddDate(-1, 0, 0)
	counts, err := h.st.CalendarHeatmap(user.ID, from, to)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not build heatmap")
		return
	}
	series := make([]map[string]any, 0, 366)
	for day := from; !day.After(to); day = day.AddDate(0, 0, 1) {
		key := day.Format("2006-01-02")
		series = append(series, map[string]any{"date": key, "count": counts[key]})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"from": from.Format("2006-01-02"), "to": to.Format("2006-01-02"), "series": series,
	})
}

func (h *Handler) handleAdminUserSessions(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	user, err := h.w5AdminUser(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	sessions, err := h.st.ListSessions(user.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list sessions")
		return
	}
	out := make([]map[string]any, 0, len(sessions))
	for i := range sessions {
		out = append(out, sessionToDTO(&sessions[i], ""))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleAdminUserStatistics(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	user, err := h.w5AdminUser(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	assets, albums, err := h.st.CountUserLibrary(user.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not count the library")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"assets":     assets,
		"albums":     albums,
		"usageBytes": h.userUsageBytes(user.ID),
	})
}

func (h *Handler) handleAdminUserPreferences(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	user, err := h.w5AdminUser(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	writeJSON(w, http.StatusOK, h.loadPreferences(user.ID))
}

func (h *Handler) handleAdminUpdateUserPreferences(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	user, err := h.w5AdminUser(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "user not found")
		return
	}
	var body map[string]any
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	prefs := mergePreferences(h.loadPreferences(user.ID), body)
	encoded, err := json.Marshal(prefs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not encode preferences")
		return
	}
	if err := h.st.SetMeta(prefsMetaKey(user.ID), string(encoded)); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not save preferences")
		return
	}
	writeJSON(w, http.StatusOK, prefs)
}

// w5AdminConfig reports what this server is configured to do. Secrets live in a
// different struct and are never part of this answer.
func (h *Handler) w5AdminConfig() map[string]any {
	cfg := h.cfg
	if cfg == nil {
		return map[string]any{}
	}
	return map[string]any{
		"serverName":       cfg.ServerName,
		"publicUrl":        cfg.PublicURL,
		"listenAddr":       cfg.ListenAddr,
		"dataDir":          cfg.DataDir,
		"streamMode":       cfg.DefaultStreamMode,
		"streamTtlSeconds": cfg.StreamTTLSeconds,
		"scanIntervalMin":  cfg.ScanIntervalMin,
		"thumbCacheMaxGb":  cfg.ThumbCacheMaxGB,
		"trashDays":        cfg.TrashDays,
	}
}

func (h *Handler) handleAdminConfig(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, h.w5AdminConfig())
}

func (h *Handler) handleAdminConfigDefaults(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	// This server is configured by file; there are no runtime defaults to offer
	// beyond the shape, so the answer is the same object the config reports.
	writeJSON(w, http.StatusOK, h.w5AdminConfig())
}

const maintenanceMetaKey = "server.maintenance"

func (h *Handler) handleAdminMaintenanceStatus(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	active := false
	if raw, err := h.st.GetMeta(maintenanceMetaKey); err == nil {
		active = strings.TrimSpace(raw) == "1"
	}
	writeJSON(w, http.StatusOK, map[string]any{"active": active})
}

func (h *Handler) handleAdminMaintenance(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	var req struct {
		Action string `json:"action"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if action != "enable" && action != "disable" {
		writeError(w, http.StatusBadRequest, "action must be enable or disable")
		return
	}
	value := "0"
	if action == "enable" {
		value = "1"
	}
	if err := h.st.SetMeta(maintenanceMetaKey, value); err != nil {
		writeError(w, http.StatusInternalServerError, "could not set maintenance mode")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"active": value == "1"})
}

// ---- asset copy ----

func (h *Handler) handleCopyAsset(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		SourceID    string `json:"sourceId"`
		TargetID    string `json:"targetId"`
		Albums      *bool  `json:"albums"`
		SharedLinks *bool  `json:"sharedLinks"`
		Sidecar     *bool  `json:"sidecar"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.SourceID == "" || req.TargetID == "" {
		writeError(w, http.StatusBadRequest, "sourceId and targetId are required")
		return
	}
	if err := h.st.CopyAssetData(auth.User.ID, req.SourceID, req.TargetID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "asset not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not copy the asset")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminCreateNotification stores one notification row. It is a single
// insert, which is why the endpoint is cheap enough to belong here.
func (h *Handler) handleAdminCreateNotification(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	var req struct {
		Level   string `json:"level"`
		Type    string `json:"type"`
		Title   string `json:"title"`
		Message string `json:"message"`
		UserID  string `json:"userId"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Title) == "" {
		writeError(w, http.StatusBadRequest, "title is required")
		return
	}
	if req.UserID == "" {
		writeError(w, http.StatusBadRequest, "userId is required")
		return
	}
	note, err := h.st.CreateNotification(req.UserID, req.Level, req.Type, req.Title, req.Message, "{}")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not store notification")
		return
	}
	writeJSON(w, http.StatusOK, note)
}

// handleAdminUnlinkAllOAuth answers a call this server can honour: nothing is ever
// linked, so unlinking everyone is a successful no-op.
func (h *Handler) handleAdminUnlinkAllOAuth(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
