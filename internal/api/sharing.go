package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

func (h *Handler) handleListSharedLinks(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	links, err := h.st.ListSharedLinks(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list shared links")
		return
	}
	out := make([]map[string]any, 0, len(links))
	for i := range links {
		out = append(out, h.w5SharedLinkDTO(&links[i], auth, false))
	}
	writeJSON(w, http.StatusOK, out)
}

type w5CreateSharedLinkRequest struct {
	Type          string   `json:"type"`
	AssetIDs      []string `json:"assetIds"`
	AlbumID       string   `json:"albumId"`
	Description   *string  `json:"description"`
	Password      *string  `json:"password"`
	Slug          *string  `json:"slug"`
	ExpiresAt     *string  `json:"expiresAt"`
	AllowUpload   *bool    `json:"allowUpload"`
	AllowDownload *bool    `json:"allowDownload"`
	ShowMetadata  *bool    `json:"showMetadata"`
}

func (h *Handler) handleCreateSharedLink(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req w5CreateSharedLinkRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	linkType := strings.ToUpper(strings.TrimSpace(req.Type))
	switch linkType {
	case "ALBUM":
		if req.AlbumID == "" || len(req.AssetIDs) > 0 {
			writeError(w, http.StatusBadRequest, "albumId is required for ALBUM links")
			return
		}
		album, _, _, err := h.st.GetAlbum(req.AlbumID, false)
		if err != nil || album.OwnerID != auth.User.ID {
			writeError(w, http.StatusBadRequest, "album not found")
			return
		}
	case "INDIVIDUAL":
		if len(req.AssetIDs) == 0 || req.AlbumID != "" {
			writeError(w, http.StatusBadRequest, "assetIds are required for INDIVIDUAL links")
			return
		}
		for _, assetID := range req.AssetIDs {
			asset, err := h.st.GetAsset(assetID)
			if err != nil || asset.OwnerID != auth.User.ID {
				writeError(w, http.StatusBadRequest, "asset not found")
				return
			}
		}
	default:
		writeError(w, http.StatusBadRequest, "invalid shared link type")
		return
	}

	link := &store.SharedLink{
		UserID:        auth.User.ID,
		Type:          linkType,
		AssetIDs:      req.AssetIDs,
		Description:   "",
		AllowUpload:   false,
		AllowDownload: true,
		ShowMetadata:  true,
	}
	if linkType == "ALBUM" {
		albumID := req.AlbumID
		link.AlbumID = &albumID
	}
	if req.Description != nil {
		link.Description = *req.Description
	}
	if req.Password != nil {
		link.Password = *req.Password
	}
	if req.AllowUpload != nil {
		link.AllowUpload = *req.AllowUpload
	}
	if req.AllowDownload != nil {
		link.AllowDownload = *req.AllowDownload
	}
	if req.ShowMetadata != nil {
		link.ShowMetadata = *req.ShowMetadata
	}
	if req.ExpiresAt != nil && strings.TrimSpace(*req.ExpiresAt) != "" {
		expires := w5ParseTime(*req.ExpiresAt)
		if expires.IsZero() {
			writeError(w, http.StatusBadRequest, "invalid expiresAt")
			return
		}
		link.ExpiresAt = &expires
	}
	if err := h.st.CreateSharedLink(link); err != nil {
		writeError(w, http.StatusInternalServerError, "could not create shared link")
		return
	}
	writeJSON(w, http.StatusCreated, h.w5SharedLinkDTO(link, auth, true))
}

func (h *Handler) handleGetMySharedLink(w http.ResponseWriter, r *http.Request) {
	var link *store.SharedLink
	if auth, err := h.authenticate(r); err == nil && auth != nil && auth.SharedLink != nil {
		link = auth.SharedLink
	}
	if link == nil {
		if key := strings.TrimSpace(r.URL.Query().Get("key")); key != "" {
			if found, err := h.st.GetSharedLinkByKeyMeta(key); err == nil {
				supplied := strings.TrimSpace(r.URL.Query().Get("password"))
				if supplied == "" {
					supplied = strings.TrimSpace(r.Header.Get("x-immich-share-password"))
				}
				if found.Password == "" || subtle.ConstantTimeCompare([]byte(found.Password), []byte(supplied)) == 1 {
					link = found
				}
			}
		}
	}
	if link == nil {
		writeError(w, http.StatusUnauthorized, "shared link not found")
		return
	}
	if link.ExpiresAt != nil && !link.ExpiresAt.IsZero() && time.Now().After(*link.ExpiresAt) {
		writeError(w, http.StatusUnauthorized, "shared link expired")
		return
	}
	writeJSON(w, http.StatusOK, h.w5SharedLinkDTO(link, w5LinkViewAuth(link), true))
}

