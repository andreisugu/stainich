package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/andreisugu/stainich/internal/store"
)

// w5AlbumByID loads an album, its members, and (optionally) its assets and
// renders the Immich AlbumResponseDto.
func (h *Handler) w5AlbumByID(id string, includeAssets bool, auth *AuthContext) (map[string]any, *store.Album, []store.AlbumUser, error) {
	album, assets, users, err := h.st.GetAlbum(id, includeAssets)
	if err != nil {
		return nil, nil, nil, err
	}
	// Only the cover's visibility is read here, and GetAsset also fetches the
	// exif row this check never looks at.
	if album.ThumbnailAssetID != nil && *album.ThumbnailAssetID != "" {
		if cover, coverErr := h.st.GetAssetForThumb(*album.ThumbnailAssetID); coverErr == nil && cover.Visibility == "locked" {
			album.ThumbnailAssetID = nil
		}
	}
	// One batched read for the owner and every member. The per-user loop cost a
	// statement per row, which a shared album with a dozen members paid on every
	// open of the album.
	userIDs := make([]string, 0, len(users)+1)
	userIDs = append(userIDs, album.OwnerID)
	for _, member := range users {
		userIDs = append(userIDs, member.UserID)
	}
	resolved, err := h.st.UsersByIDs(userIDs)
	if err != nil {
		return nil, nil, nil, err
	}
	// A user that no longer exists stays absent, which is what the per-id loop
	// produced by skipping its error; albumToDTO renders the album without them.
	owner := resolved[album.OwnerID]
	userMap := make(map[string]*store.User, len(users))
	for _, member := range users {
		if user, ok := resolved[member.UserID]; ok {
			userMap[member.UserID] = user
		}
	}
	dto := albumToDTO(album, owner, users, userMap, assets, includeAssets, auth)
	return dto, album, users, nil
}

func w5AlbumRole(album *store.Album, users []store.AlbumUser, userID string) string {
	if album == nil {
		return ""
	}
	if album.OwnerID == userID {
		return "owner"
	}
	for _, member := range users {
		if member.UserID == userID {
			return member.Role
		}
	}
	return ""
}

func (h *Handler) handleListAlbums(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	query := r.URL.Query()
	albums, err := h.st.ListAlbums(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list albums")
		return
	}
	assetID := strings.TrimSpace(query.Get("assetId"))
	sharedFilter, hasSharedFilter := w5BoolQuery(query.Get("shared"))
	if !hasSharedFilter {
		sharedFilter, hasSharedFilter = w5BoolQuery(query.Get("isShared"))
	}

	albumIDs := make([]string, len(albums))
	for i, album := range albums {
		albumIDs[i] = album.ID
	}
	if assetID != "" {
		containing, err := h.st.AlbumsContainingAsset(albumIDs, assetID)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "could not list albums")
			return
		}
		kept := make([]store.Album, 0, len(albums))
		keptIDs := make([]string, 0, len(albums))
		for _, album := range albums {
			if !containing[album.ID] {
				continue
			}
			kept = append(kept, album)
			keptIDs = append(keptIDs, album.ID)
		}
		albums, albumIDs = kept, keptIDs
	}

	members, err := h.st.AlbumUsersByAlbum(albumIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list albums")
		return
	}
	userIDs := make([]string, 0, len(albums))
	coverIDs := make([]string, 0, len(albums))
	for _, album := range albums {
		userIDs = append(userIDs, album.OwnerID)
		if album.ThumbnailAssetID != nil && *album.ThumbnailAssetID != "" {
			coverIDs = append(coverIDs, *album.ThumbnailAssetID)
		}
		for _, member := range members[album.ID] {
			userIDs = append(userIDs, member.UserID)
		}
	}
	users, err := h.st.UsersByIDs(userIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list albums")
		return
	}
	locked, err := h.st.LockedAssetIDs(coverIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list albums")
		return
	}
	// hasSharedLink is answered for the whole page in one chunked query. The
	// field was hardcoded false, so the app's share badge never lit up even for
	// an album that was publicly shared.
	sharedLinks, err := h.st.AlbumsWithActiveSharedLinks(albumIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list albums")
		return
	}

	out := make([]map[string]any, 0, len(albums))
	for _, album := range albums {
		if album.ThumbnailAssetID != nil && locked[*album.ThumbnailAssetID] {
			album.ThumbnailAssetID = nil
		}
		dto := albumToDTO(&album, users[album.OwnerID], members[album.ID],
			users, nil, false, auth)
		dto["hasSharedLink"] = sharedLinks[album.ID]
		if hasSharedFilter {
			shared, _ := dto["shared"].(bool)
			if shared != *sharedFilter {
				continue
			}
		}
		out = append(out, dto)
	}
	writeJSON(w, http.StatusOK, out)
}

type w5AlbumUserInput struct {
	UserID string `json:"userId"`
	Role   string `json:"role"`
}

type w5CreateAlbumRequest struct {
	AlbumName   string             `json:"albumName"`
	Description *string            `json:"description"`
	AssetIDs    []string           `json:"assetIds"`
	AlbumUsers  []w5AlbumUserInput `json:"albumUsers"`
}

