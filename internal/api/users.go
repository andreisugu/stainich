package api

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

// ---- Current user ----

func (h *Handler) handleGetMyUser(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, userAdminToDTO(auth.User, h.cachedUserUsageBytes(auth.User.ID)))
}

func (h *Handler) handleUpdateMyUser(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	var body struct {
		Email       string  `json:"email"`
		Password    *string `json:"password"`
		Name        string  `json:"name"`
		AvatarColor string  `json:"avatarColor"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if body.Password != nil && *body.Password == "" {
		writeError(w, http.StatusBadRequest, "Password must not be empty")
		return
	}
	user, err := h.st.UpdateUserProfile(auth.User.ID, strings.TrimSpace(body.Name), body.AvatarColor, nil, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not update profile")
		return
	}
	if body.Password != nil {
		if err := h.st.UpdateUserPassword(auth.User.ID, *body.Password); err != nil {
			writeError(w, http.StatusInternalServerError, "Could not update password")
			return
		}
	}
	// Name, avatar and password all ride on the cached caller.
	h.authCache.clear()
	writeJSON(w, http.StatusOK, userAdminToDTO(user, h.userUsageBytes(user.ID)))
}

func (h *Handler) handleGetMyPreferences(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, h.loadPreferences(auth.User.ID))
}

func (h *Handler) handlePutMyPreferences(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	var body map[string]any
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	prefs := mergePreferences(h.loadPreferences(auth.User.ID), body)
	encoded, err := json.Marshal(prefs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not encode preferences")
		return
	}
	if err := h.st.SetMeta(prefsMetaKey(auth.User.ID), string(encoded)); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not save preferences")
		return
	}
	writeJSON(w, http.StatusOK, prefs)
}

func (h *Handler) handleGetMyOnboarding(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"isOnboarded": h.loadOnboarded(auth.User.ID)})
}

func (h *Handler) handlePutMyOnboarding(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	var body struct {
		IsOnboarded *bool `json:"isOnboarded"`
	}
	_ = readJSON(r, &body)
	isOnboarded := true
	if body.IsOnboarded != nil {
		isOnboarded = *body.IsOnboarded
	}
	encoded, _ := json.Marshal(map[string]any{"isOnboarded": isOnboarded})
	if err := h.st.SetMeta(onboardingMetaKey(auth.User.ID), string(encoded)); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not save onboarding state")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"isOnboarded": isOnboarded})
}

func (h *Handler) handleGetMyLicense(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil || auth.User == nil {
		return
	}
	// Same answer as GET /server/license: 404 until a key was stored, then the
	// stored key echoed. This server does not validate licences.
	licence, ok := h.w5License(auth.User.ID)
	if !ok {
		writeError(w, http.StatusNotFound, "No license is set")
		return
	}
	writeJSON(w, http.StatusOK, licence)
}

// ---- Users ----

func (h *Handler) handleListUsers(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireUser(w, r); auth == nil {
		return
	}
	users, err := h.st.ListUsers()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not list users")
		return
	}
	out := make([]map[string]any, 0, len(users))
	for i := range users {
		out = append(out, userToDTO(&users[i]))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleGetUser(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireUser(w, r); auth == nil {
		return
	}
	user, err := h.st.GetUserByID(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "User not found")
		return
	}
	writeJSON(w, http.StatusOK, userToDTO(user))
}

// profileImageMimeTypes is the extension-to-type table for stored avatars. A
// minimal Linux /etc/mime.types has no .heic, .avif or .jxl, so
// mime.TypeByExtension answers nothing for the formats a phone actually sends and
// ServeContent would fall back to sniffing the bytes. The upload path stores the
// extension it detected, so the table and the sniffer agree by construction.
var profileImageMimeTypes = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".webp": "image/webp",
	".gif":  "image/gif",
	".bmp":  "image/bmp",
	".heic": "image/heic",
	".avif": "image/avif",
	".jxl":  "image/jxl",
}

// profileImageMimeType names the type of a stored avatar from its extension, and
// reports the empty string for an extension the table does not know, which leaves
// the decision to ServeContent.
func profileImageMimeType(path string) string {
	return profileImageMimeTypes[strings.ToLower(filepath.Ext(path))]
}

func (h *Handler) handleGetUserProfileImage(w http.ResponseWriter, r *http.Request) {
	// requireAuth, not requireUser: a viewer of a shared album renders the
	// owner's avatar in its header, and the share key already names that owner.
	// An anonymous request is still refused with 401.
	if auth := h.requireAuth(w, r); auth == nil {
		return
	}
	user, err := h.st.GetUserByID(r.PathValue("id"))
	if err != nil || !user.HasProfileImage || strings.TrimSpace(user.ProfileImagePath) == "" {
		writeError(w, http.StatusNotFound, "Profile image not found")
		return
	}
	file, err := os.Open(user.ProfileImagePath)
	if err != nil {
		writeError(w, http.StatusNotFound, "Profile image not found")
		return
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || info.IsDir() {
		writeError(w, http.StatusNotFound, "Profile image not found")
		return
	}
	if ct := profileImageMimeType(user.ProfileImagePath); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	// A cache-busting query is what the mobile app appends after an upload, so
	// it names one exact avatar and can be kept for a year. Without it the URL
	// outlives the file and a day is the honest window, with Last-Modified
	// asking the server before either of them answers again.
	w.Header().Set("Cache-Control", versionedCacheControl(r, profileImageCacheControl))
	http.ServeContent(w, r, filepath.Base(user.ProfileImagePath), info.ModTime(), file)
}

// profileImageCacheControl is the unversioned policy for a stored avatar: long
// enough that a page full of avatars costs one request each per day, short enough
// that a replaced avatar shows up on its own without a cache-busting URL.
const profileImageCacheControl = "private, max-age=86400"

// profileImageMaxBytes bounds an avatar upload. A phone sends the picture the
// user picked, which for a modern camera is a few megabytes and for a 48MP HEIC
// can pass 20 MiB, so the previous 16 MiB limit refused a legitimate image with
// what the client could only report as a failed upload.
const profileImageMaxBytes = 32 << 20

// rejectProfileImage answers one refused upload and leaves a diagnostic in the
// journal. A rejected avatar is invisible from the outside - the phone shows a
// spinner and gives up - so the reason has to be readable server-side. Nothing
// here is secret: a user id and a fixed reason.
func (h *Handler) rejectProfileImage(w http.ResponseWriter, auth *AuthContext, status int, reason string) {
	log.Printf("profile-image: upload rejected for user %s: %s", auth.User.ID, reason)
	writeError(w, status, reason)
}

// profileImageTooLarge reports whether err is the MaxBytesReader refusing the
// body, which is the one upload failure with its own status code.
func profileImageTooLarge(err error) bool {
	var maxErr *http.MaxBytesError
	return errors.As(err, &maxErr)
}

// detectProfileImageFormat names an avatar by its leading bytes. It replaces
// http.DetectContentType here because that sniffer answers "application/octet-
// stream" for HEIC, HEIF, AVIF and JPEG XL, which is exactly what a phone uploads:
// the mobile client sent a HEIC selfie and the server answered 400 unsupported
// profile image type.
func detectProfileImageFormat(head []byte) (ext, mimeType string, ok bool) {
	switch {
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		return ".png", "image/png", true
	case bytes.HasPrefix(head, []byte{0xff, 0xd8, 0xff}):
		return ".jpg", "image/jpeg", true
	case len(head) >= 12 && bytes.Equal(head[0:4], []byte("RIFF")) && bytes.Equal(head[8:12], []byte("WEBP")):
		return ".webp", "image/webp", true
	case bytes.HasPrefix(head, []byte("GIF87a")), bytes.HasPrefix(head, []byte("GIF89a")):
		return ".gif", "image/gif", true
	case bytes.HasPrefix(head, []byte("BM")):
		return ".bmp", "image/bmp", true
	case bytes.HasPrefix(head, []byte{0xff, 0x0a}):
		// A JPEG XL codestream, which is the bare form; the boxed form names
		// itself in an ftyp brand below.
		return ".jxl", "image/jxl", true
	}
	return ftypProfileImageFormat(head)
}

// ftypProfileImageFormat reads an ISO base media file type box: a 32-bit box
// size, then "ftyp", then the major brand and the list of compatible brands. A
// HEIC names itself in the major brand, but AVIF writers commonly put "mif1"
// there and list "avif" among the compatible brands, so a specific brand wins
// wherever it appears and the generic HEIF brands are only the fallback.
func ftypProfileImageFormat(head []byte) (ext, mimeType string, ok bool) {
	if len(head) < 12 || !bytes.Equal(head[4:8], []byte("ftyp")) {
		return "", "", false
	}
	end := len(head)
	if size := int(binary.BigEndian.Uint32(head[0:4])); size >= 16 && size < end {
		end = size
	}
	brands := []string{string(head[8:12])}
	for offset := 16; offset+4 <= end; offset += 4 {
		brands = append(brands, string(head[offset:offset+4]))
	}
	if ext, mimeType, ok := profileImageBrandFormat(brands[0]); ok {
		return ext, mimeType, ok
	}
	for _, brand := range brands[1:] {
		if ext, mimeType, ok := profileImageBrandFormat(brand); ok {
			return ext, mimeType, ok
		}
	}
	if profileImageGenericBrand(brands[0]) {
		// A HEIF that names no codec brand is a HEIC to a client: it is the
		// container the phone wrote, and the alternative is refusing the file.
		return ".heic", "image/heic", true
	}
	for _, brand := range brands[1:] {
		if profileImageGenericBrand(brand) {
			return ".heic", "image/heic", true
		}
	}
	return "", "", false
}

// profileImageBrandFormat maps one specific ftyp brand onto the format it names.
// The HEIF brands are all image/heic because that is what the file is to a client.
func profileImageBrandFormat(brand string) (ext, mimeType string, ok bool) {
	switch brand {
	case "heic", "heix", "hevc", "hevx", "heim", "heis":
		return ".heic", "image/heic", true
	case "avif", "avis":
		return ".avif", "image/avif", true
	case "jxl ":
		return ".jxl", "image/jxl", true
	}
	return "", "", false
}

// profileImageGenericBrand reports the brands that name the HEIF container
// without naming the codec inside it, which is what makes them a fallback rather
// than an answer.
func profileImageGenericBrand(brand string) bool {
	return brand == "mif1" || brand == "msf1"
}

func (h *Handler) handleUploadUserProfileImage(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	if h.cfg == nil || strings.TrimSpace(h.cfg.DataDir) == "" {
		h.rejectProfileImage(w, auth, http.StatusServiceUnavailable, "storage is not configured")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, profileImageMaxBytes)
	reader, err := r.MultipartReader()
	if err != nil {
		if profileImageTooLarge(err) {
			h.rejectProfileImage(w, auth, http.StatusRequestEntityTooLarge, "profile image is too large")
			return
		}
		h.rejectProfileImage(w, auth, http.StatusBadRequest, "expected multipart/form-data")
		return
	}
	var imagePath string
	defer func() {
		if imagePath != "" {
			_ = os.Remove(imagePath)
		}
	}()
	for {
		part, err := reader.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if profileImageTooLarge(err) {
				h.rejectProfileImage(w, auth, http.StatusRequestEntityTooLarge, "profile image is too large")
				return
			}
			h.rejectProfileImage(w, auth, http.StatusBadRequest, "invalid multipart body")
			return
		}
		// A photo arrives as "file". A client that names the part something else
		// still means the one file part it sent, so a part with a filename is
		// accepted rather than dropped into a "file is required" answer.
		if part.FormName() != "file" && part.FileName() == "" {
			_, _ = io.Copy(io.Discard, part)
			_ = part.Close()
			continue
		}
		if imagePath != "" {
			_ = part.Close()
			h.rejectProfileImage(w, auth, http.StatusBadRequest, "multiple profile image parts")
			return
		}
		head := make([]byte, 512)
		n, readErr := io.ReadFull(part, head)
		if readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF) && !errors.Is(readErr, io.EOF) {
			_ = part.Close()
			if profileImageTooLarge(readErr) {
				h.rejectProfileImage(w, auth, http.StatusRequestEntityTooLarge, "profile image is too large")
				return
			}
			h.rejectProfileImage(w, auth, http.StatusBadRequest, "could not read profile image")
			return
		}
		ext, _, ok := detectProfileImageFormat(head[:n])
		if !ok {
			_ = part.Close()
			h.rejectProfileImage(w, auth, http.StatusBadRequest, "unsupported profile image type")
			return
		}
		dir := filepath.Join(h.cfg.AvatarsDir(), auth.User.ID)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			_ = part.Close()
			h.rejectProfileImage(w, auth, http.StatusInternalServerError, "could not create profile image directory")
			return
		}
		file, err := os.CreateTemp(dir, "profile-*"+ext)
		if err != nil {
			_ = part.Close()
			h.rejectProfileImage(w, auth, http.StatusInternalServerError, "could not store profile image")
			return
		}
		imagePath = file.Name()
		_, writeErr := file.Write(head[:n])
		if writeErr == nil {
			_, writeErr = io.Copy(file, part)
		}
		closeErr := file.Close()
		_ = part.Close()
		if writeErr != nil || closeErr != nil {
			if profileImageTooLarge(writeErr) {
				h.rejectProfileImage(w, auth, http.StatusRequestEntityTooLarge, "profile image is too large")
				return
			}
			h.rejectProfileImage(w, auth, http.StatusBadRequest, "could not read profile image")
			return
		}
	}
	if imagePath == "" {
		h.rejectProfileImage(w, auth, http.StatusBadRequest, "file is required")
		return
	}
	hasProfileImage := true
	updated, err := h.st.UpdateUserProfile(auth.User.ID, "", "", &hasProfileImage, &imagePath)
	if err != nil {
		h.rejectProfileImage(w, auth, http.StatusInternalServerError, "could not save profile image")
		return
	}
	oldPath := auth.User.ProfileImagePath
	if auth.User.HasProfileImage && oldPath != "" && oldPath != imagePath &&
		strings.HasPrefix(oldPath, filepath.Join(h.cfg.AvatarsDir(), auth.User.ID)+string(os.PathSeparator)) {
		_ = os.Remove(oldPath)
	}
	imagePath = ""
	h.authCache.clear()
	writeJSON(w, http.StatusCreated, map[string]any{
		"userId":           updated.ID,
		"profileImagePath": updated.ProfileImagePath,
		"profileChangedAt": isoTime(updated.ProfileChangedAt),
	})
}

func (h *Handler) handleDeleteUserProfileImage(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	hasProfileImage := false
	emptyPath := ""
	if _, err := h.st.UpdateUserProfile(auth.User.ID, "", "", &hasProfileImage, &emptyPath); err != nil {
		writeError(w, http.StatusInternalServerError, "could not delete profile image")
		return
	}
	if oldPath := auth.User.ProfileImagePath; oldPath != "" && h.cfg != nil &&
		strings.HasPrefix(oldPath, filepath.Join(h.cfg.AvatarsDir(), auth.User.ID)+string(os.PathSeparator)) {
		_ = os.Remove(oldPath)
	}
	h.authCache.clear()
	w.WriteHeader(http.StatusNoContent)
}

// ---- Admin users ----

func (h *Handler) handleAdminListUsers(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	users, err := h.st.ListUsers()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not list users")
		return
	}
	withDeleted := r.URL.Query().Get("withDeleted") == "true"
	filterID := r.URL.Query().Get("id")
	out := make([]map[string]any, 0, len(users))
	for i := range users {
		u := &users[i]
		if filterID != "" && u.ID != filterID {
			continue
		}
		if !withDeleted && u.DeletedAt != nil {
			continue
		}
		out = append(out, userAdminToDTO(u, h.userUsageBytes(u.ID)))
	}
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) handleAdminCreateUser(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	var body struct {
		Email                string `json:"email"`
		Password             string `json:"password"`
		Name                 string `json:"name"`
		IsAdmin              bool   `json:"isAdmin"`
		StorageLabel         string `json:"storageLabel"`
		QuotaSizeInBytes     *int64 `json:"quotaSizeInBytes"`
		ShouldChangePassword bool   `json:"shouldChangePassword"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if strings.TrimSpace(body.Email) == "" || body.Password == "" {
		writeError(w, http.StatusBadRequest, "Email and password are required")
		return
	}
	user, err := h.st.CreateUser(body.Email, body.Name, body.Password, body.IsAdmin, body.StorageLabel)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, userAdminToDTO(user, 0))
}

