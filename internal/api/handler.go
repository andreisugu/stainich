package api

import (
	"context"
	"log"
	"net/http"
	"net/url"
	"runtime/debug"
	"strings"
	"time"

	"github.com/andreisugu/stainich/internal/live"
	"github.com/andreisugu/stainich/internal/passkey"
)

// The challenge store is the only server-side state a ceremony needs, so it gets
// a hard cap and a short life: 256 outstanding ceremonies is far more than one
// household can start, and two minutes is the timeout the options advertise.
const (
	passkeyChallengeMaxEntries = 256
	passkeyChallengeTTL        = 2 * time.Minute
)

// routeMux records every pattern registered on the API mux. The capability
// tests use the inventory to prove that each advertised feature has a route
// behind it, instead of trusting a constant that can drift.
//
// The mux also carries the handler's observability state — the /metrics gate
// and the HTTP request counters. It hangs off the mux because Handler's struct
// is declared in types.go; newRouteMux runs once per Handler in New, so the
// state is per-handler either way.
type routeMux struct {
	*http.ServeMux
	patterns []string
	obs      observabilityState
}

func newRouteMux() *routeMux {
	return &routeMux{ServeMux: http.NewServeMux()}
}

func (m *routeMux) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	m.patterns = append(m.patterns, pattern)
	m.ServeMux.HandleFunc(pattern, handler)
}

func (m *routeMux) hasPattern(pattern string) bool {
	for _, registered := range m.patterns {
		if registered == pattern {
			return true
		}
	}
	return false
}

func (m *routeMux) patternContains(substr string) []string {
	var out []string
	for _, registered := range m.patterns {
		if strings.Contains(registered, substr) {
			out = append(out, registered)
		}
	}
	return out
}

// New constructs the Stainich HTTP handler and registers the Immich v4.0.1
// compatible routes plus the Stainich admin endpoints.
// maintenanceActive reports the cached maintenance flag, loading it from meta on
// first use. The flag lives in the database, but reading it per request would put
// a query in front of every thumbnail; the toggle refreshes this copy instead.
func (h *Handler) maintenanceActive() bool {
	if h.st == nil {
		return false
	}
	if h.maintLoaded.Load() == 0 {
		h.reloadMaintenance()
	}
	return h.maintMode.Load() == 1
}

func (h *Handler) reloadMaintenance() {
	active := int32(0)
	if raw, err := h.st.GetMeta(maintenanceMetaKey); err == nil && strings.TrimSpace(raw) == "1" {
		active = 1
	}
	h.maintMode.Store(active)
	h.maintLoaded.Store(1)
}

// Lifecycle returns the context background work runs under. It is cancelled by
// Close, which is what lets a 221k-file integrity walk stop on shutdown rather
// than reading a store somebody just closed.
func (h *Handler) Lifecycle() context.Context {
	h.lifecycleOnce.Do(func() {
		if h.lifecycleCtx == nil {
			h.lifecycleCtx, h.lifecycleCancel = context.WithCancel(context.Background())
		}
	})
	if h.lifecycleCtx == nil {
		return context.Background()
	}
	return h.lifecycleCtx
}

func New(deps Deps) *Handler {
	challenges := passkey.NewChallengeStore()
	challenges.MaxEntries = passkeyChallengeMaxEntries
	challenges.TTL = passkeyChallengeTTL
	// The hub is created here when the caller supplies none: an empty hub costs
	// one mutex acquire per write and Publish returns before encoding anything,
	// so the Socket.IO surface is never a reason to hold back a feature.
	hub := deps.Live
	if hub == nil {
		hub = live.New()
	}
	h := &Handler{
		cfg:               deps.Config,
		secrets:           deps.Secrets,
		st:                deps.Store,
		dav:               deps.Storage,
		thumbs:            deps.Thumbs,
		scan:              deps.Scanner,
		geo:               deps.Geo,
		oidc:              deps.OIDC,
		live:              hub,
		mailer:            deps.Mailer,
		webUI:             deps.WebUI,
		mux:               newRouteMux(),
		allowedOrigins:    map[string]struct{}{},
		authLimiter:       newAuthRateLimiter(),
		passkeyChallenges: challenges,
	}
	if deps.Config != nil {
		h.trustedProxies = parseTrustedProxies(deps.Config.TrustedProxies)
		for _, origin := range deps.Config.AllowedOrigins {
			if norm := normalizeOrigin(origin); norm != "" {
				h.allowedOrigins[norm] = struct{}{}
			}
		}
		// The canonical public address is a browser origin by definition: the
		// Web UI is served from it, so its own API calls must stay allowed.
		if u, err := url.Parse(strings.TrimSpace(deps.Config.PublicURL)); err == nil && u.Scheme != "" && u.Host != "" {
			h.allowedOrigins[normalizeOrigin(u.Scheme+"://"+u.Host)] = struct{}{}
		}
	}
	h.registerRoutes()
	return h
}

// Close releases the Socket.IO hub. Every poll blocks until the hub is closed or
// its 20 second wait expires, so a graceful shutdown that waited for the
// server's connections would hold a SIGTERM for the full poll timeout. Closing
// the hub first makes those polls return at once.
func (h *Handler) Close() {
	if h == nil {
		return
	}
	// Cancel background work first: an integrity walk reads the store, and a
	// shutdown that closed it underneath the walk would fail mid-report.
	h.lifecycleOnce.Do(func() {
		if h.lifecycleCtx == nil {
			h.lifecycleCtx, h.lifecycleCancel = context.WithCancel(context.Background())
		}
	})
	if h.lifecycleCancel != nil {
		h.lifecycleCancel()
	}
	if h.live == nil {
		return
	}
	h.live.Close()
}

