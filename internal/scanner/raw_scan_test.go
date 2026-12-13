package scanner

// The scanner admits a file the moment media.ClassifyExt answers with an asset
// type, so teaching that function the RAW containers is what puts a RAW in the
// catalogue at all. These tests pin the whole path: the walk, the header probe,
// the asset row and the EXIF row.

import (
	"context"
	"encoding/binary"
	"testing"

	"github.com/andreisugu/stainich/internal/storage"
)

// rawTIFF builds the header of a TIFF-based RAW: IFD0 carries Make, Model and
// Orientation, which is everything the scanner reads out of the container.
func rawTIFF(t *testing.T) []byte {
	t.Helper()
	buf := make([]byte, 96)
	copy(buf[0:], []byte{'I', 'I'})
	binary.LittleEndian.PutUint16(buf[2:], 42)
	binary.LittleEndian.PutUint32(buf[4:], 8)

	binary.LittleEndian.PutUint16(buf[8:], 3)
	e := 10
	binary.LittleEndian.PutUint16(buf[e:], 0x010F) // Make
	binary.LittleEndian.PutUint16(buf[e+2:], 2)    // ASCII
	binary.LittleEndian.PutUint32(buf[e+4:], 4)
	copy(buf[e+8:], "Sony")
	e += 12
	binary.LittleEndian.PutUint16(buf[e:], 0x0110) // Model
	binary.LittleEndian.PutUint16(buf[e+2:], 2)
	binary.LittleEndian.PutUint32(buf[e+4:], 4)
	copy(buf[e+8:], "A1\x00\x00")
	e += 12
	binary.LittleEndian.PutUint16(buf[e:], 0x0112) // Orientation
	binary.LittleEndian.PutUint16(buf[e+2:], 3)    // SHORT
	binary.LittleEndian.PutUint32(buf[e+4:], 1)
	binary.LittleEndian.PutUint16(buf[e+8:], 8) // rotate 270 CW
	return buf
}

func TestScanAdmitsRAWFiles(t *testing.T) {
	for _, tc := range []struct {
		name    string
		wantMim string
	}{
		{name: "DSC_0001.nef", wantMim: "image/x-nikon-nef"},
		{name: "IMG_0002.arw", wantMim: "image/x-sony-arw"},
		{name: "IMG_0003.cr3", wantMim: "image/x-canon-cr3"},
		{name: "DSCF0004.raf", wantMim: "image/x-fuji-raf"},
		{name: "IMG_0005.dng", wantMim: "image/x-adobe-dng"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := "immich/library"
			rel := root + "/alice/2023/" + tc.name
			data := rawTIFF(t)
			dav := &mockDAV{
				dirs: map[string][]storage.Entry{
					root:                 {{Name: "alice", IsDir: true}},
					root + "/alice":      {{Name: "2023", IsDir: true}},
					root + "/alice/2023": {{Name: tc.name, Size: int64(len(data))}},
				},
				files: map[string][]byte{rel: data},
			}
			st := &mockStore{users: testUsers()}
			s := New(st, dav, testConfig(root))

			if err := s.ScanSync(context.Background(), false); err != nil {
				t.Fatalf("ScanSync: %v", err)
			}
			if status := s.Status(); status.AddedAssets != 1 || status.Errors != 0 {
				t.Fatalf("unexpected status: %+v", status)
			}
			if len(st.assets) != 1 {
				t.Fatalf("expected 1 asset, got %d", len(st.assets))
			}
			asset := st.assets[0]
			if asset.Type != "IMAGE" {
				t.Errorf("Type = %q, want IMAGE", asset.Type)
			}
			if asset.OriginalMimeType != tc.wantMim {
				t.Errorf("OriginalMimeType = %q, want %q", asset.OriginalMimeType, tc.wantMim)
			}
			if asset.Exif == nil {
				t.Fatal("Exif not populated")
			}
			// A RAF carries its metadata in an embedded JPEG, not in a TIFF
			// directory, so only the TIFF-based containers expose Make here.
			if tc.wantMim != "image/x-fuji-raf" {
				if asset.Exif.Make != "Sony" {
					t.Errorf("Exif.Make = %q, want Sony", asset.Exif.Make)
				}
				if asset.Exif.Orientation != "8" {
					t.Errorf("Exif.Orientation = %q, want 8", asset.Exif.Orientation)
				}
			}
			if asset.LocalDateTime.IsZero() {
				t.Error("LocalDateTime is zero")
			}
		})
	}
}
