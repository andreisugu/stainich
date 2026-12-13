package importer

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/hex"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

const (
	testAdminID      = "11111111-1111-4111-8111-111111111111"
	testAssetImageID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	testAssetVideoID = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	testAlbumID      = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	testPersonID     = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
	testFaceID       = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	testChecksumHex  = "0123456789abcdef0123456789abcdef01234567"
)

type mockImportStore struct {
	users       []*store.User
	assets      []*store.Asset
	exifs       []*store.AssetExif
	encoded     map[string]string
	albums      []*store.Album
	albumUsers  []*store.AlbumUser
	albumAssets []*store.AlbumAsset
	people      []*store.Person
	faces       []*store.AssetFace
}

func (m *mockImportStore) UpsertImportedUser(u *store.User) error {
	m.users = append(m.users, u)
	return nil
}

func (m *mockImportStore) UpsertAsset(a *store.Asset) error {
	m.assets = append(m.assets, a)
	return nil
}

func (m *mockImportStore) UpsertAssetExif(ex *store.AssetExif) error {
	m.exifs = append(m.exifs, ex)
	return nil
}

func (m *mockImportStore) UpdateEncodedVideoPath(assetID, encPath string) error {
	if m.encoded == nil {
		m.encoded = map[string]string{}
	}
	m.encoded[assetID] = encPath
	return nil
}

func (m *mockImportStore) UpsertImportedAlbum(a *store.Album) error {
	m.albums = append(m.albums, a)
	return nil
}

func (m *mockImportStore) UpsertImportedAlbumUser(au *store.AlbumUser) error {
	m.albumUsers = append(m.albumUsers, au)
	return nil
}

func (m *mockImportStore) UpsertImportedAlbumAsset(aa *store.AlbumAsset) error {
	m.albumAssets = append(m.albumAssets, aa)
	return nil
}

func (m *mockImportStore) UpsertPerson(p *store.Person) error {
	m.people = append(m.people, p)
	return nil
}

func (m *mockImportStore) UpsertAssetFace(f *store.AssetFace) error {
	m.faces = append(m.faces, f)
	return nil
}

func copyStmt(table string, cols []string, rows ...string) string {
	var b strings.Builder
	b.WriteString("COPY public.")
	b.WriteString(table)
	b.WriteString(" (")
	for i, c := range cols {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(`"`)
		b.WriteString(c)
		b.WriteString(`"`)
	}
	b.WriteString(") FROM stdin;\n")
	for _, row := range rows {
		b.WriteString(row)
		b.WriteString("\n")
	}
	b.WriteString("\\.\n\n")
	return b.String()
}

func nullRow(cols []string) map[string]string {
	vals := make(map[string]string, len(cols))
	for _, c := range cols {
		vals[c] = `\N`
	}
	return vals
}

func buildRow(cols []string, vals map[string]string) string {
	fields := make([]string, len(cols))
	for i, c := range cols {
		fields[i] = vals[c]
	}
	return strings.Join(fields, "\t")
}