func (h *Handler) handleCreateAlbum(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req w5CreateAlbumRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	req.AlbumName = strings.TrimSpace(req.AlbumName)
	if req.AlbumName == "" {
		writeError(w, http.StatusBadRequest, "albumName is required")
		return
	}
	description := ""
	if req.Description != nil {
		description = *req.Description
	}
	album, err := h.st.CreateAlbum(auth.User.ID, req.AlbumName, description, req.AssetIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not create album")
		return
	}
	members := make([]store.AlbumUser, 0, len(req.AlbumUsers))
	for _, input := range req.AlbumUsers {
		if input.UserID == "" || input.UserID == auth.User.ID {
			continue
		}
		role := input.Role
		if role != "editor" && role != "viewer" {
			role = "editor"
		}
		members = append(members, store.AlbumUser{UserID: input.UserID, Role: role})
	}
	if len(members) > 0 {
		if err := h.st.AddAlbumUsers(album.ID, members); err != nil {
			writeError(w, http.StatusInternalServerError, "could not add album users")
			return
		}
	}
	dto, _, _, err := h.w5AlbumByID(album.ID, true, auth)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load album")
		return
	}
	writeJSON(w, http.StatusCreated, dto)
}

func (h *Handler) handleAlbumStatistics(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	albums, err := h.st.ListAlbums(auth.User.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list albums")
		return
	}
	albumIDs := make([]string, len(albums))
	for i, album := range albums {
		albumIDs[i] = album.ID
	}
	members, err := h.st.AlbumUsersByAlbum(albumIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list albums")
		return
	}
	memberIDs := make([]string, 0, len(albums))
	for _, album := range albums {
		for _, member := range members[album.ID] {
			memberIDs = append(memberIDs, member.UserID)
		}
	}
	users, err := h.st.UsersByIDs(memberIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not list albums")
		return
	}
	owned, shared := 0, 0
	for _, album := range albums {
		if album.OwnerID == auth.User.ID {
			owned++
		}
		// albumToDTO calls an album shared when it renders more than one user:
		// the owner, plus every member whose user row still exists and who is
		// not the owner. Count exactly that instead of building each DTO.
		_, ownerShown := users[album.OwnerID]
		shown := map[string]bool{}
		for _, member := range members[album.ID] {
			if _, ok := users[member.UserID]; !ok {
				continue
			}
			if ownerShown && member.UserID == album.OwnerID {
				continue
			}
			shown[member.UserID] = true
		}
		total := len(shown)
		if ownerShown {
			total++
		}
		if total > 1 && len(members[album.ID]) > 0 {
			shared++
		}
	}
	notShared := len(albums) - shared
	if notShared < 0 {
		notShared = 0
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"owned":     owned,
		"shared":    shared,
		"notShared": notShared,
	})
}

func (h *Handler) handleGetAlbum(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	includeAssets := true
	if value := r.URL.Query().Get("withoutAssets"); value != "" {
		if parsed, err := strconv.ParseBool(value); err == nil && parsed {
			includeAssets = false
		}
	}
	dto, album, users, err := h.w5AlbumByID(id, includeAssets, auth)
	if err != nil {
		writeError(w, http.StatusNotFound, "album not found")
		return
	}
	if role := w5AlbumRole(album, users, auth.User.ID); role == "" {
		writeError(w, http.StatusNotFound, "album not found")
		return
	}
	if shared, err := h.st.AlbumsWithActiveSharedLinks([]string{album.ID}); err == nil {
		dto["hasSharedLink"] = shared[album.ID]
	}
	writeJSON(w, http.StatusOK, dto)
}

// handleAlbumContributions serves the Immich v4.0.1
// GET /api/albums/{id}/contributions endpoint: the per-owner count of live,
// unlocked assets in the album. Any caller with read access (owner or member)
// may ask; shared-link-only callers are rejected by requireUser, and an album
// the caller cannot see is a 404, matching handleGetAlbum.
func (h *Handler) handleAlbumContributions(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	album, _, users, err := h.st.GetAlbum(id, false)
	if err != nil {
		writeError(w, http.StatusNotFound, "album not found")
		return
	}
	if role := w5AlbumRole(album, users, auth.User.ID); role == "" {
		writeError(w, http.StatusNotFound, "album not found")
		return
	}
	contributions, err := h.st.AlbumContributions(album.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load album contributions")
		return
	}
	out := make([]map[string]any, 0, len(contributions))
	for _, c := range contributions {
		out = append(out, map[string]any{
			"userId":     c.UserID,
			"assetCount": c.AssetCount,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

type w5UpdateAlbumRequest struct {
	AlbumName             *string `json:"albumName"`
	Description           *string `json:"description"`
	AlbumThumbnailAssetID *string `json:"albumThumbnailAssetId"`
	IsActivityEnabled     *bool   `json:"isActivityEnabled"`
	IsPinned              *bool   `json:"isPinned"`
	Order                 *string `json:"order"`
}

func (h *Handler) handleUpdateAlbum(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	var req w5UpdateAlbumRequest
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	album, err := h.st.UpdateAlbum(auth.User.ID, id, req.AlbumName, req.Description,
		req.AlbumThumbnailAssetID, req.Order, req.IsActivityEnabled)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "album not found")
		} else {
			writeError(w, http.StatusBadRequest, "could not update album")
		}
		return
	}
	if req.IsPinned != nil {
		album, err = h.st.SetAlbumPinned(auth.User.ID, album.ID, *req.IsPinned)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusNotFound, "album not found")
			} else {
				writeError(w, http.StatusBadRequest, "could not update album pinning")
			}
			return
		}
	}
	dto, _, _, err := h.w5AlbumByID(album.ID, true, auth)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load album")
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

