package geodata

import (
	"database/sql"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fixtureCity is one row of a synthetic cities dump. Coordinates are chosen to
// exercise the grid, not to be the real position of the named place.
type fixtureCity struct {
	name   string
	lat    float64
	lon    float64
	cc     string
	admin1 string
	pop    int
}

// citiesTSV renders the columns cities500.txt documents, with the ones the
// builder ignores left in place so the column indices under test are the real
// ones.
func citiesTSV(rows []fixtureCity) string {
	var b strings.Builder
	for i, row := range rows {
		fields := make([]string, 19)
		fields[0] = strconv.Itoa(1000 + i)
		fields[1] = row.name
		fields[2] = strings.ToLower(row.name)
		fields[4] = strconv.FormatFloat(row.lat, 'f', 5, 64)
		fields[5] = strconv.FormatFloat(row.lon, 'f', 5, 64)
		fields[6] = "P"
		fields[7] = "PPL"
		fields[8] = row.cc
		fields[10] = row.admin1
		fields[14] = strconv.Itoa(row.pop)
		fields[18] = "2024-01-01"
		b.WriteString(strings.Join(fields, "\t"))
		b.WriteString("\n")
	}
	return b.String()
}

const admin1Fixture = "" +
	"NO.20\tTroms\tTroms\t1\n" +
	"NO.03\tOslo\tOslo\t2\n" +
	"IS.01\tCapital Region\tCapital Region\t3\n" +
	"FJ.03\tNorthern\tNorthern\t4\n"

const countryFixture = "" +
	"#ISO\tISO3\tISO-Numeric\tfips\tCountry\tCapital\n" +
	"NO\tNOR\t578\tNO\tNorway\tOslo\n" +
	"IS\tISL\t352\tIC\tIceland\tReykjavik\n" +
	"FJ\tFJI\t242\tFJ\tFiji\tSuva\n" +
	"GH\tGHA\t288\tGH\tGhana\tAccra\n"

// buildTestIndex builds a database from the given rows and opens it, failing the
// test on any error.
func buildTestIndex(tb testing.TB, rows []fixtureCity) *Index {
	tb.Helper()
	path := filepath.Join(tb.TempDir(), "geodata.db")
	count, err := BuildFromGeoNames(
		strings.NewReader(citiesTSV(rows)),
		strings.NewReader(admin1Fixture),
		strings.NewReader(countryFixture),
		path,
	)
	if err != nil {
		tb.Fatalf("BuildFromGeoNames: %v", err)
	}
	if count != len(rows) {
		tb.Fatalf("BuildFromGeoNames wrote %d rows, want %d", count, len(rows))
	}
	ix, err := Open(path)
	if err != nil {
		tb.Fatalf("Open: %v", err)
	}
	tb.Cleanup(func() {
		if err := ix.Close(); err != nil {
			tb.Errorf("Close: %v", err)
		}
	})
	return ix
}

// TestReverseGeocodeResolvesCityStateCountry is the round trip: a dump goes in,
// an exact hit comes out with the state and country names resolved through the
// two optional files.
func TestReverseGeocodeResolvesCityStateCountry(t *testing.T) {
	ix := buildTestIndex(t, []fixtureCity{
		{name: "Tromso", lat: 69.6496, lon: 18.9569, cc: "NO", admin1: "20", pop: 52436},
	})
	if got := ix.Count(); got != 1 {
		t.Fatalf("Count = %d, want 1", got)
	}
	if ix.Path() == "" {
		t.Fatal("Path is empty")
	}
	place, ok := ix.ReverseGeocode(69.6496, 18.9569)
	if !ok {
		t.Fatal("ReverseGeocode found nothing at the city's own coordinate")
	}
	if place.City != "Tromso" {
		t.Errorf("City = %q, want %q", place.City, "Tromso")
	}
	if place.State != "Troms" {
		t.Errorf("State = %q, want %q", place.State, "Troms")
	}
	if place.Country != "Norway" {
		t.Errorf("Country = %q, want %q", place.Country, "Norway")
	}
	if place.DistanceKM != 0 {
		t.Errorf("DistanceKM = %v, want 0", place.DistanceKM)
	}
}

// TestReverseGeocodeAntimeridian asks from the west side of the 180° meridian
// for a city listed at +179.95°, which is ten kilometres east of the query and
// half a world away in naive coordinate arithmetic.
func TestReverseGeocodeAntimeridian(t *testing.T) {
	ix := buildTestIndex(t, []fixtureCity{
		{name: "Taveuni", lat: -16.8, lon: 179.95, cc: "FJ", admin1: "03", pop: 1200},
	})
	place, ok := ix.ReverseGeocode(-16.8, -179.95)
	if !ok {
		t.Fatal("ReverseGeocode missed a city across the antimeridian")
	}
	if place.City != "Taveuni" {
		t.Errorf("City = %q, want %q", place.City, "Taveuni")
	}
	if place.DistanceKM < 10 || place.DistanceKM > 11.5 {
		t.Errorf("DistanceKM = %v, want about 10.7 (the two cells are neighbours)", place.DistanceKM)
	}
}

// TestReverseGeocodeHighLatitude covers the longitude span widening: at 69°N a
// 0.25° cell is 9.7 km wide, so a city three cells east is only 21 km away and
// a 3x3 block would never see it.
func TestReverseGeocodeHighLatitude(t *testing.T) {
	ix := buildTestIndex(t, []fixtureCity{
		{name: "Tromso", lat: 69.6496, lon: 18.9569, cc: "NO", admin1: "20", pop: 52436},
		{name: "Reykjavik", lat: 64.1355, lon: -21.8954, cc: "IS", admin1: "01", pop: 118918},
	})
	if want, got := 3, lonRadiusFor(69.6496); got != want {
		t.Fatalf("lonRadiusFor(69.6496) = %d, want %d", got, want)
	}
	place, ok := ix.ReverseGeocode(69.6496, 19.5)
	if !ok {
		t.Fatal("ReverseGeocode missed Tromso three longitude cells east")
	}
	if place.City != "Tromso" {
		t.Errorf("City = %q, want %q", place.City, "Tromso")
	}
	if place.DistanceKM < 20 || place.DistanceKM > 22 {
		t.Errorf("DistanceKM = %v, want about 21", place.DistanceKM)
	}
	place, ok = ix.ReverseGeocode(64.1355, -21.8954)
	if !ok || place.City != "Reykjavik" {
		t.Fatalf("ReverseGeocode at Reykjavik = %+v, %v; want Reykjavik", place, ok)
	}
}

// TestReverseGeocodeOpenOceanReturnsNothing is the null island case with no
// special-casing: (0, 0) is 600 km from the nearest fixture, so the radius says
// no.
func TestReverseGeocodeOpenOceanReturnsNothing(t *testing.T) {
	ix := buildTestIndex(t, []fixtureCity{
		{name: "Accra", lat: 5.556, lon: -0.1969, cc: "GH", pop: 2029143},
	})
	for _, point := range [][2]float64{
		{0, 0},
		{-40.0, -30.0},
		{-16.5, -150.0},
	} {
		if place, ok := ix.ReverseGeocode(point[0], point[1]); ok {
			t.Errorf("ReverseGeocode(%v, %v) = %+v, want no place", point[0], point[1], place)
		}
	}
}

// TestReverseGeocodeRuralFallback covers the second pass: a town 66 km south of
// the query sits two cells out, outside the 3x3 block, and inside the radius.
// The town at 111 km is outside the radius and must stay unmatched even after
// the expansion.
func TestReverseGeocodeRuralFallback(t *testing.T) {
	ix := buildTestIndex(t, []fixtureCity{
		{name: "Nordby", lat: 60.0, lon: 10.0, cc: "NO", admin1: "03", pop: 800},
	})
	if latCellOf(60.6)-latCellOf(60.0) != 2 {
		t.Fatalf("fixture does not exercise the fallback ring: cells %d and %d", latCellOf(60.6), latCellOf(60.0))
	}
	place, ok := ix.ReverseGeocode(60.6, 10.0)
	if !ok {
		t.Fatal("ReverseGeocode missed a town in the ±2 cell ring")
	}
	if place.City != "Nordby" {
		t.Errorf("City = %q, want %q", place.City, "Nordby")
	}
	if place.DistanceKM < 60 || place.DistanceKM > 73 {
		t.Errorf("DistanceKM = %v, want about 66.7", place.DistanceKM)
	}
	if place, ok := ix.ReverseGeocode(61.0, 10.0); ok {
		t.Errorf("ReverseGeocode(61.0, 10.0) = %+v, want no place at 111 km", place)
	}
}

// TestReverseGeocodeTieBreakByPopulation pins the tie-break: two names at one
// coordinate are the same distance away, and the answer is the larger place.
func TestReverseGeocodeTieBreakByPopulation(t *testing.T) {
	ix := buildTestIndex(t, []fixtureCity{
		{name: "Springfield", lat: 40.0, lon: -75.0, cc: "NO", pop: 100},
		{name: "Shelbyville", lat: 40.0, lon: -75.0, cc: "NO", pop: 90000},
	})
	place, ok := ix.ReverseGeocode(40.0, -75.0)
	if !ok {
		t.Fatal("ReverseGeocode found nothing")
	}
	if place.City != "Shelbyville" {
		t.Errorf("City = %q, want %q (equal distance, higher population)", place.City, "Shelbyville")
	}
}

// TestReverseGeocodeRejectsInvalidCoordinates covers what a projection or a
// missing GPS fix hands over.
func TestReverseGeocodeRejectsInvalidCoordinates(t *testing.T) {
	ix := buildTestIndex(t, []fixtureCity{
		{name: "Tromso", lat: 69.6496, lon: 18.9569, cc: "NO", admin1: "20", pop: 52436},
	})
	for _, point := range [][2]float64{
		{math.NaN(), 18.9},
		{69.6, math.NaN()},
		{math.Inf(1), 18.9},
		{69.6, math.Inf(-1)},
		{90.1, 18.9},
		{-90.1, 18.9},
		{69.6, 180.1},
		{69.6, -180.1},
	} {
		if place, ok := ix.ReverseGeocode(point[0], point[1]); ok {
			t.Errorf("ReverseGeocode(%v, %v) = %+v, want no place", point[0], point[1], place)
		}
	}
}

// TestQueryPlanUsesIndex is the anti-regression for the whole design: a plan
// that scans geocities would still answer correctly while going from tens of
// microseconds to milliseconds.
func TestQueryPlanUsesIndex(t *testing.T) {
	ix := buildTestIndex(t, []fixtureCity{
		{name: "Tromso", lat: 69.6496, lon: 18.9569, cc: "NO", admin1: "20", pop: 52436},
	})
	const want = "SEARCH geocities USING INDEX idx_geocities_cell (lat_cell=? AND lon_cell=?)"
	// Every neighbourhood size the engine can ask for, including the widest:
	// a 3x3 block at the equator and the 5x13 block a high-latitude fallback
	// produces.
	for _, cells := range []int{9, 21, 35, 65} {
		args := make([]any, 0, cells*2)
		for i := 0; i < cells*2; i++ {
			args = append(args, i)
		}
		// The driver binds every placeholder even for a plan, so the cell
		// arguments are supplied; any cell produces the same plan.
		rows, err := ix.db.Query("EXPLAIN QUERY PLAN "+ix.lookupQuery(cells), args...)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN for %d cells: %v", cells, err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, aux int
			var detail string
			if err := rows.Scan(&id, &parent, &aux, &detail); err != nil {
				rows.Close()
				t.Fatalf("scan plan row: %v", err)
			}
			plan = append(plan, detail)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			t.Fatalf("read plan: %v", err)
		}
		joined := strings.Join(plan, "\n")
		if !strings.Contains(joined, want) {
			t.Fatalf("plan for %d cells =\n%s\nwant a line %q", cells, joined, want)
		}
		for _, line := range plan {
			if strings.HasPrefix(line, "SCAN geocities") {
				t.Fatalf("plan for %d cells scans the table: %q", cells, plan)
			}
		}
	}
}