func (h *Handler) handleGetSharedLink(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	link, err := h.st.GetSharedLinkByID(id)
	if err != nil {
		writeError(w, http.StatusNotFound, "shared link not found")
		return
	}
	if link.UserID != auth.User.ID {
		writeError(w, http.StatusNotFound, "shared link not found")
		return
	}
	writeJSON(w, http.StatusOK, h.w5SharedLinkDTO(link, auth, true))
}

func (h *Handler) handleDeleteSharedLink(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	if err := h.st.DeleteSharedLink(auth.User.ID, id); err != nil {
		writeError(w, http.StatusNotFound, "shared link not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// w5LinkViewAuth is the auth context a shared link's own DTOs are rendered with.
//
// It is never nil. assetToDTO and albumToDTO strip exifInfo — GPS included — only
// when they see a shared link whose showMetadata is false, so rendering a public
// response under a nil context published the whole EXIF block of a link that had
// explicitly asked to hide it.
func w5LinkViewAuth(link *store.SharedLink) *AuthContext {
	if link == nil {
		return nil
	}
	return &AuthContext{SharedLink: link}
}

// w5EnsureLinkAssetIDs returns an INDIVIDUAL link's asset ids, reading the link's
// own rows when the caller loaded the link through the metadata loader. An ALBUM
// link carries its photos on the album, so its list stays as it is.
func (h *Handler) w5EnsureLinkAssetIDs(link *store.SharedLink) []string {
	if link == nil {
		return nil
	}
	if len(link.AssetIDs) > 0 || (link.AlbumID != nil && *link.AlbumID != "") {
		return link.AssetIDs
	}
	ids, err := h.st.ListSharedLinkAssetIDs(link.ID)
	if err != nil {
		return nil
	}
	link.AssetIDs = ids
	return ids
}

func (h *Handler) w5SharedLinkDTO(link *store.SharedLink, auth *AuthContext, includeAlbumAssets bool) map[string]any {
	if link == nil {
		return map[string]any{}
	}
	// A public response must never render with a nil context: that is what turns
	// showMetadata:false into a response that still carries the EXIF and its GPS.
	viewAuth := auth
	if viewAuth == nil || viewAuth.SharedLink == nil {
		viewAuth = w5LinkViewAuth(link)
	}
	assetIDs := h.w5EnsureLinkAssetIDs(link)
	assets := make([]map[string]any, 0, len(assetIDs))
	for _, assetID := range assetIDs {
		asset, err := h.st.GetAsset(assetID)
		if err != nil {
			continue
		}
		assets = append(assets, assetToDTO(asset, viewAuth))
	}
	dto := map[string]any{
		"id":            link.ID,
		"description":   link.Description,
		"password":      strOrNil(link.Password),
		"userId":        link.UserID,
		"key":           link.Key,
		"type":          link.Type,
		"createdAt":     isoTime(link.CreatedAt),
		"expiresAt":     isoTimePtr(link.ExpiresAt),
		"assets":        assets,
		"allowUpload":   link.AllowUpload,
		"allowDownload": link.AllowDownload,
		"showMetadata":  link.ShowMetadata,
		"slug":          nil,
	}
	if link.AlbumID != nil && *link.AlbumID != "" {
		if albumDTO, _, _, err := h.w5AlbumByID(*link.AlbumID, includeAlbumAssets, viewAuth); err == nil {
			albumDTO["hasSharedLink"] = true
			albumDTO["shared"] = true
			dto["album"] = albumDTO
		}
	}
	return dto
}

// ---- Edits, asset membership and the password exchange ----

type w5EditSharedLinkRequest struct {
	Description   json.RawMessage `json:"description"`
	Password      json.RawMessage `json:"password"`
	Slug          *string         `json:"slug"`
	ExpiresAt     json.RawMessage `json:"expiresAt"`
	AllowUpload   *bool           `json:"allowUpload"`
	AllowDownload *bool           `json:"allowDownload"`
	ShowMetadata  *bool           `json:"showMetadata"`
}

// w5NullableString tells apart the three states the schema allows: absent leaves
// the field alone, null clears it, and a string sets it. It reports whether the
// field was sent, the value to store, and whether the JSON was a usable string.
func w5NullableString(raw json.RawMessage) (sent bool, value string, ok bool) {
	if len(raw) == 0 {
		return false, "", true
	}
	if string(raw) == "null" {
		return true, "", true
	}
	var parsed string
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return true, "", false
	}
	return true, parsed, true
}

type w5SharedLinkAssetsRequest struct {
	AssetIDs []string `json:"assetIds"`
}

// w5SharedLinkID reads the link id from the path. Routes ending in /assets carry
// the id in a named segment, so the last segment is only a fallback.
func w5SharedLinkID(r *http.Request) string {
	if id := r.PathValue("id"); id != "" {
		return id
	}
	return w5LastPathSegment(r)
}

func (h *Handler) handleUpdateSharedLink(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req w5EditSharedLinkRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	update := store.SharedLinkUpdate{
		AllowUpload:   req.AllowUpload,
		AllowDownload: req.AllowDownload,
		ShowMetadata:  req.ShowMetadata,
	}
	if sent, value, ok := w5NullableString(req.Description); sent {
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid description")
			return
		}
		update.Description = &value
	}
	if sent, value, ok := w5NullableString(req.Password); sent {
		if !ok {
			writeError(w, http.StatusBadRequest, "invalid password")
			return
		}
		update.Password = &value
	}
	if sent, value, ok := w5NullableString(req.ExpiresAt); sent {
		switch {
		case !ok:
			writeError(w, http.StatusBadRequest, "invalid expiresAt")
			return
		case strings.TrimSpace(value) == "":
			update.ClearExpiry = true
		default:
			parsed := w5ParseTime(value)
			if parsed.IsZero() {
				writeError(w, http.StatusBadRequest, "invalid expiresAt")
				return
			}
			update.ExpiresAt = &parsed
		}
	}
	link, err := h.st.UpdateSharedLink(auth.User.ID, w5SharedLinkID(r), update)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "shared link not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not update shared link")
		}
		return
	}
	writeJSON(w, http.StatusOK, h.w5SharedLinkDTO(link, auth, true))
}

