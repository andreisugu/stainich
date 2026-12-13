package api

// Offline reverse geocoding, end to end. The geodata package has its own tests
// for the lookup itself; these drive the HTTP surface the mobile app uses and
// the two write paths that fill a place name in: upload and scan.
//
// Nothing here needs a network: a synthetic dump of three cities is built into a
// SQLite file in t.TempDir() and handed to api.Deps.Geo, which is exactly the
// wiring `stainich serve` does from <data_dir>/geodata.db.

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/jpeg"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/geodata"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// geoFixtureCities is the dump every test in this file builds from. The
// coordinates are the real ones so a rounding mistake in the grid shows up as a
// missing city rather than as a plausible neighbour.
const geoFixtureCities = "" +
	"3041903\tTromso\tTromso\tTromso\t69.64961\t18.95694\tP\tPPL\tNO\tNO.20\t20\t\t52436\t\t114\tNO\tEurope/Oslo\t2024-01-01\n" +
	"2610613\tReykjavik\tReykjavik\tReykjavik\t64.13548\t-21.89541\tP\tPPL\tIS\tIS.01\t01\t\t118918\t\t61\tIS\tAtlantic/Reykjavik\t2024-01-01\n" +
	"2988507\tParis\tParis\tParis\t48.85341\t2.34880\tP\tPPL\tFR\tFR.11\t11\t\t2138551\t\t42\tFR\tEurope/Paris\t2024-01-01\n"

const geoFixtureAdmin1 = "" +
	"NO.20\tTroms\tTroms\t1\n" +
	"IS.01\tCapital Region\tCapital Region\t2\n" +
	"FR.11\tIle-de-France\tIle-de-France\t3\n"

const geoFixtureCountries = "" +
	"#ISO\tISO3\tISO-Numeric\tfips\tCountry\tCapital\n" +
	"NO\tNOR\t578\tNO\tNorway\tOslo\n" +
	"IS\tISL\t352\tIC\tIceland\tReykjavik\n" +
	"FR\tFRA\t250\tFR\tFrance\tParis\n"

// geoTestIndex builds a geodata file in its own temporary directory and opens
// it. The returned path is <dir>/geodata.db, the name the server looks for, so
// the state endpoint's file name assertion is about production behaviour.
func geoTestIndex(t *testing.T) *geodata.Index {
	t.Helper()
	path := filepath.Join(t.TempDir(), "geodata.db")
	count, err := geodata.BuildFromGeoNames(
		strings.NewReader(geoFixtureCities),
		strings.NewReader(geoFixtureAdmin1),
		strings.NewReader(geoFixtureCountries),
		path,
	)
	if err != nil {
		t.Fatalf("BuildFromGeoNames: %v", err)
	}
	if count != 3 {
		t.Fatalf("BuildFromGeoNames wrote %d cities, want 3", count)
	}
	ix, err := geodata.Open(path)
	if err != nil {
		t.Fatalf("geodata.Open: %v", err)
	}
	t.Cleanup(func() { _ = ix.Close() })
	return ix
}