// TestOpenRejectsDatabaseWithoutGeocities keeps a misconfigured path from
// looking like an empty gazetteer.
func TestOpenRejectsDatabaseWithoutGeocities(t *testing.T) {
	path := filepath.Join(t.TempDir(), "other.db")
	db, err := sql.Open(sqliteDriver, buildDSN(path))
	if err != nil {
		t.Fatalf("open scratch database: %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE other (x INTEGER)`); err != nil {
		t.Fatalf("create scratch table: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close scratch database: %v", err)
	}
	if _, err := Open(path); err == nil {
		t.Fatal("Open accepted a database with no geocities table")
	}
	if _, err := Open(filepath.Join(t.TempDir(), "missing.db")); err == nil {
		t.Fatal("Open accepted a missing file")
	}
	if _, err := Open("   "); err == nil {
		t.Fatal("Open accepted an empty path")
	}
}

// TestBuildWithoutOptionalFiles is the terser answer: no admin1 and no country
// file, so the state is empty and the country is the ISO-2 code.
func TestBuildWithoutOptionalFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "geodata.db")
	count, err := BuildFromGeoNames(strings.NewReader(citiesTSV([]fixtureCity{
		{name: "Tromso", lat: 69.6496, lon: 18.9569, cc: "NO", admin1: "20", pop: 52436},
	})), nil, nil, path)
	if err != nil {
		t.Fatalf("BuildFromGeoNames: %v", err)
	}
	if count != 1 {
		t.Fatalf("count = %d, want 1", count)
	}
	ix, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer ix.Close()
	place, ok := ix.ReverseGeocode(69.6496, 18.9569)
	if !ok {
		t.Fatal("ReverseGeocode found nothing")
	}
	if place.State != "" {
		t.Errorf("State = %q, want empty without admin1CodesASCII.txt", place.State)
	}
	if place.Country != "NO" {
		t.Errorf("Country = %q, want the ISO-2 code", place.Country)
	}
}

