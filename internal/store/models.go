package store

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
)

// NewUUIDv4 returns a standard lowercase UUIDv4 string (required by Immich v3.4.2 mobile schemas).
func NewUUIDv4() string {
	return uuid.New().String()
}

// updateIDMu guards the clock reading and the counter NewUpdateID shares, so
// two ids minted in the same millisecond still sort in creation order.
var (
	updateIDMu   sync.Mutex
	updateIDLast int64
	updateIDSeq  uint16
)

// NewUpdateID generates a strictly monotonic, sortable UUIDv7 string for Immich
// Sync Stream v2 cursors.
//
// The cursor is compared as text, so two ids minted inside the same millisecond
// must still order by creation: a batch of writes (a stack, its members, a
// re-OCR) routinely happens in one millisecond, and random low bits would make
// the later row sort first — a stream that pages past it would never send it.
// The 12 random bits of a stock UUIDv7 therefore become a counter, and the rest
// of the node is random as before.
func NewUpdateID() string {
	var b [16]byte
	updateIDMu.Lock()
	ms := time.Now().UTC().UnixMilli()
	if ms <= updateIDLast {
		ms = updateIDLast
		updateIDSeq++
		if updateIDSeq == 1<<12 {
			// 4096 ids inside one millisecond is not a real write rate; borrow
			// the next millisecond rather than wrapping into an older id.
			ms++
			updateIDLast = ms
			updateIDSeq = 0
		}
	} else {
		updateIDLast = ms
		updateIDSeq = 0
	}
	seq := updateIDSeq
	updateIDMu.Unlock()

	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	_, _ = rand.Read(b[6:])
	b[6] = byte(seq>>8)&0x0f | 0x70 // version 7, and the counter's high nibble
	b[7] = byte(seq)
	b[8] = (b[8] & 0x3f) | 0x80 // variant 10
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		binary.BigEndian.Uint32(b[0:4]),
		binary.BigEndian.Uint16(b[4:6]),
		binary.BigEndian.Uint16(b[6:8]),
		binary.BigEndian.Uint16(b[8:10]),
		b[10:16])
}

// User represents a Stainich / Immich account.
type User struct {
	ID                   string     `json:"id"`
	Email                string     `json:"email"`
	Name                 string     `json:"name"`
	PasswordHash         string     `json:"-"`
	IsAdmin              bool       `json:"isAdmin"`
	StorageLabel         string     `json:"storageLabel"`
	AvatarColor          string     `json:"avatarColor"`
	HasProfileImage      bool       `json:"hasProfileImage"`
	ProfileImagePath     string     `json:"profileImagePath"`
	ProfileChangedAt     time.Time  `json:"profileChangedAt"`
	QuotaSizeInBytes     *int64     `json:"quotaSizeInBytes"`
	ShouldChangePassword bool       `json:"shouldChangePassword"`
	PinCodeHash          string     `json:"-"`
	DeletedAt            *time.Time `json:"deletedAt"`
	CreatedAt            time.Time  `json:"createdAt"`
	UpdatedAt            time.Time  `json:"updatedAt"`
	UpdateID             string     `json:"updateId"`
	// OAuthID is the subject of the OpenID Connect identity bound to this
	// account, or empty when no provider is linked.
	OAuthID string `json:"oauthId"`
}

