package api

// The remaining Sync Stream v2 entity types over real HTTP: partners, partner
// assets and EXIFs, stacks, OCR entries and edits, with the exact JSON keys the
// Immich v3.4.2 client decodes, their tombstones, and the cancellation check the
// new loops share with the older ones.

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

// w5SyncKeys returns the sorted keys of a sync line's data object, so a test can
// pin the wire shape rather than only the values it happens to read.
func w5SyncKeys(line *w5SyncLine) []string {
	keys := make([]string, 0, len(line.Data))
	for key := range line.Data {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func w5RequireKeys(t *testing.T, line *w5SyncLine, what string, want ...string) {
	t.Helper()
	sort.Strings(want)
	got := w5SyncKeys(line)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s keys = %v, want %v", what, got, want)
	}
}

// w5SecondUser creates a normal user through the admin endpoint and logs in, so
// a test can exercise a share from the other side.
func w5SecondUser(t *testing.T, srvURL, adminToken, email string) (token, userID string) {
	t.Helper()
	resp, body := w5DoJSON(t, http.MethodPost, srvURL+"/api/admin/users", adminToken, map[string]any{
		"email": email, "password": "password123", "name": "Partner",
	}, nil)
	w5RequireStatus(t, "create user "+email, resp, http.StatusCreated)
	created := w5DecodeMap(t, body)
	if got := w5StringField(t, created, "email"); got != email {
		t.Fatalf("created user email = %q, want %q", got, email)
	}

	resp, body = w5DoJSON(t, http.MethodPost, srvURL+"/api/auth/login", "",
		map[string]any{"email": email, "password": "password123"}, nil)
	w5RequireStatus(t, "login "+email, resp, http.StatusOK, http.StatusCreated)
	payload := w5DecodeMap(t, body)
	token, _ = payload["accessToken"].(string)
	userID, _ = payload["userId"].(string)
	if token == "" || userID == "" {
		t.Fatalf("login payload for %s = %#v", email, payload)
	}
	return token, userID
}

// TestSyncStreamsPartnerEntities: a share appears for both users with the pair
// Immich publishes, the partner's assets and EXIF rows reach the recipient, and
// an asset behind the locked folder never does.
func TestSyncStreamsPartnerEntities(t *testing.T) {
	srv, st := newSearchTestServer(t)
	adminToken, adminID := signUpAdmin(t, srv.URL)
	partnerToken, partnerID := w5SecondUser(t, srv.URL, adminToken, "partner@example.com")

	// The partner shares their library with the admin.
	resp, _ := w5DoJSON(t, http.MethodPost, srv.URL+"/api/partners", partnerToken,
		map[string]any{"sharedWithId": adminID}, nil)
	w5RequireStatus(t, "share with admin", resp, http.StatusOK, http.StatusCreated)

	sharedID := w5UploadAsset(t, srv.URL, partnerToken, "shared-with-admin.jpg", 3)
	lockedID := w5UploadAsset(t, srv.URL, partnerToken, "private.jpg", 5)
	locked := "locked"
	if _, err := st.UpdateAssetFields(partnerID, lockedID, nil, &locked, nil, nil, nil, nil, nil); err != nil {
		t.Fatalf("lock partner asset: %v", err)
	}

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/sync/stream", adminToken,
		map[string]any{
			"reset": true,
			"types": []string{"PartnersV1", "PartnerAssetsV2", "PartnerAssetExifsV1"},
		}, nil)
	w5RequireStatus(t, "partner sync stream", resp, http.StatusOK)
	lines := w5ParseSync(t, body)

	// ---- the partnership, in Immich's shape -------------------------------
	edge := w5FindSync(lines, "PartnerV1", "")
	if edge == nil {
		t.Fatalf("PartnersV1 streamed no partnership: %s", body)
	}
	w5RequireKeys(t, edge, "PartnerV1", "sharedById", "sharedWithId", "inTimeline")
	if edge.Data["sharedById"] != partnerID || edge.Data["sharedWithId"] != adminID {
		t.Fatalf("partnership = %v -> %v, want %s -> %s",
			edge.Data["sharedById"], edge.Data["sharedWithId"], partnerID, adminID)
	}
	if edge.Data["inTimeline"] != true {
		t.Fatalf("partnership inTimeline = %#v, want true", edge.Data["inTimeline"])
	}

	// ---- the partner's asset, and only the visible one --------------------
	asset := w5FindSync(lines, "PartnerAssetV2", sharedID)
	if asset == nil {
		t.Fatalf("PartnerAssetsV2 streamed no asset for %q: %s", sharedID, body)
	}
	w5RequireKeys(t, asset, "PartnerAssetV2",
		"id", "ownerId", "originalFileName", "thumbhash", "checksum", "fileCreatedAt",
		"fileModifiedAt", "createdAt", "localDateTime", "duration", "type", "deletedAt",
		"isFavorite", "visibility", "livePhotoVideoId", "stackId", "libraryId",
		"width", "height", "isEdited")
	if asset.Data["ownerId"] != partnerID {
		t.Fatalf("partner asset owner = %#v, want %s", asset.Data["ownerId"], partnerID)
	}
	for _, line := range lines {
		if line.Type == "PartnerAssetV2" && line.Data["id"] == lockedID {
			t.Fatalf("a locked partner asset leaked into the stream: %s", body)
		}
		if line.Type == "PartnerAssetExifV1" && line.Data["assetId"] == lockedID {
			t.Fatalf("a locked partner asset's EXIF leaked into the stream: %s", body)
		}
	}

	// ---- the partner's EXIF row -------------------------------------------
	exif := w5FindSync(lines, "PartnerAssetExifV1", sharedID)
	if exif == nil {
		t.Fatalf("PartnerAssetExifsV1 streamed no EXIF row for %q: %s", sharedID, body)
	}
	w5RequireKeys(t, exif, "PartnerAssetExifV1",
		"assetId", "description", "exifImageWidth", "exifImageHeight", "fileSizeInByte",
		"orientation", "dateTimeOriginal", "modifyDate", "timeZone", "latitude",
		"longitude", "projectionType", "city", "state", "country", "make", "model",
		"lensModel", "fNumber", "focalLength", "iso", "exposureTime",
		"profileDescription", "rating", "fps")

	// ---- removing the share leaves a tombstone for both sides -------------
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/partners/"+adminID, partnerToken, nil, nil)
	w5RequireStatus(t, "remove partner", resp, http.StatusNoContent)

	for _, who := range []struct{ name, token string }{
		{"recipient", adminToken},
		{"sharer", partnerToken},
	} {
		resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/sync/stream", who.token,
			map[string]any{"reset": true, "types": []string{"PartnersV1"}}, nil)
		w5RequireStatus(t, "partners after removal", resp, http.StatusOK)
		lines = w5ParseSync(t, body)
		gone := w5FindSync(lines, "PartnerDeleteV1", "")
		if gone == nil {
			t.Fatalf("%s saw no PartnerDeleteV1 after the share was removed: %s", who.name, body)
		}
		w5RequireKeys(t, gone, "PartnerDeleteV1", "sharedById", "sharedWithId")
		if gone.Data["sharedById"] != partnerID || gone.Data["sharedWithId"] != adminID {
			t.Fatalf("%s tombstone = %v -> %v, want %s -> %s", who.name,
				gone.Data["sharedById"], gone.Data["sharedWithId"], partnerID, adminID)
		}
		if w5FindSync(lines, "PartnerV1", "") != nil {
			t.Fatalf("%s still received the removed partnership: %s", who.name, body)
		}
	}
}