// normalizeOrigin lowercases the scheme and host of a single origin and drops a
// trailing slash, so "https://App.Example.com/" and "https://app.example.com"
// compare equal. Anything without a scheme is compared as typed.
func normalizeOrigin(raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return ""
	}
	if i := strings.Index(value, "://"); i > 0 {
		return strings.ToLower(value[:i]) + "://" + strings.ToLower(strings.TrimRight(value[i+3:], "/"))
	}
	return strings.ToLower(strings.TrimRight(value, "/"))
}

// isAllowedOrigin reports whether a browser Origin may receive credentialed
// CORS headers: it is either this server's own origin for the request or an
// entry in the allowlist. Reflection is deliberately not a fallback.
func (h *Handler) isAllowedOrigin(origin string, r *http.Request) bool {
	if origin == "" {
		return false
	}
	if host := strings.TrimSpace(r.Host); host != "" {
		scheme := "http"
		if h.isHTTPS(r) {
			scheme = "https"
		}
		if normalizeOrigin(origin) == normalizeOrigin(scheme+"://"+host) {
			return true
		}
	}
	if len(h.allowedOrigins) == 0 {
		return false
	}
	_, ok := h.allowedOrigins[normalizeOrigin(origin)]
	return ok
}

func (h *Handler) registerRoutes() {
	mux := h.mux

	// ---- Discovery ----
	// The official mobile app probes this unauthenticated route before any API
	// call and uses api.endpoint as its base path. Real Immich answers /api.
	mux.HandleFunc("GET /.well-known/immich", h.handleWellKnownImmich)

	// ---- Server / system ----
	mux.HandleFunc("GET /api/server/ping", h.handleServerPing)
	mux.HandleFunc("GET /api/server/version", h.handleServerVersion)
	mux.HandleFunc("GET /api/server/about", h.handleServerAbout)
	mux.HandleFunc("GET /api/server/config", h.handleServerConfig)
	mux.HandleFunc("GET /api/server/features", h.handleServerFeatures)
	mux.HandleFunc("GET /api/server/media-types", h.handleServerMediaTypes)
	mux.HandleFunc("GET /api/server/storage", h.handleServerStorage)
	mux.HandleFunc("GET /api/server/statistics", h.handleServerStatistics)
	mux.HandleFunc("GET /api/server/theme", h.handleServerTheme)
	mux.HandleFunc("GET /api/server/version-history", h.handleServerVersionHistory)
	mux.HandleFunc("GET /api/server/version-check", h.handleServerVersionCheck)
	mux.HandleFunc("GET /api/server/apk-links", h.handleServerAPKLinks)
	mux.HandleFunc("GET /api/system-config", h.handleSystemConfig)
	mux.HandleFunc("GET /api/system-metadata/admin-onboarding", h.handleGetAdminOnboarding)
	mux.HandleFunc("POST /api/system-metadata/admin-onboarding", h.handleSetAdminOnboarding)

	// ---- Auth ----
	mux.HandleFunc("POST /api/auth/login", h.handleLogin)
	mux.HandleFunc("POST /api/auth/code", h.handleAuthCodeCreate)
	mux.HandleFunc("POST /api/auth/exchange", h.handleAuthCodeExchange)
	mux.HandleFunc("POST /api/auth/logout", h.handleLogout)
	mux.HandleFunc("POST /api/auth/admin-sign-up", h.handleAdminSignUp)
	mux.HandleFunc("POST /api/auth/validateToken", h.handleValidateToken)
	mux.HandleFunc("GET /api/auth/status", h.handleAuthStatus)
	mux.HandleFunc("GET /api/config", h.handleGetConfig)
	mux.HandleFunc("GET /api/system-metadata/reverse-geocoding-state", h.handleReverseGeocodingState)
	mux.HandleFunc("GET /api/system-metadata/version-check-state", h.handleVersionCheckState)
	mux.HandleFunc("GET /api/map/reverse-geocode", h.handleReverseGeocode)
	mux.HandleFunc("GET /api/config/defaults", h.handleGetConfigDefaults)
	mux.HandleFunc("GET /api/public/config", h.handleGetPublicConfig)
	mux.HandleFunc("GET /api/system-config/defaults", h.handleGetSystemConfigDefaults)
	mux.HandleFunc("PUT /api/system-config", h.handlePutSystemConfig)
	mux.HandleFunc("GET /api/system-config/storage-template-options", h.handleStorageTemplateOptions)
	mux.HandleFunc("GET /api/server/license", h.handleGetLicense)
	mux.HandleFunc("PUT /api/server/license", h.handleSetLicense)
	mux.HandleFunc("DELETE /api/server/license", h.handleDeleteLicense)
	mux.HandleFunc("PUT /api/users/me/license", h.handleSetLicense)
	mux.HandleFunc("DELETE /api/users/me/license", h.handleDeleteLicense)
	mux.HandleFunc("DELETE /api/users/me/onboarding", h.handleDismissOnboarding)
	mux.HandleFunc("POST /api/auth/change-password", h.handleChangePassword)
	mux.HandleFunc("POST /api/auth/session/lock", h.handleSessionLock)
	mux.HandleFunc("POST /api/auth/session/unlock", h.handleSessionUnlock)
	mux.HandleFunc("POST /api/auth/pin-code", h.handlePinSetup)
	mux.HandleFunc("PUT /api/auth/pin-code", h.handlePinChange)
	mux.HandleFunc("DELETE /api/auth/pin-code", h.handlePinReset)
	mux.HandleFunc("POST /api/oauth/authorize", h.handleOAuthAuthorize)
	mux.HandleFunc("POST /api/oauth/mobile-redirect", h.handleOAuthMobileRedirect)
	mux.HandleFunc("GET /api/oauth/mobile-redirect", h.handleOAuthMobileRedirectGet)
	mux.HandleFunc("POST /api/oauth/callback", h.handleOAuthCallback)
	mux.HandleFunc("POST /api/oauth/link", h.handleOAuthLink)
	mux.HandleFunc("POST /api/oauth/unlink", h.handleOAuthUnlink)
	mux.HandleFunc("POST /api/oauth/backchannel-logout", h.handleOAuthBackchannelLogout)

	// ---- Passkeys (WebAuthn Level 2) ----
	// The two authentication routes are unauthenticated by definition, so they
	// are rate limited like /auth/login; registration and management require a
	// session.
	mux.HandleFunc("GET /api/passkeys", h.handleListPasskeys)
	mux.HandleFunc("GET /api/passkeys/{id}", h.handleGetPasskey)
	mux.HandleFunc("PATCH /api/passkeys/{id}", h.handleUpdatePasskey)
	mux.HandleFunc("DELETE /api/passkeys/{id}", h.handleDeletePasskey)
	mux.HandleFunc("POST /api/passkeys/registration/start", h.handlePasskeyRegistrationStart)
	mux.HandleFunc("POST /api/passkeys/registration/finish", h.handlePasskeyRegistrationFinish)
	mux.HandleFunc("POST /api/passkeys/authentication/start", h.handlePasskeyAuthenticationStart)
	mux.HandleFunc("POST /api/passkeys/authentication/finish", h.handlePasskeyAuthenticationFinish)

	// ---- Sessions & API keys ----
	mux.HandleFunc("GET /api/sessions", h.handleListSessions)
	mux.HandleFunc("POST /api/sessions", h.handleCreateSession)
	mux.HandleFunc("DELETE /api/sessions", h.handleDeleteAllSessions)
	mux.HandleFunc("PUT /api/sessions/{id}", h.handleUpdateSession)
	mux.HandleFunc("PATCH /api/sessions/{id}", h.handleUpdateSession)
	mux.HandleFunc("DELETE /api/sessions/{id}", h.handleDeleteSession)
	mux.HandleFunc("POST /api/sessions/{id}/lock", h.handleLockSession)
	mux.HandleFunc("GET /api/api-keys", h.handleListAPIKeys)
	mux.HandleFunc("POST /api/api-keys", h.handleCreateAPIKey)
	mux.HandleFunc("DELETE /api/api-keys/{id}", h.handleDeleteAPIKey)
	mux.HandleFunc("GET /api/api-keys/me", h.handleGetMyAPIKey)
	mux.HandleFunc("GET /api/api-keys/{id}", h.handleGetAPIKey)
	mux.HandleFunc("PUT /api/api-keys/{id}", h.handleUpdateAPIKey)
	mux.HandleFunc("PATCH /api/api-keys/{id}", h.handleUpdateAPIKey)
	mux.HandleFunc("POST /api/api-keys/{id}/rotate", h.handleRotateAPIKey)

	// ---- Users ----
	mux.HandleFunc("GET /api/users/me", h.handleGetMyUser)
	mux.HandleFunc("GET /api/users/me/calendar-heatmap", h.handleCalendarHeatmap)
	mux.HandleFunc("PUT /api/users/me", h.handleUpdateMyUser)
	// Immich v3.4.2 accepts PATCH on the same route; the Android client sends it.
	mux.HandleFunc("PATCH /api/users/me", h.handleUpdateMyUser)
	mux.HandleFunc("GET /api/users/me/preferences", h.handleGetMyPreferences)
	mux.HandleFunc("PUT /api/users/me/preferences", h.handlePutMyPreferences)
	mux.HandleFunc("PATCH /api/users/me/preferences", h.handlePutMyPreferences)
	mux.HandleFunc("GET /api/users/me/onboarding", h.handleGetMyOnboarding)
	mux.HandleFunc("PUT /api/users/me/onboarding", h.handlePutMyOnboarding)
	mux.HandleFunc("GET /api/users/me/license", h.handleGetMyLicense)
	mux.HandleFunc("GET /api/users", h.handleListUsers)
	mux.HandleFunc("GET /api/users/{id}", h.handleGetUser)
	mux.HandleFunc("GET /api/users/{id}/profile-image", h.handleGetUserProfileImage)
	mux.HandleFunc("POST /api/users/profile-image", h.handleUploadUserProfileImage)
	mux.HandleFunc("DELETE /api/users/profile-image", h.handleDeleteUserProfileImage)
	mux.HandleFunc("GET /api/admin/users", h.handleAdminListUsers)
	mux.HandleFunc("GET /api/admin/users/{id}", h.handleAdminGetUser)
	mux.HandleFunc("GET /api/admin/users/{id}/calendar-heatmap", h.handleAdminUserHeatmap)
	mux.HandleFunc("GET /api/admin/users/{id}/sessions", h.handleAdminUserSessions)
	mux.HandleFunc("GET /api/admin/users/{id}/statistics", h.handleAdminUserStatistics)
	mux.HandleFunc("GET /api/admin/users/{id}/preferences", h.handleAdminUserPreferences)
	mux.HandleFunc("PUT /api/admin/users/{id}/preferences", h.handleAdminUpdateUserPreferences)
	mux.HandleFunc("PATCH /api/admin/users/{id}/preferences", h.handleAdminUpdateUserPreferences)
	mux.HandleFunc("GET /api/admin/config", h.handleAdminConfig)
	mux.HandleFunc("GET /api/admin/config/defaults", h.handleAdminConfigDefaults)
	mux.HandleFunc("GET /api/admin/maintenance/status", h.handleAdminMaintenanceStatus)
	mux.HandleFunc("POST /api/admin/notifications", h.handleAdminCreateNotification)
	mux.HandleFunc("POST /api/admin/auth/unlink-all", h.handleAdminUnlinkAllOAuth)
	mux.HandleFunc("POST /api/admin/maintenance", h.handleAdminMaintenance)
	mux.HandleFunc("GET /api/admin/maintenance/detect-install", h.handleAdminDetectInstall)
	mux.HandleFunc("POST /api/admin/maintenance/login", h.handleAdminMaintenanceLogin)
	mux.HandleFunc("PUT /api/admin/config", h.handleAdminPutConfig)
	mux.HandleFunc("POST /api/admin/notifications/templates/{name}", h.handleAdminNotificationTemplate)
	// Mail is opt-in: the feature flag and these routes follow the relay the
	// operator configured, so with no smtp block the trigger refuses and says so.
	mux.HandleFunc("POST /api/admin/notifications/test-email", h.handleAdminTestEmail)
	// Integrity: the summary and the report list read the on-disk report
	// directory, the POST walks the library, and the file and csv routes hand
	// back what that walk wrote.
	mux.HandleFunc("GET /api/admin/integrity/summary", h.handleIntegritySummary)
	mux.HandleFunc("GET /api/admin/integrity/report", h.handleIntegrityReportList)
	mux.HandleFunc("POST /api/admin/integrity/report", h.handleIntegrityReportRun)
	mux.HandleFunc("GET /api/admin/integrity/report/{id}/file", h.handleIntegrityReportFile)
	mux.HandleFunc("GET /api/admin/integrity/report/{type}/csv", h.handleIntegrityReportCSV)
	mux.HandleFunc("DELETE /api/admin/integrity/report/{id}", h.handleIntegrityReportDelete)
	mux.HandleFunc("POST /api/admin/users/{id}/restore", h.handleAdminRestoreUser)
	mux.HandleFunc("GET /api/admin/database-backups", h.handleListDatabaseBackups)
	mux.HandleFunc("DELETE /api/admin/database-backups", h.handleDeleteDatabaseBackups)
	mux.HandleFunc("GET /api/admin/database-backups/{filename}", h.handleDownloadDatabaseBackup)
	mux.HandleFunc("POST /api/admin/database-backups/upload", h.handleUploadDatabaseBackup)
	mux.HandleFunc("POST /api/admin/database-backups/start-restore", h.handleStartRestore)
	mux.HandleFunc("POST /api/admin/users", h.handleAdminCreateUser)
	mux.HandleFunc("PUT /api/admin/users/{id}", h.handleAdminUpdateUser)
	mux.HandleFunc("PATCH /api/admin/users/{id}", h.handleAdminUpdateUser)
	mux.HandleFunc("DELETE /api/admin/users/{id}", h.handleAdminDeleteUser)

	// ---- Sync v2 ----
	mux.HandleFunc("POST /api/sync/stream", h.handleSyncStream)
	mux.HandleFunc("GET /api/sync/ack", h.handleSyncAckGet)
	mux.HandleFunc("POST /api/sync/ack", h.handleSyncAckSet)
	mux.HandleFunc("DELETE /api/sync/ack", h.handleSyncAckDelete)
	mux.HandleFunc("POST /api/sync/full-sync", h.handleSyncFullSync)

	// ---- Timeline / collections ----
	mux.HandleFunc("GET /api/timeline/buckets", h.handleTimelineBuckets)
	mux.HandleFunc("GET /api/timeline/bucket", h.handleTimelineBucket)
	mux.HandleFunc("GET /api/partners", h.handleListPartners)
	mux.HandleFunc("POST /api/partners", h.handleAddPartner)
	mux.HandleFunc("POST /api/partners/{id}", h.handleAddPartner)
	mux.HandleFunc("PUT /api/partners/{id}", h.handleUpdatePartner)
	mux.HandleFunc("DELETE /api/partners/{id}", h.handleRemovePartner)
	mux.HandleFunc("GET /api/stacks", h.handleListStacks)
	mux.HandleFunc("POST /api/stacks", h.handleCreateStack)
	mux.HandleFunc("DELETE /api/stacks", h.handleDeleteAllStacks)
	mux.HandleFunc("GET /api/stacks/{id}", h.handleGetStack)
	mux.HandleFunc("PUT /api/stacks/{id}", h.handleUpdateStack)
	mux.HandleFunc("PATCH /api/stacks/{id}", h.handleUpdateStack)
	mux.HandleFunc("DELETE /api/stacks/{id}", h.handleDeleteStack)
	mux.HandleFunc("DELETE /api/stacks/{id}/assets/{assetId}", h.handleRemoveStackAsset)
	mux.HandleFunc("GET /api/tags", h.handleListTags)
	mux.HandleFunc("POST /api/tags", h.handleCreateTag)
	mux.HandleFunc("PUT /api/tags", h.handleUpsertTags)
	mux.HandleFunc("PUT /api/tags/assets", h.handleTagAssetsBulk)
	mux.HandleFunc("PATCH /api/tags/{id}", h.handleUpdateTag)
	mux.HandleFunc("DELETE /api/tags/assets", h.handleBulkUntagAssets)
	mux.HandleFunc("POST /api/tags/assets/search", h.handleTagsForAssets)
	mux.HandleFunc("GET /api/tags/{id}", h.handleGetTag)
	mux.HandleFunc("PUT /api/tags/{id}", h.handleUpdateTag)
	mux.HandleFunc("DELETE /api/tags/{id}", h.handleDeleteTag)
	mux.HandleFunc("PUT /api/tags/{id}/assets", h.handleTagAssets)
	mux.HandleFunc("DELETE /api/tags/{id}/assets", h.handleUntagAssets)
	mux.HandleFunc("GET /api/libraries", h.handleLibraries)
	mux.HandleFunc("POST /api/libraries", h.handleCreateLibrary)
	mux.HandleFunc("GET /api/libraries/{id}", h.handleGetLibrary)
	mux.HandleFunc("PUT /api/libraries/{id}", h.handleUpdateLibrary)
	mux.HandleFunc("PATCH /api/libraries/{id}", h.handleUpdateLibrary)
	mux.HandleFunc("DELETE /api/libraries/{id}", h.handleDeleteLibrary)
	mux.HandleFunc("POST /api/libraries/{id}/scan", h.handleScanLibrary)
	mux.HandleFunc("GET /api/libraries/{id}/statistics", h.handleLibraryStatistics)
	mux.HandleFunc("POST /api/libraries/{id}/validate", h.handleValidateLibrary)
	mux.HandleFunc("GET /api/notifications", h.handleListNotifications)
	mux.HandleFunc("PUT /api/notifications", h.handleUpdateNotifications)
	mux.HandleFunc("DELETE /api/notifications", h.handleDeleteNotifications)
	mux.HandleFunc("GET /api/notifications/apprise/tags", h.handleAppriseTags)
	mux.HandleFunc("GET /api/notifications/{id}", h.handleGetNotification)
	mux.HandleFunc("PUT /api/notifications/{id}", h.handleUpdateNotifications)
	mux.HandleFunc("DELETE /api/notifications/{id}", h.handleDeleteNotifications)
	mux.HandleFunc("GET /api/view/folder/unique-paths", h.handleFolderUniquePaths)
	mux.HandleFunc("GET /api/view/folder", h.handleFolderAssets)
	mux.HandleFunc("GET /api/duplicates", h.handleDuplicates)
	mux.HandleFunc("GET /api/activities", h.handleListActivities)
	mux.HandleFunc("POST /api/activities", h.handleCreateActivity)
	mux.HandleFunc("GET /api/activities/statistics", h.handleActivityStatistics)
	mux.HandleFunc("DELETE /api/activities/{id}", h.handleDeleteActivity)
	mux.HandleFunc("DELETE /api/duplicates", h.handleDeleteDuplicates)
	mux.HandleFunc("POST /api/duplicates/resolve", h.handleResolveDuplicates)
	mux.HandleFunc("DELETE /api/duplicates/{id}", h.handleDeleteDuplicateGroup)

	// ---- Socket.IO long-polling ----
	// Engine.IO v4 over polling only: no websocket upgrade, no binary. The
	// handshake opens a hub session, GET polls it, POST acknowledges it.
	mux.HandleFunc("GET /api/socket.io/", h.handleSocketIOGet)
	mux.HandleFunc("POST /api/socket.io/", h.handleSocketIOPost)

	// ---- Stainich admin ----
	mux.HandleFunc("GET /api/stainich/stats", h.handleStainichStats)
	mux.HandleFunc("GET /api/stainich/scan", h.handleStainichScanStatus)
	mux.HandleFunc("POST /api/stainich/scan", h.handleStainichScanTrigger)
	mux.HandleFunc("POST /api/stainich/backup", h.handleStainichBackup)

	// ---- Assets ----
	mux.HandleFunc("POST /api/assets", h.handleUploadAsset)
	mux.HandleFunc("POST /api/assets/bulk-upload-check", h.handleBulkUploadCheck)
	mux.HandleFunc("POST /api/assets/exist", h.handleAssetsExist)
	mux.HandleFunc("POST /api/assets/jobs", h.handleAssetJobs)
	mux.HandleFunc("GET /api/assets/device/{deviceId}", h.handleGetDeviceAssets)
	mux.HandleFunc("GET /api/assets/statistics", h.handleAssetStatistics)
	mux.HandleFunc("GET /api/assets/{id}", h.handleGetAsset)
	mux.HandleFunc("PUT /api/assets/{id}", h.handleUpdateAsset)
	// PATCH is the verb Immich v3.4.2 documents for both asset edits; PUT stays
	// because the existing clients send it.
	mux.HandleFunc("PATCH /api/assets/{id}", h.handleUpdateAsset)
	mux.HandleFunc("PUT /api/assets", h.handleUpdateAssets)
	mux.HandleFunc("PATCH /api/assets", h.handleUpdateAssets)
	mux.HandleFunc("PUT /api/assets/copy", h.handleCopyAsset)
	mux.HandleFunc("GET /api/asset-files", h.handleListAssetFiles)
	mux.HandleFunc("GET /api/asset-files/{id}", h.handleGetAssetFile)
	mux.HandleFunc("GET /api/asset-files/{id}/download", h.handleDownloadAssetFile)
	mux.HandleFunc("DELETE /api/asset-files/{id}", h.handleDeleteAssetFile)
	mux.HandleFunc("DELETE /api/assets", h.handleDeleteAssets)
	// The three asset sub-resources share one wildcard pattern: registering
	// them individually would collide with the literal /api/assets/device/{id}
	// route, which net/http rejects because neither pattern is more specific.
	mux.HandleFunc("GET /api/assets/{id}/{action...}", h.handleAssetSubresource)
	// Metadata writes need the same wildcard for the same reason, and the two
	// bulk routes are literal so they stay out of the wildcard's way.
	mux.HandleFunc("PUT /api/assets/metadata", h.handleUpsertBulkAssetMetadata)
	mux.HandleFunc("DELETE /api/assets/metadata", h.handleDeleteBulkAssetMetadata)
	mux.HandleFunc("PUT /api/assets/{id}/{action...}", h.handleAssetMetadataWrite)
	mux.HandleFunc("DELETE /api/assets/{id}/{action...}", h.handleAssetMetadataWrite)
	mux.HandleFunc("POST /api/trash/empty", h.handleTrashEmpty)
	mux.HandleFunc("POST /api/trash/restore", h.handleTrashRestore)
	mux.HandleFunc("POST /api/trash/restore/assets", h.handleTrashRestoreAssets)

	// ---- Albums ----
	mux.HandleFunc("GET /api/albums", h.handleListAlbums)
	mux.HandleFunc("POST /api/albums", h.handleCreateAlbum)
	mux.HandleFunc("GET /api/albums/statistics", h.handleAlbumStatistics)
	mux.HandleFunc("PUT /api/albums/assets", h.handleBulkAddAlbumsAssets)
	mux.HandleFunc("GET /api/albums/{id}", h.handleGetAlbum)
	mux.HandleFunc("GET /api/albums/{id}/contributions", h.handleAlbumContributions)
	mux.HandleFunc("GET /api/albums/{id}/map-markers", h.handleAlbumMapMarkers)
	mux.HandleFunc("PUT /api/albums/{id}", h.handleUpdateAlbum)
	mux.HandleFunc("PATCH /api/albums/{id}", h.handleUpdateAlbum)
	mux.HandleFunc("DELETE /api/albums/{id}", h.handleDeleteAlbum)
	mux.HandleFunc("PUT /api/albums/{id}/assets", h.handleAddAlbumAssets)
	mux.HandleFunc("DELETE /api/albums/{id}/assets", h.handleRemoveAlbumAssets)
	mux.HandleFunc("PUT /api/albums/{id}/users", h.handleAddAlbumUsers)
	mux.HandleFunc("DELETE /api/albums/{id}/user/{userId}", h.handleRemoveAlbumUser)
	mux.HandleFunc("PUT /api/albums/{id}/user/{userId}", h.handleAlbumUserRole)

	// ---- Offloaded worker jobs (face detection, OCR, embeddings, ...) ----
	mux.HandleFunc("POST /api/jobs/claim", h.handleClaimJobs)
	mux.HandleFunc("POST /api/jobs/heartbeat", h.handleJobHeartbeat)
	mux.HandleFunc("POST /api/jobs/enqueue", h.handleEnqueueJobs)
	mux.HandleFunc("POST /api/jobs/backfill", h.handleJobBackfill)
	mux.HandleFunc("GET /api/jobs/status", h.handleJobStatus)
	mux.HandleFunc("GET /api/jobs/depth", h.handleJobDepth)
	mux.HandleFunc("GET /api/jobs/stats", h.handleJobStats)
	mux.HandleFunc("GET /api/jobs", h.handleListJobsLegacy)
	mux.HandleFunc("POST /api/jobs", h.handleCreateJob)
	mux.HandleFunc("PUT /api/jobs/{name}", h.handleQueueCommandLegacy)

	// ---- Queues and download estimates ----
	mux.HandleFunc("GET /api/queues", h.handleListQueues)
	mux.HandleFunc("GET /api/queues/{name}", h.handleGetQueue)
	mux.HandleFunc("PUT /api/queues/{name}", h.handleUpdateQueue)
	mux.HandleFunc("GET /api/queues/{name}/jobs", h.handleQueueJobs)
	mux.HandleFunc("DELETE /api/queues/{name}/jobs", h.handleEmptyQueue)
	mux.HandleFunc("POST /api/download/info", h.handleDownloadInfo)
	mux.HandleFunc("POST /api/download/archive", h.handleDownloadArchive)
	mux.HandleFunc("GET /api/jobs/{id}/image", h.handleJobImage)
	mux.HandleFunc("GET /api/jobs/{id}/faces", h.handleJobFaces)
	mux.HandleFunc("GET /api/jobs/{id}", h.handleJobDetail)
	mux.HandleFunc("POST /api/jobs/{id}/thumbnail", h.handleJobThumbnail)
	mux.HandleFunc("POST /api/jobs/{id}/result", h.handleJobResult)
	mux.HandleFunc("POST /api/jobs/{id}/fail", h.handleJobFail)

	// ---- Search / map / memories ----
	mux.HandleFunc("POST /api/search/metadata", h.handleSearchMetadata)
	mux.HandleFunc("POST /api/search/smart", h.handleSearchSmart)
	mux.HandleFunc("GET /api/search/person", h.handleSearchPerson)
	mux.HandleFunc("POST /api/search/random", h.handleSearchRandom)
	mux.HandleFunc("POST /api/search/large-assets", h.handleLargeAssets)
	mux.HandleFunc("GET /api/search/explore", h.handleSearchExplore)
	mux.HandleFunc("GET /api/search/cities", h.handleSearchCities)
	mux.HandleFunc("GET /api/search/places", h.handleSearchPlaces)
	mux.HandleFunc("POST /api/search/statistics", h.handleSearchStatistics)
	mux.HandleFunc("GET /api/search/suggestions", h.handleSearchSuggestions)
	mux.HandleFunc("GET /api/map/markers", h.handleMapMarkers)
	mux.HandleFunc("GET /api/memories", h.handleMemories)
	mux.HandleFunc("POST /api/memories", h.handleCreateMemory)
	mux.HandleFunc("GET /api/memories/statistics", h.handleMemoryStatistics)
	mux.HandleFunc("GET /api/memories/{id}", h.handleGetMemory)
	mux.HandleFunc("PUT /api/memories/{id}", h.handleUpdateMemory)
	mux.HandleFunc("PATCH /api/memories/{id}", h.handleUpdateMemory)
	mux.HandleFunc("DELETE /api/memories/{id}", h.handleDeleteMemory)
	mux.HandleFunc("PUT /api/memories/{id}/assets", h.handleAddMemoryAssets)
	mux.HandleFunc("DELETE /api/memories/{id}/assets", h.handleRemoveMemoryAssets)

	// ---- Faces ----
	mux.HandleFunc("GET /api/faces", h.handleListFaces)
	mux.HandleFunc("POST /api/faces", h.handleCreateFace)
	mux.HandleFunc("PUT /api/faces/{id}", h.handleReassignFace)
	mux.HandleFunc("DELETE /api/faces/{id}", h.handleDeleteFace)

	// ---- People ----
	mux.HandleFunc("GET /api/people", h.handleListPeople)
	mux.HandleFunc("POST /api/people", h.handleCreatePerson)
	mux.HandleFunc("PUT /api/people", h.handleUpdatePeople)
	mux.HandleFunc("DELETE /api/people", h.handleDeletePeople)
	mux.HandleFunc("GET /api/people/users", h.handleListPersonUsers)
	mux.HandleFunc("PUT /api/people/users", h.handleUpsertPersonUsers)
	mux.HandleFunc("DELETE /api/people/users", h.handleDeletePersonUsers)
	mux.HandleFunc("GET /api/people/{id}", h.handleGetPerson)
	mux.HandleFunc("PUT /api/people/{id}", h.handleUpdatePerson)
	mux.HandleFunc("PATCH /api/people/{id}", h.handleUpdatePerson)
	mux.HandleFunc("PUT /api/people/{id}/reassign", h.handleReassignFaces)
	mux.HandleFunc("POST /api/people/merge", h.handleMergePeople)
	mux.HandleFunc("POST /api/people/{id}/merge", h.handleMergePersonInto)
	mux.HandleFunc("DELETE /api/people/{id}", h.handleDeletePerson)
	mux.HandleFunc("GET /api/people/{id}/thumbnail", h.handlePersonThumbnail)
	mux.HandleFunc("GET /api/people/{id}/statistics", h.handlePersonStatistics)

	// ---- Shared links ----
	mux.HandleFunc("GET /api/shared-links", h.handleListSharedLinks)
	mux.HandleFunc("POST /api/shared-links", h.handleCreateSharedLink)
	mux.HandleFunc("POST /api/shared-links/login", h.handleSharedLinkLogin)
	mux.HandleFunc("GET /api/shared-links/me", h.handleGetMySharedLink)
	mux.HandleFunc("GET /api/shared-links/{id}", h.handleGetSharedLink)
	mux.HandleFunc("PATCH /api/shared-links/{id}", h.handleUpdateSharedLink)
	mux.HandleFunc("DELETE /api/shared-links/{id}", h.handleDeleteSharedLink)
	mux.HandleFunc("PUT /api/shared-links/{id}/assets", h.handleAddSharedLinkAssets)
	mux.HandleFunc("DELETE /api/shared-links/{id}/assets", h.handleRemoveSharedLinkAssets)

	// ---- Observability ----
	// The health probes are unauthenticated and stay up during maintenance mode
	// (see maintenanceExempt); /metrics answers only to admins or, when the
	// operator enabled it, a direct local scrape (see handleMetrics).
	mux.HandleFunc("GET /health", h.handleHealth)
	mux.HandleFunc("GET /healthz", h.handleHealth)
	mux.HandleFunc("GET /metrics", h.handleMetrics)

	// ---- Root: embedded Web UI, or 404 JSON for unknown API paths ----
	mux.HandleFunc("/", h.handleRoot)
}