// TestBuildSkipsMalformedLines keeps one bad row from sinking a dump, and keeps
// a dump of nothing but bad rows from producing a file that answers "nowhere"
// for the whole planet.
func TestBuildSkipsMalformedLines(t *testing.T) {
	good := citiesTSV([]fixtureCity{
		{name: "Tromso", lat: 69.6496, lon: 18.9569, cc: "NO", admin1: "20", pop: 52436},
	})
	short := "1\tShort\tShort\n"
	badLat := strings.Replace(good, "69.64960", "not-a-latitude", 1)
	badLon := strings.Replace(good, "18.95690", "181.0", 1)
	path := filepath.Join(t.TempDir(), "geodata.db")
	count, err := BuildFromGeoNames(strings.NewReader(good+short+badLat+badLon), nil, nil, path)
	if err != nil {
		t.Fatalf("BuildFromGeoNames: %v", err)
	}
	if count != 1 {
		t.Fatalf("count = %d, want 1 (only the good row)", count)
	}
	if _, err := BuildFromGeoNames(strings.NewReader(short+badLat), nil, nil, filepath.Join(t.TempDir(), "empty.db")); err == nil {
		t.Fatal("BuildFromGeoNames accepted a dump with no usable rows")
	}
}

// TestBuildReplacesFileInPlace covers the rename: a rebuild over an existing
// path must leave a file that opens and answers with the new data.
func TestBuildReplacesFileInPlace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "geodata.db")
	if _, err := BuildFromGeoNames(strings.NewReader(citiesTSV([]fixtureCity{
		{name: "Tromso", lat: 69.6496, lon: 18.9569, cc: "NO", admin1: "20", pop: 52436},
	})), nil, nil, path); err != nil {
		t.Fatalf("first build: %v", err)
	}
	if _, err := BuildFromGeoNames(strings.NewReader(citiesTSV([]fixtureCity{
		{name: "Oslo", lat: 59.9139, lon: 10.7522, cc: "NO", admin1: "03", pop: 580000},
	})), nil, nil, path); err != nil {
		t.Fatalf("second build: %v", err)
	}
	ix, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer ix.Close()
	place, ok := ix.ReverseGeocode(59.9139, 10.7522)
	if !ok || place.City != "Oslo" {
		t.Fatalf("ReverseGeocode = %+v, %v; want Oslo from the rebuild", place, ok)
	}
	if _, ok := ix.ReverseGeocode(69.6496, 18.9569); ok {
		t.Fatal("the rebuild still answers with the old city")
	}
}