// TestSyncStreamsStacks: a stack streams with its primary and timestamps, and a
// dissolved stack leaves a tombstone.
func TestSyncStreamsStacks(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)

	first := w5UploadAsset(t, srv.URL, token, "burst-1.jpg", 11)
	second := w5UploadAsset(t, srv.URL, token, "burst-2.jpg", 13)
	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/stacks", token,
		map[string]any{"assetIds": []string{first, second}}, nil)
	w5RequireStatus(t, "create stack", resp, http.StatusCreated)
	stackID := w5StringField(t, w5DecodeMap(t, body), "id")
	// Pin the primary so the assertion below does not depend on which of two
	// uploads landed in the same millisecond.
	resp, _ = w5DoJSON(t, http.MethodPut, srv.URL+"/api/stacks/"+stackID, token,
		map[string]any{"primaryAssetId": second}, nil)
	w5RequireStatus(t, "set stack primary", resp, http.StatusOK)

	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/sync/stream", token,
		map[string]any{"reset": true, "types": []string{"StacksV1", "PartnerStacksV1"}}, nil)
	w5RequireStatus(t, "stack sync stream", resp, http.StatusOK)
	lines := w5ParseSync(t, body)
	stack := w5FindSync(lines, "StackV1", stackID)
	if stack == nil {
		t.Fatalf("StacksV1 streamed no stack %q: %s", stackID, body)
	}
	w5RequireKeys(t, stack, "StackV1", "id", "createdAt", "updatedAt", "primaryAssetId", "ownerId")
	if stack.Data["primaryAssetId"] != second {
		t.Fatalf("stack primary = %#v, want %q", stack.Data["primaryAssetId"], second)
	}
	for _, field := range []string{"createdAt", "updatedAt"} {
		if value, _ := stack.Data[field].(string); !strings.HasSuffix(value, "Z") {
			t.Fatalf("stack %s = %#v, want an ISO timestamp", field, stack.Data[field])
		}
	}
	// Nothing was shared with anybody, so the partner stream stays empty.
	if got := w5FindSync(lines, "PartnerStackV1", ""); got != nil {
		t.Fatalf("PartnerStacksV1 streamed a stack nobody shared: %s", body)
	}

	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/stacks/"+stackID, token, nil, nil)
	w5RequireStatus(t, "delete stack", resp, http.StatusNoContent)
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/sync/stream", token,
		map[string]any{"reset": true, "types": []string{"StacksV1"}}, nil)
	w5RequireStatus(t, "stack sync stream after delete", resp, http.StatusOK)
	lines = w5ParseSync(t, body)
	gone := w5FindSync(lines, "StackDeleteV1", "")
	if gone == nil {
		t.Fatalf("no StackDeleteV1 after the stack was dissolved: %s", body)
	}
	w5RequireKeys(t, gone, "StackDeleteV1", "stackId")
	if gone.Data["stackId"] != stackID {
		t.Fatalf("stack tombstone names %#v, want %q", gone.Data["stackId"], stackID)
	}
	if w5FindSync(lines, "StackV1", stackID) != nil {
		t.Fatalf("the dissolved stack was still streamed: %s", body)
	}
}

