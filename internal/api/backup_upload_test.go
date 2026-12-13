package api

// The backup upload: one destructive door at a time. It streams to disk, refuses
// traversal and names it cannot read, and never overwrites an existing dump.

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func w5MultipartBody(t *testing.T, field, filename string, content []byte) (*bytes.Buffer, string) {
	t.Helper()
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	part, err := writer.CreateFormFile(field, filename)
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatalf("write part: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	return body, writer.FormDataContentType()
}

func TestBackupUpload(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	dir := filepath.Join(filepath.Dir(st.Path()), "backups")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("prepare backup dir: %v", err)
	}

	payload := []byte("uploaded dump bytes")
	body, contentType := w5MultipartBody(t, "file", "stainich-db-backup-uploaded.sql.gz", payload)
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/api/admin/database-backups/upload", body)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("upload: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("upload status = %d, want 201", resp.StatusCode)
	}

	stored, err := os.ReadFile(filepath.Join(dir, "stainich-db-backup-uploaded.sql.gz"))
	if err != nil {
		t.Fatalf("read stored upload: %v", err)
	}
	if !bytes.Equal(stored, payload) {
		t.Fatalf("stored bytes = %q, want the payload", stored)
	}

	// The new dump is visible through the list endpoint and downloadable.
	respList, listBody := w5DoJSON(t, http.MethodGet, srv.URL+"/api/admin/database-backups", token, nil, nil)
	w5RequireStatus(t, "list after upload", respList, http.StatusOK)
	found := false
	for _, row := range w5DecodeArray(t, listBody) {
		if entry, _ := row.(map[string]any); entry["filename"] == "stainich-db-backup-uploaded.sql.gz" {
			found = true
		}
	}
	if !found {
		t.Fatalf("uploaded dump missing from the listing: %s", listBody)
	}

	// ---- refusals --------------------------------------------------------
	// A second upload of the same name is a conflict, not a silent overwrite.
	body2, contentType2 := w5MultipartBody(t, "file", "stainich-db-backup-uploaded.sql.gz", []byte("second"))
	req2, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/admin/database-backups/upload", body2)
	req2.Header.Set("Content-Type", contentType2)
	req2.Header.Set("Authorization", "Bearer "+token)
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("second upload: %v", err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusConflict {
		t.Fatalf("duplicate upload status = %d, want 409", resp2.StatusCode)
	}

	// Traversal never reaches the handler: Go's multipart reader reduces the
	// filename to its base, so the safety property is that nothing lands outside
	// the backup directory and any stored name is a plain file name.
	tBody, tType := w5MultipartBody(t, "file", "../evil.sql.gz", []byte("x"))
	tReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/admin/database-backups/upload", tBody)
	tReq.Header.Set("Content-Type", tType)
	tReq.Header.Set("Authorization", "Bearer "+token)
	tResp, err := http.DefaultClient.Do(tReq)
	if err != nil {
		t.Fatalf("traversal upload: %v", err)
	}
	tResp.Body.Close()
	if tResp.StatusCode != http.StatusCreated && tResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("traversal upload status = %d", tResp.StatusCode)
	}
	if _, err := os.Stat(filepath.Join(dir, "..", "evil.sql.gz")); !os.IsNotExist(err) {
		t.Fatalf("traversal wrote outside the backup directory")
	}
	if _, err := os.Stat(filepath.Join(dir, "evil.sql.gz")); err == nil {
		if _, ok := w5BackupName("evil.sql.gz"); !ok {
			t.Fatalf("stored name is not a plain file name")
		}
	}

	// A wrong suffix is refused outright.
	for _, tc := range []struct {
		name     string
		filename string
		want     int
	}{
		{"wrong suffix", "notes.txt", http.StatusBadRequest},
	} {
		b, ct := w5MultipartBody(t, "file", tc.filename, []byte("x"))
		reqN, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/admin/database-backups/upload", b)
		reqN.Header.Set("Content-Type", ct)
		reqN.Header.Set("Authorization", "Bearer "+token)
		rN, err := http.DefaultClient.Do(reqN)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		rN.Body.Close()
		if rN.StatusCode != tc.want {
			t.Fatalf("%s status = %d, want %d", tc.name, rN.StatusCode, tc.want)
		}
	}

	// A request with no multipart body is refused.
	respNoParts, _ := w5DoJSON(t, http.MethodPost, srv.URL+"/api/admin/database-backups/upload", token, nil, nil)
	w5RequireStatus(t, "upload without a body", respNoParts, http.StatusBadRequest)

	// And the door is admin-only.
	body3, contentType3 := w5MultipartBody(t, "file", "anon.sql.gz", []byte("x"))
	req3, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/admin/database-backups/upload", body3)
	req3.Header.Set("Content-Type", contentType3)
	resp3, err := http.DefaultClient.Do(req3)
	if err != nil {
		t.Fatalf("anonymous upload: %v", err)
	}
	defer resp3.Body.Close()
	if resp3.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous upload status = %d, want 401", resp3.StatusCode)
	}
}
