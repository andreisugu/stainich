package store

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/andreisugu/stainich/internal/dedup"
)

// DuplicateGroup is one set of assets that are the same picture, either because
// they share a checksum or because their perceptual hashes agree.
// SuggestedKeep is the copy worth keeping: the highest-resolution one, so the
// cleanup loses no pixels.
type DuplicateGroup struct {
	DuplicateID      string   `json:"duplicateId"`
	AssetIDs         []string `json:"assetIds"`
	SuggestedKeepIDs []string `json:"suggestedKeepAssetIds"`
}

// DuplicateGroups lists the groups the dedupe screen shows: the perceptual
// groups a previous ComputeDuplicateGroups run stored, plus any checksum group
// the catalogue still holds.
//
// The stored groups are read from asset_duplicates, which is small by design, so
// this endpoint never touches the library's indexes. Members are re-checked
// against the live set on the way out: a copy that was trashed or locked since
// the run must not be offered for deletion, and a group left with fewer than two
// live members is dropped rather than shown as a group of one.
func (s *Store) DuplicateGroups(ownerID string, limit int) ([]DuplicateGroup, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	perceptual, err := s.storedDuplicateGroups(ownerID, limit)
	if err != nil {
		return nil, err
	}
	checksum, err := s.checksumDuplicateGroups(ownerID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]DuplicateGroup, 0, len(perceptual)+len(checksum))
	seen := make(map[string]bool, len(perceptual)+len(checksum))
	for _, group := range perceptual {
		seen[assetSetKey(group.AssetIDs)] = true
		out = append(out, group)
	}
	for _, group := range checksum {
		// A pair the perceptual screen already reported must not appear twice
		// with two different IDs: the app would show the same two photos in two
		// cards.
		if seen[assetSetKey(group.AssetIDs)] {
			continue
		}
		out = append(out, group)
	}
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// storedDuplicateGroups reads the perceptual groups of a previous run.
func (s *Store) storedDuplicateGroups(ownerID string, limit int) ([]DuplicateGroup, error) {
	rows, err := s.reader().Query(`SELECT d.duplicate_id, d.asset_id, d.is_suggested
		FROM asset_duplicates d JOIN assets a ON a.id = d.asset_id
		WHERE d.owner_id = ? AND d.dismissed = 0
		  AND a.deleted_at IS NULL AND a.visibility <> 'locked'
		ORDER BY d.duplicate_id ASC, a.file_created_at ASC, a.id ASC`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: duplicate groups: %w", err)
	}
	defer rows.Close()
	out := make([]DuplicateGroup, 0, 16)
	var current *DuplicateGroup
	for rows.Next() {
		var duplicateID, assetID string
		var suggested int
		if err := rows.Scan(&duplicateID, &assetID, &suggested); err != nil {
			return nil, fmt.Errorf("store: duplicate groups: %w", err)
		}
		if current == nil || current.DuplicateID != duplicateID {
			out = append(out, DuplicateGroup{DuplicateID: duplicateID})
			current = &out[len(out)-1]
		}
		current.AssetIDs = append(current.AssetIDs, assetID)
		if suggested != 0 {
			current.SuggestedKeepIDs = append(current.SuggestedKeepIDs, assetID)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: duplicate groups: %w", err)
	}
	kept := out[:0]
	for _, group := range out {
		if len(group.AssetIDs) < 2 {
			continue
		}
		// A suggestion whose copy was trashed in the meantime is no suggestion,
		// so the group falls back to the first live member rather than leaving
		// the app with nothing to preselect.
		if len(group.SuggestedKeepIDs) == 0 {
			group.SuggestedKeepIDs = group.AssetIDs[:1]
		}
		kept = append(kept, group)
	}
	if len(kept) > limit {
		kept = kept[:limit]
	}
	return kept, nil
}

// checksumDuplicateGroups finds checksums that appear more than once for an
// owner. It caps the number of groups so a pathological library cannot make this
// endpoint expensive: duplicates are reviewed by hand, nobody scrolls past a
// hundred.
func (s *Store) checksumDuplicateGroups(ownerID string, limit int) ([]DuplicateGroup, error) {
	// The predicate matches idx_assets_checksum_unique exactly (owner_id,
	// checksum, WHERE checksum != '' AND deleted_at IS NULL) so the GROUP BY
	// runs index-only. Adding visibility <> 'locked' here instead forces a table
	// page per row: 94 s on a 221k-asset library against 0.5 s index-only.
	// Locked copies are still filtered when the members are loaded below, and a
	// group left with fewer than two members is dropped, so the answer is the
	// same. That index also makes a group of two impossible for live assets.
	rows, err := s.reader().Query(`SELECT checksum, COUNT(*) AS n FROM assets
		WHERE owner_id = ? AND deleted_at IS NULL AND checksum <> ''
		GROUP BY checksum HAVING n > 1 ORDER BY n DESC, checksum LIMIT ?`, ownerID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: duplicate groups: %w", err)
	}
	defer rows.Close()
	checksums := make([]string, 0, limit)
	for rows.Next() {
		var checksum string
		var n int
		if err := rows.Scan(&checksum, &n); err != nil {
			return nil, fmt.Errorf("store: duplicate groups: %w", err)
		}
		checksums = append(checksums, checksum)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: duplicate groups: %w", err)
	}
	out := make([]DuplicateGroup, 0, len(checksums))
	for _, checksum := range checksums {
		arows, err := s.reader().Query(`SELECT id FROM assets
			WHERE owner_id = ? AND checksum = ? AND deleted_at IS NULL AND visibility <> 'locked'
			ORDER BY file_created_at ASC, id ASC`, ownerID, checksum)
		if err != nil {
			return nil, fmt.Errorf("store: duplicate members: %w", err)
		}
		ids := make([]string, 0, 4)
		for arows.Next() {
			var id string
			if err := arows.Scan(&id); err != nil {
				arows.Close()
				return nil, fmt.Errorf("store: duplicate members: %w", err)
			}
			ids = append(ids, id)
		}
		if err := arows.Close(); err != nil {
			return nil, fmt.Errorf("store: duplicate members: %w", err)
		}
		if len(ids) < 2 {
			continue
		}
		out = append(out, DuplicateGroup{DuplicateID: checksum, AssetIDs: ids, SuggestedKeepIDs: ids[:1]})
	}
	return out, nil
}

// assetSetKey is a comparable form of a group's membership, used to make sure the
// same pair of photos is never reported under two IDs.
func assetSetKey(ids []string) string {
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	return strings.Join(sorted, "\x00")
}

// duplicateGroupID derives a group's ID from its membership, so the same set of
// photos gets the same ID on every run. That is what lets a dismissal survive a
// rerun: the stored row and the recomputed group agree.
func duplicateGroupID(assetIDs []string) string {
	sum := sha256.Sum256([]byte(assetSetKey(assetIDs)))
	return "p" + hex.EncodeToString(sum[:8])
}

// UpsertAssetDHash records the perceptual difference hash of one asset. The hash
// is a uint64, stored as the signed integer SQLite holds natively and read back
// unchanged, since the bits are what matter and int64(uint64) round-trips them.
func (s *Store) UpsertAssetDHash(ownerID, assetID string, hash uint64) error {
	if strings.TrimSpace(ownerID) == "" || strings.TrimSpace(assetID) == "" {
		return fmt.Errorf("store: asset dhash needs an owner and an asset")
	}
	_, err := s.db.Exec(`INSERT INTO asset_hashes(asset_id, owner_id, dhash, updated_at)
		VALUES(?, ?, ?, ?)
		ON CONFLICT(asset_id) DO UPDATE SET
			owner_id = excluded.owner_id, dhash = excluded.dhash, updated_at = excluded.updated_at`,
		assetID, ownerID, int64(hash), ts(time.Now().UTC()))
	if err != nil {
		return fmt.Errorf("store: upsert asset dhash: %w", err)
	}
	return nil
}

// ListUnhashedAssetIDs pages the live, unlocked images that have no perceptual
// hash yet, keyset-paginated on the asset ID after afterID. A caller walks the
// catalogue one bounded batch at a time, so a backfill over a large library never
// holds more than a batch of IDs in memory.
func (s *Store) ListUnhashedAssetIDs(ownerID, afterID string, limit int) ([]string, error) {
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	// The left join is the "missing row" test: an asset is unhashed exactly when
	// asset_hashes has no row for it. Ordering by the primary key keeps the
	// keyset predicate (a.id > ?) and the sort on the same index, so the scan
	// walks forward instead of sorting the owner's library per batch.
	rows, err := s.reader().Query(`SELECT a.id FROM assets a
		LEFT JOIN asset_hashes h ON h.asset_id = a.id
		WHERE a.owner_id = ? AND a.type = 'IMAGE'
		  AND a.deleted_at IS NULL AND a.visibility <> 'locked'
		  AND h.asset_id IS NULL AND a.id > ?
		ORDER BY a.id ASC LIMIT ?`, ownerID, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("store: unhashed assets: %w", err)
	}
	defer rows.Close()
	out := make([]string, 0, limit)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: unhashed assets: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: unhashed assets: %w", err)
	}
	return out, nil
}

