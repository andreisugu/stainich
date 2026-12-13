package store

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

var personColumns = []string{
	"id", "owner_id", "name", "birth_date", "is_hidden", "is_favorite",
	"color", "face_asset_id", "created_at", "updated_at", "update_id",
}

var personSelectColumns = withPrefix("p.", personColumns)

var personUpsertSQL = buildUpsertSQL("people", personColumns, "id", "created_at")

var faceColumns = []string{
	"id", "asset_id", "person_id", "owner_id", "image_width", "image_height",
	"bounding_box_x1", "bounding_box_y1", "bounding_box_x2", "bounding_box_y2",
	"source_type", "is_visible", "deleted_at", "updated_at", "update_id",
}

var faceSelectColumns = withPrefix("f.", faceColumns)

var faceUpsertSQL = buildUpsertSQL("asset_faces", faceColumns, "id")

func scanPerson(sc rowScanner) (*Person, error) {
	var (
		p         Person
		birth     sql.NullString
		hidden    int
		favorite  int
		faceAsset sql.NullString
		createdAt string
		updatedAt string
	)
	if err := sc.Scan(&p.ID, &p.OwnerID, &p.Name, &birth, &hidden, &favorite,
		&p.Color, &faceAsset, &createdAt, &updatedAt, &p.UpdateID); err != nil {
		return nil, err
	}
	p.IsHidden = i2b(hidden)
	p.IsFavorite = i2b(favorite)
	p.FaceAssetID = strPtr(faceAsset)
	var err error
	if p.BirthDate, err = nullTime(birth); err != nil {
		return nil, err
	}
	if p.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, err
	}
	if p.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	return &p, nil
}

func personArgs(p *Person) []any {
	return []any{
		p.ID, p.OwnerID, p.Name, tsPtr(p.BirthDate), b2i(p.IsHidden),
		b2i(p.IsFavorite), p.Color, nullStr(p.FaceAssetID), ts(p.CreatedAt),
		ts(p.UpdatedAt), p.UpdateID,
	}
}

func scanFace(sc rowScanner) (*AssetFace, error) {
	var (
		f         AssetFace
		personID  sql.NullString
		visible   int
		deletedAt sql.NullString
		updatedAt string
	)
	if err := sc.Scan(&f.ID, &f.AssetID, &personID, &f.OwnerID, &f.ImageWidth,
		&f.ImageHeight, &f.BoundingBoxX1, &f.BoundingBoxY1, &f.BoundingBoxX2,
		&f.BoundingBoxY2, &f.SourceType, &visible, &deletedAt, &updatedAt,
		&f.UpdateID); err != nil {
		return nil, err
	}
	f.PersonID = strPtr(personID)
	f.IsVisible = i2b(visible)
	var err error
	if f.DeletedAt, err = nullTime(deletedAt); err != nil {
		return nil, err
	}
	if f.UpdatedAt, err = parseTime(updatedAt); err != nil {
		return nil, err
	}
	return &f, nil
}

func faceArgs(f *AssetFace) []any {
	return []any{
		f.ID, f.AssetID, nullStr(f.PersonID), f.OwnerID, f.ImageWidth,
		f.ImageHeight, f.BoundingBoxX1, f.BoundingBoxY1, f.BoundingBoxX2,
		f.BoundingBoxY2, f.SourceType, b2i(f.IsVisible), tsPtr(f.DeletedAt),
		ts(f.UpdatedAt), f.UpdateID,
	}
}

// GetFaceForPerson returns the best face bounding box for a person, preferring
// the one Immich recorded as their thumbnail asset.
func (s *Store) GetFaceForPerson(ownerID, personID, preferredAssetID string) (*AssetFace, error) {
	row := s.reader().QueryRow(`SELECT `+faceSelectColumns+` FROM asset_faces f
		JOIN assets a ON a.id = f.asset_id
		WHERE f.owner_id = ? AND f.person_id = ? AND f.deleted_at IS NULL AND f.is_visible = 1
		  AND a.deleted_at IS NULL AND a.visibility <> 'locked'
		ORDER BY (f.asset_id = ?) DESC, f.updated_at DESC LIMIT 1`, ownerID, personID, preferredAssetID)
	face, err := scanFace(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: face for person: %w", err)
	}
	return face, nil
}

