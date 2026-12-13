package scanner

// The scanner's half of offline reverse geocoding: a geotagged file gains its
// place name while the EXIF row is written, and a scanner without a geocoder
// behaves exactly as before. The geodata file is built from a synthetic dump so
// the test owns the answer.

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/jpeg"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andreisugu/stainich/internal/geodata"
	"github.com/andreisugu/stainich/internal/storage"
)

// geoScannerDump is one city, in the columns the builder reads.
const geoScannerDump = "" +
	"3041903\tTromso\tTromso\tTromso\t69.64961\t18.95694\tP\tPPL\tNO\tNO.20\t20\t\t52436\t\t114\tNO\tEurope/Oslo\t2024-01-01\n"

// geoScannerIndex builds and opens a one-city geodata file.
func geoScannerIndex(t *testing.T) *geodata.Index {
	t.Helper()
	path := filepath.Join(t.TempDir(), "geodata.db")
	if _, err := geodata.BuildFromGeoNames(
		strings.NewReader(geoScannerDump),
		strings.NewReader("NO.20\tTroms\tTroms\t1\n"),
		strings.NewReader("#ISO\tISO3\tISO-Numeric\tfips\tCountry\tCapital\nNO\tNOR\t578\tNO\tNorway\tOslo\n"),
		path,
	); err != nil {
		t.Fatalf("BuildFromGeoNames: %v", err)
	}
	ix, err := geodata.Open(path)
	if err != nil {
		t.Fatalf("geodata.Open: %v", err)
	}
	t.Cleanup(func() { _ = ix.Close() })
	return ix
}

// geoExifTag is one little-endian IFD record for the synthetic TIFF below.
type geoExifTag struct {
	id    uint16
	typ   uint16
	count uint32
	data  []byte
}

// geoPutIFD writes one directory plus the data of its out-of-line values.
func geoPutIFD(buf []byte, off int, tags []geoExifTag) {
	binary.LittleEndian.PutUint16(buf[off:], uint16(len(tags)))
	p := off + 2
	dataOff := off + 2 + 12*len(tags) + 4
	for _, tg := range tags {
		binary.LittleEndian.PutUint16(buf[p:], tg.id)
		binary.LittleEndian.PutUint16(buf[p+2:], tg.typ)
		binary.LittleEndian.PutUint32(buf[p+4:], tg.count)
		if len(tg.data) <= 4 {
			copy(buf[p+8:p+12], tg.data)
		} else {
			binary.LittleEndian.PutUint32(buf[p+8:], uint32(dataOff))
			copy(buf[dataOff:], tg.data)
			dataOff += len(tg.data)
			if len(tg.data)%2 == 1 {
				dataOff++
			}
		}
		p += 12
	}
	binary.LittleEndian.PutUint32(buf[p:], 0)
}