func (h *Handler) handleAdminUpdateUser(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	id := r.PathValue("id")
	var body struct {
		Email        string  `json:"email"`
		Password     *string `json:"password"`
		Name         string  `json:"name"`
		AvatarColor  string  `json:"avatarColor"`
		StorageLabel string  `json:"storageLabel"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	if body.Password != nil && *body.Password == "" {
		writeError(w, http.StatusBadRequest, "Password must not be empty")
		return
	}
	user, err := h.st.UpdateUserProfile(id, strings.TrimSpace(body.Name), body.AvatarColor, nil, nil)
	if err != nil {
		writeError(w, http.StatusNotFound, "User not found")
		return
	}
	if body.Password != nil {
		if err := h.st.UpdateUserPassword(id, *body.Password); err != nil {
			writeError(w, http.StatusInternalServerError, "Could not update password")
			return
		}
	}
	if reloaded, err := h.st.GetUserByID(id); err == nil {
		user = reloaded
	}
	// The edited user may be the caller, or may hold a cached session, and the
	// profile fields and password it just changed live in that cache.
	h.authCache.clear()
	writeJSON(w, http.StatusOK, userAdminToDTO(user, h.userUsageBytes(user.ID)))
}

func (h *Handler) handleAdminDeleteUser(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	if err := h.st.DeleteUser(r.PathValue("id")); err != nil {
		writeError(w, http.StatusNotFound, "User not found")
		return
	}
	// A deleted user's sessions must stop authenticating immediately.
	h.authCache.clear()
	w.WriteHeader(http.StatusNoContent)
}

// ---- helpers ----

// userUsageBytes sums a user's photo and video storage usage.
func (h *Handler) userUsageBytes(userID string) int64 {
	_, _, photoBytes, videoBytes, err := h.st.GetUserUsage(userID)
	if err != nil {
		return 0
	}
	return photoBytes + videoBytes
}

func prefsMetaKey(userID string) string      { return "prefs:" + userID }
func onboardingMetaKey(userID string) string { return "onboarding:" + userID }

// defaultPreferences mirrors the Immich v4.0.0 user preference defaults,
// including every section required by UserPreferencesResponseDto. The mobile
// app's generated Dart model does not tolerate missing required sections.
func defaultPreferences() map[string]any {
	return map[string]any{
		"albums": map[string]any{"defaultAssetOrder": "desc"},
		"appriseNotifications": map[string]any{
			"enabled": false, "tags": []any{},
			"albumInvite": false, "albumUpdate": false, "tag": "",
			"urls": []any{}, "useServerConfig": false,
		},
		"cast": map[string]any{"gCastEnabled": false},
		"download": map[string]any{
			"archiveSize": int64(4 * 1024 * 1024 * 1024), "includeEmbeddedVideos": false,
		},
		"emailNotifications": map[string]any{
			"enabled": true, "albumInvite": true, "albumUpdate": true,
		},
		"folders": map[string]any{"enabled": false, "sidebarWeb": false},
		"memories": map[string]any{
			"enabled": true, "sidebarWeb": false, "duration": 5,
		},
		"people": map[string]any{
			"enabled": true, "sidebarWeb": false, "minimumFaces": 3, "updateStrategy": "everyone",
		},
		"purchase": map[string]any{
			"showSupportBadge": true, "hideBuyButtonUntil": "2022-02-12T00:00:00.000Z",
		},
		"ratings":       map[string]any{"enabled": false},
		"recentlyAdded": map[string]any{"sidebarWeb": false},
		"sharedLinks":   map[string]any{"enabled": true, "sidebarWeb": false},
		"tags":          map[string]any{"enabled": false, "sidebarWeb": false},
	}
}

func (h *Handler) loadPreferences(userID string) map[string]any {
	prefs := defaultPreferences()
	if raw, err := h.st.GetMeta(prefsMetaKey(userID)); err == nil && strings.TrimSpace(raw) != "" {
		var stored map[string]any
		if err := json.Unmarshal([]byte(raw), &stored); err == nil {
			prefs = mergePreferences(prefs, stored)
		}
	}
	return prefs
}

// mergePreferences applies a shallow per-section merge of overrides onto base.
func mergePreferences(base, overrides map[string]any) map[string]any {
	out := make(map[string]any, len(base))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overrides {
		if incoming, ok := v.(map[string]any); ok {
			if existing, ok := out[k].(map[string]any); ok {
				merged := make(map[string]any, len(existing)+len(incoming))
				for ek, ev := range existing {
					merged[ek] = ev
				}
				for ik, iv := range incoming {
					merged[ik] = iv
				}
				out[k] = merged
				continue
			}
		}
		out[k] = v
	}
	return out
}

func (h *Handler) loadOnboarded(userID string) bool {
	raw, err := h.st.GetMeta(onboardingMetaKey(userID))
	if err != nil || strings.TrimSpace(raw) == "" {
		return true
	}
	var stored struct {
		IsOnboarded *bool `json:"isOnboarded"`
	}
	if err := json.Unmarshal([]byte(raw), &stored); err != nil || stored.IsOnboarded == nil {
		return true
	}
	return *stored.IsOnboarded
}
