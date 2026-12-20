package store

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// mustAlbum writes an album with an explicit created_at, which CreateAlbum
// cannot do: two albums made in the same millisecond tie on created_at and the
// listing then breaks the tie by a random uuid, so a test that asserts an order
// has to control the timestamp.
func mustAlbum(t *testing.T, s *Store, ownerID, name string, created time.Time) *Album {
	t.Helper()
	al := &Album{
		ID:        NewUUIDv4(),
		OwnerID:   ownerID,
		Name:      name,
		Order:     "desc",
		CreatedAt: created,
		UpdatedAt: created,
		UpdateID:  NewUpdateID(),
	}
	if err := s.UpsertImportedAlbum(al); err != nil {
		t.Fatalf("UpsertImportedAlbum(%q): %v", name, err)
	}
	return al
}

func albumNames(albums []Album) string {
	names := make([]string, len(albums))
	for i, al := range albums {
		names[i] = al.Name
	}
	return strings.Join(names, ",")
}

func listedAlbums(t *testing.T, s *Store, userID string) []Album {
	t.Helper()
	albums, err := s.ListAlbums(userID)
	if err != nil {
		t.Fatalf("ListAlbums: %v", err)
	}
	return albums
}

// TestAlbumPinning covers the v4 pin end to end against real rows: the flag
// round-trips, the listing floats pinned albums and leaves the unpinned ones in
// their old order, and only the owner can move it.
func TestAlbumPinning(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "pins@example.com")
	stranger := mustUser(t, s, "pins-stranger@example.com")
	base := time.Date(2024, 3, 1, 12, 0, 0, 0, time.UTC)

	older := mustAlbum(t, s, owner.ID, "Older", base.Add(-2*time.Hour))
	newer := mustAlbum(t, s, owner.ID, "Newer", base.Add(-time.Hour))
	newest := mustAlbum(t, s, owner.ID, "Newest", base)

	// A column added without a default would make every existing album pinned or
	// unreadable, so the migration's default is part of the contract.
	if got := albumNames(listedAlbums(t, s, owner.ID)); got != "Newest,Newer,Older" {
		t.Fatalf("fresh albums = %q, want newest first", got)
	}
	for _, al := range listedAlbums(t, s, owner.ID) {
		if al.IsPinned {
			t.Fatalf("album %q came back pinned before anything pinned it", al.Name)
		}
	}

	pinned, err := s.SetAlbumPinned(owner.ID, older.ID, true)
	if err != nil {
		t.Fatalf("SetAlbumPinned: %v", err)
	}
	if !pinned.IsPinned {
		t.Fatalf("SetAlbumPinned returned isPinned = false")
	}
	if pinned.UpdateID == older.UpdateID {
		t.Fatalf("pin left update_id at %q, so AlbumsV3 would never stream it", pinned.UpdateID)
	}
	if !pinned.UpdatedAt.After(older.UpdatedAt) {
		t.Fatalf("pin left updated_at at %v, want it after %v", pinned.UpdatedAt, older.UpdatedAt)
	}

	// Pinned first, then the untouched albums in exactly their old order.
	if got := albumNames(listedAlbums(t, s, owner.ID)); got != "Older,Newest,Newer" {
		t.Fatalf("pinned listing = %q, want the pin to lead", got)
	}
	fromGet, _, _, err := s.GetAlbum(older.ID, false)
	if err != nil {
		t.Fatalf("GetAlbum: %v", err)
	}
	if !fromGet.IsPinned {
		t.Fatalf("GetAlbum lost the pin: %+v", fromGet)
	}

	// Unpinning puts the album back where its created_at says it belongs.
	unpinned, err := s.SetAlbumPinned(owner.ID, older.ID, false)
	if err != nil {
		t.Fatalf("unpin: %v", err)
	}
	if unpinned.IsPinned {
		t.Fatalf("unpin left isPinned = true")
	}
	if got := albumNames(listedAlbums(t, s, owner.ID)); got != "Newest,Newer,Older" {
		t.Fatalf("unpinned listing = %q, want the created_at order back", got)
	}

	// Somebody else cannot pin the album, and neither can a guessed id.
	if _, err := s.SetAlbumPinned(stranger.ID, older.ID, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stranger pin err = %v, want ErrNotFound", err)
	}
	if _, err := s.SetAlbumPinned(owner.ID, "no-such-album", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown album pin err = %v, want ErrNotFound", err)
	}
	if again, _, _, err := s.GetAlbum(older.ID, false); err != nil {
		t.Fatalf("GetAlbum after refused pins: %v", err)
	} else if again.IsPinned {
		t.Fatalf("a refused pin still flipped the flag")
	}
	if newer.IsPinned || newest.IsPinned {
		t.Fatalf("a pin leaked onto another album: newer=%v newest=%v", newer.IsPinned, newest.IsPinned)
	}

	// The pin travels on the sync cursor: the album shows up past a cursor that
	// predates the pin, carrying the new flag and id.
	cursor := newest.UpdateID
	bumped, err := s.SetAlbumPinned(owner.ID, older.ID, true)
	if err != nil {
		t.Fatalf("re-pin: %v", err)
	}
	after, err := s.ListAlbumsAfter(owner.ID, cursor)
	if err != nil {
		t.Fatalf("ListAlbumsAfter: %v", err)
	}
	if len(after) != 1 || after[0].ID != older.ID {
		t.Fatalf("ListAlbumsAfter(%q) = %s, want just %q", cursor, albumNames(after), older.Name)
	}
	if !after[0].IsPinned || after[0].UpdateID != bumped.UpdateID {
		t.Fatalf("streamed album = %+v, want the pinned row %q", after[0], bumped.UpdateID)
	}
}