func (h *Handler) handleDeleteAlbum(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	if err := h.st.DeleteAlbum(auth.User.ID, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "album not found")
		} else {
			writeError(w, http.StatusInternalServerError, "could not delete album")
		}
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) handleAddAlbumAssets(w http.ResponseWriter, r *http.Request) {
	h.w5AlbumAssetMutation(w, r, true)
}

func (h *Handler) handleRemoveAlbumAssets(w http.ResponseWriter, r *http.Request) {
	h.w5AlbumAssetMutation(w, r, false)
}

func (h *Handler) w5AlbumAssetMutation(w http.ResponseWriter, r *http.Request, add bool) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	album, _, users, err := h.st.GetAlbum(id, false)
	if err != nil {
		writeError(w, http.StatusNotFound, "album not found")
		return
	}
	role := w5AlbumRole(album, users, auth.User.ID)
	if role != "owner" && role != "editor" {
		writeError(w, http.StatusForbidden, "album is read-only")
		return
	}
	var req struct {
		IDs []string `json:"ids"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if add {
		_, err = h.st.AddAssetsToAlbum(album.ID, req.IDs)
	} else {
		err = h.st.RemoveAssetsFromAlbum(album.ID, req.IDs)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not update album assets")
		return
	}
	results := make([]map[string]any, 0, len(req.IDs))
	for _, assetID := range req.IDs {
		results = append(results, map[string]any{"id": assetID, "success": true})
	}
	writeJSON(w, http.StatusOK, results)
}

func (h *Handler) handleBulkAddAlbumsAssets(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	var req struct {
		AlbumIDs []string `json:"albumIds"`
		AssetIDs []string `json:"assetIds"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	for _, albumID := range req.AlbumIDs {
		album, _, users, err := h.st.GetAlbum(albumID, false)
		if err != nil {
			continue
		}
		role := w5AlbumRole(album, users, auth.User.ID)
		if role != "owner" && role != "editor" {
			continue
		}
		_, _ = h.st.AddAssetsToAlbum(album.ID, req.AssetIDs)
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (h *Handler) handleAddAlbumUsers(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	album, _, _, err := h.st.GetAlbum(id, false)
	if err != nil {
		writeError(w, http.StatusNotFound, "album not found")
		return
	}
	if album.OwnerID != auth.User.ID {
		writeError(w, http.StatusForbidden, "only the owner can share this album")
		return
	}
	var req struct {
		AlbumUsers []w5AlbumUserInput `json:"albumUsers"`
	}
	if err := readJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	members := make([]store.AlbumUser, 0, len(req.AlbumUsers))
	for _, input := range req.AlbumUsers {
		if input.UserID == "" || input.UserID == auth.User.ID {
			continue
		}
		role := input.Role
		if role != "editor" && role != "viewer" {
			role = "editor"
		}
		members = append(members, store.AlbumUser{UserID: input.UserID, Role: role})
	}
	if err := h.st.AddAlbumUsers(album.ID, members); err != nil {
		writeError(w, http.StatusInternalServerError, "could not add album users")
		return
	}
	dto, _, _, err := h.w5AlbumByID(album.ID, false, auth)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load album")
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

func (h *Handler) handleRemoveAlbumUser(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	id := r.PathValue("id")
	if id == "" {
		id = w5LastPathSegment(r)
	}
	userID := r.PathValue("userId")
	if userID == "me" {
		userID = auth.User.ID
	}
	album, _, _, err := h.st.GetAlbum(id, false)
	if err != nil {
		writeError(w, http.StatusNotFound, "album not found")
		return
	}
	if album.OwnerID != auth.User.ID {
		writeError(w, http.StatusForbidden, "only the owner can unshare this album")
		return
	}
	if userID == "" || userID == album.OwnerID {
		writeError(w, http.StatusBadRequest, "cannot remove the album owner")
		return
	}
	if err := h.st.RemoveAlbumUser(album.ID, userID); err != nil {
		writeError(w, http.StatusNotFound, "album user not found")
		return
	}
	dto, _, _, err := h.w5AlbumByID(album.ID, false, auth)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not load album")
		return
	}
	writeJSON(w, http.StatusOK, dto)
}

// w5BoolQuery parses an optional boolean query parameter.
func w5BoolQuery(value string) (*bool, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, false
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return nil, false
	}
	return &parsed, true
}