// Session represents a logged-in mobile or web session (tracked for Sync Stream v2 checkpoints).
type Session struct {
	ID            string    `json:"id"`
	UserID        string    `json:"userId"`
	TokenHash     string    `json:"-"`
	DeviceType    string    `json:"deviceType"`
	DeviceOS      string    `json:"deviceOS"`
	AppVersion    string    `json:"appVersion"`
	IsPendingSync bool      `json:"isPendingSyncReset"`
	IsElevated    bool      `json:"isElevated"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// APIKey represents an Immich x-api-key credential.
type APIKey struct {
	ID          string    `json:"id"`
	UserID      string    `json:"userId"`
	Name        string    `json:"name"`
	KeyHash     string    `json:"-"`
	Permissions []string  `json:"permissions"`
	CreatedAt   time.Time `json:"createdAt"`
	UpdatedAt   time.Time `json:"updatedAt"`
}

// Asset represents a photo or video stored on the WebDAV host.
type Asset struct {
	ID               string     `json:"id"`
	OwnerID          string     `json:"ownerId"`
	DeviceAssetID    string     `json:"deviceAssetId"`
	DeviceID         string     `json:"deviceId"`
	Type             string     `json:"type"`             // IMAGE | VIDEO | AUDIO | OTHER
	OriginalPath     string     `json:"originalPath"`     // WebDAV relative path (e.g. immich/library/...)
	EncodedVideoPath string     `json:"encodedVideoPath"` // Optional pre-encoded path (e.g. immich/encoded-video/...)
	OriginalFileName string     `json:"originalFileName"`
	OriginalMimeType string     `json:"originalMimeType"`
	Checksum         string     `json:"checksum"`  // base64 SHA-1
	Thumbhash        string     `json:"thumbhash"` // base64 ThumbHash
	FileCreatedAt    time.Time  `json:"fileCreatedAt"`
	FileModifiedAt   time.Time  `json:"fileModifiedAt"`
	LocalDateTime    time.Time  `json:"localDateTime"`
	DurationMs       *int64     `json:"durationMs"` // int32 ms for Immich v3.4.2 SyncAssetV2 / AssetResponseDto
	Width            *int       `json:"width"`
	Height           *int       `json:"height"`
	SizeBytes        int64      `json:"sizeBytes"`
	IsFavorite       bool       `json:"isFavorite"`
	IsExternal       bool       `json:"isExternal"`
	IsOffline        bool       `json:"isOffline"`
	IsEdited         bool       `json:"isEdited"`
	Visibility       string     `json:"visibility"` // timeline | archive | hidden | locked
	LivePhotoVideoID *string    `json:"livePhotoVideoId"`
	StackID          *string    `json:"stackId"`
	LibraryID        *string    `json:"libraryId"`
	DeletedAt        *time.Time `json:"deletedAt"`
	CreatedAt        time.Time  `json:"createdAt"`
	UpdatedAt        time.Time  `json:"updatedAt"`
	UpdateID         string     `json:"updateId"`
	// FolderPath is the normalized directory of OriginalPath, derived on write
	// and indexed with the owner, so the folder browser never has to parse a
	// path. It is not part of the API response: the asset DTOs carry paths.
	FolderPath string `json:"-"`

	Exif *AssetExif `json:"exif,omitempty"`
}

// AssetExif holds EXIF, GPS, camera, and location fields (matches SyncAssetExifV1 / ExifResponseDto).
type AssetExif struct {
	AssetID            string     `json:"assetId"`
	Description        string     `json:"description"`
	ExifImageWidth     *int       `json:"exifImageWidth"`
	ExifImageHeight    *int       `json:"exifImageHeight"`
	FileSizeInByte     *int64     `json:"fileSizeInByte"`
	Orientation        string     `json:"orientation"`
	DateTimeOriginal   *time.Time `json:"dateTimeOriginal"`
	ModifyDate         *time.Time `json:"modifyDate"`
	TimeZone           string     `json:"timeZone"`
	Latitude           *float64   `json:"latitude"`
	Longitude          *float64   `json:"longitude"`
	ProjectionType     string     `json:"projectionType"`
	City               string     `json:"city"`
	State              string     `json:"state"`
	Country            string     `json:"country"`
	Make               string     `json:"make"`
	Model              string     `json:"model"`
	LensModel          string     `json:"lensModel"`
	FNumber            *float64   `json:"fNumber"`
	FocalLength        *float64   `json:"focalLength"`
	ISO                *int       `json:"iso"`
	ExposureTime       string     `json:"exposureTime"`
	ProfileDescription string     `json:"profileDescription"`
	Rating             *int       `json:"rating"`
	FPS                *float64   `json:"fps"`
	UpdatedAt          time.Time  `json:"updatedAt"`
	UpdateID           string     `json:"updateId"`
}

// Album represents an Immich album.
type Album struct {
	ID                string     `json:"id"`
	OwnerID           string     `json:"ownerId"`
	Name              string     `json:"albumName"`
	Description       string     `json:"description"`
	ThumbnailAssetID  *string    `json:"albumThumbnailAssetId"`
	IsActivityEnabled bool       `json:"isActivityEnabled"`
	Order             string     `json:"order"` // asc | desc
	DeletedAt         *time.Time `json:"deletedAt"`
	CreatedAt         time.Time  `json:"createdAt"`
	UpdatedAt         time.Time  `json:"updatedAt"`
	UpdateID          string     `json:"updateId"`
	AssetCount        int        `json:"assetCount,omitempty"`
	// IsPinned floats the album to the top of the list. Immich's client sorts
	// pinned albums first itself, so the flag travels through sync and the
	// store's own listing honours it too.
	IsPinned bool `json:"isPinned"`
}

// AlbumContribution is one row of the Immich v4.0.1
// GET /api/albums/{id}/contributions response: how many live, unlocked assets
// in the album each owner contributed.
type AlbumContribution struct {
	UserID     string `json:"userId"`
	AssetCount int    `json:"assetCount"`
}

// AlbumUser represents album sharing membership.
type AlbumUser struct {
	AlbumID   string    `json:"albumId"`
	UserID    string    `json:"userId"`
	Role      string    `json:"role"` // owner | editor | viewer
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	UpdateID  string    `json:"updateId"`
}

// AlbumAsset represents an album-to-asset association.
type AlbumAsset struct {
	AlbumID   string    `json:"albumId"`
	AssetID   string    `json:"assetId"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	UpdateID  string    `json:"updateId"`
}

