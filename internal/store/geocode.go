package store

import (
	"fmt"
	"time"
)

// GeocodeCandidate is one asset_exif row that carries coordinates but no place
// name: the work list for `stainich geodata-backfill`.
type GeocodeCandidate struct {
	AssetID   string
	Latitude  float64
	Longitude float64
}

// listGeocodeCandidatesSQL walks idx_asset_exif_geo in asset_id order. The
// keyset cursor (asset_id > ?) keeps every page a seek instead of an OFFSET
// scan, so a library of a few hundred thousand rows backfills in bounded
// memory without the cost growing per page.
const listGeocodeCandidatesSQL = `SELECT asset_id, latitude, longitude FROM asset_exif
	WHERE asset_id > ? AND latitude IS NOT NULL AND longitude IS NOT NULL AND city = ''
	ORDER BY asset_id LIMIT ?`

// ListGeocodeCandidates returns up to limit geotagged rows with an empty city
// whose asset id sorts after afterID, in ascending id order.
func (s *Store) ListGeocodeCandidates(afterID string, limit int) ([]GeocodeCandidate, error) {
	if limit <= 0 {
		limit = 500
	}
	rows, err := s.reader().Query(listGeocodeCandidatesSQL, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list geocode candidates: %w", err)
	}
	defer rows.Close()
	out := make([]GeocodeCandidate, 0, limit)
	for rows.Next() {
		var c GeocodeCandidate
		if err := rows.Scan(&c.AssetID, &c.Latitude, &c.Longitude); err != nil {
			return nil, fmt.Errorf("store: read geocode candidate: %w", err)
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read geocode candidates: %w", err)
	}
	return out, nil
}

// setAssetPlaceSQL touches only the three place columns. The AFTER UPDATE
// trigger on asset_exif(city, state, country) keeps asset_city_counts exact, so
// the place browser and /api/search/cities see a backfilled city immediately
// without a rebuild.
const setAssetPlaceSQL = `UPDATE asset_exif
	SET city = ?, state = ?, country = ?, updated_at = ?, update_id = ?
	WHERE asset_id = ?`

// SetAssetPlace writes a resolved place name onto one asset's EXIF row. The
// update_id is bumped so sync clients receive the corrected EXIF row instead of
// keeping the empty city they were sent before.
func (s *Store) SetAssetPlace(assetID, city, state, country string) error {
	if assetID == "" {
		return fmt.Errorf("store: set asset place: empty asset id")
	}
	if _, err := s.db.Exec(setAssetPlaceSQL, city, state, country,
		ts(time.Now().UTC()), NewUpdateID(), assetID); err != nil {
		return fmt.Errorf("store: set asset place %q: %w", assetID, err)
	}
	return nil
}
