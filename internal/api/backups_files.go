package api

import (
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/andreisugu/stainich/internal/store"
)

// The two read-mostly surfaces that only need files this server already has:
// the nightly backups and an asset's files on storage.

// backupDir is <data_dir>/backups: the directory the backup timer writes to.
// backup_nas_path is deliberately not used here -- it names the offsite copy on
// the NAS, not the local dumps, and following it made the API list a directory
// that never holds the nightly file.
func (h *Handler) backupDir() string {
	base := "."
	if h.cfg != nil && strings.TrimSpace(h.cfg.DataDir) != "" {
		base = h.cfg.DataDir
	}
	return filepath.Join(base, "backups")
}

// w5BackupName rejects anything that is not a plain file name: the name arrives
// from the URL or a request body and must never walk out of the backup directory.
func w5BackupName(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	name := filepath.Base(raw)
	if name == "" || name == "." || name == ".." || name != raw {
		return "", false
	}
	if strings.ContainsAny(name, `/\`) {
		return "", false
	}
	return name, true
}

func (h *Handler) handleListDatabaseBackups(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	out := make([]map[string]any, 0, 8)
	entries, err := os.ReadDir(h.backupDir())
	if err != nil {
		// No backup directory yet is a normal state, not a failure.
		writeJSON(w, http.StatusOK, out)
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".gz") && !strings.HasSuffix(name, ".sqlite") {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		out = append(out, map[string]any{
			"filename":  name,
			"filesize":  info.Size(),
			"createdAt": isoTime(info.ModTime()),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i]["createdAt"].(string) > out[j]["createdAt"].(string)
	})
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleDeleteDatabaseBackups(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	var req struct {
		Backups []string `json:"backups"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(req.Backups) == 0 {
		writeError(w, http.StatusBadRequest, "backups is required")
		return
	}
	dir := h.backupDir()
	deleted := make([]string, 0, len(req.Backups))
	for _, raw := range req.Backups {
		name, ok := w5BackupName(raw)
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid backup name")
			return
		}
		err := os.Remove(filepath.Join(dir, name))
		if err != nil && !os.IsNotExist(err) {
			writeError(w, http.StatusInternalServerError, "could not delete backup")
			return
		}
		if err == nil {
			deleted = append(deleted, name)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": deleted})
}

func (h *Handler) handleDownloadDatabaseBackup(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	name, ok := w5BackupName(r.PathValue("filename"))
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid backup name")
		return
	}
	path := filepath.Join(h.backupDir(), name)
	if info, err := os.Stat(path); err != nil || info.IsDir() {
		writeError(w, http.StatusNotFound, "backup not found")
		return
	}
	w.Header().Set("Content-Type", "application/gzip")
	http.ServeFile(w, r, path)
}

// ---- asset files ----

// w5AssetFiles lists the files an asset has on storage. Only the original and,
// when the asset was edited, the edited copy exist in this deployment.
func (h *Handler) w5AssetFiles(asset *store.Asset, wantType string, wantEdited *bool) []map[string]any {
	entries := make([]map[string]any, 0, 2)
	add := func(id, kind string, edited bool) {
		if wantType != "" && !strings.EqualFold(wantType, kind) {
			return
		}
		if wantEdited != nil && *wantEdited != edited {
			return
		}
		entries = append(entries, map[string]any{
			"id":            id,
			"path":          asset.OriginalPath,
			"type":          kind,
			"isEdited":      edited,
			"isProgressive": false,
			"isTransparent": strings.Contains(strings.ToLower(asset.OriginalMimeType), "png"),
			"createdAt":     isoTime(asset.CreatedAt),
			"updatedAt":     isoTime(asset.UpdatedAt),
		})
	}
	add(asset.ID, "original", false)
	if asset.IsEdited {
		add(asset.ID+"-edited", "edited", true)
	}
	return entries
}

func (h *Handler) handleListAssetFiles(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	query := r.URL.Query()
	assetID := strings.TrimSpace(query.Get("assetId"))
	if assetID == "" {
		writeError(w, http.StatusBadRequest, "assetId is required")
		return
	}
	asset, err := h.st.GetAsset(assetID)
	if err != nil || asset.OwnerID != auth.User.ID {
		writeError(w, http.StatusNotFound, "asset not found")
		return
	}
	var wantEdited *bool
	if raw := strings.TrimSpace(query.Get("isEdited")); raw != "" {
		value := raw == "true" || raw == "1"
		wantEdited = &value
	}
	writeJSON(w, http.StatusOK, h.w5AssetFiles(asset, query.Get("type"), wantEdited))
}

// w5ResolveAssetFile turns a file id back into the asset it belongs to.
func (h *Handler) w5ResolveAssetFile(id string) (*store.Asset, error) {
	assetID := strings.TrimSuffix(id, "-edited")
	return h.st.GetAsset(assetID)
}

func (h *Handler) handleGetAssetFile(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	asset, err := h.w5ResolveAssetFile(r.PathValue("id"))
	if err != nil || asset.OwnerID != auth.User.ID {
		writeError(w, http.StatusNotFound, "asset file not found")
		return
	}
	entries := h.w5AssetFiles(asset, "", nil)
	for _, entry := range entries {
		if entry["id"] == r.PathValue("id") {
			writeJSON(w, http.StatusOK, entry)
			return
		}
	}
	writeError(w, http.StatusNotFound, "asset file not found")
}

func (h *Handler) handleDownloadAssetFile(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	asset, err := h.w5ResolveAssetFile(r.PathValue("id"))
	if err != nil || asset.OwnerID != auth.User.ID {
		writeError(w, http.StatusNotFound, "asset file not found")
		return
	}
	// The edited copy shares the original path in this deployment, so both
	// resolve to the same stored object.
	h.w5ServeStream(w, r, asset.OriginalPath, asset.OriginalMimeType)
}

// handleDeleteAssetFile removes an asset's file from storage. It refuses unless
// the asset is already in the trash: this endpoint exists to reclaim space for
// pictures the user discarded, not to delete originals behind their back.
func (h *Handler) handleDeleteAssetFile(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := r.PathValue("id")
	asset, err := h.w5ResolveAssetFile(id)
	if err != nil || asset.OwnerID != auth.User.ID {
		writeError(w, http.StatusNotFound, "asset file not found")
		return
	}
	if asset.DeletedAt == nil {
		writeError(w, http.StatusConflict, "only an asset in the trash can have its file deleted")
		return
	}
	if h.dav == nil {
		writeError(w, http.StatusInternalServerError, "storage is not configured")
		return
	}
	if err := h.dav.DeleteFile(r.Context(), asset.OriginalPath); err != nil {
		// A file that is already gone is the state the caller wanted.
		if !isStorageNotFound(err) {
			writeError(w, http.StatusInternalServerError, "could not delete the file")
			return
		}
	}
	if err := h.st.MarkAssetOffline(asset.ID); err != nil {
		writeError(w, http.StatusInternalServerError, "could not record the deletion")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// isStorageNotFound reports whether a delete failed because the object was
// already absent.
func isStorageNotFound(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "404") || strings.Contains(message, "not found")
}