// TestDumpSource maps the dataset names, including the empty default.
func TestDumpSource(t *testing.T) {
	for _, name := range []string{"", DatasetCities500, "cities500", " cities500 "} {
		url, member, err := dumpSource(name)
		if err != nil {
			t.Fatalf("dumpSource(%q): %v", name, err)
		}
		if url != GeoNamesCities500URL || member != "cities500.txt" {
			t.Errorf("dumpSource(%q) = %q %q, want the cities500 dump", name, url, member)
		}
	}
	url, member, err := dumpSource(DatasetCities5000)
	if err != nil {
		t.Fatalf("dumpSource(%q): %v", DatasetCities5000, err)
	}
	if url != GeoNamesCities5000URL || member != "cities5000.txt" {
		t.Errorf("dumpSource(%q) = %q %q, want the cities5000 dump", DatasetCities5000, url, member)
	}
	if _, _, err := dumpSource("cities1000"); err == nil {
		t.Fatal("dumpSource accepted an unknown dataset")
	}
}

// TestDownloadAndBuildRejectsBadInput covers the argument checks that run before
// any network call.
func TestDownloadAndBuildRejectsBadInput(t *testing.T) {
	if _, err := DownloadAndBuild(nil, nil, "   ", DatasetCities500); err == nil {
		t.Fatal("DownloadAndBuild accepted an empty output path")
	}
	if _, err := DownloadAndBuild(nil, nil, filepath.Join(t.TempDir(), "geodata.db"), "cities1000"); err == nil {
		t.Fatal("DownloadAndBuild accepted an unknown dataset")
	}
}

