package api

import (
	"net/http"
	"strings"
	"time"

	"chaonius/piclite/internal/store"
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
			if found, err := h.st.GetSharedLinkByKey(key); err == nil {
				supplied := strings.TrimSpace(r.URL.Query().Get("password"))
				if supplied == "" {
					supplied = strings.TrimSpace(r.Header.Get("x-immich-share-password"))
				}
				if found.Password == "" || found.Password == supplied {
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
	writeJSON(w, http.StatusOK, h.w5SharedLinkDTO(link, nil, true))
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

func (h *Handler) w5SharedLinkDTO(link *store.SharedLink, auth *AuthContext, includeAlbumAssets bool) map[string]any {
	if link == nil {
		return map[string]any{}
	}
	assets := make([]map[string]any, 0, len(link.AssetIDs))
	for _, assetID := range link.AssetIDs {
		asset, err := h.st.GetAsset(assetID)
		if err != nil {
			continue
		}
		assets = append(assets, assetToDTO(asset, auth))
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
		if albumDTO, _, _, err := h.w5AlbumByID(*link.AlbumID, includeAlbumAssets, auth); err == nil {
			albumDTO["hasSharedLink"] = true
			albumDTO["shared"] = true
			dto["album"] = albumDTO
		}
	}
	return dto
}
