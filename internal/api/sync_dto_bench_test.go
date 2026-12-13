package api

import (
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

func benchAsset() *store.Asset {
	w, h := 4032, 3024
	return &store.Asset{
		ID:               "asset-1",
		OwnerID:          "user-1",
		Type:             "IMAGE",
		OriginalFileName: "IMG_0001.jpg",
		Checksum:         "abc123",
		FileCreatedAt:    time.Now(),
		FileModifiedAt:   time.Now(),
		LocalDateTime:    time.Now(),
		CreatedAt:        time.Now(),
		UpdatedAt:        time.Now(),
		UpdateID:         "01a25c2e-ccbb-7104-a8f1-a73fa95e3aa8",
		Width:            &w,
		Height:           &h,
		SizeBytes:        4123456,
	}
}

func benchExif() *store.AssetExif {
	return &store.AssetExif{
		AssetID:        "asset-1",
		ExifImageWidth: ptrInt(4032), ExifImageHeight: ptrInt(3024),
		FileSizeInByte:   ptrInt64(4123456),
		DateTimeOriginal: func() *time.Time { t := time.Now(); return &t }(),
		ModifyDate:       func() *time.Time { t := time.Now(); return &t }(),
		Latitude:         ptrF64(44.43), Longitude: ptrF64(26.10),
		FNumber: ptrF64(1.8), FocalLength: ptrF64(4.2), ISO: ptrInt(100),
		Rating:    ptrInt(3),
		UpdatedAt: time.Now(), UpdateID: "01a25c2e-ccbb-7104-a8f1-a73fa95e3aa8",
	}
}

func benchFace() *store.AssetFace {
	return &store.AssetFace{
		ID: "face-1", AssetID: "asset-1", OwnerID: "user-1",
		ImageWidth: 512, ImageHeight: 512,
		BoundingBoxX1: 10, BoundingBoxY1: 20, BoundingBoxX2: 100, BoundingBoxY2: 120,
		SourceType: "model", IsVisible: true,
		UpdatedAt: time.Now(), UpdateID: "01a25c2e-ccbb-7104-a8f1-a73fa95e3aa8",
	}
}

func ptrInt(v int) *int         { return &v }
func ptrInt64(v int64) *int64   { return &v }
func ptrF64(v float64) *float64 { return &v }

func BenchmarkSyncAssetV2Encode(b *testing.B) {
	a := benchAsset()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = json.NewEncoder(io.Discard).Encode(syncEnvelope{Type: "AssetV2", Data: syncAssetV2Data(a), Ack: "AssetV2|01"})
	}
}

func BenchmarkSyncAssetExifV1Encode(b *testing.B) {
	ex := benchExif()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = json.NewEncoder(io.Discard).Encode(syncEnvelope{Type: "AssetExifV1", Data: syncAssetExifV1Data(ex), Ack: "AssetExifV1|01"})
	}
}

func BenchmarkSyncAssetFaceEncode(b *testing.B) {
	f := benchFace()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		data := map[string]any{
			"id": f.ID, "assetId": f.AssetID, "personId": f.PersonID,
			"imageWidth": f.ImageWidth, "imageHeight": f.ImageHeight,
			"boundingBoxX1": f.BoundingBoxX1, "boundingBoxY1": f.BoundingBoxY1,
			"boundingBoxX2": f.BoundingBoxX2, "boundingBoxY2": f.BoundingBoxY2,
			"sourceType": f.SourceType, "deletedAt": isoTimePtr(f.DeletedAt),
			"isVisible": f.IsVisible,
		}
		_ = json.NewEncoder(io.Discard).Encode(syncEnvelope{Type: "AssetFaceV2", Data: data, Ack: "AssetFaceV2|01"})
	}
}
