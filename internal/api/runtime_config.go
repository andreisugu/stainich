package api

import (
	"encoding/json"
	"math"
	"net/http"
	"strings"
)

// Safe runtime settings.
//
// Most of the Immich admin configuration is a file on this host: a value the
// server cannot honour is worse than a refusal, so those keys answer 400. Six
// settings are different — they are pure presentation, or a bound this server
// really reads — and the admin UI writes them by submitting the whole
// SystemConfigDto. Accepting only a changed allowlist, and only where the
// submitted value differs from the file-managed one, is what lets that form work
// without turning the API into a second configuration file.
const (
	// runtimeConfigMetaKey is the meta row the overrides live in.
	runtimeConfigMetaKey = "runtime_config_overrides_v1"

	// maxLoginPageMessageBytes bounds the login banner.
	maxLoginPageMessageBytes = 1000
	// maxCustomCSSBytes bounds the theme sheet. It is inlined into the page, so
	// the bound is about the browser and the response size, not the database.
	maxCustomCSSBytes = 32768
	// maxRuntimeTrashDays is ten years: past that the value is a typo, and the
	// purge it drives would keep files nobody can reach.
	maxRuntimeTrashDays = 3650
	// Facial recognition needs a floor of one face to name a person, and a
	// ceiling of 100 is far past any real cluster.
	minRuntimeMinFaces = 1
	maxRuntimeMinFaces = 100
	// maxConfigDepth bounds the JSON walk a PUT may hand us.
	maxConfigDepth = 16
	// defaultMinFaces is the face threshold the client shows when nobody has
	// set one. The generated document carries zero, which is not a threshold
	// this server would ever use: it names a person from one face up.
	defaultMinFaces = 3
)

// The allowlist, as the dotted paths the Immich DTO nests them under.
const (
	keyLoginPageMessage = "server.loginPageMessage"
	keyPublicUsers      = "server.publicUsers"
	keyCustomCSS        = "theme.customCss"
	keyTrashDays        = "trash.days"
	keyTrashEnabled     = "trash.enabled"
	keyMinFaces         = "machineLearning.facialRecognition.minFaces"
)

// isRuntimeAllowlisted reports whether key is one of the six writable settings.
func isRuntimeAllowlisted(key string) bool {
	switch key {
	case keyLoginPageMessage, keyPublicUsers, keyCustomCSS, keyTrashDays, keyTrashEnabled, keyMinFaces:
		return true
	default:
		return false
	}
}

// runtimeOverrides is the persisted subset. Every field is a pointer so "not
// overridden" is distinguishable from "overridden to the zero value": clearing
// the login banner and never setting one must both be possible.
type runtimeOverrides struct {
	LoginPageMessage *string `json:"server.loginPageMessage,omitempty"`
	PublicUsers      *bool   `json:"server.publicUsers,omitempty"`
	CustomCSS        *string `json:"theme.customCss,omitempty"`
	TrashDays        *int    `json:"trash.days,omitempty"`
	TrashEnabled     *bool   `json:"trash.enabled,omitempty"`
	MinFaces         *int    `json:"machineLearning.facialRecognition.minFaces,omitempty"`
}

// runtimeOverrides returns the cached overrides, loading them from the meta row
// on first use. The load happens once per process; every read after that is a
// mutex acquire, which is why the config and theme endpoints can overlay it
// without spending a query per request.
func (h *Handler) runtimeOverrides() *runtimeOverrides {
	h.runtimeCfgMu.RLock()
	cached := h.runtimeCfg
	h.runtimeCfgMu.RUnlock()
	if cached != nil {
		return cached
	}
	loaded := &runtimeOverrides{}
	if h.st != nil {
		if raw, err := h.st.GetMeta(runtimeConfigMetaKey); err == nil && strings.TrimSpace(raw) != "" {
			// A row this process cannot parse is treated as no overrides: the
			// file values still answer, which is better than failing every
			// config read.
			if err := json.Unmarshal([]byte(raw), loaded); err != nil {
				loaded = &runtimeOverrides{}
			}
		}
	}
	h.runtimeCfgMu.Lock()
	h.runtimeCfg = loaded
	h.runtimeCfgMu.Unlock()
	return loaded
}

// setRuntimeOverrides replaces the cache after a write, so the next read sees
// what the request just persisted.
func (h *Handler) setRuntimeOverrides(overrides *runtimeOverrides) {
	h.runtimeCfgMu.Lock()
	h.runtimeCfg = overrides
	h.runtimeCfgMu.Unlock()
}

