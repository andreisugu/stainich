package api

import (
	"bytes"
	"errors"
	"image"
	"image/draw"
	"image/jpeg"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/andreisugu/piclite/internal/store"
)

func (h *Handler) handleListPeople(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	query := r.URL.Query()
	withHidden, _ := strconv.ParseBool(query.Get("withHidden"))
	people, err := h.st.ListPeople(auth.User.ID, withHidden)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list people")
		return
	}
	favoriteFilter, hasFavorite := w5BoolQuery(query.Get("isFavorite"))
	hiddenFilter, hasHidden := w5BoolQuery(query.Get("isHidden"))
	nameFilter := strings.ToLower(strings.TrimSpace(query.Get("name")))

	filtered := make([]store.Person, 0, len(people))
	for _, person := range people {
		if hasFavorite && person.IsFavorite != *favoriteFilter {
			continue
		}
		if hasHidden && person.IsHidden != *hiddenFilter {
			continue
		}
		if nameFilter != "" && !strings.Contains(strings.ToLower(person.Name), nameFilter) {
			continue
		}
		filtered = append(filtered, person)
	}
	visible, hidden := 0, 0
	for _, person := range filtered {
		if person.IsHidden {
			hidden++
		} else {
			visible++
		}
	}

	page, _ := strconv.Atoi(query.Get("page"))
	if page < 1 {
		page = 1
	}
	size, _ := strconv.Atoi(query.Get("size"))
	if size <= 0 {
		size = 500
	}
	if size > 1000 {
		size = 1000
	}
	start := (page - 1) * size
	if start > len(filtered) {
		start = len(filtered)
	}
	end := start + size
	if end > len(filtered) {
		end = len(filtered)
	}

	dtos := make([]map[string]any, 0, end-start)
	for i := start; i < end; i++ {
		dtos = append(dtos, personToDTO(&filtered[i]))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"people":      dtos,
		"total":       len(dtos),
		"visible":     visible,
		"hidden":      hidden,
		"hasNextPage": end < len(filtered),
	})
}

func (h *Handler) handleGetPerson(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	person, err := h.st.GetPerson(auth.User.ID, id)
	if err != nil {
		writeError(w, http.StatusNotFound, "person not found")
		return
	}
	writeJSON(w, http.StatusOK, personToDTO(person))
}

type w5PersonUpdateRequest struct {
	Name        *string `json:"name"`
	BirthDate   *string `json:"birthDate"`
	IsHidden    *bool   `json:"isHidden"`
	IsFavorite  *bool   `json:"isFavorite"`
	Color       *string `json:"color"`
	UserID      string  `json:"userId"`
	FeatureFace *string `json:"featureFaceAssetId"`
}

// handleCreatePerson answers POST /api/people. Every field of the create schema
// is optional, so an empty body is a valid nameless person: the app makes one
// and renames it later, exactly as it would with a scanned person.
func (h *Handler) handleCreatePerson(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req w5PersonUpdateRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	person := &store.Person{OwnerID: auth.User.ID}
	if req.Name != nil {
		person.Name = strings.TrimSpace(*req.Name)
	}
	if req.IsHidden != nil {
		person.IsHidden = *req.IsHidden
	}
	if req.IsFavorite != nil {
		person.IsFavorite = *req.IsFavorite
	}
	if req.Color != nil {
		person.Color = *req.Color
	}
	if req.BirthDate != nil {
		if value := strings.TrimSpace(*req.BirthDate); value != "" {
			birth := w5ParseTime(value)
			if birth.IsZero() {
				writeError(w, http.StatusBadRequest, "invalid birth date")
				return
			}
			if birth.After(time.Now().UTC()) {
				writeError(w, http.StatusBadRequest, "birth date cannot be in the future")
				return
			}
			person.BirthDate = &birth
		}
	}
	if err := h.st.UpsertPerson(person); err != nil {
		writeError(w, http.StatusInternalServerError, "could not create person")
		return
	}
	writeJSON(w, http.StatusCreated, personToDTO(person))
}

func (h *Handler) handleUpdatePerson(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	var req w5PersonUpdateRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	person, err := h.w5ApplyPersonUpdate(auth.User.ID, id, &req)
	if err != nil {
		writeError(w, http.StatusNotFound, "person not found")
		return
	}
	writeJSON(w, http.StatusOK, personToDTO(person))
}