func buildDump() string {
	var b strings.Builder
	b.WriteString("--\n-- PostgreSQL database dump\n--\n\n")
	b.WriteString("SET statement_timeout = 0;\nSELECT pg_catalog.set_config('search_path', '', false);\n\n")
	b.WriteString("CREATE TABLE public.asset (id uuid NOT NULL, \"ownerId\" uuid);\n")
	b.WriteString("ALTER TABLE public.asset OWNER TO immich;\n\n")

	userCols := []string{"id", "email", "name", "password", "isAdmin", "storageLabel", "quotaSizeInBytes", "createdAt", "updatedAt"}
	u := nullRow(userCols)
	u["id"] = testAdminID
	u["email"] = "admin@example.com"
	u["name"] = "Admin"
	u["password"] = "$2b$10$abcdefghijklmnopqrstuv"
	u["isAdmin"] = "t"
	u["storageLabel"] = "admin"
	u["createdAt"] = "2024-01-01 10:00:00+00"
	u["updatedAt"] = "2024-01-02 10:00:00+00"
	b.WriteString(copyStmt(`"user"`, userCols, buildRow(userCols, u)))

	assetCols := []string{
		"id", "deviceAssetId", "ownerId", "deviceId", "type", "originalPath",
		"originalFileName", "originalMimeType", "thumbhash", "fileCreatedAt",
		"fileModifiedAt", "localDateTime", "updatedAt", "isFavorite",
		"isArchived", "isTrashed", "duration", "checksum", "isExternal",
	}
	a1 := nullRow(assetCols)
	a1["id"] = testAssetImageID
	a1["deviceAssetId"] = "device-a1"
	a1["ownerId"] = testAdminID
	a1["deviceId"] = "phone"
	a1["type"] = "IMAGE"
	a1["originalPath"] = "/data/library/ab/cd/" + testAssetImageID + ".jpg"
	a1["originalFileName"] = "IMG_0001.jpg"
	a1["originalMimeType"] = "image/jpeg"
	a1["thumbhash"] = `\\x0102ff`
	a1["fileCreatedAt"] = "2024-05-01 12:34:56.123+00"
	a1["fileModifiedAt"] = "2024-05-02 08:00:00+00"
	a1["localDateTime"] = "2024-05-01 12:34:56.123"
	a1["updatedAt"] = "2024-05-02 08:00:00+00"
	a1["isFavorite"] = "t"
	a1["isArchived"] = "f"
	a1["isTrashed"] = "f"
	a1["checksum"] = `\\x` + testChecksumHex
	a1["isExternal"] = "f"

	a2 := nullRow(assetCols)
	a2["id"] = testAssetVideoID
	a2["deviceAssetId"] = "device-a2"
	a2["ownerId"] = testAdminID
	a2["deviceId"] = "phone"
	a2["type"] = "VIDEO"
	a2["originalPath"] = "/usr/src/app/library/ab/cd/" + testAssetVideoID + ".mp4"
	a2["originalFileName"] = "clip.mp4"
	a2["originalMimeType"] = "video/mp4"
	a2["fileCreatedAt"] = "2024-06-01 09:00:00+00"
	a2["fileModifiedAt"] = "2024-06-01 09:00:00+00"
	a2["localDateTime"] = "2024-06-01 09:00:00"
	a2["updatedAt"] = "2024-06-01 09:05:00+00"
	a2["isFavorite"] = "f"
	a2["isArchived"] = "f"
	a2["isTrashed"] = "f"
	a2["duration"] = "0:00:12.345"
	a2["isExternal"] = "f"
	b.WriteString(copyStmt("asset", assetCols, buildRow(assetCols, a1), buildRow(assetCols, a2)))

	exifCols := []string{
		"assetId", "description", "exifImageWidth", "exifImageHeight",
		"fileSizeInByte", "orientation", "dateTimeOriginal", "modifyDate",
		"timeZone", "latitude", "longitude", "city", "state", "country",
		"make", "model", "lensModel", "fNumber", "focalLength", "iso",
		"exposureTime", "rating", "fps", "updatedAt",
	}
	e := nullRow(exifCols)
	e["assetId"] = testAssetImageID
	e["description"] = `Sunset\tin Paris`
	e["exifImageWidth"] = "4032"
	e["exifImageHeight"] = "3024"
	e["fileSizeInByte"] = "2048000"
	e["orientation"] = "1"
	e["dateTimeOriginal"] = "2024-05-01 12:34:56+00"
	e["timeZone"] = "Europe/Paris"
	e["latitude"] = "48.8584"
	e["longitude"] = "2.2945"
	e["city"] = "Paris"
	e["country"] = "France"
	e["make"] = "Apple"
	e["model"] = "iPhone 15"
	e["fNumber"] = "1.78"
	e["focalLength"] = "6.86"
	e["iso"] = "100"
	e["exposureTime"] = "1/120"
	e["updatedAt"] = "2024-05-02 08:00:00+00"
	b.WriteString(copyStmt("asset_exif", exifCols, buildRow(exifCols, e)))

	fileCols := []string{"id", "assetId", "path", "type", "createdAt", "updatedAt"}
	f1 := nullRow(fileCols)
	f1["id"] = "f1111111-1111-4111-8111-111111111111"
	f1["assetId"] = testAssetImageID
	f1["path"] = "/data/library/ab/cd/" + testAssetImageID + ".jpg"
	f1["type"] = "original"
	f1["createdAt"] = "2024-05-01 12:00:00+00"
	f1["updatedAt"] = "2024-05-01 12:00:00+00"

	f2 := nullRow(fileCols)
	f2["id"] = "f2222222-2222-4222-8222-222222222222"
	f2["assetId"] = testAssetVideoID
	f2["path"] = "/data/encoded-video/ab/cd/" + testAssetVideoID + ".mp4"
	f2["type"] = "encoded-video"
	f2["createdAt"] = "2024-06-01 09:10:00+00"
	f2["updatedAt"] = "2024-06-01 09:10:00+00"
	b.WriteString(copyStmt("asset_file", fileCols, buildRow(fileCols, f1), buildRow(fileCols, f2)))

	albumCols := []string{"id", "ownerId", "albumName", "description", "albumThumbnailAssetId", "isActivityEnabled", "order", "createdAt", "updatedAt"}
	al := nullRow(albumCols)
	al["id"] = testAlbumID
	al["ownerId"] = testAdminID
	al["albumName"] = "Summer"
	al["description"] = "Holidays"
	al["albumThumbnailAssetId"] = testAssetImageID
	al["isActivityEnabled"] = "t"
	al["order"] = "asc"
	al["createdAt"] = "2024-05-01 10:00:00+00"
	al["updatedAt"] = "2024-05-02 10:00:00+00"
	b.WriteString(copyStmt("album", albumCols, buildRow(albumCols, al)))

	auCols := []string{"albumId", "userId", "role", "createdAt", "updatedAt"}
	au := nullRow(auCols)
	au["albumId"] = testAlbumID
	au["userId"] = testAdminID
	au["role"] = "editor"
	au["createdAt"] = "2024-05-01 10:00:00+00"
	au["updatedAt"] = "2024-05-02 10:00:00+00"
	b.WriteString(copyStmt("album_user", auCols, buildRow(auCols, au)))

	aaCols := []string{"albumId", "assetId", "createdAt", "updatedAt"}
	aa := nullRow(aaCols)
	aa["albumId"] = testAlbumID
	aa["assetId"] = testAssetImageID
	aa["createdAt"] = "2024-05-01 10:00:00+00"
	aa["updatedAt"] = "2024-05-02 10:00:00+00"
	b.WriteString(copyStmt("album_asset", aaCols, buildRow(aaCols, aa)))

	personCols := []string{"personGroupId", "ownerId", "name", "birthDate", "isHidden", "isFavorite", "color", "createdAt", "updatedAt"}
	p := nullRow(personCols)
	p["personGroupId"] = testPersonID
	p["ownerId"] = testAdminID
	p["name"] = "Alice"
	p["isHidden"] = "f"
	p["isFavorite"] = "t"
	p["color"] = "#6b7280"
	p["createdAt"] = "2024-02-01 10:00:00+00"
	p["updatedAt"] = "2024-03-01 10:00:00+00"
	b.WriteString(copyStmt("person", personCols, buildRow(personCols, p)))

	faceCols := []string{
		"id", "assetId", "personId", "imageWidth", "imageHeight",
		"boundingBoxX1", "boundingBoxY1", "boundingBoxX2", "boundingBoxY2",
		"sourceType", "isVisible", "deletedAt", "updatedAt",
	}
	face := nullRow(faceCols)
	face["id"] = testFaceID
	face["assetId"] = testAssetImageID
	face["personId"] = testPersonID
	face["imageWidth"] = "4032"
	face["imageHeight"] = "3024"
	face["boundingBoxX1"] = "100"
	face["boundingBoxY1"] = "200"
	face["boundingBoxX2"] = "300"
	face["boundingBoxY2"] = "400"
	face["sourceType"] = "machine-learning"
	face["isVisible"] = "t"
	face["updatedAt"] = "2024-05-02 08:00:00+00"
	b.WriteString(copyStmt("asset_face", faceCols, buildRow(faceCols, face)))

	// A 260 KB embedding row in a table Stainich does not import. The importer
	// must drain it in 64 KiB chunks without retaining it.
	embedding := strings.Repeat("0.123456789,", 22000)
	b.WriteString(copyStmt("smart_search", []string{"id", "assetId", "embedding"},
		strings.Join([]string{"99999999-9999-4999-8999-999999999999", testAssetImageID, embedding}, "\t")))

	b.WriteString("--\n-- PostgreSQL database dump complete\n--\n")
	return b.String()
}

