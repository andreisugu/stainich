package api

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// One destructive door at a time. This is the backup upload: it writes a file
// into the backup directory so a restore has something to choose. Restore itself
// and deleting an asset's file are still unbuilt.

// w5MaxBackupUpload bounds a single upload. The largest real dump here is about
// 128 MiB compressed; 2 GiB leaves room for a bigger library without letting a
// request fill the disk.
const w5MaxBackupUpload = 2 << 30

// handleUploadDatabaseBackup streams a multipart file straight to disk. Nothing is
// buffered in memory: a 128 MiB dump must not become 128 MiB of heap on a box
// capped at 192 MiB.
func (h *Handler) handleUploadDatabaseBackup(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, w5MaxBackupUpload)
	reader, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "expected a multipart upload")
		return
	}
	dir := h.backupDir()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		writeError(w, http.StatusInternalServerError, "could not prepare the backup directory")
		return
	}

	written := ""
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			writeError(w, http.StatusBadRequest, "could not read the upload")
			return
		}
		// The file part is the one with a filename; other fields are ignored.
		name := part.FileName()
		if name == "" {
			_ = part.Close()
			continue
		}
		safe, ok := w5BackupName(name)
		if !ok {
			_ = part.Close()
			writeError(w, http.StatusBadRequest, "invalid backup name")
			return
		}
		if !strings.HasSuffix(safe, ".gz") && !strings.HasSuffix(safe, ".sqlite") {
			_ = part.Close()
			writeError(w, http.StatusBadRequest, "a backup must be a .gz or .sqlite file")
			return
		}
		target := filepath.Join(dir, safe)
		// Never overwrite: a second upload with the same name is a mistake the
		// caller should see, not a silent replacement of the only good dump.
		file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
		if err != nil {
			_ = part.Close()
			if os.IsExist(err) {
				writeError(w, http.StatusConflict, "a backup with that name already exists")
			} else {
				writeError(w, http.StatusInternalServerError, "could not create the backup file")
			}
			return
		}
		_, copyErr := io.Copy(file, part)
		syncErr := file.Sync()
		closeErr := file.Close()
		_ = part.Close()
		if copyErr != nil || syncErr != nil || closeErr != nil {
			// A partial file is worse than none: remove what was written.
			_ = os.Remove(target)
			writeError(w, http.StatusInternalServerError, "could not store the backup")
			return
		}
		written = safe
		break
	}
	if written == "" {
		writeError(w, http.StatusBadRequest, "no file part in the upload")
		return
	}
	info, err := os.Stat(filepath.Join(dir, written))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read back the backup")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"filename":  written,
		"filesize":  info.Size(),
		"createdAt": isoTime(info.ModTime()),
	})
}