// UpsertPerson inserts or updates an imported or manually created person.
func (s *Store) UpsertPerson(p *Person) error {
	if p == nil {
		return errors.New("store: nil person")
	}
	if p.ID == "" {
		p.ID = NewUUIDv4()
	}
	if p.OwnerID == "" {
		return errors.New("store: person requires an owner")
	}
	now := time.Now().UTC()
	if p.CreatedAt.IsZero() {
		p.CreatedAt = now
	}
	if p.UpdatedAt.IsZero() {
		p.UpdatedAt = now
	}
	if p.UpdateID == "" {
		p.UpdateID = NewUpdateID()
	}
	if _, err := s.db.Exec(personUpsertSQL, personArgs(p)...); err != nil {
		return fmt.Errorf("store: upsert person %q: %w", p.ID, err)
	}
	return nil
}

// UpsertAssetFace inserts or updates a face bounding box.
func (s *Store) UpsertAssetFace(f *AssetFace) error {
	if f == nil {
		return errors.New("store: nil face")
	}
	if f.ID == "" {
		f.ID = NewUUIDv4()
	}
	if f.AssetID == "" || f.OwnerID == "" {
		return errors.New("store: face requires asset and owner ids")
	}
	if f.UpdatedAt.IsZero() {
		f.UpdatedAt = time.Now().UTC()
	}
	if f.UpdateID == "" {
		f.UpdateID = NewUpdateID()
	}
	if _, err := s.db.Exec(faceUpsertSQL, faceArgs(f)...); err != nil {
		return fmt.Errorf("store: upsert face %q: %w", f.ID, err)
	}
	return nil
}

