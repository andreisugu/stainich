package geodata

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// The official GeoNames dump endpoints. The cities archives and the two text
// files are published under a stable name, so the default update path needs no
// configuration and no API key.
const (
	GeoNamesBaseURL = "https://download.geonames.org/export/dump/"

	GeoNamesCities500URL  = GeoNamesBaseURL + "cities500.zip"
	GeoNamesCities5000URL = GeoNamesBaseURL + "cities5000.zip"
	GeoNamesAdmin1URL     = GeoNamesBaseURL + "admin1CodesASCII.txt"
	GeoNamesCountryURL    = GeoNamesBaseURL + "countryInfo.txt"
)

// Dataset names accepted by DownloadAndBuild.
const (
	// DatasetCities500 is every settlement above 500 inhabitants, about 200k
	// rows: the default, and the one that finds a village.
	DatasetCities500 = "cities500"
	// DatasetCities5000 is the smaller dump of towns above 5000 inhabitants.
	// Worth the coarser answer when a small disk or a slow link matters.
	DatasetCities5000 = "cities5000"
)

const (
	// maxDumpBytes bounds the archive download. cities500.zip is under 15 MiB
	// uncompressed to about 24 MiB of text; the limit is generous enough for
	// the dump to grow for years and small enough that a wrong URL serving
	// something enormous fails instead of filling the disk.
	maxDumpBytes = 128 << 20

	// maxTextBytes bounds admin1CodesASCII.txt and countryInfo.txt, which are
	// tens of kilobytes each; they are held in memory because they are joined
	// against every city row.
	maxTextBytes = 16 << 20

	// maxLineBytes is the scanner's ceiling for one dump line. Real lines are
	// a few hundred bytes; alternatenames on a large city can make one long.
	maxLineBytes = 1 << 20

	// downloadTimeout covers both the archive and the two text files. The dump
	// is a few megabytes over a home link, so minutes rather than seconds.
	downloadTimeout = 5 * time.Minute
)

// insertCitySQL is the builder's only insert. The cell is written with the row
// so a lookup never has to compute it from lat/lon on the fly.
const insertCitySQL = `INSERT INTO geocities (lat_cell, lon_cell, lat, lon, city, state, country, population) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`

// schemaSQL is the on-disk layout: one flat table plus a small key/value table
// for provenance. The index is deliberately absent here and created after the
// bulk insert, which is several times faster than inserting through it.
const schemaSQL = `
CREATE TABLE geocities (
    lat_cell   INTEGER NOT NULL,
    lon_cell   INTEGER NOT NULL,
    lat        REAL NOT NULL,
    lon        REAL NOT NULL,
    city       TEXT NOT NULL,
    state      TEXT NOT NULL,
    country    TEXT NOT NULL,
    population INTEGER NOT NULL
);
CREATE TABLE geodata_meta (
    "key" TEXT PRIMARY KEY,
    value TEXT NOT NULL
);`

