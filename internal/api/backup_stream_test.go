package api

// The backup endpoint used to build the whole gzipped snapshot in memory, which
// cost this 1 GiB host about 900 MiB of RSS. These tests pin the replacement: the
// upload is a real gzipped SQLite database streamed from a temp file, the size in
// the answer is the size that was uploaded, and the temp file does not outlive
// the request.

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sqliteMagic = "SQLite format 3\x00"

func TestStainichBackupStreamsGzippedSnapshot(t *testing.T) {
	fx := newHardeningServer(t)

	resp, body := w5Do(t, http.MethodPost, fx.srv.URL+"/api/stainich/backup", fx.token, nil, nil)
	w5RequireStatus(t, "backup", resp, http.StatusOK)
	answer := w5DecodeMap(t, body)
	if answer["successful"] != true {
		t.Fatalf("backup answer = %#v, want successful", answer)
	}
	if got := w5StringField(t, answer, "path"); got != "backups/stainich.db.gz" {
		t.Fatalf("backup path = %q, want the default", got)
	}
	uploaded, ok := fx.mock.file("/backups/stainich.db.gz")
	if !ok {
		t.Fatalf("the backup never reached WebDAV: %v", fx.mock.w5Calls())
	}
	if size, _ := answer["bytes"].(float64); int64(size) != int64(len(uploaded)) {
		t.Fatalf("answer bytes = %v, want the %d bytes uploaded", answer["bytes"], len(uploaded))
	}
	if contentType := fx.mock.types["/backups/stainich.db.gz"]; contentType != "application/gzip" {
		t.Fatalf("upload content type = %q, want application/gzip", contentType)
	}

	// The payload has to be a real database, not an empty gzip member: a backup
	// nobody can restore is worse than no backup.
	zr, err := gzip.NewReader(bytes.NewReader(uploaded))
	if err != nil {
		t.Fatalf("uploaded backup is not gzip: %v", err)
	}
	head := make([]byte, len(sqliteMagic))
	if _, err := io.ReadFull(zr, head); err != nil {
		t.Fatalf("read decompressed head: %v", err)
	}
	if string(head) != sqliteMagic {
		t.Fatalf("decompressed backup starts with %q, want a SQLite database", head)
	}

	// The spool file is removed after the upload, so repeated backups cannot
	// fill the data directory.
	entries, err := os.ReadDir(fx.cfg.DataDir)
	if err != nil {
		t.Fatalf("read data dir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".stainich-backup-") {
			t.Fatalf("backup left %s behind", filepath.Join(fx.cfg.DataDir, entry.Name()))
		}
	}
}