// TestSyncStreamsOcrAndEdits: both list-valued tables publish one entity per
// element with the Immich keys, and a removed element leaves a tombstone.
func TestSyncStreamsOcrAndEdits(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	assetID := w5UploadAsset(t, srv.URL, token, "receipt.jpg", 19)

	// Two OCR lines, written the way the ocr worker writes them.
	if err := st.ApplyOCRResult(assetID, `{"text":"TOTAL 42","lines":[
		{"text":"TOTAL","x1":0.1,"y1":0.2,"x2":0.5,"y2":0.3},
		{"text":"42","x1":0.1,"y1":0.4,"x2":0.3,"y2":0.5}]}`); err != nil {
		t.Fatalf("apply ocr: %v", err)
	}

	// Two edit actions, through the endpoint the app calls.
	resp, _ := w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/"+assetID+"/edits", token,
		map[string]any{"edits": []any{
			map[string]any{"action": "crop", "parameters": map[string]any{"x": 1, "y": 2, "width": 3, "height": 4}},
			map[string]any{"action": "rotate", "parameters": map[string]any{"angle": 90}},
		}}, nil)
	w5RequireStatus(t, "set edits", resp, http.StatusOK)

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/sync/stream", token,
		map[string]any{"reset": true, "types": []string{"AssetOcrV1", "AssetEditsV1"}}, nil)
	w5RequireStatus(t, "ocr and edits sync stream", resp, http.StatusOK)
	lines := w5ParseSync(t, body)

	ocrCount := 0
	for i := range lines {
		if lines[i].Type != "AssetOcrV1" {
			continue
		}
		ocrCount++
		w5RequireKeys(t, &lines[i], "AssetOcrV1", "id", "assetId",
			"x1", "y1", "x2", "y2", "x3", "y3", "x4", "y4",
			"boxScore", "textScore", "text", "isVisible")
		if lines[i].Data["assetId"] != assetID {
			t.Fatalf("OCR entry assetId = %#v, want %q", lines[i].Data["assetId"], assetID)
		}
		if lines[i].Data["isVisible"] != true {
			t.Fatalf("OCR entry isVisible = %#v, want true", lines[i].Data["isVisible"])
		}
	}
	if ocrCount != 2 {
		t.Fatalf("AssetOcrV1 streamed %d entries, want one per line: %s", ocrCount, body)
	}

	editCount := 0
	var sequences []float64
	for i := range lines {
		if lines[i].Type != "AssetEditV1" {
			continue
		}
		editCount++
		w5RequireKeys(t, &lines[i], "AssetEditV1", "id", "assetId", "action", "parameters", "sequence")
		if lines[i].Data["assetId"] != assetID {
			t.Fatalf("edit assetId = %#v, want %q", lines[i].Data["assetId"], assetID)
		}
		if seq, ok := lines[i].Data["sequence"].(float64); ok {
			sequences = append(sequences, seq)
		}
	}
	if editCount != 2 {
		t.Fatalf("AssetEditsV1 streamed %d actions, want 2: %s", editCount, body)
	}
	sort.Float64s(sequences)
	if len(sequences) != 2 || sequences[0] != 0 || sequences[1] != 1 {
		t.Fatalf("edit sequences = %v, want 0 and 1", sequences)
	}
	first := w5FindSync(lines, "AssetEditV1", assetID)
	params, _ := first.Data["parameters"].(map[string]any)
	if first.Data["action"] != "crop" || params["width"] != float64(3) {
		t.Fatalf("first edit = %#v, want the crop with its parameters", first.Data)
	}

	// ---- clearing both leaves tombstones ----------------------------------
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/assets/"+assetID+"/edits", token, nil, nil)
	w5RequireStatus(t, "delete edits", resp, http.StatusNoContent)
	if err := st.ApplyOCRResult(assetID, `{"text":"TOTAL","lines":[{"text":"TOTAL","x1":0.1,"y1":0.2,"x2":0.5,"y2":0.3}]}`); err != nil {
		t.Fatalf("re-apply ocr: %v", err)
	}

	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/sync/stream", token,
		map[string]any{"reset": true, "types": []string{"AssetOcrV1", "AssetEditsV1"}}, nil)
	w5RequireStatus(t, "ocr and edits sync stream after removals", resp, http.StatusOK)
	lines = w5ParseSync(t, body)

	if gone := w5FindSync(lines, "AssetEditDeleteV1", ""); gone == nil {
		t.Fatalf("no AssetEditDeleteV1 after the edits were cleared: %s", body)
	} else {
		w5RequireKeys(t, gone, "AssetEditDeleteV1", "editId")
		if id, _ := gone.Data["editId"].(string); id == "" {
			t.Fatalf("edit tombstone carries no editId: %s", body)
		}
	}
	ocrGone := 0
	for i := range lines {
		if lines[i].Type != "AssetOcrDeleteV1" {
			continue
		}
		ocrGone++
		w5RequireKeys(t, &lines[i], "AssetOcrDeleteV1", "id", "assetId", "deletedAt")
		if lines[i].Data["assetId"] != assetID {
			t.Fatalf("OCR tombstone assetId = %#v, want %q", lines[i].Data["assetId"], assetID)
		}
		if at, _ := lines[i].Data["deletedAt"].(string); !strings.HasSuffix(at, "Z") {
			t.Fatalf("OCR tombstone deletedAt = %#v, want an ISO timestamp", lines[i].Data["deletedAt"])
		}
	}
	if ocrGone != 1 {
		t.Fatalf("AssetOcrDeleteV1 streamed %d tombstones, want the one dropped line: %s", ocrGone, body)
	}
	if got := w5FindSync(lines, "AssetEditV1", ""); got != nil {
		t.Fatalf("cleared edits were still streamed: %s", body)
	}
}

