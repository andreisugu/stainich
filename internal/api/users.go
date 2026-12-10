package api

import (
	"encoding/json"
	"net/http"
	"strings"
)

// ---- Current user ----

func (h *Handler) handleGetMyUser(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	writeJSON(w, http.StatusOK, userAdminToDTO(auth.User, h.userUsageBytes(auth.User.ID)))
}

func (h *Handler) handleUpdateMyUser(w http.ResponseWriter, r *http.Request) {
	auth := h.requireUser(w, r)
	if auth == nil {
		return
	}
	var body struct {
		Email       string `json:"email"`
		Password    string `json:"password"`
		Name        string `json:"name"`
		AvatarColor string `json:"avatarColor"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	user, err := h.st.UpdateUserProfile(auth.User.ID, strings.TrimSpace(body.Name), body.AvatarColor, nil, nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not update profile")
		return
	}
	if body.Password != "" {
		if err := h.st.UpdateUserPassword(auth.User.ID, body.Password); err != nil {
			writeError(w, http.StatusInternalServerError, "Could not update password")
			return
		}
	}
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
	if auth := h.requireUser(w, r); auth == nil {
		return
	}
	writeError(w, http.StatusNotFound, "No license is set")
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

func (h *Handler) handleGetUserProfileImage(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireUser(w, r); auth == nil {
		return
	}
	user, err := h.st.GetUserByID(r.PathValue("id"))
	if err != nil || !user.HasProfileImage {
		writeError(w, http.StatusNotFound, "Profile image not found")
		return
	}
	writeError(w, http.StatusNotFound, "Profile image not found")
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
		Email        string `json:"email"`
		Password     string `json:"password"`
		Name         string `json:"name"`
		AvatarColor  string `json:"avatarColor"`
		StorageLabel string `json:"storageLabel"`
	}
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request body")
		return
	}
	user, err := h.st.UpdateUserProfile(id, strings.TrimSpace(body.Name), body.AvatarColor, nil, nil)
	if err != nil {
		writeError(w, http.StatusNotFound, "User not found")
		return
	}
	if body.Password != "" {
		if err := h.st.UpdateUserPassword(id, body.Password); err != nil {
			writeError(w, http.StatusInternalServerError, "Could not update password")
			return
		}
	}
	if reloaded, err := h.st.GetUserByID(id); err == nil {
		user = reloaded
	}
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

// defaultPreferences mirrors the Immich v3.4.2 user preference defaults
// (server/src/utils/preferences.ts getDefaultPreferences) exactly, including
// every section required by UserPreferencesResponseDto. The mobile app's
// generated Dart model does not tolerate missing required sections.
func defaultPreferences() map[string]any {
	return map[string]any{
		"albums": map[string]any{"defaultAssetOrder": "desc"},
		"cast":   map[string]any{"gCastEnabled": false},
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
