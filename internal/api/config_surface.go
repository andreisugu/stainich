package api

import (
	"net/http"
)

// The config surface. The shapes combine the legacy generated sections with
// the v4.0.0 additions so every section the app's models require is present;
// only the values this server actually runs with are overlaid on top, and writes
// are refused because the configuration lives in a file on disk.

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

	// The three optional subsystems answer for what this process actually built,
	// not for what the file says: a flag that is on with no route behind it
	// makes the admin UI offer a feature that cannot work.
	oauth := cfg["oauth"].(map[string]any)
	oauth["enabled"] = h.oidc != nil
	if h.oidc != nil {
		oauth["issuerUrl"] = h.cfg.OAuth.IssuerURL
		oauth["clientId"] = h.cfg.OAuth.ClientID
		oauth["buttonText"] = h.cfg.OAuthButtonText()
		oauth["autoLaunch"] = h.cfg.OAuth.AutoLaunch
		oauth["autoRegister"] = h.cfg.OAuth.AutoRegister
		oauth["scope"] = h.cfg.OAuthScope()
	}
	// Passkeys are always available: this server implements WebAuthn itself, so
	// there is no configuration that switches them on or off.
	if passkeySection, ok := cfg["passkey"].(map[string]any); ok {
		passkeySection["enabled"] = true
	}
	if geoSection, ok := cfg["reverseGeocoding"].(map[string]any); ok {
		geoSection["enabled"] = h.geo != nil
	}
	h.applyAdminNotifications(cfg)
	// The allowlisted runtime settings are the last word: they exist precisely
	// to override what the file set.
	h.applyRuntimeToAdmin(cfg)
	return cfg
}

// applyAdminNotifications reports the SMTP relay the process holds. The password
// is never part of the answer: the admin UI reads this DTO after every save, and
// a secret it can read back is a secret that leaks through every log of a page
// load.
func (h *Handler) applyAdminNotifications(cfg map[string]any) {
	smtp := configMap(cfg, "notifications", "smtp")
	if smtp == nil {
		return
	}
	if h.mailer != nil && h.mailer.Enabled() {
		port := h.mailer.Port
		if port == 0 {
			port = 587
		}
		smtp["enabled"] = true
		smtp["from"] = h.mailer.From
		transport := configMap(smtp, "transport")
		if transport != nil {
			transport["host"] = h.mailer.Host
			transport["port"] = port
			transport["username"] = h.mailer.Username
			transport["ignoreCert"] = h.mailer.IgnoreCert
			// Port 465 starts TLS before the greeting; every other port upgrades
			// with STARTTLS when the relay offers it.
			transport["secure"] = port == 465
			transport["password"] = ""
		}
	}
}

func (h *Handler) w5UserConfig() map[string]any {
	cfg := w5UserConfigDefaults()
	if h.cfg != nil {
		if server, ok := cfg["server"].(map[string]any); ok {
			server["loginPageMessage"] = ""
		}
	}
	h.applyRuntimeToUser(cfg)
	return cfg
}

func (h *Handler) w5PublicConfig() map[string]any {
	cfg := w5PublicConfigDefaults()
	if login, ok := cfg["passwordLogin"].(map[string]any); ok {
		login["enabled"] = true
	}
	// The login screen is what renders the banner, and it reads this DTO before
	// anybody signs in.
	if server, ok := cfg["server"].(map[string]any); ok {
		server["loginPageMessage"] = h.runtimeLoginPageMessage("")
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

// handlePutSystemConfig writes the allowlisted runtime subset. Every other key
// is still a file on disk, so a write that would change one is refused with the
// key's name instead of being accepted and dropped.
func (h *Handler) handlePutSystemConfig(w http.ResponseWriter, r *http.Request) {
	h.handlePutRuntimeConfig(w, r)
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