// TestAlbumPinSurvivesRename keeps the pin off UpdateAlbum's column list drift:
// a rename must not quietly unpin the album through a stale upsert.
func TestAlbumPinSurvivesRename(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "pin-rename@example.com")
	al := mustAlbum(t, s, owner.ID, "Holidays", time.Date(2024, 3, 1, 12, 0, 0, 0, time.UTC))

	if _, err := s.SetAlbumPinned(owner.ID, al.ID, true); err != nil {
		t.Fatalf("SetAlbumPinned: %v", err)
	}
	renamed := "Holidays 2024"
	updated, err := s.UpdateAlbum(owner.ID, al.ID, &renamed, nil, nil, nil, nil)
	if err != nil {
		t.Fatalf("UpdateAlbum: %v", err)
	}
	if !updated.IsPinned {
		t.Fatalf("rename dropped the pin: %+v", updated)
	}
}

// TestBulkUntagAssets covers DELETE /api/tags/assets: one transaction over many
// tags and many assets, a repeat reports 0, and a tag that is not the caller's
// fails the whole batch instead of deleting a subset.
func TestBulkUntagAssets(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "bulk-untag@example.com")
	other := mustUser(t, s, "bulk-untag-other@example.com")
	now := time.Date(2024, 5, 1, 9, 0, 0, 0, time.UTC)
	a1 := mustAsset(t, s, owner.ID, "bu-one.jpg", now, "sum-bu-one")
	a2 := mustAsset(t, s, owner.ID, "bu-two.jpg", now.Add(time.Hour), "sum-bu-two")

	trips, err := s.CreateTag(owner.ID, "Trips", "#ff0000", nil)
	if err != nil {
		t.Fatalf("create trips tag: %v", err)
	}
	family, err := s.CreateTag(owner.ID, "Family", "", nil)
	if err != nil {
		t.Fatalf("create family tag: %v", err)
	}
	foreign, err := s.CreateTag(other.ID, "Trips", "", nil)
	if err != nil {
		t.Fatalf("create foreign tag: %v", err)
	}
	if _, err := s.TagAssets(owner.ID, trips.ID, []string{a1.ID, a2.ID}); err != nil {
		t.Fatalf("tag trips: %v", err)
	}
	if _, err := s.TagAssets(owner.ID, family.ID, []string{a1.ID}); err != nil {
		t.Fatalf("tag family: %v", err)
	}

	removed, err := s.BulkUntagAssets(owner.ID, []string{trips.ID, family.ID}, []string{a1.ID, a2.ID})
	if err != nil {
		t.Fatalf("BulkUntagAssets: %v", err)
	}
	if removed != 3 {
		t.Fatalf("BulkUntagAssets removed %d links, want 3", removed)
	}
	for _, tag := range []*Tag{trips, family} {
		ids, err := s.AssetsForTag(owner.ID, tag.ID)
		if err != nil {
			t.Fatalf("AssetsForTag(%q): %v", tag.Name, err)
		}
		if len(ids) != 0 {
			t.Fatalf("tag %q still carries %v", tag.Name, ids)
		}
	}

	// The same request again is a no-op, not an error.
	if again, err := s.BulkUntagAssets(owner.ID, []string{trips.ID, family.ID}, []string{a1.ID, a2.ID}); err != nil || again != 0 {
		t.Fatalf("repeat BulkUntagAssets = %d, %v; want 0, nil", again, err)
	}
	// Empty lists are answered without touching the database.
	if none, err := s.BulkUntagAssets(owner.ID, nil, []string{a1.ID}); err != nil || none != 0 {
		t.Fatalf("empty tag list = %d, %v; want 0, nil", none, err)
	}
	if none, err := s.BulkUntagAssets(owner.ID, []string{trips.ID}, nil); err != nil || none != 0 {
		t.Fatalf("empty asset list = %d, %v; want 0, nil", none, err)
	}

	// One tag that is not this owner's fails the batch and deletes nothing.
	if _, err := s.TagAssets(owner.ID, trips.ID, []string{a1.ID}); err != nil {
		t.Fatalf("re-tag trips: %v", err)
	}
	for _, bad := range [][]string{{trips.ID, foreign.ID}, {foreign.ID}, {trips.ID, "no-such-tag"}} {
		if _, err := s.BulkUntagAssets(owner.ID, bad, []string{a1.ID}); !errors.Is(err, ErrNotFound) {
			t.Fatalf("BulkUntagAssets(%v) err = %v, want ErrNotFound", bad, err)
		}
		ids, err := s.AssetsForTag(owner.ID, trips.ID)
		if err != nil {
			t.Fatalf("AssetsForTag after refused batch: %v", err)
		}
		if len(ids) != 1 || ids[0] != a1.ID {
			t.Fatalf("a refused batch deleted links: %v", ids)
		}
	}
}

