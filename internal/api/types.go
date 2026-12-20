// Package api implements the Immich v4.0.0-compatible HTTP API plus Stainich
// admin endpoints (scan, backup, import status).
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/geodata"
	"github.com/andreisugu/stainich/internal/live"
	"github.com/andreisugu/stainich/internal/mailer"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/oidc"
	"github.com/andreisugu/stainich/internal/passkey"
	"github.com/andreisugu/stainich/internal/scanner"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// ServerVersion is the Immich API compatibility target.
const (
	ImmichMajor = 4
	ImmichMinor = 0
	ImmichPatch = 0
	// ImmichFeatureLevel is what /server/version advertises. It is not the
	// release version: clients use it to decide which optional endpoint
	// families exist. Album pinning is implemented, so the level says so; the
	// guard in capabilities_test.go keeps the advertisement tied to the route.
	ImmichFeatureLevel = ServerFeatureLevelAlbumPinning
	StainichVersion    = "1.0.0"
)

// Server feature levels from the Immich v4.0.0 ServerFeatureLevel enum.
const (
	ServerFeatureLevelPassword         = 1
	ServerFeatureLevelPasskeys         = 2
	ServerFeatureLevelSyncPendingReset = 3
	ServerFeatureLevelAlbumPinning     = 4
	ServerFeatureLevelResumableUploads = 5
)

// Deps wires the concrete services into Handler.
type Deps struct {
	Config  *config.Config
	Secrets *config.Secrets
	Store   *store.Store
	Storage *storage.Client
	Thumbs  *media.ThumbCache
	Scanner *scanner.Scanner
	// Geo is the optional offline reverse geocoder. Nil means this server has
	// no geodata file: the map endpoints then refuse and the feature flag says
	// so, instead of answering with empty place names.
	Geo *geodata.Index
	// OIDC is the optional OpenID Connect client. Nil means this server has no
	// provider configured, and every /api/oauth route then refuses rather than
	// pretending a flow it cannot run. Built only when oauth.enabled is set, so
	// a deployment without one pays no memory for it.
	OIDC  *oidc.Client
	WebUI http.Handler // optional embedded Web UI served for non-/api paths
	// Live is the optional Socket.IO event hub. Nil means New() creates one:
	// the hub costs one mutex and an empty map when nobody is polling, so it is
	// never worth switching off. Supplying one lets a caller (a test, or a
	// future second listener) hold the hub it publishes to.
	Live *live.Hub
	// Mailer is the optional SMTP relay. Nil means this server sends no mail:
	// the email feature flag then says false and the test-email route refuses,
	// instead of pretending a relay it does not have.
	Mailer *mailer.Config
}

// Handler serves all Immich v4.0.0 /api/* endpoints and delegates non-API paths
// to the embedded Web UI.
type Handler struct {
	trustedProxies []*net.IPNet
	// allowedOrigins is the normalised set of browser origins allowed to make
	// credentialed cross-origin calls: the configured allowed_origins plus the
	// origin of public_url. A request whose Origin is not in it gets no
	// Access-Control-Allow-Origin at all.
	allowedOrigins map[string]struct{}
	authLimiter    *authRateLimiter
	// authCodes is lazy: its map is allocated only when a phone-browser code is
	// first created. It has no background cleanup goroutine.
	authCodes authCodeStore
	// passkeyChallenges holds the WebAuthn challenges this process issued. It is
	// in memory on purpose: bounded in size and lifetime, and a restart cancels
	// every outstanding ceremony.
	passkeyChallenges *passkey.ChallengeStore
	maintMode         atomic.Int32
	maintLoaded       atomic.Int32
	cfg               *config.Config
	secrets           *config.Secrets
	st                *store.Store
	dav               *storage.Client
	thumbs            *media.ThumbCache
	scan              *scanner.Scanner
	geo               *geodata.Index
	oidc              *oidc.Client
	live              *live.Hub
	mailer            *mailer.Config
	webUI             http.Handler
	mux               *routeMux
	usageCache        usageCacheMap
	authCache         authCacheMap
	videoFailures     videoFailureCache
	// runtimeCfg holds the safe runtime settings persisted in the meta table.
	// It is loaded once and refreshed on write, so the config and theme
	// endpoints overlay it without a query per request.
	runtimeCfgMu sync.RWMutex
	runtimeCfg   *runtimeOverrides
	// integrityRunning is 1 while the streaming DB-vs-storage check runs, so a
	// second trigger answers 409 instead of starting a walk beside the first.
	integrityRunning atomic.Int32
	// lifecycle is the process-wide context background work hangs off: the
	// integrity walk, and anything else that outlives its request. It is
	// cancelled by Close, so a shutdown stops the walk instead of leaving it
	// reading a closed store.
	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc
	lifecycleOnce   sync.Once
}

