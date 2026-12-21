package store

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

type smallOwnerQueryResult struct {
	columns []string
	rows    [][]any
}

func readSmallOwnerQuery(t *testing.T, s *Store, query string, args ...any) smallOwnerQueryResult {
	t.Helper()
	rows, err := s.reader().Query(query, args...)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	columns, err := rows.Columns()
	if err != nil {
		rows.Close()
		t.Fatalf("columns: %v", err)
	}
	result := smallOwnerQueryResult{columns: columns}
	for rows.Next() {
		values := make([]any, len(columns))
		destinations := make([]any, len(columns))
		for i := range values {
			destinations[i] = &values[i]
		}
		if err := rows.Scan(destinations...); err != nil {
			rows.Close()
			t.Fatalf("scan: %v", err)
		}
		for i, value := range values {
			if bytes, ok := value.([]byte); ok {
				values[i] = string(bytes)
			}
		}
		result.rows = append(result.rows, values)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		t.Fatalf("rows: %v", err)
	}
	if err := rows.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return result
}

func smallOwnerCursor(t *testing.T, result smallOwnerQueryResult) string {
	t.Helper()
	if len(result.rows) == 0 {
		t.Fatal("cannot take a cursor from an empty page")
	}
	index := -1
	for i, column := range result.columns {
		if column == "update_id" || strings.HasSuffix(column, ".update_id") {
			index = i
			break
		}
	}
	if index < 0 {
		t.Fatalf("query columns %v have no update_id", result.columns)
	}
	cursor, ok := result.rows[len(result.rows)-1][index].(string)
	if !ok || cursor == "" {
		t.Fatalf("update_id = %#v, want a non-empty string", result.rows[len(result.rows)-1][index])
	}
	return cursor
}

func TestSmallOwnerSyncQueryPlans(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "small-owner-plans@example.com")

	cases := []struct {
		name           string
		query          string
		args           []any
		want           string
		allowTempBTree bool
	}{
		{
			name:  "ownerHasFewAssets",
			query: ownerHasFewAssetsSQL,
			args:  []any{owner.ID, smallOwnerAssetLimit + 1},
			want:  "USING COVERING INDEX idx_assets_owner_update",
		},
		{
			name:           "ListAssetExifsAfter/small owner",
			query:          listAssetExifsAfterSmallOwnerSQL,
			args:           []any{owner.ID, "", 500},
			want:           "USING INDEX idx_assets_owner_update",
			allowTempBTree: true,
		},
		{
			name:           "ListAssetOcrAfter/small owner",
			query:          listAssetOcrAfterSmallOwnerSQL,
			args:           []any{owner.ID, "", 500},
			want:           "USING INDEX idx_assets_owner_update",
			allowTempBTree: true,
		},
		{
			name:           "ListAssetFacesAfter/small owner",
			query:          listAssetFacesAfterSmallOwnerSQL,
			args:           []any{owner.ID, "", 500},
			want:           "USING INDEX idx_assets_owner_update",
			allowTempBTree: true,
		},
		{
			name:           "ListAssetMetadataAfter/small owner",
			query:          listAssetMetadataAfterSmallOwnerSQL,
			args:           []any{owner.ID, "", 500},
			want:           "USING INDEX idx_assets_owner_update",
			allowTempBTree: true,
		},
		{
			name:           "ListAssetEditsAfter/small owner",
			query:          listAssetEditsAfterSmallOwnerSQL,
			args:           []any{owner.ID, "", 500},
			want:           "USING INDEX idx_assets_owner_update",
			allowTempBTree: true,
		},
	}

	for _, tc := range cases {
		plan := strings.Join(explainPlan(t, s, tc.query, tc.args...), "\n")
		if !strings.Contains(plan, tc.want) {
			t.Errorf("%s: plan lost %q:\n%s", tc.name, tc.want, plan)
		}
		for _, line := range strings.Split(plan, "\n") {
			if table, scanned := scansTable(line); scanned && containsString(libraryTables, table) {
				t.Errorf("%s: full scan of %s:\n%s", tc.name, table, plan)
			}
			if strings.Contains(line, "SCAN a") && !strings.Contains(line, "USING") {
				t.Errorf("%s: full scan of assets:\n%s", tc.name, plan)
			}
			if strings.Contains(line, "SCAN asset_") && !strings.Contains(line, "USING") {
				t.Errorf("%s: full scan of a child table:\n%s", tc.name, plan)
			}
			if strings.Contains(line, "TEMP B-TREE") && !tc.allowTempBTree {
				t.Errorf("%s: unexpected sort:\n%s", tc.name, plan)
			}
		}
	}
}