// ServeHTTP applies CORS, panic recovery, and dispatches to the mux.
// maintenanceExempt reports the paths that must keep working while maintenance is
// on: the health probes, the auth surface, and the admin routes that turn it off
// again. Everything else answers 503, which is the whole point of the mode.
//
// /api/server/ping and /api/server/version-check are on the list because they are
// what a load balancer, a phone or the app's own watchdog asks: answering 503
// there tells the upstream the server is down, so maintenance mode took the
// health check down with it and a proxy would stop routing to a process that was
// only meant to refuse requests. /health and /healthz are on the list for the
// same reason: they are the probe a tunnel or an uptime check asks directly.
func maintenanceExempt(path string) bool {
	return strings.HasPrefix(path, "/api/admin/") ||
		strings.HasPrefix(path, "/api/auth/") ||
		path == "/api/server/ping" ||
		path == "/api/server/version" ||
		path == "/api/server/version-check" ||
		path == "/api/server/features" ||
		path == "/api/server/config" ||
		path == "/health" ||
		path == "/healthz"
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Request accounting wraps every request, maintenance rejections included:
	// an in-flight gauge and one counter per status class, all atomic, with the
	// status recorder recycled through a pool so the hot path allocates nothing.
	// Only the /metrics scrape reads these counters.
	if obs := h.obsState(); obs != nil {
		obs.inFlight.Add(1)
		defer obs.inFlight.Add(-1)
		rec := acquireStatusRecorder(w)
		defer func() {
			obs.recordStatus(rec.status)
			releaseStatusRecorder(rec)
		}()
		w = rec
	}
	if r.Method != http.MethodOptions && h.maintenanceActive() && !maintenanceExempt(r.URL.Path) {
		w.Header().Set("Retry-After", "60")
		writeError(w, http.StatusServiceUnavailable, "Server is in maintenance mode")
		return
	}
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("api: panic on %s %s: %v\n%s", r.Method, r.URL.Path, rec, debug.Stack())
			writeError(w, http.StatusInternalServerError, "Internal server error")
		}
	}()

	// Credentialed CORS is allowlist-only. Reflecting any Origin together with
	// Allow-Credentials let a third-party page read authenticated responses
	// with the visitor's cookies, which matters the moment the server is
	// reachable from the public internet.
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin != "" {
		w.Header().Add("Vary", "Origin")
		if h.isAllowedOrigin(origin, r) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}
	} else {
		// No browser origin: a mobile app, CLI or curl. The wildcard carries no
		// credentials, so it cannot be abused the way a reflection can.
		w.Header().Set("Access-Control-Allow-Origin", "*")
	}
	w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, HEAD, OPTIONS")
	w.Header().Set("Access-Control-Allow-Headers",
		"Authorization, Content-Type, Accept, x-api-key, x-immich-checksum, "+
			"x-immich-share-key, x-immich-user-token, x-immich-session-token, "+
			"x-immich-device-type, x-immich-device-os, x-immich-app-version, x-immich-timezone")
	w.Header().Set("Access-Control-Expose-Headers", "Content-Length, Content-Type, Content-Range")
	w.Header().Set("Access-Control-Max-Age", "86400")

	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	if h.mux == nil {
		writeError(w, http.StatusNotFound, "Not found")
		return
	}
	gw := wrapGzip(w, r)
	if gw == nil {
		h.mux.ServeHTTP(w, r)
		return
	}
	// The compressor must be released on every path, and a panic must not leave
	// half a compressed response behind: close it, then let the recoverer above
	// answer on the original writer, which close() never touched.
	defer func() {
		if rec := recover(); rec != nil {
			gw.close()
			panic(rec)
		}
		gw.close()
	}()
	h.mux.ServeHTTP(gw, r)
}

