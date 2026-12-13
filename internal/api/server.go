package api

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"time"

	"github.com/andreisugu/stainich/internal/config"
)

// stainichStartedAt records process start for uptime reporting.
var stainichStartedAt = time.Now()

// ---- Server endpoints ----

// handleWellKnownImmich advertises the API base path to Immich clients. The
// mobile app probes it before login; a 404 leaves the app using the bare
// origin, so /server/version and every other call miss the /api prefix.
func (h *Handler) handleWellKnownImmich(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"api": map[string]string{"endpoint": "/api"},
	})
}

func (h *Handler) handleServerPing(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"res": "pong"})
}

func serverVersionDTO() map[string]any {
	return map[string]any{
		"major":        ImmichMajor,
		"minor":        ImmichMinor,
		"patch":        ImmichPatch,
		"prerelease":   nil,
		"featureLevel": ImmichFeatureLevel,
	}
}

func (h *Handler) handleServerVersion(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, serverVersionDTO())
}

func (h *Handler) handleServerAbout(w http.ResponseWriter, r *http.Request) {
	// Immich reports its Node build here. This server has none, so the field
	// carries the Go runtime it was actually built with rather than a hardcoded
	// version that drifted from the toolchain.
	goRuntime := runtime.Version()
	writeJSON(w, http.StatusOK, map[string]any{
		"version":       fmt.Sprintf("v%d.%d.%d", ImmichMajor, ImmichMinor, ImmichPatch),
		"versionUrl":    fmt.Sprintf("https://github.com/immich-app/immich/releases/tag/v%d.%d.%d", ImmichMajor, ImmichMinor, ImmichPatch),
		"repository":    "immich-app/immich",
		"repositoryUrl": "https://github.com/immich-app/immich",
		"sourceRef":     fmt.Sprintf("v%d.%d.%d", ImmichMajor, ImmichMinor, ImmichPatch),
		"sourceCommit":  "",
		"sourceUrl":     "",
		"build":         "Stainich " + StainichVersion,
		"buildUrl":      "",
		"buildImage":    "",
		"buildImageUrl": "",
		"nodejs":        goRuntime,
		"ffmpeg":        "",
		"imagemagick":   "",
		"libvips":       "",
		"exiftool":      "",
		"licensed":      true,
	})
}

func (h *Handler) handleServerConfig(w http.ResponseWriter, r *http.Request) {
	initialized := false
	if count, err := h.st.CountUsers(); err == nil {
		initialized = count > 0
	}
	trashDays := 30
	if h.cfg != nil && h.cfg.TrashDays > 0 {
		trashDays = h.cfg.TrashDays
	}
	// The label is empty unless a provider is configured: the app renders the
	// button only when the text is there, so an unconfigured server shows no
	// sign-in option it cannot honour.
	oauthButtonText := ""
	if h.oidc != nil && h.cfg != nil {
		oauthButtonText = h.cfg.OAuthButtonText()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"isInitialized":    initialized,
		"isOnboarded":      true,
		"trashDays":        h.runtimeTrashDays(trashDays),
		"userDeleteDelay":  7,
		"externalDomain":   "",
		"oauthButtonText":  oauthButtonText,
		"loginPageMessage": h.runtimeLoginPageMessage(""),
		"publicUsers":      h.runtimePublicUsers(false),
		"mapDarkStyleUrl":  "",
		"mapLightStyleUrl": "",
		"maintenanceMode":  false,
		"minFaces":         h.runtimeMinFaces(defaultMinFaces),
	})
}

// handleServerFeatures advertises what the routes behind each flag implement.
// duplicateDetection is the SHA-1 upload check, not near-duplicate grouping:
// the mobile app reads it to decide whether to call
// POST /api/assets/bulk-upload-check before sending bytes, which is exactly
// what Stainich answers. With it false a re-backup uploads every file in full
// only for the server to discard the duplicate.
//
// reverseGeocoding follows the geodata index rather than a constant: the app
// shows place names on the map only when this is true, and it is true only when
// a geodata.db was loaded, so a deployment without one never promises names it
// cannot resolve.
func (h *Handler) handleServerFeatures(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"passwordLogin":       true,
		"trash":               true,
		"map":                 true,
		"search":              true,
		"backups":             true,
		"facialRecognition":   true,
		"smartSearch":         true,
		"duplicateDetection":  true,
		"configFile":          false,
		"reverseGeocoding":    h.geo != nil,
		"importFaces":         false,
		"oauth":               h.oidc != nil,
		"oauthAutoLaunch":     h.oidc != nil && h.cfg != nil && h.cfg.OAuth.AutoLaunch,
		"sidecar":             true,
		"email":               h.mailer != nil && h.mailer.Enabled(),
		"ocr":                 true,
		"realtimeTranscoding": false,
	})
}