func (h *Handler) w5ApplyPersonUpdate(ownerID, id string, req *w5PersonUpdateRequest) (*store.Person, error) {
	person, err := h.st.GetPerson(ownerID, id)
	if err != nil {
		return nil, err
	}
	if req.Name != nil {
		person.Name = strings.TrimSpace(*req.Name)
	}
	if req.IsHidden != nil {
		person.IsHidden = *req.IsHidden
	}
	if req.IsFavorite != nil {
		person.IsFavorite = *req.IsFavorite
	}
	if req.Color != nil {
		person.Color = *req.Color
	}
	if req.BirthDate != nil {
		if strings.TrimSpace(*req.BirthDate) == "" {
			person.BirthDate = nil
		} else if parsed := w5ParseTime(*req.BirthDate); !parsed.IsZero() {
			person.BirthDate = &parsed
		}
	}
	if req.FeatureFace != nil {
		if strings.TrimSpace(*req.FeatureFace) == "" {
			person.FaceAssetID = nil
		} else {
			person.FaceAssetID = req.FeatureFace
		}
	}
	person.UpdatedAt = time.Now().UTC()
	person.UpdateID = store.NewUpdateID()
	if err := h.st.UpsertPerson(person); err != nil {
		return nil, err
	}
	return person, nil
}

func (h *Handler) handleUpdatePeople(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		People []struct {
			ID         string  `json:"id"`
			Name       *string `json:"name"`
			BirthDate  *string `json:"birthDate"`
			IsHidden   *bool   `json:"isHidden"`
			IsFavorite *bool   `json:"isFavorite"`
			Color      *string `json:"color"`
		} `json:"people"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	out := make([]map[string]any, 0, len(req.People))
	for _, item := range req.People {
		if item.ID == "" {
			continue
		}
		update := w5PersonUpdateRequest{
			Name:       item.Name,
			BirthDate:  item.BirthDate,
			IsHidden:   item.IsHidden,
			IsFavorite: item.IsFavorite,
			Color:      item.Color,
		}
		person, err := h.w5ApplyPersonUpdate(auth.User.ID, item.ID, &update)
		if err != nil {
			continue
		}
		out = append(out, personToDTO(person))
	}
	writeJSON(w, http.StatusOK, out)
}

// w5FaceCrop serves a square face crop from the cached grid thumbnail.
// Immich's People tab shows faces, not whole photos. This costs one small
// local decode and no network request.
func (h *Handler) w5FaceCrop(assetID string, face *store.AssetFace) []byte {
	if h.thumbs == nil || face == nil || face.ImageWidth <= 0 || face.ImageHeight <= 0 {
		return nil
	}
	path, ok := h.thumbs.Exists(assetID, "thumbnail")
	if !ok {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	src, _, err := image.Decode(f)
	if err != nil {
		return nil
	}
	bounds := src.Bounds()
	sx := float64(bounds.Dx()) / float64(face.ImageWidth)
	sy := float64(bounds.Dy()) / float64(face.ImageHeight)
	const pad = 0.18
	padX := float64(face.ImageWidth) * pad
	padY := float64(face.ImageHeight) * pad
	x1 := int(math.Floor((float64(face.BoundingBoxX1) - padX) * sx))
	y1 := int(math.Floor((float64(face.BoundingBoxY1) - padY) * sy))
	x2 := int(math.Ceil((float64(face.BoundingBoxX2) + padX) * sx))
	y2 := int(math.Ceil((float64(face.BoundingBoxY2) + padY) * sy))

	// Square crop around the face centre, like Immich's avatars.
	side := x2 - x1
	if ht := y2 - y1; ht > side {
		side = ht
	}
	cx, cy := (x1+x2)/2, (y1+y2)/2
	x1, y1 = cx-side/2, cy-side/2
	x2, y2 = x1+side, y1+side

	// Clamp into the thumbnail, shifting rather than shrinking the crop.
	if x1 < 0 {
		x2 -= x1
		x1 = 0
	}
	if y1 < 0 {
		y2 -= y1
		y1 = 0
	}
	if x2 > bounds.Dx() {
		x2 = bounds.Dx()
	}
	if y2 > bounds.Dy() {
		y2 = bounds.Dy()
	}
	if x1 >= x2 || y1 >= y2 {
		return nil
	}
	dst := image.NewRGBA(image.Rect(0, 0, x2-x1, y2-y1))
	draw.Draw(dst, dst.Bounds(), src, image.Pt(bounds.Min.X+x1, bounds.Min.Y+y1), draw.Src)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 82}); err != nil {
		return nil
	}
	return buf.Bytes()
}

// handleMergePeople answers POST /people/merge: fold the listed people into the
// first one. The app sends the two ids the user picked on the People screen.
func (h *Handler) handleMergePeople(w http.ResponseWriter, r *http.Request) {
	h.mergePeople(w, r, "")
}

// handleMergePersonInto answers POST /people/{id}/merge: same operation with the
// surviving person named in the path.
func (h *Handler) handleMergePersonInto(w http.ResponseWriter, r *http.Request) {
	h.mergePeople(w, r, r.PathValue("id"))
}

func (h *Handler) mergePeople(w http.ResponseWriter, r *http.Request, pathTarget string) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var body struct {
		IDs []string `json:"ids"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	ids := body.IDs
	if pathTarget != "" {
		ids = append([]string{pathTarget}, ids...)
	}
	if len(ids) < 2 {
		writeError(w, http.StatusBadRequest, "at least two ids are required")
		return
	}
	merged, err := h.st.MergePeopleInto(auth.User.ID, ids)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusBadRequest, "one or more people were not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not merge people")
		return
	}
	out := make([]map[string]any, 0, len(merged))
	for _, id := range merged {
		out = append(out, map[string]any{"id": id, "success": true})
	}
	writeJSON(w, http.StatusOK, out)
}

