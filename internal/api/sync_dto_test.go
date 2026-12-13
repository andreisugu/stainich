package api

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"testing"
)

// encodeSyncLine renders one sync stream line exactly the way emit() does.
func encodeSyncLine(t *testing.T, entityType, updateID string, data any) []byte {
	t.Helper()
	rec := httptest.NewRecorder()
	out := newSyncStream(rec)
	// The stream buffers, so the line only reaches the recorder once the stream
	// is closed — the same flush a real response ends with.
	defer out.close()
	if err := out.emit(entityType, updateID, data); err != nil {
		t.Fatalf("emit: %v", err)
	}
	out.flush()
	return rec.Body.Bytes()
}

// TestSyncDTOWireShape guards the Immich v3.4.2 wire contract while the DTO
// builders are optimised: nullable fields must stay present as explicit null
// (the mobile conformance test asserts e.g. AssetV2 duration == null), and the
// valued fields must keep their names.
func TestSyncDTOWireShape(t *testing.T) {
	assetLine := encodeSyncLine(t, "AssetV2", "u1", syncAssetV2Data(benchAsset()))
	var env map[string]any
	if err := json.Unmarshal(assetLine, &env); err != nil {
		t.Fatalf("unmarshal asset line: %v", err)
	}
	data, _ := env["data"].(map[string]any)
	if data == nil {
		t.Fatalf("asset line has no data object: %s", assetLine)
	}
	for _, k := range []string{"duration", "deletedAt", "thumbhash", "livePhotoVideoId", "stackId", "libraryId"} {
		v, ok := data[k]
		if !ok || v != nil {
			t.Fatalf("AssetV2 field %q = %#v (present=%v), want present null", k, v, ok)
		}
	}
	for _, k := range []string{"id", "ownerId", "originalFileName", "checksum", "fileCreatedAt", "fileModifiedAt", "createdAt", "localDateTime", "type", "isFavorite", "visibility", "width", "height", "isEdited"} {
		if _, ok := data[k]; !ok {
			t.Fatalf("AssetV2 missing required field %q: %s", k, assetLine)
		}
	}
	if data["visibility"] != "timeline" {
		t.Fatalf("AssetV2 visibility = %#v, want default timeline", data["visibility"])
	}

	exifLine := encodeSyncLine(t, "AssetExifV1", "u1", syncAssetExifV1Data(benchExif()))
	env = nil
	if err := json.Unmarshal(exifLine, &env); err != nil {
		t.Fatalf("unmarshal exif line: %v", err)
	}
	edata, _ := env["data"].(map[string]any)
	for _, k := range []string{"orientation", "timeZone", "projectionType", "city", "state", "country", "make", "model", "lensModel", "exposureTime", "profileDescription"} {
		v, ok := edata[k]
		if !ok || v != nil {
			t.Fatalf("AssetExifV1 field %q = %#v (present=%v), want present null", k, v, ok)
		}
	}
	for _, k := range []string{"assetId", "exifImageWidth", "exifImageHeight", "fileSizeInByte", "dateTimeOriginal", "modifyDate", "latitude", "longitude", "fNumber", "focalLength", "iso", "rating", "fps"} {
		if _, ok := edata[k]; !ok {
			t.Fatalf("AssetExifV1 missing required field %q: %s", k, exifLine)
		}
	}
}

// TestSyncEncodeAllocs is the perf gate: the sync DTOs are rendered hundreds of
// thousands of times per stream (221k assets + 221k exifs + 110k faces on the
// live library), so the per-line allocation count must stay low. The old
// map[string]any builders cost 30/48/20 allocs per line; typed structs must
// roughly halve that or better.
func TestSyncEncodeAllocs(t *testing.T) {
	asset := benchAsset()
	exif := benchExif()
	cases := []struct {
		name     string
		maxAlloc float64
		encode   func()
	}{
		{"AssetV2", 20, func() {
			_ = json.NewEncoder(io.Discard).Encode(syncEnvelope{Type: "AssetV2", Data: syncAssetV2Data(asset), Ack: "AssetV2|01"})
		}},
		{"AssetExifV1", 24, func() {
			_ = json.NewEncoder(io.Discard).Encode(syncEnvelope{Type: "AssetExifV1", Data: syncAssetExifV1Data(exif), Ack: "AssetExifV1|01"})
		}},
	}
	for _, c := range cases {
		got := testing.AllocsPerRun(300, c.encode)
		if got > c.maxAlloc {
			t.Fatalf("%s: %v allocs/op, want <= %v", c.name, got, c.maxAlloc)
		}
	}
}