func (h *Handler) handleServerMediaTypes(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"video": []string{
			"video/mp4", "video/quicktime", "video/x-msvideo", "video/x-matroska",
			"video/webm", "video/3gpp", "video/x-m4v", "video/mpeg", "video/ogg",
			"video/x-flv", "video/x-ms-wmv",
		},
		"image": []string{
			"image/jpeg", "image/png", "image/webp", "image/gif", "image/bmp",
			"image/tiff", "image/heic", "image/heif", "image/avif", "image/jxl",
			"image/x-adobe-dng", "image/x-canon-cr2", "image/x-canon-cr3",
			"image/x-nikon-nef", "image/x-sony-arw", "image/x-panasonic-rw2",
			"image/x-olympus-orf", "image/x-fuji-raf", "image/x-pentax-pef",
			"image/x-samsung-srw", "image/svg+xml",
		},
		"sidecar": []string{".xmp"},
	})
}

func (h *Handler) handleServerStorage(w http.ResponseWriter, r *http.Request) {
	auth := h.requireAuth(w, r)
	if auth == nil {
		return
	}
	dir := "/"
	if h.cfg != nil && h.cfg.DataDir != "" {
		dir = h.cfg.DataDir
	}
	total, used, available := diskUsage(dir)
	percent := 0.0
	if total > 0 {
		percent = float64(used) / float64(total) * 100
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"diskSize":            formatDiskSize(total),
		"diskUse":             formatDiskSize(used),
		"diskAvailable":       formatDiskSize(available),
		"diskSizeRaw":         int64(total),
		"diskUseRaw":          int64(used),
		"diskAvailableRaw":    int64(available),
		"diskUsagePercentage": percent,
	})
}

func (h *Handler) handleServerStatistics(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAuth(w, r); auth == nil {
		return
	}
	stats, err := h.st.GetStats("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not read statistics")
		return
	}
	users, err := h.st.ListUsers()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not read users")
		return
	}
	usageByUser := make([]map[string]any, 0, len(users))
	for i := range users {
		u := &users[i]
		photos, videos, photoBytes, videoBytes, err := h.st.GetUserUsage(u.ID)
		if err != nil {
			continue
		}
		usageByUser = append(usageByUser, map[string]any{
			"userId":           u.ID,
			"userName":         u.Name,
			"photos":           photos,
			"videos":           videos,
			"usage":            photoBytes + videoBytes,
			"usagePhotos":      photoBytes,
			"usageVideos":      videoBytes,
			"quotaSizeInBytes": u.QuotaSizeInBytes,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"photos":      stats.Photos,
		"videos":      stats.Videos,
		"usage":       stats.UsageBytes,
		"usagePhotos": stats.PhotoBytes,
		"usageVideos": stats.VideoBytes,
		"usageByUser": usageByUser,
	})
}

func (h *Handler) handleServerTheme(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"customCss": h.runtimeCustomCSS()})
}

func (h *Handler) handleServerVersionHistory(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, []any{})
}

func (h *Handler) handleServerVersionCheck(w http.ResponseWriter, r *http.Request) {
	version := serverVersionDTO()
	writeJSON(w, http.StatusOK, map[string]any{
		"isAvailable":    false,
		"checkedAt":      isoTime(time.Now().UTC()),
		"serverVersion":  version,
		"releaseVersion": version,
		"type":           nil,
	})
}

func (h *Handler) handleServerAPKLinks(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"arm64v8a":   "",
		"armeabiv7a": "",
		"universal":  "",
		"x86_64":     "",
	})
}

// handleSystemConfig returns the admin SystemConfigDto with frugal defaults.
func (h *Handler) handleSystemConfig(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, h.w5AdminConfig())
}

func (h *Handler) handleGetAdminOnboarding(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAuth(w, r); auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"isOnboarded": true})
}