func TestSmallOwnerSyncQueryParity(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "small-owner-parity@example.com")
	other := mustUser(t, s, "small-owner-parity-other@example.com")
	now := time.Now().UTC()

	assets := make([]*Asset, 3)
	for i := range assets {
		assets[i] = mustAsset(t, s, owner.ID, fmt.Sprintf("small-owner-parity-%d.jpg", i), now, fmt.Sprintf("small-owner-parity-%d", i))
	}
	otherAsset := mustAsset(t, s, other.ID, "small-owner-parity-other.jpg", now, "small-owner-parity-other")

	for i, asset := range assets {
		suffix := fmt.Sprintf("%02d", i)
		if _, err := s.db.Exec(`INSERT INTO asset_exif(asset_id, description, updated_at, update_id)
			VALUES(?, ?, ?, ?)
			ON CONFLICT(asset_id) DO UPDATE SET description = excluded.description,
				updated_at = excluded.updated_at, update_id = excluded.update_id`,
			asset.ID, "parity", ts(now), "exif-"+suffix); err != nil {
			t.Fatalf("seed exif: %v", err)
		}
		if _, err := s.db.Exec(`INSERT INTO asset_ocr(asset_id, text, lines, updated_at, update_id)
			VALUES(?, ?, ?, ?, ?)`, asset.ID, "parity", `[{"text":"line","x1":0,"y1":0,"x2":1,"y2":1}]`, ts(now), "ocr-"+suffix); err != nil {
			t.Fatalf("seed ocr: %v", err)
		}
		if _, err := s.db.Exec(`INSERT INTO asset_edits(asset_id, edits, updated_at, update_id)
			VALUES(?, ?, ?, ?)`, asset.ID, `[]`, ts(now), "edits-"+suffix); err != nil {
			t.Fatalf("seed edits: %v", err)
		}
		for j, key := range []string{"z", "a"} {
			if _, err := s.db.Exec(`INSERT INTO asset_metadata(asset_id, key, value, update_id, updated_at)
				VALUES(?, ?, ?, ?, ?)`, asset.ID, key, `{"parity":true}`, fmt.Sprintf("metadata-%02d-%d", i, j), ts(now)); err != nil {
				t.Fatalf("seed metadata: %v", err)
			}
		}
		for j := 0; j < 2; j++ {
			var deleted any
			if j == 1 {
				deleted = ts(now)
			}
			if _, err := s.db.Exec(`INSERT INTO asset_faces(id, asset_id, owner_id, updated_at, update_id, deleted_at)
				VALUES(?, ?, ?, ?, ?, ?)`, fmt.Sprintf("face-%02d-%d", i, j), asset.ID, owner.ID, ts(now), fmt.Sprintf("face-%02d-%d", i, j), deleted); err != nil {
				t.Fatalf("seed face: %v", err)
			}
		}
	}

	if _, err := s.db.Exec(`INSERT INTO asset_exif(asset_id, updated_at, update_id)
		VALUES(?, ?, 'zz-other-exif') ON CONFLICT(asset_id) DO UPDATE SET update_id = excluded.update_id`, otherAsset.ID, ts(now)); err != nil {
		t.Fatalf("seed other exif: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO asset_ocr(asset_id, lines, updated_at, update_id)
		VALUES(?, '[]', ?, 'zz-other-ocr')`, otherAsset.ID, ts(now)); err != nil {
		t.Fatalf("seed other ocr: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO asset_edits(asset_id, edits, updated_at, update_id)
		VALUES(?, '[]', ?, 'zz-other-edits')`, otherAsset.ID, ts(now)); err != nil {
		t.Fatalf("seed other edits: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO asset_metadata(asset_id, key, value, update_id, updated_at)
		VALUES(?, 'other', '{}', 'zz-other-metadata', ?)`, otherAsset.ID, ts(now)); err != nil {
		t.Fatalf("seed other metadata: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO asset_faces(id, asset_id, owner_id, updated_at, update_id)
		VALUES('other-face', ?, ?, ?, 'zz-other-face')`, otherAsset.ID, other.ID, ts(now)); err != nil {
		t.Fatalf("seed other face: %v", err)
	}

	cases := []struct {
		name       string
		largeQuery string
		smallQuery string
		wantRows   int
	}{
		{name: "exif", largeQuery: listAssetExifsAfterSQL, smallQuery: listAssetExifsAfterSmallOwnerSQL, wantRows: 3},
		{name: "ocr", largeQuery: listAssetOcrAfterSQL(), smallQuery: listAssetOcrAfterSmallOwnerSQL, wantRows: 3},
		{name: "faces", largeQuery: listAssetFacesAfterSQL, smallQuery: listAssetFacesAfterSmallOwnerSQL, wantRows: 6},
		{name: "metadata", largeQuery: listAssetMetadataAfterSQL(), smallQuery: listAssetMetadataAfterSmallOwnerSQL, wantRows: 6},
		{name: "edits", largeQuery: listAssetEditsAfterSQL(), smallQuery: listAssetEditsAfterSmallOwnerSQL, wantRows: 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			after := ""
			total := 0
			for page := 0; ; page++ {
				if page > 20 {
					t.Fatal("pagination did not terminate")
				}
				args := []any{owner.ID, after, 2}
				large := readSmallOwnerQuery(t, s, tc.largeQuery, args...)
				small := readSmallOwnerQuery(t, s, tc.smallQuery, args...)
				if !reflect.DeepEqual(large.rows, small.rows) {
					t.Fatalf("rows differ after %q:\nlarge: %#v\nsmall: %#v", after, large.rows, small.rows)
				}
				total += len(large.rows)
				if len(large.rows) < 2 {
					break
				}
				next := smallOwnerCursor(t, large)
				if next == after {
					t.Fatalf("cursor did not advance: %q", after)
				}
				after = next
			}
			if total != tc.wantRows {
				t.Fatalf("streamed %d rows, want %d", total, tc.wantRows)
			}
		})
	}
}

