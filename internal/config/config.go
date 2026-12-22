package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

// ErrReadOnlyLibrary is wrapped by RequireWritable when a write targets a
// library declared with read_only: true.
var ErrReadOnlyLibrary = errors.New("config: library is read-only")

// IsReadOnlyLibraryError reports whether err comes from a read-only library.
func IsReadOnlyLibraryError(err error) bool { return errors.Is(err, ErrReadOnlyLibrary) }

// Stream modes accepted by default_stream_mode.
const (
	StreamModeAuto     = "auto"
	StreamModeRedirect = "redirect"
	StreamModeProxy    = "proxy"
)

// DefaultStreamSignPath is the path prefix signed into every redirect URL when
// stream_sign_path is unset. Any external signer that validates the documented
// message can be used; the prefix only has to match that signer.
const DefaultStreamSignPath = "/stream/"

// Default WebDAV locations, relative to the WebDAV root. They follow the stock
// Immich data layout: the upload library lives under immich/library and the
// pre-encoded videos under immich/encoded-video. A deployment that keeps the
// files elsewhere sets the matching key in config.yml.
const (
	DefaultUploadPrefix  = "immich/library"
	DefaultEncodedPrefix = "immich/encoded-video"
	DefaultBackupPath    = "backups/stainich.db.gz"
)

// Scan worker bounds. Measured against a WebDAV subtree of 815 assets on a
// small ARM server: 6 workers give ~76 assets/s, 8 give ~87, 12 give ~88 - the
// knee is 8, which also matches the measured 8-request comfort zone of that
// server. The serial PROPFIND walker adds one more in-flight request. Each
// worker holds one 64 KiB head buffer.
const (
	DefaultScanWorkers = 8
	MaxScanWorkers     = 32
)

// Defaults for the optional OpenID Connect sign-in. The scope is the set every
// provider understands, and the button text is what the Web UI and the mobile
// app show when the operator configures nothing else.
const (
	DefaultOAuthScope      = "openid email profile"
	DefaultOAuthButtonText = "Login with OAuth"
)

// OAuthConfig turns on sign-in through an external OpenID Connect provider. It
// holds no secret: the client secret lives in secrets.yml, and a public client
// that relies on PKCE alone needs none at all.
type OAuthConfig struct {
	Enabled bool `yaml:"enabled"`
	// IssuerURL is the provider's issuer identifier, e.g.
	// "https://id.example.com"; discovery is read from it.
	IssuerURL string `yaml:"issuer_url"`
	ClientID  string `yaml:"client_id"`
	// Scope defaults to DefaultOAuthScope.
	Scope string `yaml:"scope"`
	// ButtonText defaults to DefaultOAuthButtonText.
	ButtonText string `yaml:"button_text"`
	// AutoRegister creates an account for an OAuth identity that matches no
	// existing user. Off by default: an open provider would otherwise let any
	// of its users into this server.
	AutoRegister bool `yaml:"auto_register"`
	// AutoLaunch sends a browser straight to the provider instead of showing
	// the password form first.
	AutoLaunch bool `yaml:"auto_launch"`
}

// DefaultSMTPPort is the port an enabled-but-portless smtp block submits on:
// submission, which every provider documents first and which upgrades with
// STARTTLS.
const DefaultSMTPPort = 587

// SMTPConfig turns on outbound mail through an SMTP relay. It holds no secret:
// the password lives in secrets.yml, and a relay on the local host needs none.
type SMTPConfig struct {
	Enabled bool `yaml:"enabled"`
	// Host is the relay's hostname or address.
	Host string `yaml:"host"`
	// Port defaults to DefaultSMTPPort. 465 means TLS from the first byte.
	Port int `yaml:"port"`
	// Username and the secrets-file password authenticate with AUTH PLAIN when
	// Username is set.
	Username string `yaml:"username"`
	// From is the sender header, either a bare address or "Name <address>".
	From string `yaml:"from"`
	// IgnoreCert skips verification of the relay's certificate, for a
	// self-hosted relay with a self-signed one.
	IgnoreCert bool `yaml:"ignore_cert"`
}