// TestTagsForAssets covers POST /api/tags/assets/search: every requested asset
// answered in one pass, in tag-value order, with only the caller's tags.
func TestTagsForAssets(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "tags-for-assets@example.com")
	other := mustUser(t, s, "tags-for-assets-other@example.com")
	now := time.Date(2024, 5, 1, 9, 0, 0, 0, time.UTC)
	a1 := mustAsset(t, s, owner.ID, "tfa-one.jpg", now, "sum-tfa-one")
	a2 := mustAsset(t, s, owner.ID, "tfa-two.jpg", now.Add(time.Hour), "sum-tfa-two")
	a3 := mustAsset(t, s, owner.ID, "tfa-three.jpg", now.Add(2*time.Hour), "sum-tfa-three")

	trips, err := s.CreateTag(owner.ID, "Trips", "#ff0000", nil)
	if err != nil {
		t.Fatalf("create trips: %v", err)
	}
	family, err := s.CreateTag(owner.ID, "Family", "", nil)
	if err != nil {
		t.Fatalf("create family: %v", err)
	}
	if _, err := s.TagAssets(owner.ID, trips.ID, []string{a1.ID, a2.ID}); err != nil {
		t.Fatalf("tag trips: %v", err)
	}
	if _, err := s.TagAssets(owner.ID, family.ID, []string{a1.ID}); err != nil {
		t.Fatalf("tag family: %v", err)
	}
	// A label from another account on the same asset. TagAssets refuses to link
	// an asset its caller does not own, so the link is written directly: this is
	// a shared asset carrying somebody else's tag, which must not surface.
	private, err := s.CreateTag(other.ID, "Private", "", nil)
	if err != nil {
		t.Fatalf("create foreign tag: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO tag_asset(tag_id, asset_id) VALUES(?, ?)`, private.ID, a1.ID); err != nil {
		t.Fatalf("link foreign tag: %v", err)
	}

	got, err := s.TagsForAssets(owner.ID, []string{a1.ID, a2.ID, a3.ID, a1.ID, ""})
	if err != nil {
		t.Fatalf("TagsForAssets: %v", err)
	}
	if names := tagNames(got[a1.ID]); names != "Family,Trips" {
		t.Fatalf("asset one tags = %q, want Family,Trips by value", names)
	}
	if names := tagNames(got[a2.ID]); names != "Trips" {
		t.Fatalf("asset two tags = %q, want Trips", names)
	}
	if _, ok := got[a3.ID]; ok {
		t.Fatalf("untagged asset came back with %v", got[a3.ID])
	}
	if len(got) != 2 {
		t.Fatalf("TagsForAssets returned %d keys, want the 2 tagged assets: %v", len(got), got)
	}

	// The tagJoinSelectColumns decode has to fill the whole tag, not just the
	// columns the caller happened to look at.
	if tag := got[a2.ID][0]; tag.OwnerID != owner.ID || tag.UpdateID == "" || tag.CreatedAt.IsZero() {
		t.Fatalf("tag decoded incomplete: %+v", tag)
	}

	// Looked up as the other account, only its own tag is visible.
	foreign, err := s.TagsForAssets(other.ID, []string{a1.ID})
	if err != nil {
		t.Fatalf("TagsForAssets as the other owner: %v", err)
	}
	if names := tagNames(foreign[a1.ID]); names != "Private" {
		t.Fatalf("other owner tags = %q, want Private only", names)
	}

	// Unknown asset ids and an unknown owner are empty answers, not errors.
	if none, err := s.TagsForAssets(owner.ID, []string{"no-such-asset"}); err != nil || len(none) != 0 {
		t.Fatalf("unknown asset = %v, %v; want an empty map", none, err)
	}
	if none, err := s.TagsForAssets("no-such-owner", []string{a1.ID}); err != nil || len(none) != 0 {
		t.Fatalf("unknown owner = %v, %v; want an empty map", none, err)
	}
	if none, err := s.TagsForAssets(owner.ID, nil); err != nil || len(none) != 0 {
		t.Fatalf("empty selection = %v, %v; want an empty map", none, err)
	}
}

