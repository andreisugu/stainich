package api

// Sync now carries the two tables that gained data this session: asset metadata
// and memories, including their tombstones.

import (
	"net/http"
	"testing"
)

func TestSyncStreamsMetadataAndMemories(t *testing.T) {
	srv, _ := newSearchTestServer(t)
	token, _ := signUpAdmin(t, srv.URL)
	assetID := w5UploadAsset(t, srv.URL, token, "sync-meta.jpg", 8)

	// A metadata pair and a memory, both written before the stream is asked.
	resp, _ := w5DoJSON(t, http.MethodPut, srv.URL+"/api/assets/"+assetID+"/metadata", token,
		map[string]any{"items": []any{
			map[string]any{"key": "album", "value": map[string]any{"name": "Summer"}},
		}}, nil)
	w5RequireStatus(t, "upsert metadata", resp, http.StatusOK)

	resp, body := w5DoJSON(t, http.MethodPost, srv.URL+"/api/memories", token, map[string]any{
		"type":     "ON_THIS_DAY",
		"data":     map[string]any{"year": 2018},
		"memoryAt": "2018-07-04T00:00:00.000Z",
		"assetIds": []string{assetID},
	}, nil)
	w5RequireStatus(t, "create memory", resp, http.StatusCreated)
	memoryID := w5StringField(t, w5DecodeMap(t, body), "id")

	// ---- the stream carries both, plus the link between them --------------
	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/sync/stream", token,
		map[string]any{
			"reset": true,
			"types": []string{"AssetMetadataV1", "MemoriesV1", "MemoryToAssetsV1"},
		}, nil)
	w5RequireStatus(t, "sync stream", resp, http.StatusOK)
	lines := w5ParseSync(t, body)
	for _, want := range []string{"AssetMetadataV1", "MemoriesV1", "MemoryToAssetsV1", "SyncCompleteV1"} {
		if w5FindSync(lines, want, "") == nil {
			t.Fatalf("sync stream missing %s", want)
		}
	}
	meta := w5FindSync(lines, "AssetMetadataV1", "")
	if meta == nil || meta.Data["key"] != "album" {
		t.Fatalf("metadata line = %#v", meta)
	}
	if value, _ := meta.Data["value"].(map[string]any); value["name"] != "Summer" {
		t.Fatalf("metadata value in the stream = %#v", meta.Data["value"])
	}
	memory := w5FindSync(lines, "MemoriesV1", memoryID)
	if memory == nil {
		t.Fatalf("memory %s missing from the stream", memoryID)
	}
	if memory.Data["type"] != "ON_THIS_DAY" {
		t.Fatalf("streamed memory type = %#v", memory.Data["type"])
	}
	link := w5FindSync(lines, "MemoryToAssetsV1", "")
	if link == nil || link.Data["memoryId"] != memoryID || link.Data["assetId"] != assetID {
		t.Fatalf("memory-to-assets line = %#v", link)
	}

	// ---- deletes reach the stream too -------------------------------------
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/assets/"+assetID+"/metadata/album", token, nil, nil)
	w5RequireStatus(t, "delete metadata key", resp, http.StatusNoContent)
	resp, _ = w5DoJSON(t, http.MethodDelete, srv.URL+"/api/memories/"+memoryID, token, nil, nil)
	w5RequireStatus(t, "delete memory", resp, http.StatusNoContent)

	resp, body = w5DoJSON(t, http.MethodPost, srv.URL+"/api/sync/stream", token,
		map[string]any{
			"reset": true,
			"types": []string{"AssetMetadataV1", "MemoriesV1"},
		}, nil)
	w5RequireStatus(t, "sync stream after deletes", resp, http.StatusOK)
	lines = w5ParseSync(t, body)
	if w5FindSync(lines, "AssetMetadataDeleteV1", "") == nil {
		t.Fatalf("metadata delete tombstone missing from the stream")
	}
	// A memory tombstone carries memoryId, so find it by type and then check it
	// names the deleted memory.
	var memoryDelete *w5SyncLine
	for i := range lines {
		if lines[i].Type == "MemoryDeleteV1" {
			memoryDelete = &lines[i]
			break
		}
	}
	if memoryDelete == nil {
		t.Fatalf("memory delete tombstone missing from the stream")
	}
	if got, _ := memoryDelete.Data["memoryId"].(string); got != memoryID {
		t.Fatalf("memory tombstone names %q, want %q", got, memoryID)
	}
}