// LibraryConfig maps a WebDAV directory into Stainich.
type LibraryConfig struct {
	Name       string `yaml:"name"`
	Prefix     string `yaml:"prefix"`      // e.g. "immich/library" or "external/2024"
	IsExternal bool   `yaml:"is_external"` // true for external libraries, false for the managed upload tree
	ReadOnly   bool   `yaml:"read_only"`
}

// Config is loaded from /etc/stainich/config.yml (non-secret runtime config).
type Config struct {
	ListenAddr string `yaml:"listen_addr"`
	PublicURL  string `yaml:"public_url"`
	ServerName string `yaml:"server_name"`
	DataDir    string `yaml:"data_dir"`
	// TrustedProxies lists the addresses (an IP or a CIDR) allowed to speak for
	// the visitor through X-Forwarded-For. Empty means nothing is trusted and
	// the header is ignored, which is right when clients reach Stainich directly.
	TrustedProxies []string `yaml:"trusted_proxies"`
	// AllowedOrigins lists the browser origins allowed to make credentialed
	// cross-origin calls. Any other Origin is refused instead of reflected:
	// echoing an attacker's origin back with Allow-Credentials lets their page
	// read authenticated responses. The origin of public_url is always allowed,
	// and same-origin requests need no entry here.
	AllowedOrigins    []string        `yaml:"allowed_origins"`
	SecretsFile       string          `yaml:"secrets_file"`
	WebDAVBaseURL     string          `yaml:"webdav_base_url"`      // e.g. "https://nas.example.com"
	StreamBaseURL     string          `yaml:"stream_base_url"`      // e.g. "https://media.example.com/stream"
	LANStreamBaseURL  string          `yaml:"lan_stream_base_url"`  // optional LAN alternative
	StreamSecretFile  string          `yaml:"stream_secret_file"`   // e.g. "/etc/stainich/stream.secret"
	StreamSignPath    string          `yaml:"stream_sign_path"`     // signed prefix; default "/stream/"
	StreamTTLSeconds  int             `yaml:"stream_ttl_seconds"`   // default 21600 (6h)
	DefaultStreamMode string          `yaml:"default_stream_mode"`  // auto|redirect|proxy
	UploadPrefix      string          `yaml:"upload_prefix"`        // default "immich/library"
	EncodedPrefix     string          `yaml:"encoded_video_prefix"` // default "immich/encoded-video"
	BackupNASPath     string          `yaml:"backup_nas_path"`      // default "backups/stainich.db.gz"
	StoragePath       string          `yaml:"storage_path"`         // serve the same trees from a local directory
	ScanIntervalMin   int             `yaml:"scan_interval_min"`    // default 60; 0 disables
	ScanWorkers       int             `yaml:"scan_workers"`         // concurrent file reads during a scan; default 8
	ThumbCacheMaxGB   int             `yaml:"thumb_cache_max_gb"`   // soft limit on the disk thumb cache
	TrashDays         int             `yaml:"trash_days"`           // default 30
	Libraries         []LibraryConfig `yaml:"libraries"`
	// SidecarWriteBack mirrors a description, rating or location edit into an
	// ".xmp" packet beside the original, and removes that packet on a permanent
	// delete. Off by default: the storage holds no packets yet, and with the
	// flag off an edit costs no WebDAV request at all.
	SidecarWriteBack bool `yaml:"sidecar_write_back"`

	// MetricsEnabled turns on the internal metrics surface. Off by default so
	// a public tunnel never exposes internal metrics unintentionally.
	MetricsEnabled bool `yaml:"metrics_enabled"`

	// PathPrefixes maps original Immich path prefixes to WebDAV prefixes for
	// import-immich; the longest matching prefix wins. The importer already
	// maps Immich's own /data/library and /data/encoded-video layout onto
	// upload_prefix and encoded_video_prefix, so entries here are only needed
	// for external library roots that Immich recorded as host paths.
	PathPrefixes map[string]string `yaml:"path_prefixes"`

	// OAuth is the optional OpenID Connect sign-in. Disabled by default: with
	// it off this server holds no OIDC client, no state store and no secret.
	OAuth OAuthConfig `yaml:"oauth,omitempty"`

	// SMTP is the optional outbound mail relay. Disabled by default: with it
	// off this server sends no mail and advertises no email feature.
	SMTP SMTPConfig `yaml:"smtp,omitempty"`

	mu         sync.RWMutex
	secrets    Secrets
	streamKey  string
	configPath string
}