// handleRoot serves the embedded Web UI for non-API paths and a JSON 404 for
// unknown /api/ paths so the mobile client never receives an HTML error page.
func (h *Handler) handleRoot(w http.ResponseWriter, r *http.Request) {
	if isAPIPath(r.URL.Path) {
		writeError(w, http.StatusNotFound, "Cannot "+r.Method+" "+r.URL.Path)
		return
	}
	if h.webUI != nil {
		h.webUI.ServeHTTP(w, r)
		return
	}
	writeError(w, http.StatusNotFound, "Not found")
}

// handleAssetSubresource dispatches the Immich asset sub-resources reached
// through the single GET /api/assets/{id}/{action...} pattern.
func (h *Handler) handleAssetSubresource(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	switch action {
	case "thumbnail":
		h.handleAssetThumbnail(w, r)
	case "original":
		h.handleAssetOriginal(w, r)
	case "video/playback":
		h.handleAssetVideoPlayback(w, r)
	case "metadata":
		h.handleGetAssetMetadata(w, r)
	case "ocr":
		h.handleAssetOcr(w, r)
	case "edits":
		h.handleGetAssetEdits(w, r)
	default:
		if strings.HasPrefix(action, "metadata/") {
			h.handleGetAssetMetadataByKey(w, r)
			return
		}
		writeError(w, http.StatusNotFound, "Cannot "+r.Method+" "+r.URL.Path)
	}
}

// handleAssetMetadataWrite dispatches the metadata write actions that share the
// asset wildcard pattern. Every other action under this prefix keeps answering
// 404, exactly as the read dispatcher does.
func (h *Handler) handleAssetMetadataWrite(w http.ResponseWriter, r *http.Request) {
	action := r.PathValue("action")
	switch {
	case action == "metadata" && r.Method == http.MethodPut:
		h.handleUpsertAssetMetadata(w, r)
	case strings.HasPrefix(action, "metadata/") && r.Method == http.MethodDelete:
		h.handleDeleteAssetMetadataByKey(w, r)
	case action == "edits" && r.Method == http.MethodPut:
		h.handleSetAssetEdits(w, r)
	case action == "edits" && r.Method == http.MethodDelete:
		h.handleDeleteAssetEdits(w, r)
	default:
		writeError(w, http.StatusNotFound, "Cannot "+r.Method+" "+r.URL.Path)
	}
}

func isAPIPath(path string) bool {
	return path == "/api" || strings.HasPrefix(path, "/api/")
}
