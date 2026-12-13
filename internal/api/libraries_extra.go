package api

import (
	"errors"
	"math"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/andreisugu/stainich/internal/store"
)

// Library records and the handful of state endpoints that only need to answer.
// Nothing here starts a scan or a worker: the periodic scanner owns importing.

func (h *Handler) w5LibraryDTO(lib *store.Library) map[string]any {
	total, _, _, _, _ := h.st.CountLibraryAssets(lib.ID)
	return map[string]any{
		"id":                lib.ID,
		"ownerId":           lib.OwnerID,
		"name":              lib.Name,
		"importPaths":       lib.ImportPaths,
		"exclusionPatterns": lib.ExclusionPatterns,
		"assetCount":        total,
		"createdAt":         isoTime(lib.CreatedAt),
		"updatedAt":         isoTime(lib.UpdatedAt),
		"refreshedAt":       isoTimePtr(lib.RefreshedAt),
	}
}

func (h *Handler) handleCreateLibrary(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		Name              string   `json:"name"`
		OwnerID           string   `json:"ownerId"`
		ImportPaths       []string `json:"importPaths"`
		ExclusionPatterns []string `json:"exclusionPatterns"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(req.ImportPaths) == 0 {
		writeError(w, http.StatusBadRequest, "at least one import path is required")
		return
	}
	owner := strings.TrimSpace(req.OwnerID)
	if owner == "" {
		owner = auth.User.ID
	}
	if owner != auth.User.ID && !auth.User.IsAdmin {
		writeError(w, http.StatusForbidden, "cannot create a library for another user")
		return
	}
	lib := &store.Library{
		OwnerID:           owner,
		Name:              strings.TrimSpace(req.Name),
		ImportPaths:       req.ImportPaths,
		ExclusionPatterns: req.ExclusionPatterns,
	}
	if err := h.st.CreateLibrary(lib); err != nil {
		writeError(w, http.StatusInternalServerError, "could not create library")
		return
	}
	writeJSON(w, http.StatusCreated, h.w5LibraryDTO(lib))
}

func (h *Handler) handleGetLibrary(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	lib, err := h.st.GetLibrary(auth.User.ID, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "library not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not read library")
		}
		return
	}
	writeJSON(w, http.StatusOK, h.w5LibraryDTO(lib))
}

func (h *Handler) handleUpdateLibrary(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		Name              *string   `json:"name"`
		ImportPaths       *[]string `json:"importPaths"`
		ExclusionPatterns *[]string `json:"exclusionPatterns"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	lib, err := h.st.UpdateLibrary(auth.User.ID, r.PathValue("id"), req.Name, req.ImportPaths, req.ExclusionPatterns)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "library not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not update library")
		}
		return
	}
	writeJSON(w, http.StatusOK, h.w5LibraryDTO(lib))
}