// BuildFromGeoNames writes a lookup database from GeoNames dump files.
//
// admin1TSV (admin1CodesASCII.txt) and countryTSV (countryInfo.txt) are
// optional: without them the state is left empty and the country is the ISO-2
// code from the cities dump, which is still an answer, just a terser one.
//
// The rows land in a temporary file beside outDBPath, the index is built over
// the finished table, and the file is renamed into place, so a reader that is
// serving lookups keeps the old file until the rename and never sees a
// half-written one. The returned count is the number of cities written.
func BuildFromGeoNames(citiesTSV, admin1TSV, countryTSV io.Reader, outDBPath string) (int, error) {
	if citiesTSV == nil {
		return 0, errors.New("geodata: cities TSV reader is nil")
	}
	if strings.TrimSpace(outDBPath) == "" {
		return 0, errors.New("geodata: empty output path")
	}
	states, err := readAdmin1(admin1TSV)
	if err != nil {
		return 0, err
	}
	countries, err := readCountries(countryTSV)
	if err != nil {
		return 0, err
	}
	dir := filepath.Dir(outDBPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, fmt.Errorf("geodata: create %s: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, "geodata-*.db.tmp")
	if err != nil {
		return 0, fmt.Errorf("geodata: create temp database in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return 0, fmt.Errorf("geodata: close temp database: %w", err)
	}
	count, err := writeDatabase(tmpPath, citiesTSV, states, countries)
	if err != nil {
		os.Remove(tmpPath)
		return 0, err
	}
	if err := os.Rename(tmpPath, outDBPath); err != nil {
		os.Remove(tmpPath)
		return 0, fmt.Errorf("geodata: move %s into place: %w", outDBPath, err)
	}
	return count, nil
}

// writeDatabase fills the new file and closes it. The deferred close runs before
// the caller renames, so the file on disk is complete by the time it gets a
// name.
func writeDatabase(path string, cities io.Reader, states, countries map[string]string) (count int, err error) {
	db, err := sql.Open(sqliteDriver, buildDSN(path))
	if err != nil {
		return 0, fmt.Errorf("geodata: open build database: %w", err)
	}
	defer func() {
		if cerr := db.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("geodata: close build database: %w", cerr)
		}
	}()
	if _, err := db.Exec(schemaSQL); err != nil {
		return 0, fmt.Errorf("geodata: create schema: %w", err)
	}
	count, err = insertCities(db, cities, states, countries)
	if err != nil {
		return 0, err
	}
	if count == 0 {
		return 0, errors.New("geodata: no usable city rows in the dump")
	}
	if _, err := db.Exec(`CREATE INDEX idx_geocities_cell ON geocities(lat_cell, lon_cell)`); err != nil {
		return 0, fmt.Errorf("geodata: index geocities: %w", err)
	}
	if err := writeMeta(db, count); err != nil {
		return 0, err
	}
	return count, nil
}

// insertCities streams the dump into one transaction. One transaction rather
// than batches: the file is private until the rename, so there is nothing to
// commit early for, and a single transaction keeps the b-tree pages hot.
func insertCities(db *sql.DB, cities io.Reader, states, countries map[string]string) (int, error) {
	scanner := bufio.NewScanner(cities)
	scanner.Buffer(make([]byte, 64*1024), maxLineBytes)
	tx, err := db.Begin()
	if err != nil {
		return 0, fmt.Errorf("geodata: begin build transaction: %w", err)
	}
	stmt, err := tx.Prepare(insertCitySQL)
	if err != nil {
		tx.Rollback()
		return 0, fmt.Errorf("geodata: prepare insert: %w", err)
	}
	count := 0
	for scanner.Scan() {
		row, ok := parseCityLine(scanner.Text(), states, countries)
		if !ok {
			continue
		}
		if _, err := stmt.Exec(row.latCell, row.lonCell, row.lat, row.lon, row.city, row.state, row.country, row.population); err != nil {
			stmt.Close()
			tx.Rollback()
			return 0, fmt.Errorf("geodata: insert %q: %w", row.city, err)
		}
		count++
	}
	if err := scanner.Err(); err != nil {
		stmt.Close()
		tx.Rollback()
		return 0, fmt.Errorf("geodata: read cities dump: %w", err)
	}
	if err := stmt.Close(); err != nil {
		tx.Rollback()
		return 0, fmt.Errorf("geodata: close insert statement: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("geodata: commit cities: %w", err)
	}
	return count, nil
}

// cityRow is one parsed dump line, already quantised.
type cityRow struct {
	latCell, lonCell int
	lat, lon         float64
	city, state      string
	country          string
	population       int64
}

// parseCityLine reads the columns the dump documents for cities500.txt:
// 1 name, 4 latitude, 5 longitude, 8 country code, 10 admin1 code,
// 14 population. A line without those columns, or with coordinates that are not
// numbers, is skipped rather than failing the build: a dump with one broken row
// should still produce a usable file.
func parseCityLine(line string, states, countries map[string]string) (cityRow, bool) {
	fields := strings.Split(line, "\t")
	if len(fields) < 15 {
		return cityRow{}, false
	}
	name := strings.TrimSpace(fields[1])
	cc := strings.TrimSpace(fields[8])
	if name == "" || cc == "" {
		return cityRow{}, false
	}
	lat, err := strconv.ParseFloat(strings.TrimSpace(fields[4]), 64)
	if err != nil || !validCoords(lat, 0) {
		return cityRow{}, false
	}
	lon, err := strconv.ParseFloat(strings.TrimSpace(fields[5]), 64)
	if err != nil || !validCoords(0, lon) {
		return cityRow{}, false
	}
	var population int64
	if raw := strings.TrimSpace(fields[14]); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			population = n
		}
	}
	country := cc
	if full, ok := countries[strings.ToUpper(cc)]; ok && full != "" {
		country = full
	}
	state := ""
	if code := strings.TrimSpace(fields[10]); code != "" {
		state = states[strings.ToUpper(cc)+"."+code]
	}
	return cityRow{
		latCell:    latCellOf(lat),
		lonCell:    lonCellOf(lon),
		lat:        lat,
		lon:        lon,
		city:       name,
		state:      state,
		country:    country,
		population: population,
	}, true
}

// writeMeta records when the file was built and how many cities it holds. The
// timestamp is what an updater compares to decide whether a refresh is due.
func writeMeta(db *sql.DB, count int) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("geodata: begin meta transaction: %w", err)
	}
	stmt, err := tx.Prepare(`INSERT OR REPLACE INTO geodata_meta ("key", value) VALUES (?, ?)`)
	if err != nil {
		tx.Rollback()
		return fmt.Errorf("geodata: prepare meta insert: %w", err)
	}
	for _, kv := range [][2]string{
		{"built_at", time.Now().UTC().Format(time.RFC3339)},
		{"city_count", strconv.Itoa(count)},
	} {
		if _, err := stmt.Exec(kv[0], kv[1]); err != nil {
			stmt.Close()
			tx.Rollback()
			return fmt.Errorf("geodata: write meta %q: %w", kv[0], err)
		}
	}
	if err := stmt.Close(); err != nil {
		tx.Rollback()
		return fmt.Errorf("geodata: close meta statement: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("geodata: commit meta: %w", err)
	}
	return nil
}