// maxBucketMembers mirrors the bound internal/dedup puts on a CLIP bucket scan.
// A bucket above it yields no pairs there, so collecting more vectors would only
// allocate memory that cannot be used.
const maxBucketMembers = 1024

// ComputeDuplicateGroups runs both near-duplicate screens for one owner and
// rewrites the groups the dedupe screen reads.
//
// Step A is multi-index hashing over the stored difference hashes: linear in the
// catalogue instead of quadratic, because a photo library holds every picture its
// owner ever took. Step B is the bucket-local CLIP cosine scan: the quantised
// embeddings already live in k-means buckets, so one bucket at a time is scanned
// pairwise, which keeps RAM at a single bucket's worth of vectors rather than the
// whole index.
//
// A group the owner dismissed stays dismissed: group IDs are derived from
// membership, so a rerun recognises the same set of photos and skips it.
func (s *Store) ComputeDuplicateGroups(ownerID string, maxHamming int, minCLIPCosine float32) (groupsFound, assetsGrouped int, err error) {
	if maxHamming <= 0 {
		maxHamming = dedup.DefaultMaxHamming
	}
	if minCLIPCosine <= 0 {
		minCLIPCosine = 0.97
	}

	entries, err := s.liveDHashEntries(ownerID)
	if err != nil {
		return 0, 0, err
	}
	pairs := dedup.FindDHashPairs(entries, maxHamming)
	clipPairs, err := s.bucketCLIPPairs(ownerID, minCLIPCosine)
	if err != nil {
		return 0, 0, err
	}
	pairs = append(pairs, clipPairs...)
	clusters := dedup.ClusterPairs(pairs)

	dismissed, err := s.dismissedGroupSets(ownerID)
	if err != nil {
		return 0, 0, err
	}
	type pendingGroup struct {
		id     string
		member []string
		keep   string
	}
	staged := make([]pendingGroup, 0, len(clusters))
	for _, cluster := range clusters {
		if len(cluster) < 2 {
			continue
		}
		// A dismissed group covers its own members: recomputing may find the
		// same set or a subset of it (a copy was trashed since), and neither may
		// come back. Membership-derived IDs cover the exact case; the subset
		// test catches the shrunken one.
		if dismissed.covers(cluster) {
			continue
		}
		metas, err := s.assetMetasFor(ownerID, cluster)
		if err != nil {
			return 0, 0, err
		}
		if len(metas) < 2 {
			// The cluster reached the screens but not the live set: a member was
			// trashed, locked or deleted between the two reads.
			continue
		}
		ids := make([]string, 0, len(metas))
		for _, meta := range metas {
			ids = append(ids, meta.ID)
		}
		staged = append(staged, pendingGroup{
			id:     duplicateGroupID(ids),
			member: ids,
			keep:   dedup.SuggestKeep(metas),
		})
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, 0, fmt.Errorf("store: duplicate groups: %w", err)
	}
	defer tx.Rollback()
	// Only the non-dismissed rows are replaced. A dismissed row is the user's
	// last word and outlives every rerun.
	if _, err := tx.Exec(`DELETE FROM asset_duplicates WHERE owner_id = ? AND dismissed = 0`, ownerID); err != nil {
		return 0, 0, fmt.Errorf("store: duplicate groups: %w", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO asset_duplicates
		(duplicate_id, owner_id, asset_id, is_suggested, dismissed, created_at)
		VALUES(?, ?, ?, ?, 0, ?)
		ON CONFLICT(duplicate_id, asset_id) DO UPDATE SET
			is_suggested = excluded.is_suggested, created_at = excluded.created_at`)
	if err != nil {
		return 0, 0, fmt.Errorf("store: duplicate groups: %w", err)
	}
	defer stmt.Close()
	now := ts(time.Now().UTC())
	for _, group := range staged {
		for _, id := range group.member {
			suggested := 0
			if id == group.keep {
				suggested = 1
			}
			if _, err := stmt.Exec(group.id, ownerID, id, suggested, now); err != nil {
				return 0, 0, fmt.Errorf("store: duplicate groups: %w", err)
			}
		}
		assetsGrouped += len(group.member)
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("store: duplicate groups: %w", err)
	}
	return len(staged), assetsGrouped, nil
}

// DismissDuplicateGroup remembers that the owner kept every copy in a group, so a
// later ComputeDuplicateGroups run does not offer it again.
func (s *Store) DismissDuplicateGroup(ownerID, duplicateID string) error {
	if strings.TrimSpace(duplicateID) == "" {
		return fmt.Errorf("store: dismiss duplicate group needs an id")
	}
	if _, err := s.db.Exec(`UPDATE asset_duplicates SET dismissed = 1
		WHERE owner_id = ? AND duplicate_id = ?`, ownerID, duplicateID); err != nil {
		return fmt.Errorf("store: dismiss duplicate group: %w", err)
	}
	return nil
}

// liveDHashEntries reads the perceptual hashes of the owner's live, unlocked
// images, the input FindDHashPairs expects.
func (s *Store) liveDHashEntries(ownerID string) ([]dedup.HashEntry, error) {
	rows, err := s.reader().Query(`SELECT h.asset_id, h.dhash
		FROM asset_hashes h JOIN assets a ON a.id = h.asset_id
		WHERE h.owner_id = ? AND a.deleted_at IS NULL AND a.visibility <> 'locked'
		ORDER BY h.asset_id ASC`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: asset hashes: %w", err)
	}
	defer rows.Close()
	entries := make([]dedup.HashEntry, 0, 1024)
	for rows.Next() {
		var id string
		var raw int64
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, fmt.Errorf("store: asset hashes: %w", err)
		}
		entries = append(entries, dedup.HashEntry{ID: id, Hash: uint64(raw)})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: asset hashes: %w", err)
	}
	return entries, nil
}

// bucketCLIPPairs screens the owner's CLIP index one k-means bucket at a time.
//
// A bucket is the neighbourhood k-means already selected, so an embedding that
// scores above minCosine against another almost always shares one: scanning each
// bucket pairwise is what keeps the screen O(1) in RAM, at one bucket's vectors
// instead of every vector the library holds.
func (s *Store) bucketCLIPPairs(ownerID string, minCosine float32) ([][2]string, error) {
	state, ok, err := s.ClipIndexState()
	if err != nil {
		return nil, err
	}
	if !ok || state.Dims <= 0 || state.Indexed == 0 {
		return nil, nil
	}
	dims := state.Dims
	buckets, err := s.ownerClipBuckets(ownerID)
	if err != nil {
		return nil, err
	}
	pairs := make([][2]string, 0, 16)
	for _, bucket := range buckets {
		ids, vecs, members, err := s.bucketVectors(ownerID, bucket, dims)
		if err != nil {
			return nil, err
		}
		if members < 2 {
			continue
		}
		pairs = append(pairs, dedup.FindBucketCLIPPairs(ids, vecs, dims, minCosine)...)
	}
	return pairs, nil
}

// ownerClipBuckets lists the buckets the owner actually has vectors in. The
// primary key of clip_index starts with owner_id, so this is an index range and
// reads no vector blobs.
func (s *Store) ownerClipBuckets(ownerID string) ([]int, error) {
	rows, err := s.reader().Query(`SELECT DISTINCT bucket FROM clip_index
		WHERE owner_id = ? ORDER BY bucket ASC`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: clip buckets: %w", err)
	}
	defer rows.Close()
	buckets := make([]int, 0, 64)
	for rows.Next() {
		var bucket int
		if err := rows.Scan(&bucket); err != nil {
			return nil, fmt.Errorf("store: clip buckets: %w", err)
		}
		buckets = append(buckets, bucket)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: clip buckets: %w", err)
	}
	return buckets, nil
}

// bucketVectors loads one bucket's live vectors into a flat int8 slice, the
// layout FindBucketCLIPPairs reads. It reports how many members were collected:
// a bucket past the screen's bound is truncated rather than scanned, because that
// scan would return nothing anyway.
func (s *Store) bucketVectors(ownerID string, bucket, dims int) ([]string, []int8, int, error) {
	rows, err := s.reader().Query(`SELECT ci.asset_id, ci.vector
		FROM clip_index ci JOIN assets a ON a.id = ci.asset_id
		WHERE ci.owner_id = ? AND ci.bucket = ?
		  AND a.deleted_at IS NULL AND a.visibility <> 'locked'
		ORDER BY ci.asset_id ASC`, ownerID, bucket)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("store: clip bucket: %w", err)
	}
	defer rows.Close()
	ids := make([]string, 0, 256)
	vecs := make([]int8, 0, 256*dims)
	for rows.Next() {
		var id string
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, nil, 0, fmt.Errorf("store: clip bucket: %w", err)
		}
		// A vector of the wrong length belongs to an index built at another
		// dimensionality. Skipping it keeps the flat slice's stride honest
		// instead of scoring a neighbour against the wrong components.
		if len(blob) != dims {
			continue
		}
		if len(ids) >= maxBucketMembers {
			break
		}
		ids = append(ids, id)
		vecs = append(vecs, decodeInt8(blob)...)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, fmt.Errorf("store: clip bucket: %w", err)
	}
	return ids, vecs, len(ids), nil
}

// assetMetasFor loads what SuggestKeep ranks a group by. It is one query for the
// whole cluster, and it only returns live unlocked members, so a stale cluster
// entry cannot survive into a suggestion.
func (s *Store) assetMetasFor(ownerID string, assetIDs []string) ([]dedup.AssetMeta, error) {
	if len(assetIDs) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(assetIDs)+1)
	args = append(args, ownerID)
	for _, id := range assetIDs {
		args = append(args, id)
	}
	q := `SELECT id, COALESCE(width, 0), COALESCE(height, 0), size_bytes, file_created_at
		FROM assets WHERE owner_id = ? AND id IN (` + placeholders(len(assetIDs)) + `)
		  AND deleted_at IS NULL AND visibility <> 'locked'`
	rows, err := s.reader().Query(q, args...)
	if err != nil {
		return nil, fmt.Errorf("store: duplicate metas: %w", err)
	}
	defer rows.Close()
	metas := make([]dedup.AssetMeta, 0, len(assetIDs))
	for rows.Next() {
		var meta dedup.AssetMeta
		var created string
		if err := rows.Scan(&meta.ID, &meta.Width, &meta.Height, &meta.SizeBytes, &created); err != nil {
			return nil, fmt.Errorf("store: duplicate metas: %w", err)
		}
		if at, err := parseTime(created); err == nil {
			meta.FileCreatedAt = at
		}
		metas = append(metas, meta)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: duplicate metas: %w", err)
	}
	return metas, nil
}

// dismissedSets is the set of groups the owner kept, keyed by their
// membership-derived ID.
type dismissedSets map[string]map[string]bool

// covers reports whether a recomputed cluster is a dismissed group, or a subset
// of one, which is how a group that lost a member to the trash stays dismissed.
func (d dismissedSets) covers(cluster []string) bool {
	if len(d) == 0 {
		return false
	}
	if _, ok := d[duplicateGroupID(cluster)]; ok {
		return true
	}
	for _, members := range d {
		inside := true
		for _, id := range cluster {
			if !members[id] {
				inside = false
				break
			}
		}
		if inside {
			return true
		}
	}
	return false
}

// dismissedGroupSets reads the dismissed groups of an owner with their members,
// so a rerun can recognise them without re-deriving the hashes.
func (s *Store) dismissedGroupSets(ownerID string) (dismissedSets, error) {
	rows, err := s.reader().Query(`SELECT duplicate_id, asset_id FROM asset_duplicates
		WHERE owner_id = ? AND dismissed = 1`, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: dismissed duplicates: %w", err)
	}
	defer rows.Close()
	out := make(dismissedSets, 4)
	for rows.Next() {
		var duplicateID, assetID string
		if err := rows.Scan(&duplicateID, &assetID); err != nil {
			return nil, fmt.Errorf("store: dismissed duplicates: %w", err)
		}
		members, ok := out[duplicateID]
		if !ok {
			members = make(map[string]bool, 4)
			out[duplicateID] = members
		}
		members[assetID] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: dismissed duplicates: %w", err)
	}
	return out, nil
}

// assetsInFolderSQL pages one folder. It is a package variable so the plan test
// can pin the index SQLite must use for it.
var assetsInFolderSQL = `SELECT ` + assetSelectColumns + ` FROM assets a
	WHERE a.owner_id = ? AND a.folder_path = ?
	  AND a.deleted_at IS NULL AND a.visibility <> 'locked'
	ORDER BY a.original_file_name ASC, a.id ASC LIMIT ?`

// AssetsInFolder returns the assets whose original_path sits directly in dir, so
// the app's folder view can list a folder without walking the whole library.
//
// folder_path is the normalized directory of every asset, kept current on write,
// so "in this folder" is one equality on idx_assets_owner_folder rather than a
// LIKE plus an instr() over every row of the owner's library.
func (s *Store) AssetsInFolder(ownerID, dir string, limit int) ([]Asset, error) {
	folder := strings.Trim(strings.TrimSpace(dir), "/")
	if folder == "" {
		return nil, fmt.Errorf("store: folder path is required")
	}
	if limit <= 0 || limit > 5000 {
		limit = 500
	}
	rows, err := s.reader().Query(assetsInFolderSQL, ownerID, folder, limit)
	if err != nil {
		return nil, fmt.Errorf("store: folder assets: %w", err)
	}
	defer rows.Close()
	assets := make([]Asset, 0, 32)
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			return nil, fmt.Errorf("store: folder assets: %w", err)
		}
		assets = append(assets, *a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: folder assets: %w", err)
	}
	if err := s.attachExif(assets); err != nil {
		return nil, err
	}
	return assets, nil
}