func (h *Handler) handleDeleteLibrary(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	if err := h.st.DeleteLibrary(auth.User.ID, r.PathValue("id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "library not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not delete library")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleScanLibrary records that a scan was asked for. The import itself belongs
// to the periodic scanner, so this marks the library and answers 204 rather than
// pretending a filesystem walk happened.
func (h *Handler) handleScanLibrary(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	if err := h.st.TouchLibraryScan(auth.User.ID, r.PathValue("id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "library not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not record the scan")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleLibraryStatistics(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	lib, err := h.st.GetLibrary(auth.User.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "library not found")
		return
	}
	total, photos, videos, usage, err := h.st.CountLibraryAssets(lib.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read library statistics")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"total": total, "photos": photos, "videos": videos, "usage": usage,
	})
}

// handleValidateLibrary reports the import paths that could not be imported. An
// absolute path is all this server can check without walking storage.
func (h *Handler) handleValidateLibrary(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	if _, err := h.st.GetLibrary(auth.User.ID, r.PathValue("id")); err != nil {
		writeError(w, http.StatusNotFound, "library not found")
		return
	}
	var req struct {
		ImportPaths []string `json:"importPaths"`
	}
	_ = readJSON(r, &req)
	invalid := make([]string, 0, len(req.ImportPaths))
	for _, path := range req.ImportPaths {
		if !strings.HasPrefix(strings.TrimSpace(path), "/") {
			invalid = append(invalid, path)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"importPaths": invalid})
}

// ---- state endpoints ----

// handleReverseGeocodingState reports the geodata file the server is answering
// lookups from: the app shows the imported file name and its build time on the
// admin page. With no index loaded both stay empty, which is the same shape the
// client decodes for a server that has never imported a dataset.
func (h *Handler) handleReverseGeocodingState(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireUser(w, r); auth == nil {
		return
	}
	fileName, lastUpdate := "", ""
	if h.geo != nil {
		fileName = filepath.Base(h.geo.Path())
		lastUpdate = h.geo.BuiltAt()
	}
	writeJSON(w, http.StatusOK, map[string]any{"lastImportFileName": fileName, "lastUpdate": lastUpdate})
}

func (h *Handler) handleVersionCheckState(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireUser(w, r); auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"checkedAt": nil, "releaseVersion": nil})
}

// handleReverseGeocode answers the map's "which city is this point in?" lookup
// from the offline index.
//
// The response is Immich's MapReverseGeocodeResponseDto array: one entry for a
// hit and an empty array for open water, because the app renders no label for
// an empty list but would render "null" for a null entry. Without an index the
// route refuses instead of inventing an answer, so a client can tell "not
// configured" from "nothing nearby".
func (h *Handler) handleReverseGeocode(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireUser(w, r); auth == nil {
		return
	}
	if h.geo == nil {
		writeError(w, http.StatusBadRequest, "Reverse geocoding is not configured on this server")
		return
	}
	lat, err := geoQueryCoord(r, "lat", 90)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	lon, err := geoQueryCoord(r, "lon", 180)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	out := []map[string]any{}
	if place, ok := h.geo.ReverseGeocode(lat, lon); ok {
		out = append(out, map[string]any{
			"city":    strOrNil(place.City),
			"state":   strOrNil(place.State),
			"country": strOrNil(place.Country),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// geoQueryCoord parses one coordinate query parameter and rejects what a
// missing GPS fix or a bad filter produces: absent, unparseable, NaN, infinite,
// or outside the sphere.
func geoQueryCoord(r *http.Request, name string, limit float64) (float64, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return 0, errors.New(name + " is required")
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < -limit || value > limit {
		return 0, errors.New(name + " must be a number between -" +
			strconv.FormatFloat(limit, 'f', 0, 64) + " and " + strconv.FormatFloat(limit, 'f', 0, 64))
	}
	return value, nil
}

func (h *Handler) handleAdminRestoreUser(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	if err := h.st.RestoreUser(r.PathValue("id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "user not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not restore user")
		}
		return
	}
	user, err := h.st.GetUserByID(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read user")
		return
	}
	// Restoring clears deleted_at, which the cached caller carries.
	h.authCache.clear()
	writeJSON(w, http.StatusOK, userAdminToDTO(user, h.userUsageBytes(user.ID)))
}

func (h *Handler) handleAdminDetectInstall(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"storage": "webdav"})
}

// The remaining admin answers are refusals: maintenance login is not used by this
// server and notification templates are not configurable. The config writer below
// is the exception, and only for the allowlisted runtime subset.
func (h *Handler) handleAdminMaintenanceLogin(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	writeError(w, http.StatusBadRequest, "Maintenance login is not used by this server")
}

// handleAdminPutConfig writes the same allowlisted runtime subset as
// PUT /api/system-config. The Immich admin UI submits the full SystemConfigDto
// either way, so both spellings land on one handler rather than two policies.
func (h *Handler) handleAdminPutConfig(w http.ResponseWriter, r *http.Request) {
	h.handlePutRuntimeConfig(w, r)
}

func (h *Handler) handleAdminNotificationTemplate(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	writeError(w, http.StatusBadRequest, "Notification templates are not configurable")
}