func (h *Handler) handleSetAdminOnboarding(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAuth(w, r); auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"isOnboarded": true})
}

// ---- Stainich admin endpoints ----

func (h *Handler) handleStainichStats(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAuth(w, r); auth == nil {
		return
	}
	stats, err := h.st.GetStats("")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not read statistics")
		return
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	writeJSON(w, http.StatusOK, map[string]any{
		"version":       StainichVersion,
		"immichVersion": fmt.Sprintf("%d.%d.%d", ImmichMajor, ImmichMinor, ImmichPatch),
		"startedAt":     isoTime(stainichStartedAt),
		"uptimeSeconds": int64(time.Since(stainichStartedAt).Seconds()),
		"database": map[string]any{
			"photos":     stats.Photos,
			"videos":     stats.Videos,
			"albums":     stats.Albums,
			"people":     stats.People,
			"users":      stats.Users,
			"usageBytes": stats.UsageBytes,
			"photoBytes": stats.PhotoBytes,
			"videoBytes": stats.VideoBytes,
		},
		"go": map[string]any{
			"heapAllocBytes": ms.HeapAlloc,
			"heapInuseBytes": ms.HeapInuse,
			"heapSysBytes":   ms.HeapSys,
			"sysBytes":       ms.Sys,
			"numGC":          ms.NumGC,
			"goroutines":     runtime.NumGoroutine(),
		},
	})
}

func (h *Handler) handleStainichScanStatus(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAuth(w, r); auth == nil {
		return
	}
	if h.scan == nil {
		writeJSON(w, http.StatusOK, map[string]any{"running": false})
		return
	}
	writeJSON(w, http.StatusOK, h.scan.Status())
}

func (h *Handler) handleStainichScanTrigger(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAuth(w, r); auth == nil {
		return
	}
	if h.scan == nil {
		writeError(w, http.StatusServiceUnavailable, "Scanner is not configured")
		return
	}
	force := r.URL.Query().Get("force") == "true" || r.URL.Query().Get("force") == "1"
	var body struct {
		Force bool `json:"force"`
	}
	if err := readJSON(r, &body); err == nil && body.Force {
		force = true
	}
	started := h.scan.TriggerAsync(force)
	writeJSON(w, http.StatusOK, map[string]any{"started": started, "force": force})
}

// handleStainichBackup snapshots the database to WebDAV. The gzip stream goes
// through a temp file rather than a buffer: the library is hundreds of
// megabytes, and holding even the compressed copy cost this 1 GiB host around
// 900 MiB of RSS before the kernel killed it. The file is also what gives the
// upload its Content-Length, so the PUT is sized instead of chunked.
func (h *Handler) handleStainichBackup(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAuth(w, r); auth == nil {
		return
	}
	if h.dav == nil {
		writeError(w, http.StatusServiceUnavailable, "WebDAV storage is not configured")
		return
	}
	dir := os.TempDir()
	if h.cfg != nil && h.cfg.DataDir != "" {
		dir = h.cfg.DataDir
	}
	tmp, err := os.CreateTemp(dir, ".stainich-backup-*.db.gz")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not create backup file")
		return
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := h.st.SnapshotGzipTo(tmp); err != nil {
		tmp.Close()
		writeError(w, http.StatusInternalServerError, "Could not snapshot database")
		return
	}
	info, err := tmp.Stat()
	if err != nil {
		tmp.Close()
		writeError(w, http.StatusInternalServerError, "Could not stat backup file")
		return
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		tmp.Close()
		writeError(w, http.StatusInternalServerError, "Could not rewind backup file")
		return
	}
	path := config.DefaultBackupPath
	if h.cfg != nil && h.cfg.BackupNASPath != "" {
		path = h.cfg.BackupNASPath
	}
	err = h.dav.PutStream(r.Context(), path, tmp, info.Size(), "application/gzip")
	tmp.Close()
	if err != nil {
		writeError(w, http.StatusBadGateway, "Backup upload failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"successful": true,
		"path":       path,
		"bytes":      info.Size(),
	})
}

func formatDiskSize(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KiB", "MiB", "GiB", "TiB", "PiB"}
	value := float64(n)
	i := -1
	for value >= unit && i < len(units)-1 {
		value /= unit
		i++
	}
	return fmt.Sprintf("%.1f %s", value, units[i])
}