// Secrets lives in a separate 0600 file (/etc/stainich/secrets.yml).
type Secrets struct {
	WebDAVUser    string `yaml:"webdav_user"`
	WebDAVPass    string `yaml:"webdav_pass"`
	InternalToken string `yaml:"internal_token,omitempty"`
	// OAuthClientSecret is the registered client secret. Optional: a public
	// client that relies on PKCE alone registers none.
	OAuthClientSecret string `yaml:"oauth_client_secret,omitempty"`
	// SMTPPassword authenticates to the relay when smtp.username is set.
	SMTPPassword string `yaml:"smtp_password,omitempty"`
}

func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	cfg := defaultConfig(path)
	if err := yaml.Unmarshal(raw, cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	cfg.normalize()

	if err := cfg.validate(); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}

	if cfg.SecretsFile != "" {
		if b, err := os.ReadFile(cfg.SecretsFile); err == nil {
			_ = yaml.Unmarshal(b, &cfg.secrets)
		}
	}
	if cfg.StreamSecretFile != "" {
		if b, err := os.ReadFile(cfg.StreamSecretFile); err == nil {
			cfg.streamKey = strings.TrimSpace(string(b))
		}
	}
	return cfg, nil
}

// defaultConfig returns the configuration every load starts from, before the
// file or the environment overrides anything. LoadEnvOnly starts from the same
// defaults, which is what makes a config-file-less boot behave exactly like a
// minimal config.yml.
func defaultConfig(configPath string) *Config {
	return &Config{
		ListenAddr:        "127.0.0.1:2283",
		ServerName:        "Stainich",
		DataDir:           "/var/lib/stainich",
		StreamTTLSeconds:  21600,
		DefaultStreamMode: "auto",
		UploadPrefix:      DefaultUploadPrefix,
		EncodedPrefix:     DefaultEncodedPrefix,
		BackupNASPath:     DefaultBackupPath,
		ScanIntervalMin:   60,
		ScanWorkers:       DefaultScanWorkers,
		ThumbCacheMaxGB:   10,
		TrashDays:         30,
		configPath:        configPath,
	}
}

// normalize applies the same cleanups to a configuration built by hand or
// overridden from the environment that Load applies to a parsed file, so every
// path into a Config ends in the same canonical shape.
func (c *Config) normalize() {
	c.WebDAVBaseURL = strings.TrimRight(c.WebDAVBaseURL, "/")
	c.StoragePath = strings.TrimSpace(c.StoragePath)
	c.StreamBaseURL = strings.TrimRight(c.StreamBaseURL, "/")
	c.LANStreamBaseURL = strings.TrimRight(c.LANStreamBaseURL, "/")
	c.StreamSignPath = normalizeStreamSignPath(c.StreamSignPath)
	c.UploadPrefix = strings.Trim(c.UploadPrefix, "/")
	c.EncodedPrefix = strings.Trim(c.EncodedPrefix, "/")
	for i := range c.AllowedOrigins {
		c.AllowedOrigins[i] = strings.TrimRight(strings.TrimSpace(c.AllowedOrigins[i]), "/")
	}
	for from, to := range c.PathPrefixes {
		c.PathPrefixes[from] = strings.TrimSpace(strings.Trim(to, "/"))
	}
	for i := range c.Libraries {
		c.Libraries[i].Prefix = strings.Trim(c.Libraries[i].Prefix, "/")
	}
}

