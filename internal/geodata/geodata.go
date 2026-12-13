// Package geodata answers "which city is this?" from a coordinate pair using a
// prebuilt SQLite file. It is the offline half of reverse geocoding: no network
// call at lookup time, no in-memory city list, and nothing read from disk until
// the first query.
//
// The file is a plain grid index rather than a geohash tree. Every city row
// carries the integer cell it falls in at 0.25° resolution, so a lookup is one
// statement over a list of (lat_cell, lon_cell) pairs that the planner resolves
// as index seeks, instead of a distance scan over the whole table. The page
// cache is 512 KiB per connection and the driver drops the connection after two
// idle minutes, so idle resident cost is zero rather than the megabytes a parsed
// gazetteer in memory would hold.
//
// Measured on a laptop with the 200k-city dump: 1.5 s to build, 13.5 MiB on
// disk, and 60-140 µs per lookup depending on how far from the equator it is and
// how many towns share the cells. Almost all of that is the pure-Go SQLite
// driver converting rows; the plan itself is seek-per-cell.
package geodata

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

const (
	// sqliteDriver is the driver the pure-Go modernc.org/sqlite package
	// registers; the build is CGO-free, so this is the only SQLite available.
	sqliteDriver = "sqlite"

	// cellsPerDegree is the grid resolution: a cell is 0.25° a side, roughly
	// 27.8 km of latitude and, on the equator, the same of longitude.
	cellsPerDegree = 4.0

	// lonCells is the number of longitude cells around the globe. Cells are
	// numbered -720..719, so the ±180° meridian is cell -720 and its neighbour
	// across the antimeridian is 719: the wrap stays one modulo instead of a
	// branch that every caller has to remember.
	lonCells   = 1440
	lonCellMin = -lonCells / 2

	// maxLonRadius caps the longitude span of one lookup. The span is widened
	// by the cosine of the latitude (see lonRadiusFor) until it reaches this
	// cap, which is the point where a cell is under 10 km wide in longitude;
	// past it the 5x5 fallback in ReverseGeocode does the remaining work.
	maxLonRadius = 6

	// defaultMaxRadiusKM is how far away a city may be and still be reported.
	// Far enough to name the town for a rural photo, close enough that a boat
	// in open water gets an honest "nothing here".
	defaultMaxRadiusKM = 100.0

	// earthRadiusKM is the IUGG mean radius, used by the haversine below.
	earthRadiusKM = 6371.0088
)

// Place is one reverse-geocoding answer.
type Place struct {
	City       string
	State      string
	Country    string
	DistanceKM float64
}

// Index is an open geodata file. It is read-only and safe for concurrent use by
// multiple goroutines; the underlying pool holds at most two connections.
type Index struct {
	db          *sql.DB
	path        string
	builtAt     string
	count       int
	maxRadiusKM float64
	// lookups caches the statement text per neighbourhood size, keyed by cell
	// count. Reads and writes are both rare after the first requests.
	lookups sync.Map
}