// ListPeople returns an owner's people, optionally including hidden ones.
func (s *Store) ListPeople(ownerID string, withHidden bool) ([]Person, error) {
	where := "p.owner_id = ?"
	args := []any{ownerID}
	if !withHidden {
		where += " AND p.is_hidden = 0"
	}
	rows, err := s.reader().Query(`SELECT `+personSelectColumns+` FROM people p
		WHERE `+where+` ORDER BY (p.name = '') ASC, p.name ASC, p.id ASC`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list people: %w", err)
	}
	people := make([]Person, 0, 16)
	for rows.Next() {
		p, err := scanPerson(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: list people: %w", err)
		}
		people = append(people, *p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: list people: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: list people: %w", err)
	}
	return people, nil
}

// PeopleFilter is the people list as the API exposes it: the same filters
// handleListPeople used to apply in Go, plus the page it asked for.
type PeopleFilter struct {
	WithHidden bool
	IsFavorite *bool
	IsHidden   *bool
	Name       string
	Page       int
	Size       int
}

// PeoplePage is one page of people plus the totals the list header shows. The
// counts describe everything the filter matched, not just this page.
type PeoplePage struct {
	People      []Person
	Visible     int
	Hidden      int
	HasNextPage bool
}

// ListPeoplePage returns one page of an owner's people and the visible/hidden
// totals of the filtered set.
//
// The filtering, the ordering, the counts and the slice all happen in SQL. The
// handler used to read every person, filter them into a new slice and slice that:
// on a large library that is thousands of rows allocated and thrown away per
// request, for a page of at most a thousand.
//
// Semantics match handleListPeople exactly: withHidden=false still hides hidden
// people even when IsHidden asks for them, and the name match is a case-insensitive
// substring. instr() rather than LIKE because a name is data: a person called
// "100% cotton" must not match the pattern any percent searches for.
func (s *Store) ListPeoplePage(ownerID string, f PeopleFilter) (PeoplePage, error) {
	where := "p.owner_id = ?"
	args := []any{ownerID}
	if !f.WithHidden {
		where += " AND p.is_hidden = 0"
	}
	if f.IsFavorite != nil {
		where += " AND p.is_favorite = ?"
		args = append(args, b2i(*f.IsFavorite))
	}
	if f.IsHidden != nil {
		where += " AND p.is_hidden = ?"
		args = append(args, b2i(*f.IsHidden))
	}
	// lower() is ASCII-only without ICU, which is the one place this filter is
	// narrower than the strings.ToLower it replaces: a name that is not ASCII
	// case-folds only where SQLite folds it.
	if name := strings.ToLower(strings.TrimSpace(f.Name)); name != "" {
		where += " AND instr(lower(p.name), ?) > 0"
		args = append(args, name)
	}

	var page PeoplePage
	if err := s.reader().QueryRow(`SELECT
			COALESCE(SUM(CASE WHEN p.is_hidden = 0 THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN p.is_hidden <> 0 THEN 1 ELSE 0 END), 0)
		FROM people p WHERE `+where, args...).Scan(&page.Visible, &page.Hidden); err != nil {
		return PeoplePage{}, fmt.Errorf("store: count people: %w", err)
	}

	size := f.Size
	if size <= 0 {
		size = 500
	}
	if size > 1000 {
		size = 1000
	}
	number := f.Page
	if number < 1 {
		number = 1
	}
	offset := (number - 1) * size

	pageArgs := make([]any, 0, len(args)+2)
	pageArgs = append(pageArgs, args...)
	pageArgs = append(pageArgs, size, offset)
	rows, err := s.reader().Query(`SELECT `+personSelectColumns+` FROM people p
		WHERE `+where+` ORDER BY (p.name = '') ASC, p.name ASC, p.id ASC
		LIMIT ? OFFSET ?`, pageArgs...)
	if err != nil {
		return PeoplePage{}, fmt.Errorf("store: list people page: %w", err)
	}
	// A page hint of 16, not size: the point of paging in SQL is not to allocate
	// a thousand Person structs for the pages that hold two.
	page.People = make([]Person, 0, 16)
	for rows.Next() {
		p, err := scanPerson(rows)
		if err != nil {
			rows.Close()
			return PeoplePage{}, fmt.Errorf("store: list people page: %w", err)
		}
		page.People = append(page.People, *p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return PeoplePage{}, fmt.Errorf("store: list people page: %w", err)
	}
	if err := rows.Close(); err != nil {
		return PeoplePage{}, fmt.Errorf("store: list people page: %w", err)
	}
	page.HasNextPage = offset+len(page.People) < page.Visible+page.Hidden
	return page, nil
}

// GetPerson loads one person.
func (s *Store) GetPerson(ownerID, id string) (*Person, error) {
	row := s.reader().QueryRow(`SELECT `+personSelectColumns+` FROM people p
		WHERE p.owner_id = ? AND p.id = ?`, ownerID, id)
	p, err := scanPerson(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("store: get person %q: %w", id, err)
	}
	return p, nil
}

// UpdatePerson edits a person's name, hidden flag, or favorite flag.
func (s *Store) UpdatePerson(ownerID, id string, name *string, isHidden, isFav *bool) (*Person, error) {
	sets := make([]string, 0, 5)
	args := make([]any, 0, 6)
	if name != nil {
		sets = append(sets, "name = ?")
		args = append(args, *name)
	}
	if isHidden != nil {
		sets = append(sets, "is_hidden = ?")
		args = append(args, b2i(*isHidden))
	}
	if isFav != nil {
		sets = append(sets, "is_favorite = ?")
		args = append(args, b2i(*isFav))
	}
	if len(sets) == 0 {
		return s.GetPerson(ownerID, id)
	}
	sets = append(sets, "updated_at = ?", "update_id = ?")
	args = append(args, ts(time.Now().UTC()), NewUpdateID(), ownerID, id)
	res, err := s.db.Exec(`UPDATE people SET `+strings.Join(sets, ", ")+
		` WHERE owner_id = ? AND id = ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: update person: %w", err)
	}
	if err := s.requireAffected(res, "person", id); err != nil {
		return nil, err
	}
	return s.GetPerson(ownerID, id)
}

// GetPersonAssets returns the non-trashed assets a person appears in.
func (s *Store) GetPersonAssets(ownerID, personID string) ([]Asset, error) {
	rows, err := s.reader().Query(`SELECT DISTINCT `+assetSelectColumns+`
		FROM assets a JOIN asset_faces f ON f.asset_id = a.id
		WHERE f.person_id = ? AND f.deleted_at IS NULL
		  AND a.owner_id = ? AND a.deleted_at IS NULL AND a.visibility <> 'locked'
		ORDER BY a.file_created_at ASC, a.id ASC`, personID, ownerID)
	if err != nil {
		return nil, fmt.Errorf("store: person assets: %w", err)
	}
	assets := make([]Asset, 0, 32)
	for rows.Next() {
		a, err := scanAsset(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: person assets: %w", err)
		}
		assets = append(assets, *a)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: person assets: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: person assets: %w", err)
	}
	if err := s.attachExif(assets); err != nil {
		return nil, err
	}
	return assets, nil
}

// CountPersonAssets counts the visible assets a person appears in. It is one
// indexed count over the person's faces: the alternative, listing their assets,
// loads every row and its EXIF just to call len().
func (s *Store) CountPersonAssets(ownerID, personID string) (int, error) {
	if personID == "" {
		return 0, nil
	}
	var n int
	err := s.reader().QueryRow(`SELECT COUNT(DISTINCT af.asset_id)
		FROM asset_faces af JOIN assets a ON a.id = af.asset_id
		WHERE af.owner_id = ? AND af.person_id = ? AND af.deleted_at IS NULL
		  AND a.deleted_at IS NULL AND a.visibility <> 'locked'`, ownerID, personID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("store: count person assets: %w", err)
	}
	return n, nil
}

// MergePeopleInto folds several people into one: the first id survives, every
// face from the others is reassigned to it, and the emptied people (plus their
// cluster embeddings) are removed. It mirrors Immich's POST /people/merge, where
// the client sends a list and gets a bulk result back.
//
// The whole thing runs in one transaction: a half-merged set of people would be
// worse than a failed request. Every id must belong to ownerID, so a guessed id
// from another account cannot move faces.
func (s *Store) MergePeopleInto(ownerID string, ids []string) ([]string, error) {
	clean := make([]string, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		clean = append(clean, id)
	}
	if len(clean) < 2 {
		return nil, fmt.Errorf("store: merge needs at least two people")
	}
	target := clean[0]

	tx, err := s.db.Begin()
	if err != nil {
		return nil, fmt.Errorf("store: merge people: %w", err)
	}
	defer tx.Rollback()

	// Ownership first: if any id is foreign or missing, abort before writing.
	for _, id := range clean {
		var exists int
		err := tx.QueryRow(`SELECT 1 FROM people WHERE id = ? AND owner_id = ?`, id, ownerID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("store: merge people lookup: %w", err)
		}
	}

	now := ts(time.Now().UTC())
	sources := clean[1:]
	for _, id := range sources {
		if _, err := tx.Exec(`UPDATE asset_faces SET person_id = ?, updated_at = ?
			WHERE person_id = ? AND owner_id = ?`, target, now, id, ownerID); err != nil {
			return nil, fmt.Errorf("store: merge faces: %w", err)
		}
		if _, err := tx.Exec(`DELETE FROM person_embeddings WHERE person_id = ? AND owner_id = ?`,
			id, ownerID); err != nil {
			return nil, fmt.Errorf("store: merge embeddings: %w", err)
		}
		if _, err := tx.Exec(`DELETE FROM people WHERE id = ? AND owner_id = ?`, id, ownerID); err != nil {
			return nil, fmt.Errorf("store: merge people delete: %w", err)
		}
	}
	// Dropped before the commit, not after: the writer connection is exclusive, so
	// a clustering batch that starts once this transaction ends can only reload
	// the committed rows. Invalidating afterwards would leave a window in which it
	// loads the people this merge just removed.
	s.invalidateCentroids(ownerID)
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: merge commit: %w", err)
	}
	return clean, nil
}

// DeletePerson removes one person. The face rows survive with a null person so a
// later cluster can reuse the bounding boxes, which is what Immich does when its
// person entity goes away.
func (s *Store) DeletePerson(ownerID, id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: delete person: %w", err)
	}
	defer tx.Rollback()

	res, err := tx.Exec(`DELETE FROM people WHERE id = ? AND owner_id = ?`, id, ownerID)
	if err != nil {
		return fmt.Errorf("store: delete person: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: delete person: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	now := ts(time.Now().UTC())
	if _, err := tx.Exec(`UPDATE asset_faces SET person_id = NULL, updated_at = ?
		WHERE person_id = ? AND owner_id = ?`, now, id, ownerID); err != nil {
		return fmt.Errorf("store: unassign faces: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM person_embeddings WHERE person_id = ? AND owner_id = ?`,
		id, ownerID); err != nil {
		return fmt.Errorf("store: delete person embeddings: %w", err)
	}
	// Same reasoning as the merge: invalidate while this transaction still owns the
	// writer, so no batch can load the deleted person's centroid in between.
	s.invalidateCentroids(ownerID)
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: delete person commit: %w", err)
	}
	return nil
}
