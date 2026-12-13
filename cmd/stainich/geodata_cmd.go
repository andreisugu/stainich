package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/geodata"
)

// The geodata commands own the offline reverse geocoder: one SQLite file of city
// coordinates that the server reads and never writes. The file is built by an
// explicit command rather than at startup so a container image or a memory-tight
// board carries nothing until an operator asks for it.

// geodataFileName is where the geocoder lives inside the data directory. The
// serve and scan commands look for exactly this name; there is no setting to
// point elsewhere, which keeps "is reverse geocoding on?" answerable by listing
// one directory.
const geodataFileName = "geodata.db"

// openGeodata opens <data_dir>/geodata.db when it exists. A missing file is not
// an error: the server runs with no geocoder and says so. A file that exists but
// cannot be read is an error, because a silently ignored gazetteer would show up
// later as missing place names.
func openGeodata(dataDir string) (*geodata.Index, error) {
	path := filepath.Join(dataDir, geodataFileName)
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("geodata: %w", err)
	}
	geo, err := geodata.Open(path)
	if err != nil {
		return nil, err
	}
	log.Printf("geodata: loaded %d cities from %s", geo.Count(), path)
	return geo, nil
}

// runGeodataUpdate builds (or replaces) the geodata file from the public
// GeoNames dump. The write goes to a temporary file that is renamed into place,
// so a running server keeps serving lookups from the old file until the swap and
// never reads a half-written one.
func runGeodataUpdate(args []string) error {
	fs := flag.NewFlagSet("geodata-update", flag.ExitOnError)
	configPath := fs.String("config", "/etc/stainich/config.yml", "path to config.yml")
	dataDir := fs.String("data-dir", "", "override the data directory from config")
	dataset := fs.String("dataset", geodata.DatasetCities500,
		"GeoNames dump to use: cities500 (every settlement above 500) or cities5000")
	timeout := fs.Duration("timeout", 10*time.Minute, "overall deadline for the download and the build")
	fs.Parse(args)

	name := strings.TrimSpace(*dataset)
	if name == "" {
		name = geodata.DatasetCities500
	}
	if name != geodata.DatasetCities500 && name != geodata.DatasetCities5000 {
		return fmt.Errorf("geodata-update: --dataset %q is not %s or %s",
			name, geodata.DatasetCities500, geodata.DatasetCities5000)
	}
	dir, err := resolveDataDir(*dataDir, *configPath)
	if err != nil {
		return err
	}
	out := filepath.Join(dir, geodataFileName)

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	started := time.Now()
	count, err := geodata.DownloadAndBuild(ctx, &http.Client{Timeout: 5 * time.Minute}, out, name)
	if err != nil {
		return err
	}
	size := int64(0)
	if info, err := os.Stat(out); err == nil {
		size = info.Size()
	}
	return printJSON(map[string]any{
		"path":       out,
		"dataset":    name,
		"cities":     count,
		"sizeBytes":  size,
		"elapsedSec": int(time.Since(started).Seconds()),
	})
}

// runGeodataBackfill names the geotagged assets that have no city yet. It walks
// asset_exif in keyset-ordered chunks and writes each resolved place straight
// back, so the place browser is correct for the rows already handled even if the
// operator interrupts the run.
func runGeodataBackfill(args []string) error {
	fs := flag.NewFlagSet("geodata-backfill", flag.ExitOnError)
	configPath := fs.String("config", "/etc/stainich/config.yml", "path to config.yml")
	dataDir := fs.String("data-dir", "", "override the data directory from config")
	batch := fs.Int("batch", 500, "rows to read per chunk")
	limit := fs.Int("limit", 0, "stop after this many rows (0 = every candidate)")
	dryRun := fs.Bool("dry-run", false, "report the rows that would be named without writing")
	fs.Parse(args)

	dir, err := resolveDataDir(*dataDir, *configPath)
	if err != nil {
		return err
	}
	cfg, _, err := loadConfig(*configPath, "")
	if err != nil {
		if strings.TrimSpace(*dataDir) == "" {
			return err
		}
		// An explicit --data-dir is enough: the config is read for its data_dir
		// and its storage settings, neither of which a backfill needs, so an
		// unreadable config must not block a run on a directory given by hand.
		cfg = &config.Config{DataDir: dir}
	}
	// openStore reads cfg.DataDir, and DBPath keeps a pre-rename database
	// working, so the flag is applied to the config rather than used to build a
	// path of its own.
	cfg.DataDir = dir
	geo, err := openGeodata(dir)
	if err != nil {
		return err
	}
	if geo == nil {
		return fmt.Errorf("geodata-backfill: %s is missing; run `stainich geodata-update` first",
			filepath.Join(dir, geodataFileName))
	}
	defer geo.Close()

	st, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer st.Close()

	scanned, updated, unplaced := 0, 0, 0
	cursor := ""
	for {
		candidates, err := st.ListGeocodeCandidates(cursor, *batch)
		if err != nil {
			return err
		}
		if len(candidates) == 0 {
			break
		}
		for _, candidate := range candidates {
			cursor = candidate.AssetID
			scanned++
			place, ok := geo.ReverseGeocode(candidate.Latitude, candidate.Longitude)
			if !ok {
				// Open water or a coordinate no city is near: leave the row empty
				// rather than store a name 90 km away.
				unplaced++
			} else {
				if !*dryRun {
					if err := st.SetAssetPlace(candidate.AssetID, place.City, place.State, place.Country); err != nil {
						return err
					}
				}
				updated++
			}
			if *limit > 0 && scanned >= *limit {
				break
			}
		}
		if *limit > 0 && scanned >= *limit {
			break
		}
	}
	return printJSON(map[string]any{
		"scanned":  scanned,
		"updated":  updated,
		"unplaced": unplaced,
		"dryRun":   *dryRun,
	})
}