// configMap walks cfg to the nested object at path. It is how the overlay
// reaches machineLearning.facialRecognition.minFaces without a generated struct
// per section.
func configMap(cfg map[string]any, path ...string) map[string]any {
	current := cfg
	for _, segment := range path {
		next, ok := current[segment].(map[string]any)
		if !ok {
			return nil
		}
		current = next
	}
	return current
}

// applyRuntimeToAdmin overlays the persisted settings onto an admin
// SystemConfigDto.
func (h *Handler) applyRuntimeToAdmin(cfg map[string]any) {
	overrides := h.runtimeOverrides()
	if server := configMap(cfg, "server"); server != nil {
		if overrides.LoginPageMessage != nil {
			server["loginPageMessage"] = *overrides.LoginPageMessage
		}
		if overrides.PublicUsers != nil {
			server["publicUsers"] = *overrides.PublicUsers
		}
	}
	if theme := configMap(cfg, "theme"); theme != nil && overrides.CustomCSS != nil {
		theme["customCss"] = *overrides.CustomCSS
	}
	if trash := configMap(cfg, "trash"); trash != nil {
		if overrides.TrashDays != nil {
			trash["days"] = *overrides.TrashDays
			// Days drive the default: a window of zero days means nothing is
			// kept, so the switch follows it unless it was set explicitly.
			if overrides.TrashEnabled == nil {
				trash["enabled"] = *overrides.TrashDays > 0
			}
		}
		if overrides.TrashEnabled != nil {
			trash["enabled"] = *overrides.TrashEnabled
		}
	}
	if faces := configMap(cfg, "machineLearning", "facialRecognition"); faces != nil {
		faces["minFaces"] = defaultMinFaces
		if overrides.MinFaces != nil {
			faces["minFaces"] = *overrides.MinFaces
		}
	}
}

// applyRuntimeToUser overlays the user-visible half onto a UserConfigDto: the
// banner and the face threshold, both of which the client reads from there.
func (h *Handler) applyRuntimeToUser(cfg map[string]any) {
	overrides := h.runtimeOverrides()
	if server := configMap(cfg, "server"); server != nil && overrides.LoginPageMessage != nil {
		server["loginPageMessage"] = *overrides.LoginPageMessage
	}
	if faces := configMap(cfg, "machineLearning", "facialRecognition"); faces != nil {
		faces["minFaces"] = defaultMinFaces
		if overrides.MinFaces != nil {
			faces["minFaces"] = *overrides.MinFaces
		}
	}
}

// runtimeLoginPageMessage is the banner for the endpoints that answer a flat DTO
// rather than a nested one, and for the public config the login screen reads
// before anybody signs in.
func (h *Handler) runtimeLoginPageMessage(fallback string) string {
	if message := h.runtimeOverrides().LoginPageMessage; message != nil {
		return *message
	}
	return fallback
}

func (h *Handler) runtimePublicUsers(fallback bool) bool {
	if value := h.runtimeOverrides().PublicUsers; value != nil {
		return *value
	}
	return fallback
}

func (h *Handler) runtimeTrashDays(fallback int) int {
	if value := h.runtimeOverrides().TrashDays; value != nil {
		return *value
	}
	return fallback
}

func (h *Handler) runtimeMinFaces(fallback int) int {
	if value := h.runtimeOverrides().MinFaces; value != nil {
		return *value
	}
	return fallback
}

func (h *Handler) runtimeCustomCSS() string {
	if value := h.runtimeOverrides().CustomCSS; value != nil {
		return *value
	}
	return ""
}

// handlePutRuntimeConfig is the one writer behind PUT /api/system-config and
// PUT /api/admin/config. Both spell the same operation, so they share the
// validation instead of drifting apart.
//
// The rules, in order: an empty body changes nothing and is refused; a leaf
// outside the allowlist may only be echoed back unchanged; an allowlisted leaf
// must have the right type and sit inside its bound; whatever survives is
// persisted and answered with the new configuration.
func (h *Handler) handlePutRuntimeConfig(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	var body map[string]any
	if err := readJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if len(body) == 0 {
		writeError(w, http.StatusBadRequest, "no configuration fields submitted")
		return
	}
	leaves, ok := flattenConfig("", body, 0)
	if !ok {
		writeError(w, http.StatusBadRequest, "configuration is nested too deeply")
		return
	}

	// The comparison baseline is the configuration as the client last read it,
	// overrides included. That is what makes an echoed SystemConfigDto equal and
	// a changed file-managed key a refusal.
	current := h.w5AdminConfig()
	next := *h.runtimeOverrides()
	for key, value := range leaves {
		if isRuntimeAllowlisted(key) {
			if message := applyRuntimeValue(&next, key, value); message != "" {
				writeError(w, http.StatusBadRequest, message)
				return
			}
			continue
		}
		currentValue, exists := lookupConfigValue(current, key)
		if !exists || !sameConfigValue(value, currentValue) {
			writeError(w, http.StatusBadRequest,
				key+" is managed by stainich's config file, not over the API")
			return
		}
	}

	if h.st == nil {
		writeError(w, http.StatusServiceUnavailable, "storage is not configured")
		return
	}
	payload, err := json.Marshal(&next)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not encode configuration")
		return
	}
	if err := h.st.SetMeta(runtimeConfigMetaKey, string(payload)); err != nil {
		writeError(w, http.StatusInternalServerError, "could not persist configuration")
		return
	}
	h.setRuntimeOverrides(&next)
	writeJSON(w, http.StatusOK, h.w5AdminConfig())
}