// Person represents an imported or manually tagged person (0 MiB ML cost).
type Person struct {
	ID          string     `json:"id"`
	OwnerID     string     `json:"ownerId"`
	Name        string     `json:"name"`
	BirthDate   *time.Time `json:"birthDate"`
	IsHidden    bool       `json:"isHidden"`
	IsFavorite  bool       `json:"isFavorite"`
	Color       string     `json:"color"`
	FaceAssetID *string    `json:"faceAssetId"`
	CreatedAt   time.Time  `json:"createdAt"`
	UpdatedAt   time.Time  `json:"updatedAt"`
	UpdateID    string     `json:"updateId"`
}

// AssetFace links a person bounding box to an asset (imported from Immich DB dump).
type AssetFace struct {
	ID            string     `json:"id"`
	AssetID       string     `json:"assetId"`
	PersonID      *string    `json:"personId"`
	OwnerID       string     `json:"ownerId"`
	ImageWidth    int        `json:"imageWidth"`
	ImageHeight   int        `json:"imageHeight"`
	BoundingBoxX1 int        `json:"boundingBoxX1"`
	BoundingBoxY1 int        `json:"boundingBoxY1"`
	BoundingBoxX2 int        `json:"boundingBoxX2"`
	BoundingBoxY2 int        `json:"boundingBoxY2"`
	SourceType    string     `json:"sourceType"`
	IsVisible     bool       `json:"isVisible"`
	DeletedAt     *time.Time `json:"deletedAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
	UpdateID      string     `json:"updateId"`
}

// SharedLink represents a public share link for an album or individual assets.
type SharedLink struct {
	ID            string     `json:"id"`
	Key           string     `json:"key"`
	UserID        string     `json:"userId"`
	Type          string     `json:"type"` // ALBUM | INDIVIDUAL
	AlbumID       *string    `json:"albumId"`
	Description   string     `json:"description"`
	Password      string     `json:"password"`
	ExpiresAt     *time.Time `json:"expiresAt"`
	AllowUpload   bool       `json:"allowUpload"`
	AllowDownload bool       `json:"allowDownload"`
	ShowMetadata  bool       `json:"showMetadata"`
	Slug          *string    `json:"slug"`
	CreatedAt     time.Time  `json:"createdAt"`
	AssetIDs      []string   `json:"assetIds,omitempty"`
}

// SyncCheckpoint tracks per-session incremental Sync Stream v2 progress.
type SyncCheckpoint struct {
	SessionID string
	Type      string
	Ack       string
	UpdatedAt time.Time
}

// SyncDeleteRecord tracks tombstones so Sync Stream v2 notifies mobile apps of deletions.
type SyncDeleteRecord struct {
	EntityType string
	EntityID   string
	ParentID   string // e.g. albumId for AlbumToAssetDeleteV1, userId for owner scoping
	OwnerID    string
	DeletedAt  time.Time
	UpdateID   string
}

// AssetFilter specifies search / timeline query filters.
type AssetFilter struct {
	OwnerID     string
	AlbumID     string
	PersonID    string
	PersonIDs   []string // any of these people (search filters pass a list)
	Query       string   // FTS5 free-text search (filename, description, city, state, country, make, model, album)
	Type        string   // IMAGE | VIDEO
	Visibility  string   // timeline | archive | hidden | locked
	IsFavorite  *bool
	IsTrashed   *bool
	City        string
	Country     string
	Make        string
	Model       string
	TakenAfter  *time.Time
	TakenBefore *time.Time
	Order       string // asc | desc (default desc)
	Page        int
	Size        int
	SkipCount   bool // caller ignores the total, so do not pay for COUNT(*)
	// SharedLinkID restricts the page to the assets one individual shared link
	// carries. It is a membership test on shared_link_assets rather than a list
	// of ids, so a link holding thousands of photos costs one primary-key probe
	// per candidate row instead of a parameter list the plan cannot use.
	SharedLinkID string
}

// TimeBucket represents a month grouping for /api/timeline/buckets.
type TimeBucket struct {
	TimeBucket string `json:"timeBucket"` // YYYY-MM-01T00:00:00.000Z
	Count      int    `json:"count"`
}

// TimeBucketFilter is the argument list of the timeline queries plus the filters
// that arrived later. The older GetTimeBuckets and GetTimeBucketRows keep their
// positional signatures and build one of these, so callers that predate
// hasCoordinates are untouched.
type TimeBucketFilter struct {
	OwnerID string
	// TimeBucket is the month a *Rows query pages; the bucket listings ignore
	// it.
	TimeBucket string
	AlbumID    string
	IsFavorite *bool
	IsTrashed  *bool
	Visibility string
	Order      string
	// HasCoordinates restricts the result to assets whose EXIF row carries both
	// latitude and longitude (true) or to those without a position (false). nil
	// means no restriction, which is also what keeps the asset_month_counts
	// fast path available: those counts are keyed by month, not by position.
	HasCoordinates *bool
}

// Stats summarizes library storage & asset counts.
type Stats struct {
	Photos     int64
	Videos     int64
	UsageBytes int64
	PhotoBytes int64
	VideoBytes int64
	Albums     int64
	People     int64
	Users      int64
}