// geoTestServer is newSearchTestServer with a geocoder wired in. geo may be nil,
// which is the deployment without a dataset.
func geoTestServer(t *testing.T, geo *geodata.Index) (*httptest.Server, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "stainich.db"))
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	cfg := &config.Config{
		DataDir:           dir,
		UploadPrefix:      "immich/library",
		StreamBaseURL:     "https://media.example.com/stream",
		StreamTTLSeconds:  21600,
		DefaultStreamMode: "auto",
	}
	secrets := config.Secrets{WebDAVUser: "stainich", WebDAVPass: "secret"}
	if err := cfg.SaveSecrets(secrets); err != nil {
		t.Fatalf("save secrets: %v", err)
	}
	mock := w5NewMockDAV()
	t.Cleanup(mock.close)
	dav, err := storage.NewClient(mock.srv.URL, secrets.WebDAVUser, secrets.WebDAVPass,
		cfg.StreamBaseURL, "test-stream-secret", 6*time.Hour)
	if err != nil {
		t.Fatalf("new webdav client: %v", err)
	}
	handler := New(Deps{
		Config:  cfg,
		Secrets: &secrets,
		Store:   st,
		Storage: dav,
		Thumbs:  media.NewThumbCache(filepath.Join(dir, "thumbs")),
		Geo:     geo,
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv, st
}

// geoNewServer builds a server with a fresh index and signs up its admin.
func geoNewServer(t *testing.T) (*httptest.Server, *store.Store, string) {
	t.Helper()
	srv, st := geoTestServer(t, geoTestIndex(t))
	token, _ := signUpAdmin(t, srv.URL)
	return srv, st, token
}

// ---- synthetic EXIF ---------------------------------------------------------

// geoExifTag is one little-endian IFD record for the synthetic TIFF below.
type geoExifTag struct {
	id    uint16
	typ   uint16
	count uint32
	data  []byte
}

func geoRationals(vals ...[2]uint32) []byte {
	b := make([]byte, len(vals)*8)
	for i, v := range vals {
		binary.LittleEndian.PutUint32(b[i*8:], v[0])
		binary.LittleEndian.PutUint32(b[i*8+4:], v[1])
	}
	return b
}

// geoIFD writes one directory plus its out-of-line data and returns the number
// of bytes it occupies.
func geoPutIFD(buf []byte, off int, tags []geoExifTag) int {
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
	return dataOff - off
}

// geoGPSJPEG is a JPEG whose EXIF carries the given coordinate. The pixel data
// is a real 8x8 frame so the thumbnail step on upload succeeds; only the APP1
// segment is synthetic.
//
// The coordinate is split into degrees/minutes/seconds because that is the form
// a camera writes and the form media.ProbeHeader reads back through
// dmsToDecimal, so the assertion downstream is about the same conversion
// production performs.
func geoGPSJPEG(t *testing.T, lat, lon float64) []byte {
	t.Helper()
	latRef, lonRef := "N", "E"
	latDeg, lonDeg := lat, lon
	if lat < 0 {
		latRef = "S"
		latDeg = -lat
	}
	if lon < 0 {
		lonRef = "W"
		lonDeg = -lon
	}
	dms := func(v float64) [][2]uint32 {
		deg := uint32(v)
		minF := (v - float64(deg)) * 60
		min := uint32(minF)
		sec := (minF - float64(min)) * 60
		return [][2]uint32{{deg, 1}, {min, 1}, {uint32(sec * 10000), 10000}}
	}

	gps := []geoExifTag{
		{id: 0x0001, typ: 2, count: 2, data: []byte(latRef + "\x00")},
		{id: 0x0002, typ: 5, count: 3, data: geoRationals(dms(latDeg)...)},
		{id: 0x0003, typ: 2, count: 2, data: []byte(lonRef + "\x00")},
		{id: 0x0004, typ: 5, count: 3, data: geoRationals(dms(lonDeg)...)},
	}
	ifd0 := []geoExifTag{
		// GPSInfoIFDPointer, patched below once the GPS directory's offset is
		// known.
		{id: 0x8825, typ: 4, count: 1, data: make([]byte, 4)},
	}
	ifd0Off := 8
	gpsOff := ifd0Off + 2 + 12*len(ifd0) + 4
	tiff := make([]byte, 160+4*24)
	copy(tiff[0:2], "II")
	binary.LittleEndian.PutUint16(tiff[2:], 42)
	binary.LittleEndian.PutUint32(tiff[4:], uint32(ifd0Off))
	binary.LittleEndian.PutUint32(ifd0[0].data, uint32(gpsOff))
	geoPutIFD(tiff, ifd0Off, ifd0)
	geoPutIFD(tiff, gpsOff, gps)

	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	var pixels bytes.Buffer
	if err := jpeg.Encode(&pixels, img, nil); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	// Replace the encoded frame's own APP0 with the synthetic APP1: the probe
	// reads the first EXIF segment it finds and ignores JFIF.
	frame := pixels.Bytes()
	if len(frame) < 2 || frame[0] != 0xFF || frame[1] != 0xD8 {
		t.Fatalf("encoded jpeg has no SOI marker")
	}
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

// ---- discovery and state ----------------------------------------------------

// TestGeoServerFeaturesFollowsGeodataIndex pins the flag the app gates the map's
// place names on: true only while a dataset is loaded.
func TestGeoServerFeaturesFollowsGeodataIndex(t *testing.T) {
	plain := New(Deps{})
	if got := getServerJSON(t, plain, "/api/server/features")["reverseGeocoding"]; got != false {
		t.Fatalf("reverseGeocoding without a dataset = %#v, want false", got)
	}
	indexed := New(Deps{Geo: geoTestIndex(t)})
	if got := getServerJSON(t, indexed, "/api/server/features")["reverseGeocoding"]; got != true {
		t.Fatalf("reverseGeocoding with a dataset = %#v, want true", got)
	}
}

// TestGeoReverseGeocodingStateReportsTheFileAndBuildTime covers the admin page:
// the file name is the one the server opened and lastUpdate is the builder's
// timestamp, not the process start.
func TestGeoReverseGeocodingStateReportsTheFileAndBuildTime(t *testing.T) {
	srv, _, token := geoNewServer(t)
	resp, body := w5DoJSON(t, http.MethodGet, srv.URL+"/api/system-metadata/reverse-geocoding-state", token, nil, nil)
	w5RequireStatus(t, "reverse geocoding state", resp, http.StatusOK)
	state := w5DecodeMap(t, body)
	if got := state["lastImportFileName"]; got != "geodata.db" {
		t.Fatalf("lastImportFileName = %#v, want geodata.db", got)
	}
	lastUpdate, _ := state["lastUpdate"].(string)
	if lastUpdate == "" {
		t.Fatal("lastUpdate is empty; the builder records built_at")
	}
	if _, err := time.Parse(time.RFC3339, lastUpdate); err != nil {
		t.Fatalf("lastUpdate %q is not RFC 3339: %v", lastUpdate, err)
	}
}

// ---- /map/reverse-geocode ---------------------------------------------------

// TestGeoReverseGeocodeEndpoint is the route the map calls when the user drops a
// pin: one DTO for a point in a city, an empty array over open water, and a 400
// for anything that is not a coordinate.
func TestGeoReverseGeocodeEndpoint(t *testing.T) {
	srv, _, token := geoNewServer(t)
	base := srv.URL + "/api/map/reverse-geocode"

	resp, body := w5DoJSON(t, http.MethodGet, base+"?lat=69.64961&lon=18.95694", token, nil, nil)
	w5RequireStatus(t, "reverse geocode Tromso", resp, http.StatusOK)
	matches := w5DecodeArray(t, body)
	if len(matches) != 1 {
		t.Fatalf("Tromso matches = %d, want 1 (%s)", len(matches), body)
	}
	place, _ := matches[0].(map[string]any)
	if place["city"] != "Tromso" {
		t.Errorf("city = %#v, want Tromso", place["city"])
	}
	if place["state"] != "Troms" {
		t.Errorf("state = %#v, want Troms", place["state"])
	}
	if place["country"] != "Norway" {
		t.Errorf("country = %#v, want Norway", place["country"])
	}

	// A degree north of Tromso is sea; a guess there would be a name 100 km off.
	resp, body = w5DoJSON(t, http.MethodGet, base+"?lat=70.7&lon=19.0", token, nil, nil)
	w5RequireStatus(t, "reverse geocode ocean", resp, http.StatusOK)
	if matches := w5DecodeArray(t, body); len(matches) != 0 {
		t.Fatalf("ocean matches = %d, want 0", len(matches))
	}

	for _, query := range []string{
		"?lat=69.6",         // no longitude
		"?lon=18.9",         // no latitude
		"?lat=abc&lon=18.9", // not a number
		"?lat=91&lon=18.9",  // north of the pole
		"?lat=69.6&lon=181", // past the antimeridian
		"?lat=NaN&lon=18.9", // a projection artifact
		"?lat=Inf&lon=18.9", // another one
	} {
		resp, _ = w5DoJSON(t, http.MethodGet, base+query, token, nil, nil)
		w5RequireStatus(t, "reverse geocode "+query, resp, http.StatusBadRequest)
	}
}

// TestGeoReverseGeocodeRefusesWithoutDataset keeps the old answer: a server with
// no geodata file says so instead of returning an empty match, which the app
// would read as "open water".
func TestGeoReverseGeocodeRefusesWithoutDataset(t *testing.T) {
	srv, _ := geoTestServer(t, nil)
	token, _ := signUpAdmin(t, srv.URL)
	resp, body := w5DoJSON(t, http.MethodGet,
		srv.URL+"/api/map/reverse-geocode?lat=69.64961&lon=18.95694", token, nil, nil)
	w5RequireStatus(t, "reverse geocode without dataset", resp, http.StatusBadRequest)
	if !strings.Contains(string(body), "not configured") {
		t.Fatalf("body = %s, want a not-configured message", body)
	}
}

// ---- upload ----------------------------------------------------------------

// TestGeoUploadNamesPlaceAndFillsCityCounts is the path a phone backup takes: the
// file carries GPS, so the stored EXIF gains city/state/country and the place
// browser answers from asset_city_counts without a rebuild.
func TestGeoUploadNamesPlaceAndFillsCityCounts(t *testing.T) {
	srv, st, token := geoNewServer(t)
	created := time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)
	data := geoGPSJPEG(t, 69.64961, 18.95694)
	resp, body := w5UploadSidecar(t, srv.URL+"/api/assets", token, "tromso.jpg", created, data, nil)
	w5RequireStatus(t, "upload geotagged jpeg", resp, http.StatusCreated)
	assetID, _ := w5DecodeMap(t, body)["id"].(string)
	if assetID == "" {
		t.Fatalf("upload did not return an id: %s", body)
	}

	exif, err := st.GetAsset(assetID)
	if err != nil {
		t.Fatalf("read stored asset: %v", err)
	}
	// The coordinate round-trips through the degrees/minutes/seconds form the
	// camera writes, so it is compared to a tolerance rather than bit for bit.
	if exif.Exif.Latitude == nil || math.Abs(*exif.Exif.Latitude-69.64961) > 1e-4 {
		t.Fatalf("stored latitude = %v, want 69.64961", exif.Exif.Latitude)
	}
	if exif.Exif.City != "Tromso" || exif.Exif.State != "Troms" || exif.Exif.Country != "Norway" {
		t.Fatalf("stored place = %q/%q/%q, want Tromso/Troms/Norway", exif.Exif.City, exif.Exif.State, exif.Exif.Country)
	}

	// The place browser reads its counts from the trigger-maintained table, so a
	// city named on upload appears without any backfill.
	resp, body = w5DoJSON(t, http.MethodGet, srv.URL+"/api/search/cities", token, nil, nil)
	w5RequireStatus(t, "search cities", resp, http.StatusOK)
	cities := w5DecodeArray(t, body)
	if len(cities) != 1 {
		t.Fatalf("cities = %d, want 1 (%s)", len(cities), body)
	}
	city, _ := cities[0].(map[string]any)
	exifDTO, _ := city["exifInfo"].(map[string]any)
	if exifDTO["city"] != "Tromso" {
		t.Fatalf("search cities exifInfo.city = %#v, want Tromso (%s)", exifDTO["city"], body)
	}
}

// TestGeoUploadLeavesOpenWaterUnnamed is the other half: a coordinate with no
// city nearby stores the coordinates and no invented name, and the place browser
// stays empty rather than listing a blank city.
func TestGeoUploadLeavesOpenWaterUnnamed(t *testing.T) {
	srv, st, token := geoNewServer(t)
	created := time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)
	data := geoGPSJPEG(t, 0.5, -25.5) // mid-Atlantic
	resp, body := w5UploadSidecar(t, srv.URL+"/api/assets", token, "atlantic.jpg", created, data, nil)
	w5RequireStatus(t, "upload ocean jpeg", resp, http.StatusCreated)
	assetID, _ := w5DecodeMap(t, body)["id"].(string)
	exif, err := st.GetAsset(assetID)
	if err != nil {
		t.Fatalf("read stored asset: %v", err)
	}
	if exif.Exif.City != "" || exif.Exif.State != "" || exif.Exif.Country != "" {
		t.Fatalf("stored place = %q/%q/%q, want empty", exif.Exif.City, exif.Exif.State, exif.Exif.Country)
	}
	if exif.Exif.Latitude == nil || exif.Exif.Longitude == nil {
		t.Fatal("coordinates must survive a point with no city")
	}
}