// Open opens the geodata file at dbPath for read-only lookups.
//
// The DSN carries query_only and a 512 KiB page cache, and the pool is capped
// at two connections with one kept idle, so a server that never geocodes
// anything holds no pages at all. A missing file, a file without the geocities
// table, or anything SQLite refuses to read is an error rather than an empty
// index: a silently empty gazetteer is a bug that only shows up as wrong place
// names weeks later.
func Open(dbPath string) (*Index, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("geodata: empty database path")
	}
	dsn, err := readOnlyDSN(dbPath)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open(sqliteDriver, dsn)
	if err != nil {
		return nil, fmt.Errorf("geodata: open %s: %w", dbPath, err)
	}
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(1)
	db.SetConnMaxIdleTime(2 * time.Minute)
	db.SetConnMaxLifetime(0)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("geodata: ping %s: %w", dbPath, err)
	}
	var tables int
	err = db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'geocities'`).Scan(&tables)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("geodata: inspect %s: %w", dbPath, err)
	}
	if tables == 0 {
		db.Close()
		return nil, fmt.Errorf("geodata: %s has no geocities table", dbPath)
	}
	count, err := cityCount(db)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("geodata: count cities in %s: %w", dbPath, err)
	}
	return &Index{
		db:          db,
		path:        dbPath,
		builtAt:     metaValue(db, "built_at"),
		count:       count,
		maxRadiusKM: defaultMaxRadiusKM,
	}, nil
}

// Close releases the reader. Lookups after Close return no place.
func (ix *Index) Close() error {
	if ix == nil || ix.db == nil {
		return nil
	}
	err := ix.db.Close()
	ix.db = nil
	if err != nil {
		return fmt.Errorf("geodata: close %s: %w", ix.path, err)
	}
	return nil
}

// Count is the number of cities in the index, as recorded by the builder.
func (ix *Index) Count() int {
	if ix == nil {
		return 0
	}
	return ix.count
}

// Path is the database file this index was opened from.
func (ix *Index) Path() string {
	if ix == nil {
		return ""
	}
	return ix.path
}

// BuiltAt is the RFC 3339 timestamp the builder recorded for this file, or ""
// when the file predates the meta table. The API reports it as the last update
// time of the reverse-geocoding dataset.
func (ix *Index) BuiltAt() string {
	if ix == nil {
		return ""
	}
	return ix.builtAt
}

// The lookup is one statement over a list of cell pairs, not one statement per
// cell. Both were measured: twenty-one point queries into the same prepared
// statement cost 843 µs per answer, because each round trip through the driver
// pays its own prepare, bind and step, while this form costs 62-73 µs for the
// same cells. It is also the shape that keeps the equality condition on both
// index columns, so the planner reports
//
//	SEARCH geocities USING INDEX idx_geocities_cell (lat_cell=? AND lon_cell=?)
//
// and never scans the table. The expanding neighbour list is the row-value IN
// list, whose members the planner looks up in the index one by one.
const (
	lookupSelect = `SELECT city, state, country, lat, lon, population FROM geocities WHERE (lat_cell, lon_cell) IN (VALUES `
	lookupCell   = `(?, ?)`
	lookupSuffix = `)`
)

// lookupQuery renders the statement for a neighbourhood of cells, caching it:
// the text only depends on how many cells the block has, and the same handful
// of sizes recur on every request.
func (ix *Index) lookupQuery(cells int) string {
	if cached, ok := ix.lookups.Load(cells); ok {
		return cached.(string)
	}
	var b strings.Builder
	b.Grow(len(lookupSelect) + len(lookupSuffix) + cells*len(lookupCell) + 2*(cells-1))
	b.WriteString(lookupSelect)
	for i := 0; i < cells; i++ {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(lookupCell)
	}
	b.WriteString(lookupSuffix)
	query := b.String()
	ix.lookups.Store(cells, query)
	return query
}

// ReverseGeocode returns the nearest city to lat, lon and whether there is one
// within the index's maximum radius.
//
// The neighbourhood is the 3x3 block of cells around the query point, widened
// in longitude near the poles where a cell is narrow in kilometres, then once
// more out to ±2 latitude cells for the rural case: a village 60-90 km away is
// three cells out and would otherwise be missed even though it is inside the
// maximum radius.
//
// The null island at (0, 0) needs no special case: it is more than 300 km from
// the nearest land, so the radius rejects it the same way it rejects a boat.
func (ix *Index) ReverseGeocode(lat, lon float64) (Place, bool) {
	if ix == nil || ix.db == nil {
		return Place{}, false
	}
	if !validCoords(lat, lon) {
		return Place{}, false
	}
	latCell := latCellOf(lat)
	lonCell := lonCellOf(lon)
	radius := lonRadiusFor(lat)

	var best candidate
	if err := ix.scanCells(lat, lon, latCell-1, latCell+1, lonCell, radius, &best); err != nil {
		return Place{}, false
	}
	if best.found {
		return best.place, true
	}
	// Rural expansion: the same lookup over ±2 latitude cells, with a longitude
	// span wide enough to match, reused as one pass so the closer of any two
	// candidates still wins.
	if radius < 2 {
		radius = 2
	}
	if err := ix.scanCells(lat, lon, latCell-2, latCell+2, lonCell, radius, &best); err != nil {
		return Place{}, false
	}
	if !best.found {
		return Place{}, false
	}
	return best.place, true
}

// candidate is the running best of one lookup. population only breaks an exact
// distance tie, which happens when a dump lists two names at one coordinate
// (a city and its suburb, typically).
type candidate struct {
	place Place
	pop   int64
	found bool
}

// scanCells probes every cell in the given block in one statement and keeps the
// closest city within the maximum radius. An error from the driver aborts the
// scan: a half-read neighbourhood could answer with a town 90 km away while the
// right one sits in a cell that failed to read.
func (ix *Index) scanCells(lat, lon float64, latFrom, latTo, lonCell, radius int, best *candidate) error {
	cells := (latTo - latFrom + 1) * (2*radius + 1)
	args := make([]any, 0, cells*2)
	for lc := latFrom; lc <= latTo; lc++ {
		for d := -radius; d <= radius; d++ {
			args = append(args, lc, wrapLonCell(lonCell+d))
		}
	}
	rows, err := ix.db.Query(ix.lookupQuery(cells), args...)
	if err != nil {
		return fmt.Errorf("geodata: lookup %d cells around %v,%v: %w", cells, lat, lon, err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			city, state, country string
			plat, plon           float64
			pop                  int64
		)
		if err := rows.Scan(&city, &state, &country, &plat, &plon, &pop); err != nil {
			return fmt.Errorf("geodata: scan city row: %w", err)
		}
		dist := haversineKM(lat, lon, plat, plon)
		if dist > ix.maxRadiusKM {
			continue
		}
		if !best.found || dist < best.place.DistanceKM || (dist == best.place.DistanceKM && pop > best.pop) {
			best.place = Place{City: city, State: state, Country: country, DistanceKM: dist}
			best.pop = pop
			best.found = true
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("geodata: read neighbourhood around %v,%v: %w", lat, lon, err)
	}
	return nil
}

// validCoords rejects the values a projection or a missing GPS fix produces.
func validCoords(lat, lon float64) bool {
	if math.IsNaN(lat) || math.IsNaN(lon) || math.IsInf(lat, 0) || math.IsInf(lon, 0) {
		return false
	}
	return lat >= -90 && lat <= 90 && lon >= -180 && lon <= 180
}

// latCellOf is the row of the grid a latitude falls in, -360..360.
func latCellOf(lat float64) int {
	return int(math.Floor(lat * cellsPerDegree))
}

// lonCellOf is the column of the grid a longitude falls in, -720..719. ±180°
// are the same meridian and land in the same cell.
func lonCellOf(lon float64) int {
	return wrapLonCell(int(math.Floor(lon * cellsPerDegree)))
}

// wrapLonCell folds any column number back into -720..719 so that the cell west
// of -720 is 719.
func wrapLonCell(cell int) int {
	cell %= lonCells
	if cell >= lonCells/2 {
		cell -= lonCells
	}
	if cell < lonCellMin {
		cell += lonCells
	}
	return cell
}

// lonRadiusFor is how many cells on each side of the query cell the longitude
// span has to cover so that a point one degree of longitude away is still in
// range. One degree of longitude is 111 km on the equator and shrinks with the
// cosine of the latitude, so 69°N needs three cells where the equator needs one;
// without this a photo of Tromsø matched from a neighbouring cell in longitude
// would find nothing.
func lonRadiusFor(lat float64) int {
	if math.Abs(lat) >= 85 {
		// Within five degrees of a pole a longitude cell is under 10 km wide, so
		// the cosine rule asks for more cells than the cap allows. Take the cap:
		// the 5x5 fallback covers the rest, and nothing in the dump is settled
		// up there anyway.
		return maxLonRadius
	}
	radius := int(math.Ceil(1 / math.Max(0.1, math.Cos(lat*math.Pi/180))))
	if radius < 1 {
		radius = 1
	}
	if radius > maxLonRadius {
		radius = maxLonRadius
	}
	return radius
}

// haversineKM is the great-circle distance between two points. It is periodic in
// longitude as written, so a query at -179.95° and a city at +179.95° come out
// as 10 km, not as most of the way round the world.
func haversineKM(lat1, lon1, lat2, lon2 float64) float64 {
	const rad = math.Pi / 180
	phi1 := lat1 * rad
	phi2 := lat2 * rad
	dPhi := (lat2 - lat1) * rad
	dLambda := (lon2 - lon1) * rad
	sinPhi := math.Sin(dPhi / 2)
	sinLambda := math.Sin(dLambda / 2)
	h := sinPhi*sinPhi + math.Cos(phi1)*math.Cos(phi2)*sinLambda*sinLambda
	return 2 * earthRadiusKM * math.Asin(math.Min(1, math.Sqrt(h)))
}

// cityCount reads the count the builder recorded, falling back to counting the
// table when the file predates the meta table.
func cityCount(db *sql.DB) (int, error) {
	var stored string
	err := db.QueryRow(`SELECT value FROM geodata_meta WHERE "key" = 'city_count'`).Scan(&stored)
	if err == nil {
		var n int
		if _, err := fmt.Sscanf(stored, "%d", &n); err == nil && n > 0 {
			return n, nil
		}
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM geocities`).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// metaValue reads one geodata_meta entry, returning "" when the table or the
// key is absent: provenance is a nicety, not a reason to refuse an otherwise
// readable file.
func metaValue(db *sql.DB, key string) string {
	var value string
	if err := db.QueryRow(`SELECT value FROM geodata_meta WHERE "key" = ?`, key).Scan(&value); err != nil {
		return ""
	}
	return strings.TrimSpace(value)
}

// readOnlyDSN builds the file: URI. The pragmas travel in the DSN because the
// driver applies them per connection; setting them once with an Exec would leave
// every later connection in the pool without them. query_only is the read-only
// guard the store's reader pool already uses: a write over this handle fails
// loudly instead of mutating a file the updater replaces by rename. The path is
// escaped by hand and the pragma text is left literal: modernc.org/sqlite
// splits the query string itself and rejects parameters it does not know.
func readOnlyDSN(dbPath string) (string, error) {
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return "", fmt.Errorf("geodata: resolve %s: %w", dbPath, err)
	}
	return "file:" + escapeDBPath(abs) +
		"?_pragma=query_only(1)&_pragma=cache_size(-512)", nil
}

// escapeDBPath percent-encodes the characters a file: URI treats as syntax.
func escapeDBPath(path string) string {
	return strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23", " ", "%20").Replace(path)
}