// Database file names. DBName is what a fresh install creates; LegacyDBName is
// the file the same deployment used before the project was renamed.
const (
	DBName       = "stainich.db"
	LegacyDBName = "piclite.db"
)

// DBPath returns the database file to open. A fresh install gets DBName; a
// deployment that still holds the pre-rename LegacyDBName keeps using it, so an
// upgrade in place does not come back to an empty library.
func (c *Config) DBPath() string {
	current := filepath.Join(c.DataDir, DBName)
	if _, err := os.Stat(current); err != nil {
		legacy := filepath.Join(c.DataDir, LegacyDBName)
		if _, legacyErr := os.Stat(legacy); legacyErr == nil {
			return legacy
		}
	}
	return current
}

func (c *Config) ThumbsDir() string  { return filepath.Join(c.DataDir, "thumbs") }
func (c *Config) AvatarsDir() string { return filepath.Join(c.DataDir, "avatars") }

func (c *Config) GetWebDAV() (baseURL, user, pass string) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.WebDAVBaseURL, c.secrets.WebDAVUser, c.secrets.WebDAVPass
}

func (c *Config) GetStreamSecret() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.streamKey
}

func (c *Config) GetLANStreamBaseURL() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.LANStreamBaseURL
}

func (c *Config) GetDefaultStreamMode() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return normalizeStreamMode(c.DefaultStreamMode)
}

// GetStreamSignPath returns the path prefix that is signed into redirect URLs.
func (c *Config) GetStreamSignPath() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return normalizeStreamSignPath(c.StreamSignPath)
}

// GetScanWorkers returns the effective scanner concurrency: the configured
// value clamped to [1, MaxScanWorkers], or DefaultScanWorkers when unset.
func (c *Config) GetScanWorkers() int {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return clampScanWorkers(c.ScanWorkers)
}

// GetSidecarWriteBack reports whether an edit is mirrored into an XMP packet
// beside the original. False when unset, which is the shipped default.
func (c *Config) GetSidecarWriteBack() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.SidecarWriteBack
}

// normalizeStreamMode lowercases the mode and maps the empty value to auto.
func normalizeStreamMode(mode string) string {
	mode = strings.ToLower(strings.TrimSpace(mode))
	if mode == "" {
		return StreamModeAuto
	}
	return mode
}

// normalizeStreamSignPath trims space, adds the leading and trailing slash the
// signer requires, and maps the empty value to DefaultStreamSignPath.
func normalizeStreamSignPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return DefaultStreamSignPath
	}
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	if !strings.HasSuffix(p, "/") {
		p += "/"
	}
	return p
}

// validateStreamSignPath rejects a prefix that cannot appear verbatim in a
// signed URL: a query/fragment separator, a backslash or a dot-segment would
// make the signed message ambiguous for the verifier.
func validateStreamSignPath(p string) error {
	if strings.ContainsAny(p, "?#\\%") || strings.Contains(p, "..") || strings.Contains(p, "//") {
		return fmt.Errorf("stream_sign_path %q must be a plain absolute path prefix such as %q",
			p, DefaultStreamSignPath)
	}
	return nil
}

func clampScanWorkers(n int) int {
	switch {
	case n < 1:
		return DefaultScanWorkers
	case n > MaxScanWorkers:
		return MaxScanWorkers
	default:
		return n
	}
}

