package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// CountUserLibrary returns how many live assets and albums one user has.
func (s *Store) CountUserLibrary(ownerID string) (assets, albums int, err error) {
	if err := s.reader().QueryRow(`SELECT count(*) FROM assets
		WHERE owner_id = ? AND deleted_at IS NULL`, ownerID).Scan(&assets); err != nil {
		return 0, 0, fmt.Errorf("store: count assets: %w", err)
	}
	if err := s.reader().QueryRow(`SELECT count(*) FROM albums al
		WHERE al.owner_id = ? AND al.deleted_at IS NULL`, ownerID).Scan(&albums); err != nil {
		return 0, 0, fmt.Errorf("store: count albums: %w", err)
	}
	return assets, albums, nil
}

// CopyAssetData copies the metadata rows that make an asset's picture: EXIF, the
// key-value pairs and the edit list. Album membership follows when wanted. The
// binary itself is never touched, so this is a handful of inserts.
func (s *Store) CopyAssetData(ownerID, sourceID, targetID string) error {
	if err := s.requireOwnedAsset(ownerID, sourceID); err != nil {
		return err
	}
	if err := s.requireOwnedAsset(ownerID, targetID); err != nil {
		return err
	}
	if sourceID == targetID {
		return nil
	}
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: copy asset: %w", err)
	}
	defer tx.Rollback()

	if _, err := tx.Exec(`INSERT INTO asset_exif(asset_id, description, exif_image_width,
		exif_image_height, file_size_in_byte, orientation, date_time_original, modify_date,
		time_zone, latitude, longitude, projection_type, city, state, country, make, model,
		lens_model, f_number, focal_length, iso, exposure_time, profile_description, rating,
		fps, updated_at, update_id)
		SELECT ?, description, exif_image_width, exif_image_height, file_size_in_byte, orientation,
		date_time_original, modify_date, time_zone, latitude, longitude, projection_type, city,
		state, country, make, model, lens_model, f_number, focal_length, iso, exposure_time,
		profile_description, rating, fps, ?, ?
		FROM asset_exif WHERE asset_id = ?
		ON CONFLICT(asset_id) DO NOTHING`,
		targetID, ts(time.Now().UTC()), NewUpdateID(), sourceID); err != nil {
		return fmt.Errorf("store: copy exif: %w", err)
	}

	if _, err := tx.Exec(`INSERT INTO asset_metadata(asset_id, key, value, update_id, updated_at)
		SELECT ?, key, value, ?, ? FROM asset_metadata WHERE asset_id = ?
		ON CONFLICT(asset_id, key) DO NOTHING`,
		targetID, NewUpdateID(), ts(time.Now().UTC()), sourceID); err != nil {
		return fmt.Errorf("store: copy metadata: %w", err)
	}

	var edits sql.NullString
	if err := tx.QueryRow(`SELECT edits FROM asset_edits WHERE asset_id = ?`, sourceID).Scan(&edits); err == nil && edits.Valid {
		// The copy is a new row for sync purposes, so it carries its own cursor.
		if _, err := tx.Exec(`INSERT INTO asset_edits(asset_id, edits, updated_at, update_id)
			VALUES(?, ?, ?, ?)
			ON CONFLICT(asset_id) DO UPDATE SET edits = excluded.edits,
				updated_at = excluded.updated_at, update_id = excluded.update_id`,
			targetID, edits.String, ts(time.Now().UTC()), NewUpdateID()); err != nil {
			return fmt.Errorf("store: copy edits: %w", err)
		}
	} else if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("store: read edits: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: copy asset commit: %w", err)
	}
	return nil
}