// geoGPSTestJPEG is an 8x8 JPEG whose EXIF says 69°38'58.6"N 18°57'25"E, the
// coordinate of the fixture city. The frame is real so the probe reads the same
// header production reads; only the APP1 segment is synthetic.
func geoGPSTestJPEG(t *testing.T) []byte {
	t.Helper()
	rat := func(pairs ...[2]uint32) []byte {
		b := make([]byte, len(pairs)*8)
		for i, v := range pairs {
			binary.LittleEndian.PutUint32(b[i*8:], v[0])
			binary.LittleEndian.PutUint32(b[i*8+4:], v[1])
		}
		return b
	}
	gps := []geoExifTag{
		{id: 0x0001, typ: 2, count: 2, data: []byte("N\x00")},
		{id: 0x0002, typ: 5, count: 3, data: rat(
			[2]uint32{69, 1}, [2]uint32{38, 1}, [2]uint32{586000, 10000})},
		{id: 0x0003, typ: 2, count: 2, data: []byte("E\x00")},
		{id: 0x0004, typ: 5, count: 3, data: rat(
			[2]uint32{18, 1}, [2]uint32{57, 1}, [2]uint32{250000, 10000})},
	}
	ifd0 := []geoExifTag{{id: 0x8825, typ: 4, count: 1, data: make([]byte, 4)}}
	gpsOff := 8 + 2 + 12*len(ifd0) + 4
	binary.LittleEndian.PutUint32(ifd0[0].data, uint32(gpsOff))

	tiff := make([]byte, gpsOff+2+12*len(gps)+4+4*24)
	copy(tiff[0:2], "II")
	binary.LittleEndian.PutUint16(tiff[2:], 42)
	binary.LittleEndian.PutUint32(tiff[4:], 8)
	geoPutIFD(tiff, 8, ifd0)
	geoPutIFD(tiff, gpsOff, gps)

	var pixels bytes.Buffer
	if err := jpeg.Encode(&pixels, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	frame := pixels.Bytes()
	app1 := append([]byte("Exif\x00\x00"), tiff...)
	var out bytes.Buffer
	out.Write(frame[:2])
	out.Write([]byte{0xFF, 0xE1})
	var segLen [2]byte
	binary.BigEndian.PutUint16(segLen[:], uint16(len(app1)+2))
	out.Write(segLen[:])
	out.Write(app1)
	out.Write(frame[2:])
	return out.Bytes()
}

// TestGeoScannerPopulatesCity is the import path: the file carries GPS, so the
// stored EXIF row gains Tromso/Troms/Norway as it is written, and a scan without
// SetGeocoder leaves the place empty.
func TestGeoScannerPopulatesCity(t *testing.T) {
	root := "immich/library"
	rel := root + "/alice/2023/tromso.jpg"
	data := geoGPSTestJPEG(t)

	for _, withGeocoder := range []bool{false, true} {
		name := "without geocoder"
		if withGeocoder {
			name = "with geocoder"
		}
		t.Run(name, func(t *testing.T) {
			dav := &mockDAV{
				dirs: map[string][]storage.Entry{
					root:                 {{Name: "alice", IsDir: true}},
					root + "/alice":      {{Name: "2023", IsDir: true}},
					root + "/alice/2023": {{Name: "tromso.jpg", Size: int64(len(data))}},
				},
				files: map[string][]byte{rel: data},
			}
			st := &mockStore{users: testUsers()}
			s := New(st, dav, testConfig(root))
			if withGeocoder {
				s.SetGeocoder(geoScannerIndex(t))
			}
			if err := s.ScanSync(context.Background(), false); err != nil {
				t.Fatalf("ScanSync: %v", err)
			}
			if len(st.assets) != 1 {
				t.Fatalf("expected 1 asset, got %d", len(st.assets))
			}
			exif := st.assets[0].Exif
			if exif == nil {
				t.Fatal("asset has no exif")
			}
			if exif.Latitude == nil || exif.Longitude == nil {
				t.Fatalf("coordinates not read: %+v", exif)
			}
			if !withGeocoder {
				if exif.City != "" || exif.State != "" || exif.Country != "" {
					t.Fatalf("place = %q/%q/%q, want empty", exif.City, exif.State, exif.Country)
				}
				return
			}
			if exif.City != "Tromso" || exif.State != "Troms" || exif.Country != "Norway" {
				t.Fatalf("place = %q/%q/%q, want Tromso/Troms/Norway", exif.City, exif.State, exif.Country)
			}
		})
	}
}

// TestGeoScannerIgnoresFilesWithoutGPS keeps the geocoder out of the path for the
// files it cannot answer: no coordinates, no lookup, no name.
func TestGeoScannerIgnoresFilesWithoutGPS(t *testing.T) {
	root := "immich/library"
	rel := root + "/alice/2023/plain.jpg"
	data := tinyJPEG(t)
	dav := &mockDAV{
		dirs: map[string][]storage.Entry{
			root:                 {{Name: "alice", IsDir: true}},
			root + "/alice":      {{Name: "2023", IsDir: true}},
			root + "/alice/2023": {{Name: "plain.jpg", Size: int64(len(data))}},
		},
		files: map[string][]byte{rel: data},
	}
	st := &mockStore{users: testUsers()}
	s := New(st, dav, testConfig(root))
	s.SetGeocoder(geoScannerIndex(t))
	if err := s.ScanSync(context.Background(), false); err != nil {
		t.Fatalf("ScanSync: %v", err)
	}
	if len(st.assets) != 1 {
		t.Fatalf("expected 1 asset, got %d", len(st.assets))
	}
	if exif := st.assets[0].Exif; exif == nil || exif.City != "" {
		t.Fatalf("place = %+v, want no city for a file without coordinates", exif)
	}
}