// validate rejects configuration that would otherwise fail silently at run
// time: an unknown stream mode or overlapping library prefixes (which would
// index the same file twice).
func (c *Config) validate() error {
	mode := normalizeStreamMode(c.DefaultStreamMode)
	switch mode {
	case StreamModeAuto, StreamModeRedirect, StreamModeProxy:
		c.DefaultStreamMode = mode
	default:
		return fmt.Errorf("default_stream_mode %q is not one of %q, %q, %q",
			c.DefaultStreamMode, StreamModeAuto, StreamModeRedirect, StreamModeProxy)
	}

	if err := validateStreamSignPath(c.StreamSignPath); err != nil {
		return err
	}

	if err := c.validateStorageSource(); err != nil {
		return err
	}

	if err := c.validateOAuth(); err != nil {
		return err
	}

	if err := c.validateSMTP(); err != nil {
		return err
	}

	for i := range c.Libraries {
		c.Libraries[i].Prefix = strings.Trim(strings.TrimSpace(c.Libraries[i].Prefix), "/")
	}
	for i := range c.Libraries {
		a := c.Libraries[i]
		if a.Prefix == "" {
			return fmt.Errorf("library %q has an empty prefix", a.Name)
		}
		for j := i + 1; j < len(c.Libraries); j++ {
			b := c.Libraries[j]
			if b.Prefix == "" {
				continue
			}
			if pathWithin(a.Prefix, b.Prefix) || pathWithin(b.Prefix, a.Prefix) {
				return fmt.Errorf("library prefixes overlap: %q (%s) and %q (%s); assign each path to exactly one library",
					a.Prefix, a.Name, b.Prefix, b.Name)
			}
		}
	}
	return nil
}

// validateOAuth normalises the OpenID Connect settings and refuses an enabled
// block that names no provider or no client. An issuer URL is required because
// discovery is read from it, and a client id is required because every provider
// asks for one; a client secret is not, since PKCE alone is enough for a public
// client.
func (c *Config) validateOAuth() error {
	c.OAuth.IssuerURL = strings.TrimRight(strings.TrimSpace(c.OAuth.IssuerURL), "/")
	c.OAuth.ClientID = strings.TrimSpace(c.OAuth.ClientID)
	c.OAuth.Scope = strings.TrimSpace(c.OAuth.Scope)
	c.OAuth.ButtonText = strings.TrimSpace(c.OAuth.ButtonText)
	if c.OAuth.Scope == "" {
		c.OAuth.Scope = DefaultOAuthScope
	}
	if c.OAuth.ButtonText == "" {
		c.OAuth.ButtonText = DefaultOAuthButtonText
	}
	if !c.OAuth.Enabled {
		return nil
	}
	if c.OAuth.IssuerURL == "" {
		return errors.New("oauth.enabled requires oauth.issuer_url")
	}
	if c.OAuth.ClientID == "" {
		return errors.New("oauth.enabled requires oauth.client_id")
	}
	return nil
}

// validateSMTP normalises the relay settings and defaults the port. An enabled
// block without a host or a sender is refused for the same reason an enabled
// oauth block without an issuer is: the feature would be on and never work.
func (c *Config) validateSMTP() error {
	c.SMTP.Host = strings.TrimSpace(c.SMTP.Host)
	c.SMTP.Username = strings.TrimSpace(c.SMTP.Username)
	c.SMTP.From = strings.TrimSpace(c.SMTP.From)
	if !c.SMTP.Enabled {
		return nil
	}
	if c.SMTP.Port == 0 {
		c.SMTP.Port = DefaultSMTPPort
	}
	if c.SMTP.Host == "" {
		return errors.New("smtp.enabled requires smtp.host")
	}
	if c.SMTP.From == "" {
		return errors.New("smtp.enabled requires smtp.from")
	}
	return nil
}

// OAuthButtonText returns the sign-in button label, defaulting to
// DefaultOAuthButtonText so a hand-built Config still renders a label.
func (c *Config) OAuthButtonText() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if text := strings.TrimSpace(c.OAuth.ButtonText); text != "" {
		return text
	}
	return DefaultOAuthButtonText
}

// OAuthScope returns the requested scope, defaulting to DefaultOAuthScope.
func (c *Config) OAuthScope() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if scope := strings.TrimSpace(c.OAuth.Scope); scope != "" {
		return scope
	}
	return DefaultOAuthScope
}