// handleDeletePerson answers DELETE /people/{id}. The face rows stay behind with
// no person, so a later cluster can reuse them.
func (h *Handler) handleDeletePerson(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	err := h.st.DeletePerson(auth.User.ID, r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "person not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not delete person")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handlePersonThumbnail(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	person, err := h.st.GetPerson(auth.User.ID, id)
	if err != nil {
		writeError(w, http.StatusNotFound, "person not found")
		return
	}
	preferred := ""
	if person.FaceAssetID != nil {
		preferred = *person.FaceAssetID
	}
	face, ferr := h.st.GetFaceForPerson(auth.User.ID, id, preferred)
	if ferr != nil || face == nil {
		writeError(w, http.StatusNotFound, "person has no thumbnail")
		return
	}
	asset, err := h.st.GetAsset(face.AssetID)
	if err != nil || asset.OwnerID != auth.User.ID {
		writeError(w, http.StatusNotFound, "person thumbnail not found")
		return
	}
	// The crop is derived from the asset thumbnail and the face box, and neither
	// changes under a face id, so it is written to the thumbnail cache: a reload
	// of the People tab then costs a static file serve per avatar instead of a
	// decode, a crop and a JPEG encode.
	if h.thumbs != nil {
		if file, ok := h.thumbs.Exists(face.ID, "face"); ok {
			h.w5ServeFaceCrop(w, r, file)
			return
		}
	}
	if crop := h.w5FaceCrop(asset.ID, face); len(crop) > 0 {
		if h.thumbs != nil {
			if file, cacheErr := h.w5CacheFaceCrop(face.ID, crop); cacheErr == nil {
				h.w5ServeFaceCrop(w, r, file)
				return
			}
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "private, max-age=86400")
		_, _ = w.Write(crop)
		return
	}
	h.w5ServeThumbnail(w, r, asset, "thumbnail")
}

// w5ServeFaceCrop writes a cached face crop. The bytes never change for a face
// id, so the client may keep them for a day, exactly as the uncropped thumbnail
// it was cut from.
func (h *Handler) w5ServeFaceCrop(w http.ResponseWriter, r *http.Request, file string) {
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "private, max-age=86400")
	http.ServeFile(w, r, file)
}

// w5CacheFaceCrop stores a crop in the thumbnail cache atomically, so a
// concurrent request either misses the entry or serves a complete file.
func (h *Handler) w5CacheFaceCrop(faceID string, crop []byte) (string, error) {
	path := h.thumbs.PathFor(faceID, "face")
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-face-*")
	if err != nil {
		return "", err
	}
	name := tmp.Name()
	if _, err := tmp.Write(crop); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	if err := os.Chmod(name, 0o644); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return path, nil
}

func (h *Handler) handlePersonStatistics(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	if _, err := h.st.GetPerson(auth.User.ID, id); err != nil {
		writeError(w, http.StatusNotFound, "person not found")
		return
	}
	// One indexed count, not the person's whole asset list with its exif rows
	// just to call len() on it.
	count, err := h.st.CountPersonAssets(auth.User.ID, id)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not count person assets")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"assets": count})
}