// AuthContext represents an authenticated caller (session, API key, or shared link).
type AuthContext struct {
	User       *store.User
	Session    *store.Session
	APIKey     *store.APIKey
	SharedLink *store.SharedLink
	RawToken   string
}

func (a *AuthContext) IsSharedLink() bool { return a != nil && a.SharedLink != nil }

// IsElevated reports whether the session was unlocked with the PIN (or
// password), granting access to locked assets.
func (a *AuthContext) IsElevated() bool {
	return a != nil && a.Session != nil && a.Session.IsElevated
}

// writeJSON encodes v as JSON with status code.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError writes an Immich-shaped error JSON payload.
func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{
		"message":    msg,
		"error":      http.StatusText(status),
		"statusCode": status,
	})
}

// readJSON decodes a JSON request body up to 2 MiB.
func readJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("empty body")
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 2<<20))
	if err := dec.Decode(dst); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// isoTime formats t in RFC3339 milliseconds UTC (Immich JSON standard).
func isoTime(t time.Time) string {
	if t.IsZero() {
		return time.Unix(0, 0).UTC().Format("2006-01-02T15:04:05.000Z")
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

func isoTimePtr(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := isoTime(*t)
	return &s
}

func strOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func avatarColorOrDefault(c string) string {
	switch c {
	case "primary", "pink", "red", "yellow", "blue", "green", "purple", "orange", "gray", "amber":
		return c
	default:
		return "primary"
	}
}

// streamBaseForRequest picks the split-horizon LAN stream URL when the client
// connects from a private RFC1918 LAN IP, otherwise the public/default base.
//
// A base whose host is a private or tailnet address only works for clients that
// are themselves on that network. Handing it to a public visitor — the normal
// case once a tunnel fronts the server — sends their phone to an unreachable
// 100.64/10 address over a mixed-content redirect, so the answer is the empty
// base and w5ServeStream falls back to the proxy path.
func (h *Handler) streamBaseForRequest(r *http.Request) string {
	if h.cfg == nil {
		return ""
	}
	if h.cfg.LANStreamBaseURL != "" && h.isLANRequest(r) {
		return h.cfg.LANStreamBaseURL
	}
	base := h.cfg.StreamBaseURL
	if base == "" || !streamBaseIsPrivate(base) {
		return base
	}
	if client := h.clientIP(r); client != nil && !isPrivateOrTailnetIP(client) {
		return ""
	}
	return base
}

// streamBaseIsPrivate reports whether the base URL points at a private
// IP literal, as opposed to a domain name or a public address. Only IP literals
// are judged: a domain may well resolve to a private address (and a tailnet DNS
// name resolves into 100.64/10 on purpose), so it is left alone.
func streamBaseIsPrivate(base string) bool {
	u, err := url.Parse(strings.TrimSpace(base))
	if err != nil {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	if ip == nil {
		return false
	}
	return isPrivateOrTailnetIP(ip)
}

// ---- Shared Immich DTO converters (legacy shapes retained for sync) ----

// publicProfilePath hides stale imported paths once the profile image has been
// removed; the mobile app treats any non-empty profileImagePath as "has image".
func publicProfilePath(u *store.User) string {
	if u == nil || !u.HasProfileImage {
		return ""
	}
	return u.ProfileImagePath
}

func userToDTO(u *store.User) map[string]any {
	return map[string]any{
		"id":               u.ID,
		"email":            u.Email,
		"name":             u.Name,
		"profileImagePath": publicProfilePath(u),
		"avatarColor":      avatarColorOrDefault(u.AvatarColor),
		"profileChangedAt": isoTime(u.ProfileChangedAt),
	}
}

func userAdminToDTO(u *store.User, usageBytes int64) map[string]any {
	status := "active"
	if u.DeletedAt != nil {
		status = "deleted"
	}
	return map[string]any{
		"id":                   u.ID,
		"email":                u.Email,
		"name":                 u.Name,
		"profileImagePath":     publicProfilePath(u),
		"avatarColor":          avatarColorOrDefault(u.AvatarColor),
		"profileChangedAt":     isoTime(u.ProfileChangedAt),
		"clusterGroupId":       u.ID,
		"storageLabel":         strOrNil(u.StorageLabel),
		"shouldChangePassword": u.ShouldChangePassword,
		"isAdmin":              u.IsAdmin,
		"createdAt":            isoTime(u.CreatedAt),
		"deletedAt":            isoTimePtr(u.DeletedAt),
		"updatedAt":            isoTime(u.UpdatedAt),
		"oauthId":              u.OAuthID,
		"quotaSizeInBytes":     u.QuotaSizeInBytes,
		"quotaUsageInBytes":    usageBytes,
		"status":               status,
		"license":              nil,
	}
}

func exifToDTO(ex *store.AssetExif) map[string]any {
	if ex == nil {
		return nil
	}
	return map[string]any{
		"make":             strOrNil(ex.Make),
		"model":            strOrNil(ex.Model),
		"exifImageWidth":   ex.ExifImageWidth,
		"exifImageHeight":  ex.ExifImageHeight,
		"fileSizeInByte":   ex.FileSizeInByte,
		"orientation":      strOrNil(ex.Orientation),
		"dateTimeOriginal": isoTimePtr(ex.DateTimeOriginal),
		"modifyDate":       isoTimePtr(ex.ModifyDate),
		"timeZone":         strOrNil(ex.TimeZone),
		"lensModel":        strOrNil(ex.LensModel),
		"fNumber":          ex.FNumber,
		"focalLength":      ex.FocalLength,
		"iso":              ex.ISO,
		"exposureTime":     strOrNil(ex.ExposureTime),
		"latitude":         ex.Latitude,
		"longitude":        ex.Longitude,
		"city":             strOrNil(ex.City),
		"state":            strOrNil(ex.State),
		"country":          strOrNil(ex.Country),
		"description":      strOrNil(ex.Description),
		"projectionType":   strOrNil(ex.ProjectionType),
		"rating":           ex.Rating,
	}
}

func assetToDTO(a *store.Asset, auth *AuthContext) map[string]any {
	vis := a.Visibility
	if vis == "" {
		vis = "timeline"
	}
	var dur any = nil
	if a.DurationMs != nil {
		dur = *a.DurationMs
	}
	m := map[string]any{
		"id":               a.ID,
		"deviceAssetId":    a.DeviceAssetID,
		"deviceId":         a.DeviceID,
		"ownerId":          a.OwnerID,
		"libraryId":        a.LibraryID,
		"type":             a.Type,
		"originalPath":     a.OriginalPath,
		"originalFileName": a.OriginalFileName,
		"originalMimeType": a.OriginalMimeType,
		"thumbhash":        strOrNil(a.Thumbhash),
		"fileCreatedAt":    isoTime(a.FileCreatedAt),
		"fileModifiedAt":   isoTime(a.FileModifiedAt),
		"localDateTime":    isoTime(a.LocalDateTime),
		"createdAt":        isoTime(a.CreatedAt),
		"updatedAt":        isoTime(a.UpdatedAt),
		"isFavorite":       a.IsFavorite,
		"isArchived":       vis == "archive",
		"isTrashed":        a.DeletedAt != nil,
		"isOffline":        a.IsOffline,
		"isEdited":         a.IsEdited,
		"visibility":       vis,
		"duration":         dur,
		"livePhotoVideoId": a.LivePhotoVideoID,
		"checksum":         a.Checksum,
		"hasMetadata":      true,
		"resized":          true,
		"width":            a.Width,
		"height":           a.Height,
		"tags":             []any{},
		"people":           []any{},
		"duplicateId":      nil,
		"stack":            nil,
	}
	if a.Exif != nil && (auth == nil || !auth.IsSharedLink() || auth.SharedLink.ShowMetadata) {
		m["exifInfo"] = exifToDTO(a.Exif)
	}
	return m
}

func personToDTO(p *store.Person) map[string]any {
	var birth *string
	if p.BirthDate != nil && !p.BirthDate.IsZero() {
		s := p.BirthDate.UTC().Format("2006-01-02")
		birth = &s
	}
	thumb := ""
	if p.FaceAssetID != nil {
		thumb = *p.FaceAssetID
	}
	return map[string]any{
		"id":            p.ID,
		"name":          p.Name,
		"birthDate":     birth,
		"thumbnailPath": thumb,
		"isHidden":      p.IsHidden,
		"isFavorite":    p.IsFavorite,
		"updatedAt":     isoTime(p.UpdatedAt),
		"color":         p.Color,
		"otherPeople":   []any{},
		"sharedBy":      []any{},
		"sharedWith":    []any{},
	}
}

func albumToDTO(al *store.Album, owner *store.User, users []store.AlbumUser, userMap map[string]*store.User, assets []store.Asset, includeAssets bool, auth *AuthContext) map[string]any {
	albumUsers := make([]map[string]any, 0, len(users)+1)
	seen := make(map[string]bool)
	if owner != nil {
		albumUsers = append(albumUsers, map[string]any{
			"user": userToDTO(owner),
			"role": "owner",
		})
		seen[owner.ID] = true
	}
	for _, au := range users {
		if seen[au.UserID] {
			continue
		}
		if u, ok := userMap[au.UserID]; ok {
			albumUsers = append(albumUsers, map[string]any{
				"user": userToDTO(u),
				"role": au.Role,
			})
			seen[au.UserID] = true
		}
	}
	order := al.Order
	if order == "" {
		order = "desc"
	}
	assetCount := al.AssetCount
	if len(assets) > assetCount {
		assetCount = len(assets)
	}
	m := map[string]any{
		"id":                    al.ID,
		"ownerId":               al.OwnerID,
		"albumName":             al.Name,
		"description":           al.Description,
		"createdAt":             isoTime(al.CreatedAt),
		"updatedAt":             isoTime(al.UpdatedAt),
		"albumThumbnailAssetId": al.ThumbnailAssetID,
		"shared":                len(albumUsers) > 1,
		"albumUsers":            albumUsers,
		"hasSharedLink":         false,
		"assetCount":            assetCount,
		"isActivityEnabled":     al.IsActivityEnabled,
		"isPinned":              al.IsPinned,
		"order":                 order,
	}
	if owner != nil {
		m["owner"] = userToDTO(owner)
	}
	if includeAssets {
		assetCount = len(assets)
		m["assetCount"] = assetCount
		dtos := make([]map[string]any, 0, len(assets))
		for i := range assets {
			dtos = append(dtos, assetToDTO(&assets[i], auth))
		}
		m["assets"] = dtos
	} else {
		m["assets"] = []any{}
	}
	return m
}