// TestSyncCancelStopsOcrStream: the OCR stream walks the library like the asset
// one, so it has to notice a disconnected client in the same place and must not
// claim the sync completed.
func TestSyncCancelStopsOcrStream(t *testing.T) {
	handler, st, token, userID := newSyncTestHandler(t)
	const total = 60
	now := time.Now().UTC()
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("ocr-%03d.jpg", i)
		asset := &store.Asset{
			ID: store.NewUUIDv4(), OwnerID: userID, Type: "IMAGE",
			OriginalPath:     "immich/library/" + name,
			OriginalFileName: name,
			OriginalMimeType: "image/jpeg",
			Checksum:         fmt.Sprintf("sum-ocr-%03d", i),
			SizeBytes:        4, FileCreatedAt: now, LocalDateTime: now,
			CreatedAt: now, UpdatedAt: now, UpdateID: store.NewUpdateID(),
		}
		if err := st.UpsertAsset(asset); err != nil {
			t.Fatalf("upsert asset %d: %v", i, err)
		}
		if err := st.ApplyOCRResult(asset.ID, `{"text":"line","lines":[
			{"text":"line one","x1":0.1,"y1":0.1,"x2":0.9,"y2":0.2},
			{"text":"line two","x1":0.1,"y1":0.3,"x2":0.9,"y2":0.4}]}`); err != nil {
			t.Fatalf("apply ocr %d: %v", i, err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := httptest.NewRecorder()
	writer := &cancelOnFlush{ResponseWriter: rec, cancel: cancel}

	req := httptest.NewRequest(http.MethodPost, "/api/sync/stream",
		bytes.NewReader([]byte(`{"reset":true,"types":["AssetOcrV1"]}`)))
	req = req.WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+token)

	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(writer, req)
	}()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("the OCR stream did not return after the request context was cancelled")
	}
	if !writer.cancelled() {
		t.Fatalf("the stream never flushed, so cancellation was not exercised")
	}
	lines := w5ParseSync(t, rec.Body.Bytes())
	emitted := 0
	for _, line := range lines {
		switch line.Type {
		case "AssetOcrV1":
			emitted++
		case "SyncCompleteV1":
			t.Fatalf("a cancelled stream still reported SyncCompleteV1: %s", rec.Body.String())
		}
	}
	if emitted == 0 {
		t.Fatalf("the cancelled stream emitted no OCR entries at all: %s", rec.Body.String())
	}
	if emitted >= total*2 {
		t.Fatalf("the cancelled stream emitted all %d entries, so it never checked the context", emitted)
	}
}