// readAdmin1 parses admin1CodesASCII.txt: "CC.ADMIN1<TAB>name<TAB>ascii<TAB>id".
// The key keeps the dump's own spelling of the admin1 code, because that is
// what the cities dump references in column 10.
func readAdmin1(r io.Reader) (map[string]string, error) {
	if r == nil {
		return nil, nil
	}
	states := make(map[string]string, 1024)
	err := scanLines(r, func(line string) {
		if strings.HasPrefix(line, "#") {
			return
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 2 {
			return
		}
		key := strings.ToUpper(strings.TrimSpace(fields[0]))
		name := strings.TrimSpace(fields[1])
		if key == "" || name == "" {
			return
		}
		states[key] = name
	})
	if err != nil {
		return nil, fmt.Errorf("geodata: read admin1 codes: %w", err)
	}
	return states, nil
}

// readCountries parses countryInfo.txt: a '#' comment block, then one line per
// country with the ISO-2 code in column 0 and the printable name in column 4.
func readCountries(r io.Reader) (map[string]string, error) {
	if r == nil {
		return nil, nil
	}
	countries := make(map[string]string, 256)
	err := scanLines(r, func(line string) {
		if strings.HasPrefix(line, "#") {
			return
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 5 {
			return
		}
		code := strings.ToUpper(strings.TrimSpace(fields[0]))
		name := strings.TrimSpace(fields[4])
		if code == "" || name == "" {
			return
		}
		countries[code] = name
	})
	if err != nil {
		return nil, fmt.Errorf("geodata: read country info: %w", err)
	}
	return countries, nil
}

// scanLines walks a text file line by line without loading it.
func scanLines(r io.Reader, fn func(string)) error {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxLineBytes)
	for scanner.Scan() {
		fn(scanner.Text())
	}
	return scanner.Err()
}

// buildDSN is the writer DSN. The journal is off and the cache is 64 MiB: the
// file being written is disposable, it already lives under a temporary name,
// and a power cut during a build only means building again. A finished build is
// renamed into place, so no reader ever sees this half-written state.
func buildDSN(dbPath string) string {
	return "file:" + escapeDBPath(dbPath) +
		"?_txlock=immediate&_pragma=journal_mode(OFF)&_pragma=synchronous(OFF)&_pragma=cache_size(-65536)"
}

// DownloadAndBuild fetches a dump and writes outDBPath from it. dataset is
// DatasetCities500 (or empty) for every settlement above 500 inhabitants, or
// DatasetCities5000 for the town-only dump.
//
// The archive is downloaded to a temporary file rather than to memory: the zip
// directory sits at the end, so a ReaderAt is the only way to stream a member,
// and holding the whole archive in memory would cost tens of megabytes for a
// build that then also needs its own page cache.
func DownloadAndBuild(ctx context.Context, client *http.Client, outDBPath string, dataset string) (int, error) {
	if strings.TrimSpace(outDBPath) == "" {
		return 0, errors.New("geodata: empty output path")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	zipURL, member, err := dumpSource(dataset)
	if err != nil {
		return 0, err
	}
	if client == nil {
		client = &http.Client{Timeout: downloadTimeout}
	}
	admin1, err := fetchText(ctx, client, GeoNamesAdmin1URL)
	if err != nil {
		return 0, err
	}
	countries, err := fetchText(ctx, client, GeoNamesCountryURL)
	if err != nil {
		return 0, err
	}
	archive, err := os.CreateTemp("", "geodata-dump-*.zip")
	if err != nil {
		return 0, fmt.Errorf("geodata: create temp archive: %w", err)
	}
	archivePath := archive.Name()
	defer func() {
		archive.Close()
		os.Remove(archivePath)
	}()
	size, err := downloadTo(ctx, client, zipURL, maxDumpBytes, archive)
	if err != nil {
		return 0, err
	}
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return 0, fmt.Errorf("geodata: rewind archive: %w", err)
	}
	zr, err := zip.NewReader(archive, size)
	if err != nil {
		return 0, fmt.Errorf("geodata: read archive %s: %w", zipURL, err)
	}
	for _, file := range zr.File {
		if file.Name != member {
			continue
		}
		rc, err := file.Open()
		if err != nil {
			return 0, fmt.Errorf("geodata: open %s in archive: %w", member, err)
		}
		count, err := BuildFromGeoNames(rc, bytes.NewReader(admin1), bytes.NewReader(countries), outDBPath)
		if cerr := rc.Close(); cerr != nil && err == nil {
			return 0, fmt.Errorf("geodata: close %s in archive: %w", member, cerr)
		}
		if err != nil {
			return 0, err
		}
		return count, nil
	}
	return 0, fmt.Errorf("geodata: archive %s has no %s entry", zipURL, member)
}

// dumpSource maps a dataset name to its archive URL and the member to read.
func dumpSource(dataset string) (url, member string, err error) {
	switch strings.ToLower(strings.TrimSpace(dataset)) {
	case "", DatasetCities500:
		return GeoNamesCities500URL, "cities500.txt", nil
	case DatasetCities5000:
		return GeoNamesCities5000URL, "cities5000.txt", nil
	default:
		return "", "", fmt.Errorf("geodata: unknown dataset %q (want %s or %s)", dataset, DatasetCities500, DatasetCities5000)
	}
}

// downloadTo copies url into w, refusing a body larger than limit. The limit is
// checked on the copy rather than only on Content-Length, which a server is free
// to omit or to get wrong.
func downloadTo(ctx context.Context, client *http.Client, url string, limit int64, w io.Writer) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, fmt.Errorf("geodata: request %s: %w", url, err)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("geodata: GET %s: %w", url, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("geodata: GET %s: %s", url, resp.Status)
	}
	n, err := io.Copy(w, io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return n, fmt.Errorf("geodata: download %s: %w", url, err)
	}
	if n > limit {
		return n, fmt.Errorf("geodata: %s is larger than the %d byte limit", url, limit)
	}
	return n, nil
}

// fetchText reads a small text dump into memory: the admin1 and country files
// are joined against every city row, so they are read once per build.
func fetchText(ctx context.Context, client *http.Client, url string) ([]byte, error) {
	var buf bytes.Buffer
	if _, err := downloadTo(ctx, client, url, maxTextBytes, &buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