func (h *Handler) handleAddSharedLinkAssets(w http.ResponseWriter, r *http.Request) {
	h.w5SharedLinkAssetEdit(w, r, true)
}

func (h *Handler) handleRemoveSharedLinkAssets(w http.ResponseWriter, r *http.Request) {
	h.w5SharedLinkAssetEdit(w, r, false)
}

func (h *Handler) w5SharedLinkAssetEdit(w http.ResponseWriter, r *http.Request, add bool) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req w5SharedLinkAssetsRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	id := w5SharedLinkID(r)
	var (
		link *store.SharedLink
		err  error
	)
	if add {
		link, err = h.st.AddSharedLinkAssets(auth.User.ID, id, req.AssetIDs)
	} else {
		link, err = h.st.RemoveSharedLinkAssets(auth.User.ID, id, req.AssetIDs)
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "shared link not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not update shared link assets")
		}
		return
	}
	writeJSON(w, http.StatusOK, h.w5SharedLinkDTO(link, auth, true))
}

// handleSharedLinkLogin exchanges a password for access to a protected link. The
// caller proves possession of the link key alone; the password is what is being
// checked, so this route cannot require it up front.
func (h *Handler) handleSharedLinkLogin(w http.ResponseWriter, r *http.Request) {
	if h.throttleAuth(w, r) {
		return
	}
	key := strings.TrimSpace(r.Header.Get("x-immich-share-key"))
	if key == "" {
		key = strings.TrimSpace(r.URL.Query().Get("key"))
	}
	// The password exchange reads the link's own columns; its asset list is the
	// DTO's business and is loaded there for an INDIVIDUAL link.
	link, err := h.st.GetSharedLinkByKeyMeta(key)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "shared link not found")
		return
	}
	if link.ExpiresAt != nil && !link.ExpiresAt.IsZero() && time.Now().After(*link.ExpiresAt) {
		writeError(w, http.StatusUnauthorized, "shared link expired")
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if link.Password == "" {
		writeError(w, http.StatusBadRequest, "shared link is not password protected")
		return
	}
	supplied := strings.TrimSpace(req.Password)
	if subtle.ConstantTimeCompare([]byte(link.Password), []byte(supplied)) != 1 {
		writeError(w, http.StatusUnauthorized, "invalid password")
		return
	}
	writeJSON(w, http.StatusOK, h.w5SharedLinkDTO(link, w5LinkViewAuth(link), true))
}

// w5StringOrNil turns an optional JSON string into a pointer, treating absence,
// null and whitespace as "not set" on create.
func w5StringOrNil(raw json.RawMessage) *string {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	return &value
}

// strOrNilPtr reports a nullable string the way the response schemas expect.
func strOrNilPtr(value *string) any {
	if value == nil || strings.TrimSpace(*value) == "" {
		return nil
	}
	return *value
}