// flattenConfig turns a nested JSON object into dotted leaf paths. Arrays are
// leaves: an echoed list of accepted codecs compares as one value, which is what
// the client sends back unchanged.
func flattenConfig(prefix string, body map[string]any, depth int) (map[string]any, bool) {
	if depth > maxConfigDepth {
		return nil, false
	}
	out := make(map[string]any, len(body))
	for key, value := range body {
		if strings.TrimSpace(key) == "" {
			continue
		}
		path := key
		if prefix != "" {
			path = prefix + "." + key
		}
		nested, isObject := value.(map[string]any)
		if !isObject {
			out[path] = value
			continue
		}
		inner, ok := flattenConfig(path, nested, depth+1)
		if !ok {
			return nil, false
		}
		for innerKey, innerValue := range inner {
			out[innerKey] = innerValue
		}
	}
	return out, true
}

// lookupConfigValue returns the value at a dotted path and whether it exists.
func lookupConfigValue(cfg map[string]any, path string) (any, bool) {
	segments := strings.Split(path, ".")
	current := cfg
	for i, segment := range segments {
		value, ok := current[segment]
		if !ok {
			return nil, false
		}
		if i == len(segments)-1 {
			return value, true
		}
		nested, isObject := value.(map[string]any)
		if !isObject {
			return nil, false
		}
		current = nested
	}
	return nil, false
}

// sameConfigValue compares two decoded JSON values. Marshalling both is the
// shortest correct answer: it treats int 30 and float64 30 as equal (both encode
// as "30") and nested arrays and objects structurally, which is what an echoed
// DTO needs.
func sameConfigValue(a, b any) bool {
	encodedA, errA := json.Marshal(a)
	encodedB, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return string(encodedA) == string(encodedB)
}

// applyRuntimeValue validates one allowlisted leaf and records it. A non-empty
// answer is the refusal message.
func applyRuntimeValue(overrides *runtimeOverrides, key string, value any) string {
	switch key {
	case keyLoginPageMessage:
		text, ok := value.(string)
		if !ok {
			return key + " must be a string"
		}
		if len(text) > maxLoginPageMessageBytes {
			return key + " is longer than 1000 bytes"
		}
		overrides.LoginPageMessage = &text
	case keyPublicUsers:
		flag, ok := value.(bool)
		if !ok {
			return key + " must be a boolean"
		}
		overrides.PublicUsers = &flag
	case keyCustomCSS:
		text, ok := value.(string)
		if !ok {
			return key + " must be a string"
		}
		if len(text) > maxCustomCSSBytes {
			return key + " is longer than 32768 bytes"
		}
		overrides.CustomCSS = &text
	case keyTrashDays:
		days, ok := configInt(value, 0, maxRuntimeTrashDays)
		if !ok {
			return key + " must be an integer between 0 and 3650"
		}
		overrides.TrashDays = &days
	case keyTrashEnabled:
		flag, ok := value.(bool)
		if !ok {
			return key + " must be a boolean"
		}
		overrides.TrashEnabled = &flag
	case keyMinFaces:
		faces, ok := configInt(value, minRuntimeMinFaces, maxRuntimeMinFaces)
		if !ok {
			return key + " must be an integer between 1 and 100"
		}
		overrides.MinFaces = &faces
	}
	return ""
}

// configInt reads a JSON number as an int inside [min, max]. A fractional value
// is refused rather than rounded, because a caller that sends 2.5 for a count of
// faces has made a mistake this server should name.
func configInt(value any, min, max int) (int, bool) {
	var number float64
	switch typed := value.(type) {
	case float64:
		number = typed
	case float32:
		number = float64(typed)
	case int:
		number = float64(typed)
	case int64:
		number = float64(typed)
	case json.Number:
		parsed, err := typed.Float64()
		if err != nil {
			return 0, false
		}
		number = parsed
	default:
		return 0, false
	}
	if math.Trunc(number) != number || number < float64(min) || number > float64(max) {
		return 0, false
	}
	return int(number), true
}