// BenchmarkReverseGeocode measures the 3x3 path at 69°N, where the longitude
// span is the widest a normal lookup gets. The block is filled with neighbours
// so the distance loop and the row scan are part of the number: an empty
// neighbourhood would measure the index seek and nothing else. The seek cost
// itself does not grow with the table, so the size of the file is not a
// variable here.
func BenchmarkReverseGeocode(b *testing.B) {
	rows := []fixtureCity{
		{name: "Tromso", lat: 69.6496, lon: 18.9569, cc: "NO", admin1: "20", pop: 52436},
		{name: "Reykjavik", lat: 64.1355, lon: -21.8954, cc: "IS", admin1: "01", pop: 118918},
	}
	// 40 neighbours over the same 21 cells: two cities per cell, which is denser
	// than the 200k-city dump averages (1M cells, so 0.2 per cell) and roughly
	// what a dense European block holds. They sit at least 11 km out so the city
	// at the query point still wins.
	for i := 0; i < 40; i++ {
		lat := 69.6496 + 0.1 + 0.05*float64(i%5)
		lon := 18.9569 + 0.1 + 0.05*float64((i/5)%5)
		if i%2 == 1 {
			lat, lon = 69.6496-(lat-69.6496), 18.9569-(lon-18.9569)
		}
		rows = append(rows, fixtureCity{name: "Neighbour" + strconv.Itoa(i), lat: lat, lon: lon, cc: "NO", admin1: "20", pop: i})
	}
	ix := buildTestIndex(b, rows)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, ok := ix.ReverseGeocode(69.6496, 18.9569); !ok {
			b.Fatal("ReverseGeocode found nothing")
		}
	}
}