func tagNames(tags []Tag) string {
	names := make([]string, len(tags))
	for i, tag := range tags {
		names[i] = tag.Name
	}
	return strings.Join(names, ",")
}

// TestTagsForAssetsChunks keeps the batch honest across batchChunk: a selection
// larger than one statement must not lose the tail.
func TestTagsForAssetsChunks(t *testing.T) {
	s := newTestStore(t)
	owner := mustUser(t, s, "tags-chunks@example.com")
	base := time.Date(2024, 5, 1, 9, 0, 0, 0, time.UTC)
	total := batchChunk + 5
	ids := make([]string, 0, total)
	for i := 0; i < total; i++ {
		a := mustAsset(t, s, owner.ID, fmt.Sprintf("chunk-%03d.jpg", i), base.Add(time.Duration(i)*time.Minute),
			fmt.Sprintf("sum-chunk-%03d", i))
		ids = append(ids, a.ID)
	}
	tag, err := s.CreateTag(owner.ID, "Chunked", "", nil)
	if err != nil {
		t.Fatalf("create tag: %v", err)
	}
	first, last := ids[0], ids[len(ids)-1]
	if _, err := s.TagAssets(owner.ID, tag.ID, []string{first, last}); err != nil {
		t.Fatalf("tag the ends: %v", err)
	}

	got, err := s.TagsForAssets(owner.ID, ids)
	if err != nil {
		t.Fatalf("TagsForAssets: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("TagsForAssets over %d assets returned %d tagged, want 2", total, len(got))
	}
	for _, id := range []string{first, last} {
		if len(got[id]) != 1 || got[id][0].ID != tag.ID {
			t.Fatalf("asset %q tags = %+v, want the one tag", id, got[id])
		}
	}
}

// setCoordinates gives an asset a GPS position through its EXIF row, which is
// the only place the timeline looks for one.
func setCoordinates(t *testing.T, s *Store, assetID string, lat, lon float64) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE asset_exif SET latitude = ?, longitude = ? WHERE asset_id = ?`,
		lat, lon, assetID); err != nil {
		t.Fatalf("set coordinates on %q: %v", assetID, err)
	}
}

// TestTimeBucketFiltersCoordinates covers the hasCoordinates split of the
// timeline: both buckets and the month page, in both directions, with nil left
// byte-identical to the pre-v4 answer.
func TestTimeBucketFiltersCoordinates(t *testing.T) {
	s := newTestStore(t)
	u := mustUser(t, s, "buckets-gps@example.com")
	may := time.Date(2024, 5, 10, 9, 0, 0, 0, time.UTC)
	june := time.Date(2024, 6, 2, 9, 0, 0, 0, time.UTC)
	mapped1 := mustAsset(t, s, u.ID, "gps-may-1.jpg", may, "sum-gps-may-1")
	mapped2 := mustAsset(t, s, u.ID, "gps-may-2.jpg", may.AddDate(0, 0, 1), "sum-gps-may-2")
	plain := mustAsset(t, s, u.ID, "plain-may.jpg", may.AddDate(0, 0, 2), "sum-plain-may")
	juneMapped := mustAsset(t, s, u.ID, "gps-june.jpg", june, "sum-gps-june")
	setCoordinates(t, s, mapped1.ID, 52.52, 13.405)
	setCoordinates(t, s, mapped2.ID, 48.8566, 2.3522)
	setCoordinates(t, s, juneMapped.ID, 40.4168, -3.7038)
	notTrashed := false

	base := TimeBucketFilter{OwnerID: u.ID, Visibility: "timeline", IsTrashed: &notTrashed, Order: "desc"}

	// nil is the pre-v4 request and must keep answering from the aggregate.
	legacy, err := s.GetTimeBuckets(u.ID, "", nil, &notTrashed, "timeline", "desc")
	if err != nil {
		t.Fatalf("GetTimeBuckets: %v", err)
	}
	unfiltered, err := s.GetTimeBucketsWithFilter(base)
	if err != nil {
		t.Fatalf("GetTimeBucketsWithFilter(nil coordinates): %v", err)
	}
	if len(unfiltered) != len(legacy) {
		t.Fatalf("unfiltered buckets = %v, public query = %v", unfiltered, legacy)
	}
	for i := range legacy {
		if unfiltered[i] != legacy[i] {
			t.Fatalf("bucket %d = %+v, want %+v", i, unfiltered[i], legacy[i])
		}
	}
	if want := "2024-06-01T00:00:00.000Z=1,2024-05-01T00:00:00.000Z=3"; bucketCounts(unfiltered) != want {
		t.Fatalf("unfiltered buckets = %s, want %s", bucketCounts(unfiltered), want)
	}

	mapped := base
	mapped.HasCoordinates = ptrBool(true)
	withGPS, err := s.GetTimeBucketsWithFilter(mapped)
	if err != nil {
		t.Fatalf("GetTimeBucketsWithFilter(hasCoordinates=true): %v", err)
	}
	if want := "2024-06-01T00:00:00.000Z=1,2024-05-01T00:00:00.000Z=2"; bucketCounts(withGPS) != want {
		t.Fatalf("geotagged buckets = %s, want %s", bucketCounts(withGPS), want)
	}

	unmapped := base
	unmapped.HasCoordinates = ptrBool(false)
	withoutGPS, err := s.GetTimeBucketsWithFilter(unmapped)
	if err != nil {
		t.Fatalf("GetTimeBucketsWithFilter(hasCoordinates=false): %v", err)
	}
	if want := "2024-05-01T00:00:00.000Z=1"; bucketCounts(withoutGPS) != want {
		t.Fatalf("untagged-position buckets = %s, want %s", bucketCounts(withoutGPS), want)
	}

	// The rows path obeys the same split, and nil leaves it as it was.
	legacyRows, err := s.GetTimeBucketRows(u.ID, "2024-05", "", nil, &notTrashed, "timeline", "desc")
	if err != nil {
		t.Fatalf("GetTimeBucketRows: %v", err)
	}
	rowsFilter := base
	rowsFilter.TimeBucket = "2024-05"
	unfilteredRows, err := s.GetTimeBucketRowsWithFilter(rowsFilter)
	if err != nil {
		t.Fatalf("GetTimeBucketRowsWithFilter(nil): %v", err)
	}
	if got, want := rowIDs(unfilteredRows), rowIDs(legacyRows); got != want {
		t.Fatalf("unfiltered rows = %s, want %s", got, want)
	}

	rowsFilter.HasCoordinates = ptrBool(true)
	gpsRows, err := s.GetTimeBucketRowsWithFilter(rowsFilter)
	if err != nil {
		t.Fatalf("GetTimeBucketRowsWithFilter(true): %v", err)
	}
	if got, want := rowIDs(gpsRows), strings.Join([]string{mapped2.ID, mapped1.ID}, ","); got != want {
		t.Fatalf("geotagged rows = %s, want %s (newest first)", got, want)
	}

	rowsFilter.HasCoordinates = ptrBool(false)
	plainRows, err := s.GetTimeBucketRowsWithFilter(rowsFilter)
	if err != nil {
		t.Fatalf("GetTimeBucketRowsWithFilter(false): %v", err)
	}
	if got, want := rowIDs(plainRows), plain.ID; got != want {
		t.Fatalf("positionless rows = %s, want %s", got, want)
	}

	// A month with nothing geotagged is an empty answer, not an error.
	rowsFilter.TimeBucket = "2024-07"
	rowsFilter.HasCoordinates = ptrBool(true)
	if empty, err := s.GetTimeBucketRowsWithFilter(rowsFilter); err != nil || len(empty) != 0 {
		t.Fatalf("empty month = %v, %v; want no rows", empty, err)
	}
}

func bucketCounts(buckets []TimeBucket) string {
	parts := make([]string, len(buckets))
	for i, b := range buckets {
		parts[i] = fmt.Sprintf("%s=%d", b.TimeBucket, b.Count)
	}
	return strings.Join(parts, ",")
}

func rowIDs(rows []TimeBucketRow) string {
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	return strings.Join(ids, ",")
}

// TestTimeBucketFilterKeepsMonthCountsFastPath is the guard the SQL shape cannot
// give: an unfiltered timeline still answers from asset_month_counts, and asking
// for coordinates has to go to asset_exif instead of returning the unfiltered
// counts.
func TestTimeBucketFilterKeepsMonthCountsFastPath(t *testing.T) {
	log := installQueryCounter(t)
	s := newTestStore(t)
	u := mustUser(t, s, "buckets-fastpath@example.com")
	mustAsset(t, s, u.ID, "fp-one.jpg", time.Date(2024, 5, 1, 9, 0, 0, 0, time.UTC), "sum-fp-one")
	notTrashed := false

	filter := TimeBucketFilter{OwnerID: u.ID, Visibility: "timeline", IsTrashed: &notTrashed, Order: "desc"}

	log.reset()
	if _, err := s.GetTimeBucketsWithFilter(filter); err != nil {
		t.Fatalf("unfiltered buckets: %v", err)
	}
	if n := log.count("asset_month_counts"); n != 1 {
		t.Fatalf("unfiltered timeline issued %d month-count queries, want 1: %v", n, log.statements())
	}
	if n := log.count("asset_exif"); n != 0 {
		t.Fatalf("unfiltered timeline read asset_exif %d times, want 0", n)
	}

	filter.HasCoordinates = ptrBool(true)
	log.reset()
	if _, err := s.GetTimeBucketsWithFilter(filter); err != nil {
		t.Fatalf("geotagged buckets: %v", err)
	}
	if n := log.count("asset_month_counts"); n != 0 {
		t.Fatalf("geotagged timeline answered from the aggregate %d times, want 0", n)
	}
	if n := log.count("asset_exif"); n != 1 {
		t.Fatalf("geotagged timeline issued %d asset_exif queries, want 1: %v", n, log.statements())
	}
}