func gzipString(t *testing.T, s string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write([]byte(s)); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func TestImportImmichDump(t *testing.T) {
	dump := buildDump()
	gz := gzipString(t, dump)
	st := &mockImportStore{}

	sum, err := ImportImmichDump(context.Background(), bytes.NewReader(gz), true, st, Options{})
	if err != nil {
		t.Fatalf("ImportImmichDump: %v", err)
	}
	want := Summary{Users: 1, Assets: 2, Exifs: 1, Albums: 1, AlbumUsers: 1, AlbumAssets: 1, People: 1, Faces: 1, EncodedMapped: 1, SkippedTables: 1}
	if sum != want {
		t.Fatalf("summary = %+v, want %+v", sum, want)
	}

	if len(st.assets) != 2 {
		t.Fatalf("got %d assets, want 2", len(st.assets))
	}
	byID := map[string]*store.Asset{}
	for _, a := range st.assets {
		byID[a.ID] = a
	}

	img := byID[testAssetImageID]
	if img == nil {
		t.Fatal("image asset missing")
	}
	if img.Type != "IMAGE" {
		t.Errorf("image Type = %q", img.Type)
	}
	if wantPath := "immich/library/ab/cd/" + testAssetImageID + ".jpg"; img.OriginalPath != wantPath {
		t.Errorf("image OriginalPath = %q, want %q", img.OriginalPath, wantPath)
	}
	rawChecksum, _ := hex.DecodeString(testChecksumHex)
	if wantChecksum := base64.StdEncoding.EncodeToString(rawChecksum); img.Checksum != wantChecksum {
		t.Errorf("Checksum = %q, want %q", img.Checksum, wantChecksum)
	}
	if wantThumb := base64.StdEncoding.EncodeToString([]byte{0x01, 0x02, 0xff}); img.Thumbhash != wantThumb {
		t.Errorf("Thumbhash = %q, want %q", img.Thumbhash, wantThumb)
	}
	if img.DurationMs != nil {
		t.Errorf("image DurationMs = %v, want nil", *img.DurationMs)
	}
	if !img.IsFavorite {
		t.Error("image IsFavorite = false")
	}
	wantLocal := time.Date(2024, 5, 1, 12, 34, 56, 123000000, time.UTC)
	if !img.LocalDateTime.Equal(wantLocal) {
		t.Errorf("LocalDateTime = %v, want %v", img.LocalDateTime, wantLocal)
	}

	video := byID[testAssetVideoID]
	if video == nil {
		t.Fatal("video asset missing")
	}
	if wantPath := "immich/library/ab/cd/" + testAssetVideoID + ".mp4"; video.OriginalPath != wantPath {
		t.Errorf("video OriginalPath = %q, want %q", video.OriginalPath, wantPath)
	}
	if video.DurationMs == nil || *video.DurationMs != 12345 {
		t.Errorf("video DurationMs = %v, want 12345", video.DurationMs)
	}
	if video.Type != "VIDEO" {
		t.Errorf("video Type = %q", video.Type)
	}

	if len(st.exifs) != 1 {
		t.Fatalf("got %d exifs, want 1", len(st.exifs))
	}
	exif := st.exifs[0]
	if exif.AssetID != testAssetImageID {
		t.Errorf("exif AssetID = %q", exif.AssetID)
	}
	if exif.Description != "Sunset\tin Paris" {
		t.Errorf("exif Description = %q", exif.Description)
	}
	if exif.City != "Paris" || exif.Country != "France" {
		t.Errorf("exif city/country = %q/%q", exif.City, exif.Country)
	}
	if exif.Latitude == nil || *exif.Latitude != 48.8584 {
		t.Errorf("exif Latitude = %v", exif.Latitude)
	}
	if exif.ISO == nil || *exif.ISO != 100 {
		t.Errorf("exif ISO = %v", exif.ISO)
	}
	if exif.FileSizeInByte == nil || *exif.FileSizeInByte != 2048000 {
		t.Errorf("exif FileSizeInByte = %v", exif.FileSizeInByte)
	}

	if got := st.encoded[testAssetVideoID]; got != "immich/encoded-video/ab/cd/"+testAssetVideoID+".mp4" {
		t.Errorf("encoded path = %q", got)
	}

	if len(st.albums) != 1 || st.albums[0].Name != "Summer" || st.albums[0].Order != "asc" {
		t.Errorf("albums = %+v", st.albums)
	}
	if len(st.albumUsers) != 1 || st.albumUsers[0].Role != "editor" {
		t.Errorf("albumUsers = %+v", st.albumUsers)
	}
	if len(st.albumAssets) != 1 || st.albumAssets[0].AssetID != testAssetImageID {
		t.Errorf("albumAssets = %+v", st.albumAssets)
	}
	if len(st.people) != 1 || st.people[0].ID != testPersonID || st.people[0].Name != "Alice" {
		t.Errorf("people = %+v", st.people)
	}
	if len(st.faces) != 1 {
		t.Fatalf("faces = %+v", st.faces)
	}
	if st.faces[0].PersonID == nil || *st.faces[0].PersonID != testPersonID {
		t.Errorf("face PersonID = %v", st.faces[0].PersonID)
	}
	if st.faces[0].BoundingBoxX2 != 300 || st.faces[0].ImageWidth != 4032 {
		t.Errorf("face box = %+v", st.faces[0])
	}
	if len(st.users) != 1 || st.users[0].PasswordHash != "$2b$10$abcdefghijklmnopqrstuv" {
		t.Errorf("users = %+v", st.users)
	}
}

func TestImportImmichDumpDryRun(t *testing.T) {
	gz := gzipString(t, buildDump())
	st := &mockImportStore{}

	sum, err := ImportImmichDump(context.Background(), bytes.NewReader(gz), true, st, Options{DryRun: true})
	if err != nil {
		t.Fatalf("ImportImmichDump: %v", err)
	}
	if sum.Assets != 2 || sum.Users != 1 || sum.Faces != 1 {
		t.Fatalf("summary = %+v", sum)
	}
	if len(st.users) != 0 || len(st.assets) != 0 || len(st.albums) != 0 || len(st.people) != 0 {
		t.Fatalf("dry run wrote data: %+v", st)
	}
}

func TestImportSkipsHugeTableConstantMemory(t *testing.T) {
	gz := gzipString(t, buildDump())

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	st := &mockImportStore{}
	sum, err := ImportImmichDump(context.Background(), bytes.NewReader(gz), true, st, Options{})
	if err != nil {
		t.Fatalf("ImportImmichDump: %v", err)
	}

	runtime.ReadMemStats(&after)
	if sum.SkippedTables != 1 {
		t.Fatalf("SkippedTables = %d, want 1", sum.SkippedTables)
	}
	if sum.Errors != 0 {
		t.Fatalf("Errors = %d", sum.Errors)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 16<<20 {
		t.Fatalf("import allocated %d bytes, want < 16 MiB", allocated)
	}
}

func TestImportImmichDumpFile(t *testing.T) {
	gz := gzipString(t, buildDump())
	filename := t.TempDir() + "/immich.sql.gz"
	if err := os.WriteFile(filename, gz, 0o600); err != nil {
		t.Fatalf("write dump: %v", err)
	}
	st := &mockImportStore{}
	sum, err := ImportImmichDumpFile(context.Background(), filename, st, Options{})
	if err != nil {
		t.Fatalf("ImportImmichDumpFile: %v", err)
	}
	if sum.Assets != 2 || sum.Users != 1 {
		t.Fatalf("summary = %+v", sum)
	}
}

func TestRemapPath(t *testing.T) {
	cases := []struct {
		name string
		in   string
		opts Options
		want string
	}{
		{name: "immich library", in: "/data/library/ab/cd/x.jpg", want: "immich/library/ab/cd/x.jpg"},
		{name: "immich upload library", in: "upload/library/ab/cd/x.jpg", want: "immich/library/ab/cd/x.jpg"},
		{name: "encoded", in: "/data/encoded-video/ab/cd/x.mp4", want: "immich/encoded-video/ab/cd/x.mp4"},
		{name: "encoded upload", in: "upload/encoded-video/x.mp4", want: "immich/encoded-video/x.mp4"},
		{name: "mount via custom prefix", in: "/mnt/photos/2020/x.jpg",
			opts: Options{PathPrefixes: map[string]string{"/mnt/photos": "external"}},
			want: "external/2020/x.jpg"},
		{name: "mount unmapped stays absolute", in: "/mnt/photos/2020/x.jpg", want: "/mnt/photos/2020/x.jpg"},
		{name: "usr src app library", in: "/usr/src/app/library/ab/cd/x.jpg", want: "immich/library/ab/cd/x.jpg"},
		{name: "external", in: "/usr/src/app/external/2021/x.jpg", want: "external/2021/x.jpg"},
		{name: "gallery anywhere", in: "/srv/photos/Gallery/trip/x.jpg", want: "external/trip/x.jpg"},
		{name: "unmapped unchanged", in: "/srv/other/x.jpg", want: "/srv/other/x.jpg"},
		{name: "custom prefix", in: "/data/library/ab/x.jpg", opts: Options{PathPrefixes: map[string]string{"/data/library": "Custom/Lib"}}, want: "Custom/Lib/ab/x.jpg"},
		{
			name: "longest custom prefix",
			in:   "/data/library/special/a.jpg",
			opts: Options{PathPrefixes: map[string]string{
				"/data/library/":         "Short/",
				"/data/library/special/": "Special/",
			}},
			want: "Special/a.jpg",
		},
		{name: "empty", in: "", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RemapPath(tc.in, tc.opts); got != tc.want {
				t.Fatalf("RemapPath(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestParseDurationMs(t *testing.T) {
	check := func(raw string, want *int64) {
		t.Helper()
		got := parseDurationMs(raw)
		if want == nil {
			if got != nil {
				t.Fatalf("parseDurationMs(%q) = %d, want nil", raw, *got)
			}
			return
		}
		if got == nil || *got != *want {
			t.Fatalf("parseDurationMs(%q) = %v, want %d", raw, got, *want)
		}
	}
	interval := int64(12345)
	integer := int64(5000)
	long := int64(3723000)
	negative := int64(-1500)
	check(`0:00:12.345`, &interval)
	check(`5000`, &integer)
	check(`1:02:03`, &long)
	check(`-0:00:01.500`, &negative)
	check(`\N`, nil)
	check(``, nil)
}

func TestUnescapeCopy(t *testing.T) {
	if got := unescapeCopy(`a\tb\nc\\d`); got != "a\tb\nc\\d" {
		t.Fatalf("unescapeCopy = %q", got)
	}
	hx := byteaBase64(`\x0102`)
	if hx != base64.StdEncoding.EncodeToString([]byte{0x01, 0x02}) {
		t.Fatalf("byteaBase64 = %q", hx)
	}
	hx2 := byteaBase64(`\\x0102`)
	if hx2 != hx {
		t.Fatalf("escaped byteaBase64 = %q, want %q", hx2, hx)
	}
}

func TestParseCopyHeaderVariants(t *testing.T) {
	table, cols, ok := parseCopyHeader(`COPY public.user (id, "storageLabel", email) FROM stdin;`)
	if !ok || normalizeTable(table) != "user" || len(cols) != 3 {
		t.Fatalf("unquoted header parsed as table=%q cols=%v ok=%v", table, cols, ok)
	}
	if unquoteIdent(cols[1]) != "storageLabel" {
		t.Fatalf("column = %q, want storageLabel", unquoteIdent(cols[1]))
	}

	table, cols, ok = parseCopyHeader(`COPY public."user" ("id", "email") FROM stdin;`)
	if !ok || normalizeTable(table) != "user" || len(cols) != 2 {
		t.Fatalf("quoted header parsed as table=%q cols=%v ok=%v", table, cols, ok)
	}
	if unquoteIdent(cols[0]) != "id" || unquoteIdent(cols[1]) != "email" {
		t.Fatalf("quoted columns = %v", cols)
	}
}

// TestDefaultPathPrefixesFollowConfig pins the contract the CLI relies on:
// import-immich maps Immich's own layout onto the configured upload and
// encoded-video trees, and falls back to the neutral defaults when a tree is
// left unset.
func TestDefaultPathPrefixesFollowConfig(t *testing.T) {
	configured := Options{PathPrefixes: DefaultPathPrefixes("library/photos", "videos/encoded")}
	cases := []struct {
		in   string
		want string
	}{
		{"/data/library/a.jpg", "library/photos/a.jpg"},
		{"upload/library/a.jpg", "library/photos/a.jpg"},
		{"/usr/src/app/library/a.jpg", "library/photos/a.jpg"},
		{"/data/encoded-video/a.mp4", "videos/encoded/a.mp4"},
		{"upload/encoded-video/a.mp4", "videos/encoded/a.mp4"},
	}
	for _, tc := range cases {
		if got := RemapPath(tc.in, configured); got != tc.want {
			t.Errorf("RemapPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	fallback := Options{PathPrefixes: DefaultPathPrefixes("", "")}
	if got := RemapPath("/data/library/a.jpg", fallback); got != "immich/library/a.jpg" {
		t.Errorf("fallback upload map = %q, want %q", got, "immich/library/a.jpg")
	}
	if got := RemapPath("/data/encoded-video/a.mp4", fallback); got != "immich/encoded-video/a.mp4" {
		t.Errorf("fallback encoded map = %q, want %q", got, "immich/encoded-video/a.mp4")
	}
}
