package api

import (
	"net/http"
)

// The config surface. The shapes are generated from the v3.4.2 spec so every
// section the app's models require is present; only the values this server
// actually runs with are overlaid on top, and writes are refused because the
// configuration lives in a file on disk.

func (h *Handler) w5AdminConfig() map[string]any {
	cfg := w5AdminConfigDefaults()
	if h.cfg == nil {
		return cfg
	}
	server := cfg["server"].(map[string]any)
	server["externalDomain"] = h.cfg.PublicURL
	server["loginPageMessage"] = ""
	server["publicUsers"] = false

	storage := cfg["storageTemplate"].(map[string]any)
	storage["enabled"] = true
	storage["hashVerificationEnabled"] = true
	storage["template"] = ""

	trash := cfg["trash"].(map[string]any)
	trash["days"] = h.cfg.TrashDays
	trash["enabled"] = h.cfg.TrashDays > 0

	library := cfg["library"].(map[string]any)
	scan := library["scan"].(map[string]any)
	scan["enabled"] = h.cfg.ScanIntervalMin > 0
	scan["cronExpression"] = ""

	// This server has no password-less path: local accounts are the only way in.
	passwordLogin := cfg["passwordLogin"].(map[string]any)
	passwordLogin["enabled"] = true
	return cfg
}

func (h *Handler) w5UserConfig() map[string]any {
	cfg := w5UserConfigDefaults()
	if h.cfg != nil {
		if server, ok := cfg["server"].(map[string]any); ok {
			server["loginPageMessage"] = ""
		}
	}
	return cfg
}

func (h *Handler) w5PublicConfig() map[string]any {
	cfg := w5PublicConfigDefaults()
	if login, ok := cfg["passwordLogin"].(map[string]any); ok {
		login["enabled"] = true
	}
	return cfg
}

func (h *Handler) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireUser(w, r); auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, h.w5UserConfig())
}

func (h *Handler) handleGetConfigDefaults(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireUser(w, r); auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, w5UserConfigDefaults())
}

func (h *Handler) handleGetSystemConfigDefaults(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, w5AdminConfigDefaults())
}

// handlePutSystemConfig refuses the write instead of accepting and dropping it:
// the server's configuration is a file, so a 200 here would be a lie.
func (h *Handler) handlePutSystemConfig(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	writeError(w, http.StatusBadRequest,
		"Configuration is managed by stainich's config file, not over the API")
}

func (h *Handler) handleStorageTemplateOptions(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, w5StorageTemplateOptions())
}

// handleGetPublicConfig needs no authentication: the login screen reads it before
// anybody signs in.
func (h *Handler) handleGetPublicConfig(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, h.w5PublicConfig())
}