func TestSmallOwnerSyncScale(t *testing.T) {
	if testing.Short() {
		t.Skip("scale fixture")
	}
	s := newTestStore(t)
	primary := mustUser(t, s, "small-owner-scale-primary@example.com")
	secondary := mustUser(t, s, "small-owner-scale-secondary@example.com")
	now := time.Now().UTC()

	const primaryRows = 5000
	seedLargeLibrary(t, s, primary.ID, primaryRows)
	if _, err := s.db.Exec(`INSERT INTO asset_exif(asset_id, updated_at, update_id)
		SELECT a.id, ?, 'primary-exif-' || substr(a.id, 6) FROM assets a WHERE a.owner_id = ?`, ts(now), primary.ID); err != nil {
		t.Fatalf("seed primary exif: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO asset_ocr(asset_id, lines, updated_at, update_id)
		SELECT a.id, '[]', ?, 'primary-ocr-' || substr(a.id, 6) FROM assets a WHERE a.owner_id = ?`, ts(now), primary.ID); err != nil {
		t.Fatalf("seed primary ocr: %v", err)
	}

	secondaryAssets := make([]*Asset, 2)
	for i := range secondaryAssets {
		asset := mustAsset(t, s, secondary.ID, fmt.Sprintf("small-owner-scale-secondary-%d.jpg", i), now, fmt.Sprintf("small-owner-scale-secondary-%d", i))
		secondaryAssets[i] = asset
		if _, err := s.db.Exec(`UPDATE asset_exif SET update_id = ? WHERE asset_id = ?`, fmt.Sprintf("zzzz-secondary-exif-%d", i), asset.ID); err != nil {
			t.Fatalf("set secondary exif cursor: %v", err)
		}
		lines := fmt.Sprintf(`[{"text":"secondary-%d","x1":0,"y1":0,"x2":1,"y2":1,"confidence":0.9}]`, i)
		if _, err := s.db.Exec(`INSERT INTO asset_ocr(asset_id, lines, updated_at, update_id)
			VALUES(?, ?, ?, ?)`, asset.ID, lines, ts(now), fmt.Sprintf("zzzz-secondary-ocr-%d", i)); err != nil {
			t.Fatalf("seed secondary ocr: %v", err)
		}
	}

	few, err := s.ownerHasFewAssets(primary.ID)
	if err != nil {
		t.Fatalf("ownerHasFewAssets(primary): %v", err)
	}
	if few {
		t.Fatal("primary owner with 5000 assets was classified as small")
	}
	few, err = s.ownerHasFewAssets(secondary.ID)
	if err != nil {
		t.Fatalf("ownerHasFewAssets(secondary): %v", err)
	}
	if !few {
		t.Fatal("secondary owner with two assets was not classified as small")
	}

	started := time.Now()
	exifs, err := s.ListAssetExifsAfter(secondary.ID, "", 0)
	exifElapsed := time.Since(started)
	if err != nil {
		t.Fatalf("ListAssetExifsAfter: %v", err)
	}
	if len(exifs) != 2 {
		t.Fatalf("secondary exif rows = %d, want 2", len(exifs))
	}
	for _, exif := range exifs {
		if exif.AssetID != secondaryAssets[0].ID && exif.AssetID != secondaryAssets[1].ID {
			t.Fatalf("secondary exif stream returned asset %q", exif.AssetID)
		}
	}
	if exifElapsed >= 50*time.Millisecond {
		t.Fatalf("secondary exif sync took %v, want < 50ms", exifElapsed)
	}

	started = time.Now()
	entries, err := s.ListAssetOcrAfter(secondary.ID, "", 0)
	ocrElapsed := time.Since(started)
	if err != nil {
		t.Fatalf("ListAssetOcrAfter: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("secondary OCR entries = %d, want 2", len(entries))
	}
	for _, entry := range entries {
		if entry.AssetID != secondaryAssets[0].ID && entry.AssetID != secondaryAssets[1].ID {
			t.Fatalf("secondary OCR stream returned asset %q", entry.AssetID)
		}
	}
	if ocrElapsed >= 50*time.Millisecond {
		t.Fatalf("secondary OCR sync took %v, want < 50ms", ocrElapsed)
	}
}