// TestGeoUploadRespectsSidecarPosition is the interaction that is easy to get
// wrong: the sidecar corrects the position, and the stored city must describe the
// corrected position, not the one in the file's EXIF.
func TestGeoUploadRespectsSidecarPosition(t *testing.T) {
	srv, st, token := geoNewServer(t)
	created := time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)
	data := geoGPSJPEG(t, 0.5, -25.5) // the file says mid-Atlantic
	packet := []byte(`<x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF ` +
		`xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#">` +
		`<rdf:Description xmlns:exif="http://ns.adobe.com/exif/1.0/" ` +
		`exif:GPSLatitude="48,51.500N" exif:GPSLongitude="2,21.000E">` +
		`</rdf:Description></rdf:RDF></x:xmpmeta>`)
	resp, body := w5UploadSidecar(t, srv.URL+"/api/assets", token, "paris.jpg", created, data, packet)
	w5RequireStatus(t, "upload sidecar-corrected jpeg", resp, http.StatusCreated)
	assetID, _ := w5DecodeMap(t, body)["id"].(string)
	exif, err := st.GetAsset(assetID)
	if err != nil {
		t.Fatalf("read stored asset: %v", err)
	}
	if exif.Exif.City != "Paris" || exif.Exif.Country != "France" {
		t.Fatalf("stored place = %q/%q, want Paris/France: the sidecar's position wins",
			exif.Exif.City, exif.Exif.Country)
	}
}