// GetOAuthClientSecret returns the client secret from the secrets file. Empty
// is the normal case for a public client that relies on PKCE alone.
func (c *Config) GetOAuthClientSecret() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return strings.TrimSpace(c.secrets.OAuthClientSecret)
}

// GetSMTPPassword returns the relay password from the secrets file. Empty is
// the normal case for a relay on the local host, which asks for no AUTH.
func (c *Config) GetSMTPPassword() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.secrets.SMTPPassword
}

// validateStorageSource requires exactly one backend: a WebDAV host or a local
// directory. Both together is ambiguous, because two different trees would
// answer for the same prefix; neither leaves nothing to serve at all.
func (c *Config) validateStorageSource() error {
	switch {
	case c.WebDAVBaseURL != "" && c.StoragePath != "":
		return fmt.Errorf("webdav_base_url %q and storage_path %q are both set; set exactly one of them",
			c.WebDAVBaseURL, c.StoragePath)
	case c.WebDAVBaseURL == "" && c.StoragePath == "":
		return errors.New("no storage configured: set webdav_base_url for a WebDAV host or storage_path for a local directory")
	default:
		return c.validateStoragePath()
	}
}

// UsesLocalStorage reports whether the library is served from a local
// directory. Credentials and a secrets file are not needed in that case.
func (c *Config) UsesLocalStorage() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.StoragePath != ""
}

// validateStoragePath requires storage_path to be absolute, so a relative value
// cannot silently resolve against the service's working directory, which
// differs between the unit and an operator's shell.
func (c *Config) validateStoragePath() error {
	if c.StoragePath == "" {
		return nil
	}
	if !filepath.IsAbs(c.StoragePath) {
		return fmt.Errorf("storage_path %q must be an absolute path such as \"/mnt/photos\"", c.StoragePath)
	}
	return nil
}

// pathWithin reports whether rel is base itself or lives under base, matching
// on path separators only.
func pathWithin(rel, base string) bool {
	rel = strings.Trim(strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/")), "/")
	base = strings.Trim(strings.TrimSpace(strings.ReplaceAll(base, "\\", "/")), "/")
	if base == "" {
		return false
	}
	if rel == base {
		return true
	}
	return strings.HasPrefix(rel, base+"/")
}

// LibraryFor returns the most specific library whose prefix contains relPath.
func (c *Config) LibraryFor(relPath string) (LibraryConfig, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var best LibraryConfig
	found := false
	for _, lib := range c.Libraries {
		if !pathWithin(relPath, lib.Prefix) {
			continue
		}
		if !found || len(lib.Prefix) > len(best.Prefix) {
			best, found = lib, true
		}
	}
	return best, found
}

// ReadOnlyLibraryFor returns the read-only library that owns relPath. The most
// specific prefix wins, so a writable prefix nested in a read-only one is
// honoured.
func (c *Config) ReadOnlyLibraryFor(relPath string) (LibraryConfig, bool) {
	lib, ok := c.LibraryFor(relPath)
	if !ok || !lib.ReadOnly {
		return LibraryConfig{}, false
	}
	return lib, true
}

// RequireWritable is the single guard every WebDAV write goes through. It
// returns an ErrReadOnlyLibrary error naming the library that refuses the path.
func (c *Config) RequireWritable(relPath string) error {
	lib, ok := c.ReadOnlyLibraryFor(relPath)
	if !ok {
		return nil
	}
	return fmt.Errorf("%w: library %q covers %q", ErrReadOnlyLibrary, lib.Name, relPath)
}

func (c *Config) GetInternalToken() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.secrets.InternalToken
}

func (c *Config) SaveSecrets(s Secrets) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.secrets = s
	if c.SecretsFile == "" {
		return nil
	}
	out, err := yaml.Marshal(&s)
	if err != nil {
		return err
	}
	return os.WriteFile(c.SecretsFile, out, 0o600)
}