// TestFolderUniquePathsEndpoint: the sidebar asks for the folders it can browse
// and gets real paths, sorted, with nothing behind the locked folder and an
// empty list — not null — for a user with no assets.
func TestFolderUniquePathsEndpoint(t *testing.T) {
	srv, st := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	keepID := w5UploadAsset(t, srv.URL, token, "library-photo.jpg", 23)
	movedID := w5UploadAsset(t, srv.URL, token, "moved-photo.jpg", 29)

	// The upload prefix carries the user and the capture date, so the folder a
	// fresh upload lands in is read back rather than guessed.
	kept, err := st.GetAsset(keepID)
	if err != nil {
		t.Fatalf("get kept asset: %v", err)
	}
	libraryFolder := kept.OriginalPath[:strings.LastIndexByte(kept.OriginalPath, '/')]

	moved, err := st.GetAsset(movedID)
	if err != nil {
		t.Fatalf("get asset: %v", err)
	}
	moved.OriginalPath = "immich/archive/2024/moved-photo.jpg"
	if err := st.UpsertAsset(moved); err != nil {
		t.Fatalf("move asset: %v", err)
	}

	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/view/folder/unique-paths", token, nil, nil)
	w5RequireStatus(t, "folder unique paths", resp, http.StatusOK)
	got := make([]string, 0, 4)
	for _, entry := range w5DecodeArray(t, body) {
		path, _ := entry.(string)
		got = append(got, path)
	}
	want := []string{"immich/archive/2024", libraryFolder}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("folders = %v, want %v", got, want)
	}

	// Moving the archive photo into the trash drops its folder again.
	if err := st.TrashAssets(moved.OwnerID, []string{movedID}); err != nil {
		t.Fatalf("trash asset: %v", err)
	}
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/view/folder/unique-paths", token, nil, nil)
	w5RequireStatus(t, "folder unique paths after trash", resp, http.StatusOK)
	got = got[:0]
	for _, entry := range w5DecodeArray(t, body) {
		path, _ := entry.(string)
		got = append(got, path)
	}
	if len(got) != 1 || got[0] != libraryFolder {
		t.Fatalf("folders after trash = %v, want only %q", got, libraryFolder)
	}

	// The folder page for the library returns the asset that stayed there.
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/view/folder?path="+libraryFolder, token, nil, nil)
	w5RequireStatus(t, "folder page", resp, http.StatusOK)
	if len(w5DecodeArray(t, body)) != 1 {
		t.Fatalf("folder page = %s, want the one asset left in the library", body)
	}

	// A user with no assets gets an empty array, not null.
	otherToken, _ := w5SecondUser(t, srv.URL, token, "empty-folders@example.com")
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/view/folder/unique-paths", otherToken, nil, nil)
	w5RequireStatus(t, "folder unique paths for an empty library", resp, http.StatusOK)
	if strings.TrimSpace(string(body)) != "[]" {
		t.Fatalf("empty folder list = %s, want []", body)
	}
}
