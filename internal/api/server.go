package api

import (
	"bytes"
	"fmt"
	"net/http"
	"runtime"
	"syscall"
	"time"

	"chaonius/piclite/internal/config"
)

// picliteStartedAt records process start for uptime reporting.
var picliteStartedAt = time.Now()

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
	writeJSON(w, http.StatusOK, map[string]any{
		"version":       fmt.Sprintf("v%d.%d.%d", ImmichMajor, ImmichMinor, ImmichPatch),
		"versionUrl":    fmt.Sprintf("https://github.com/immich-app/immich/releases/tag/v%d.%d.%d", ImmichMajor, ImmichMinor, ImmichPatch),
		"repository":    "immich-app/immich",
		"repositoryUrl": "https://github.com/immich-app/immich",
		"sourceRef":     fmt.Sprintf("v%d.%d.%d", ImmichMajor, ImmichMinor, ImmichPatch),
		"sourceCommit":  "",
		"sourceUrl":     "",
		"build":         "PicLite " + PicLiteVersion,
		"buildUrl":      "",
		"buildImage":    "",
		"buildImageUrl": "",
		"nodejs":        "go1.22.2",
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
	writeJSON(w, http.StatusOK, map[string]any{
		"isInitialized":    initialized,
		"isOnboarded":      true,
		"trashDays":        trashDays,
		"userDeleteDelay":  7,
		"externalDomain":   "",
		"oauthButtonText":  "",
		"loginPageMessage": "",
		"publicUsers":      false,
		"mapDarkStyleUrl":  "",
		"mapLightStyleUrl": "",
		"maintenanceMode":  false,
		"minFaces":         3,
	})
}

// handleServerFeatures advertises what the routes behind each flag implement.
// duplicateDetection is the SHA-1 upload check, not near-duplicate grouping:
// the mobile app reads it to decide whether to call
// POST /api/assets/bulk-upload-check before sending bytes, which is exactly
// what PicLite answers. With it false a re-backup uploads every file in full
// only for the server to discard the duplicate.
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
		"reverseGeocoding":    false,
		"importFaces":         false,
		"oauth":               false,
		"oauthAutoLaunch":     false,
		"sidecar":             false,
		"email":               false,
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
			"image/x-adobe-dng", "image/svg+xml",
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
	var total, used, available uint64
	var stat syscall.Statfs_t
	if err := syscall.Statfs(dir, &stat); err == nil {
		total = stat.Blocks * uint64(stat.Bsize)
		available = stat.Bavail * uint64(stat.Bsize)
		free := stat.Bfree * uint64(stat.Bsize)
		if free <= total {
			used = total - free
		}
	}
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
	writeJSON(w, http.StatusOK, map[string]any{"customCss": ""})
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
	if auth := h.requireAuth(w, r); auth == nil {
		return
	}
	trashDays := 30
	if h.cfg != nil && h.cfg.TrashDays > 0 {
		trashDays = h.cfg.TrashDays
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"backup": map[string]any{
			"database": map[string]any{"enabled": false, "cronExpression": "0 02:00 * * *"},
		},
		"ffmpeg": map[string]any{
			"crf":                 23,
			"threads":             0,
			"preset":              "ultrafast",
			"targetAudioCodec":    "aac",
			"targetVideoCodec":    "h264",
			"acceptedAudioCodecs": []string{"aac", "libopus", "mp3"},
			"acceptedVideoCodecs": []string{"h264", "hevc", "vp9"},
		},
		"job": map[string]any{
			"backgroundTask":      map[string]any{"concurrency": 2},
			"smartSearch":         map[string]any{"concurrency": 1},
			"faceDetection":       map[string]any{"concurrency": 1},
			"facialRecognition":   map[string]any{"concurrency": 1},
			"ocr":                 map[string]any{"concurrency": 1},
			"thumbnailGeneration": map[string]any{"concurrency": 1},
		},
		"logging": map[string]any{"enabled": false, "level": "log"},
		"machineLearning": map[string]any{
			// PicLite has no in-process ML: the fleet's workers do the inference
			// and talk to the job queue, so the server advertises the capability
			// with an empty url (there is nothing to reach here).
			"enabled": true,
			"url":     "",
			"facialRecognition": map[string]any{
				"enabled": true, "modelName": "arcface-w600k-r50", "minScore": 0.5, "maxDistance": 0.6, "minFaces": 3,
			},
			"smartSearch": map[string]any{"enabled": true, "modelName": "clip-vit-b32"},
		},
		"map":             map[string]any{"enabled": true, "darkStyle": "", "lightStyle": ""},
		"newVersionCheck": map[string]any{"enabled": false},
		"nightlyTasks": map[string]any{
			"databaseCleanup": false, "generateThumbnails": false, "missingThumbnailGeneration": false,
			"startTime": "0 0 * * *", "syncQuotaUsage": false,
		},
		"oauth": map[string]any{
			"enabled": false, "autoLaunch": false, "autoRegister": false, "buttonText": "",
			"clientId": "", "clientSecret": "", "defaultStorageQuota": 0, "issuerUrl": "",
			"mobileOverrideEnabled": false, "mobileRedirectUri": "", "scope": "openid email profile",
			"signingAlgorithm": "RS256", "storageLabelClaim": "preferred_username",
			"storageQuotaClaim": "immich_quota",
		},
		"passwordLogin":    map[string]any{"enabled": true},
		"reverseGeocoding": map[string]any{"enabled": false},
		"server": map[string]any{
			"externalDomain": "", "loginPageMessage": "", "publicUsers": false,
		},
		"storageTemplate": map[string]any{"enabled": false, "hashVerificationEnabled": true, "template": ""},
		"theme":           map[string]any{"customCss": ""},
		"trash":           map[string]any{"days": trashDays, "enabled": true},
		"user":            map[string]any{"deleteDelay": 7},
	})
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

// ---- PicLite admin endpoints ----

func (h *Handler) handlePicLiteStats(w http.ResponseWriter, r *http.Request) {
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
		"version":       PicLiteVersion,
		"immichVersion": fmt.Sprintf("%d.%d.%d", ImmichMajor, ImmichMinor, ImmichPatch),
		"startedAt":     isoTime(picliteStartedAt),
		"uptimeSeconds": int64(time.Since(picliteStartedAt).Seconds()),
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

func (h *Handler) handlePicLiteScanStatus(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAuth(w, r); auth == nil {
		return
	}
	if h.scan == nil {
		writeJSON(w, http.StatusOK, map[string]any{"running": false})
		return
	}
	writeJSON(w, http.StatusOK, h.scan.Status())
}

func (h *Handler) handlePicLiteScanTrigger(w http.ResponseWriter, r *http.Request) {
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

func (h *Handler) handlePicLiteBackup(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAuth(w, r); auth == nil {
		return
	}
	if h.dav == nil {
		writeError(w, http.StatusServiceUnavailable, "WebDAV storage is not configured")
		return
	}
	snapshot, err := h.st.SnapshotGzipBytes()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not snapshot database")
		return
	}
	path := config.DefaultBackupPath
	if h.cfg != nil && h.cfg.BackupNASPath != "" {
		path = h.cfg.BackupNASPath
	}
	if err := h.dav.PutStream(r.Context(), path, bytes.NewReader(snapshot), int64(len(snapshot)), "application/gzip"); err != nil {
		writeError(w, http.StatusBadGateway, "Backup upload failed: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"successful": true,
		"path":       path,
		"bytes":      len(snapshot),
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
