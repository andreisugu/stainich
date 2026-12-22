package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestLoadEnvOnlyBootsWithoutAnyFile is the zero-config container boot: no
// config.yml and no secrets.yml, just the environment. The built-in defaults
// fill everything the environment does not name, and public_url falls back to
// the listen address so the server still advertises a coherent origin.
func TestLoadEnvOnlyBootsWithoutAnyFile(t *testing.T) {
	storage := t.TempDir()
	data := t.TempDir()
	t.Setenv("STAINICH_WEBDAV_BASE_URL", "")
	t.Setenv("STAINICH_STORAGE_PATH", storage)
	t.Setenv("STAINICH_DATA_DIR", data)

	cfg, err := LoadEnvOnly()
	if err != nil {
		t.Fatalf("LoadEnvOnly: %v", err)
	}
	if cfg.StoragePath != storage {
		t.Errorf("StoragePath = %q, want %q", cfg.StoragePath, storage)
	}
	if cfg.DataDir != data {
		t.Errorf("DataDir = %q, want %q", cfg.DataDir, data)
	}
	if cfg.WebDAVBaseURL != "" {
		t.Errorf("WebDAVBaseURL = %q, want empty", cfg.WebDAVBaseURL)
	}
	if !cfg.UsesLocalStorage() {
		t.Error("UsesLocalStorage() = false for an env-only storage_path boot")
	}
	// Defaults the environment did not name survive unchanged.
	if cfg.ListenAddr != "127.0.0.1:2283" {
		t.Errorf("ListenAddr = %q, want the default", cfg.ListenAddr)
	}
	if cfg.ScanIntervalMin != 60 || cfg.ScanWorkers != DefaultScanWorkers {
		t.Errorf("scan defaults = %d/%d, want 60/%d", cfg.ScanIntervalMin, cfg.ScanWorkers, DefaultScanWorkers)
	}
	if cfg.MetricsEnabled {
		t.Error("MetricsEnabled defaulted to true; metrics must be off unless asked for")
	}
	if cfg.PublicURL != "http://127.0.0.1:2283" {
		t.Errorf("PublicURL = %q, want the listen-address fallback", cfg.PublicURL)
	}
}

// TestLoadEnvOnlyWebDAV boots env-only against a WebDAV host, credentials
// included, and keeps the file-loading normalisations (trailing slash trimmed).
func TestLoadEnvOnlyWebDAV(t *testing.T) {
	t.Setenv("STAINICH_STORAGE_PATH", "")
	t.Setenv("STAINICH_WEBDAV_BASE_URL", "https://storage.example.com/")
	t.Setenv("STAINICH_WEBDAV_USER", "alice")
	t.Setenv("STAINICH_WEBDAV_PASS", "pw")
	t.Setenv("STAINICH_PUBLIC_URL", "https://photos.example.com")

	cfg, err := LoadEnvOnly()
	if err != nil {
		t.Fatalf("LoadEnvOnly: %v", err)
	}
	base, user, pass := cfg.GetWebDAV()
	if base != "https://storage.example.com" {
		t.Errorf("WebDAVBaseURL = %q, want the trailing slash trimmed", base)
	}
	if user != "alice" || pass != "pw" {
		t.Errorf("credentials = %q/%q, want alice/pw", user, pass)
	}
	if cfg.UsesLocalStorage() {
		t.Error("UsesLocalStorage() = true for a webdav env-only boot")
	}
	if cfg.PublicURL != "https://photos.example.com" {
		t.Errorf("PublicURL = %q, want the env value to win over the fallback", cfg.PublicURL)
	}
}

// TestLoadEnvOnlyPublicURLFallbackFollowsListenAddr: the fallback is derived
// from the effective listen address, not hardcoded.
func TestLoadEnvOnlyPublicURLFallbackFollowsListenAddr(t *testing.T) {
	t.Setenv("STAINICH_STORAGE_PATH", t.TempDir())
	t.Setenv("STAINICH_LISTEN_ADDR", "0.0.0.0:9000")

	cfg, err := LoadEnvOnly()
	if err != nil {
		t.Fatalf("LoadEnvOnly: %v", err)
	}
	if cfg.PublicURL != "http://0.0.0.0:9000" {
		t.Errorf("PublicURL = %q, want http://0.0.0.0:9000", cfg.PublicURL)
	}
}

// TestLoadEnvOnlyRequiresStorage: the defaults alone name no backend, so an
// env-only boot without one fails validation instead of serving nothing.
func TestLoadEnvOnlyRequiresStorage(t *testing.T) {
	t.Setenv("STAINICH_STORAGE_PATH", "")
	t.Setenv("STAINICH_WEBDAV_BASE_URL", "")

	_, err := LoadEnvOnly()
	if err == nil {
		t.Fatal("LoadEnvOnly accepted an environment with no storage backend")
	}
	for _, want := range []string{"webdav_base_url", "storage_path"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
}

// TestApplyEnvWinsOverYAML pins the precedence: the environment overlays the
// parsed file, and a variable the environment does not set leaves the file
// value untouched.
func TestApplyEnvWinsOverYAML(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(writeConfig(t, "storage_path: \""+dir+"\"\n"+
		"listen_addr: \"127.0.0.1:9999\"\n"+
		"scan_interval_min: 5\n"+
		"sidecar_write_back: false\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	t.Setenv("STAINICH_LISTEN_ADDR", "0.0.0.0:2283")
	t.Setenv("STAINICH_SCAN_INTERVAL_MIN", "15")
	t.Setenv("STAINICH_METRICS_ENABLED", "yes")
	t.Setenv("STAINICH_SIDECAR_WRITE_BACK", "1")
	if err := cfg.ApplyEnv(); err != nil {
		t.Fatalf("ApplyEnv: %v", err)
	}

	if cfg.ListenAddr != "0.0.0.0:2283" {
		t.Errorf("ListenAddr = %q, want the env value to win over YAML", cfg.ListenAddr)
	}
	if cfg.ScanIntervalMin != 15 {
		t.Errorf("ScanIntervalMin = %d, want the env value 15", cfg.ScanIntervalMin)
	}
	if !cfg.MetricsEnabled {
		t.Error("MetricsEnabled = false, want true from STAINICH_METRICS_ENABLED=yes")
	}
	if !cfg.SidecarWriteBack {
		t.Error("SidecarWriteBack = false, want true from STAINICH_SIDECAR_WRITE_BACK=1")
	}
	if cfg.StoragePath != dir {
		t.Errorf("StoragePath = %q, want the YAML value %q kept (env unset)", cfg.StoragePath, dir)
	}
}

// TestApplyEnvBoolSpellings pins the accepted boolean spellings.
func TestApplyEnvBoolSpellings(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"true", true}, {"1", true}, {"yes", true}, {"on", true}, {"TRUE", true},
		{"false", false}, {"0", false}, {"no", false}, {"off", false}, {"False", false},
	} {
		t.Run(tc.value, func(t *testing.T) {
			t.Setenv("STAINICH_STORAGE_PATH", t.TempDir())
			t.Setenv("STAINICH_METRICS_ENABLED", tc.value)
			cfg, err := LoadEnvOnly()
			if err != nil {
				t.Fatalf("LoadEnvOnly: %v", err)
			}
			if cfg.MetricsEnabled != tc.want {
				t.Errorf("MetricsEnabled = %t for %q, want %t", cfg.MetricsEnabled, tc.value, tc.want)
			}
		})
	}
}

// TestApplyEnvLists pins the comma-separated list variables: entries are
// trimmed, empty entries dropped, and the usual origin normalisation applies.
func TestApplyEnvLists(t *testing.T) {
	t.Setenv("STAINICH_STORAGE_PATH", t.TempDir())
	t.Setenv("STAINICH_TRUSTED_PROXIES", "127.0.0.1/32, 10.0.0.0/8,, fd00::/8")
	t.Setenv("STAINICH_ALLOWED_ORIGINS", "https://app.example.com, https://admin.example.com/")

	cfg, err := LoadEnvOnly()
	if err != nil {
		t.Fatalf("LoadEnvOnly: %v", err)
	}
	wantProxies := []string{"127.0.0.1/32", "10.0.0.0/8", "fd00::/8"}
	if len(cfg.TrustedProxies) != len(wantProxies) {
		t.Fatalf("TrustedProxies = %#v, want %d entries", cfg.TrustedProxies, len(wantProxies))
	}
	for i, want := range wantProxies {
		if cfg.TrustedProxies[i] != want {
			t.Errorf("TrustedProxies[%d] = %q, want %q", i, cfg.TrustedProxies[i], want)
		}
	}
	wantOrigins := []string{"https://app.example.com", "https://admin.example.com"}
	if len(cfg.AllowedOrigins) != len(wantOrigins) {
		t.Fatalf("AllowedOrigins = %#v, want %d entries", cfg.AllowedOrigins, len(wantOrigins))
	}
	for i, want := range wantOrigins {
		if cfg.AllowedOrigins[i] != want {
			t.Errorf("AllowedOrigins[%d] = %q, want %q", i, cfg.AllowedOrigins[i], want)
		}
	}
}

// TestApplyEnvOAuthAndSMTP pins the full OIDC and SMTP environment mapping,
// including where the secrets land (the secrets store, not the plain config).
func TestApplyEnvOAuthAndSMTP(t *testing.T) {
	t.Setenv("STAINICH_STORAGE_PATH", t.TempDir())
	t.Setenv("STAINICH_OAUTH_ENABLED", "true")
	t.Setenv("STAINICH_OAUTH_ISSUER_URL", "https://id.example.com/")
	t.Setenv("STAINICH_OAUTH_CLIENT_ID", "stainich")
	t.Setenv("STAINICH_OAUTH_CLIENT_SECRET", "oidc-secret")
	t.Setenv("STAINICH_OAUTH_SCOPE", "openid email")
	t.Setenv("STAINICH_OAUTH_BUTTON_TEXT", "Sign in with SSO")
	t.Setenv("STAINICH_OAUTH_AUTO_REGISTER", "true")
	t.Setenv("STAINICH_OAUTH_AUTO_LAUNCH", "1")
	t.Setenv("STAINICH_SMTP_ENABLED", "true")
	t.Setenv("STAINICH_SMTP_HOST", "mail.example.com")
	t.Setenv("STAINICH_SMTP_PORT", "465")
	t.Setenv("STAINICH_SMTP_FROM", "photos@example.com")
	t.Setenv("STAINICH_SMTP_USER", "relay")
	t.Setenv("STAINICH_SMTP_PASS", "relay-secret")
	t.Setenv("STAINICH_SMTP_IGNORE_CERT", "yes")

	cfg, err := LoadEnvOnly()
	if err != nil {
		t.Fatalf("LoadEnvOnly: %v", err)
	}

	if !cfg.OAuth.Enabled || cfg.OAuth.IssuerURL != "https://id.example.com" ||
		cfg.OAuth.ClientID != "stainich" || cfg.OAuth.Scope != "openid email" ||
		cfg.OAuth.ButtonText != "Sign in with SSO" || !cfg.OAuth.AutoRegister || !cfg.OAuth.AutoLaunch {
		t.Errorf("OAuth = %+v", cfg.OAuth)
	}
	if got := cfg.GetOAuthClientSecret(); got != "oidc-secret" {
		t.Errorf("GetOAuthClientSecret() = %q, want the env secret", got)
	}

	if !cfg.SMTP.Enabled || cfg.SMTP.Host != "mail.example.com" || cfg.SMTP.Port != 465 ||
		cfg.SMTP.From != "photos@example.com" || cfg.SMTP.Username != "relay" || !cfg.SMTP.IgnoreCert {
		t.Errorf("SMTP = %+v", cfg.SMTP)
	}
	if got := cfg.GetSMTPPassword(); got != "relay-secret" {
		t.Errorf("GetSMTPPassword() = %q, want the env secret", got)
	}
}

// TestSecretEnvFile reads a secret from its _FILE companion, the way a Docker
// secret is mounted, and trims the trailing CR/LF the mount adds.
func TestSecretEnvFile(t *testing.T) {
	t.Setenv("STAINICH_STORAGE_PATH", t.TempDir())
	secretPath := filepath.Join(t.TempDir(), "webdav.pass")
	if err := os.WriteFile(secretPath, []byte("s3cret-pass\r\n"), 0o600); err != nil {
		t.Fatalf("write secret file: %v", err)
	}
	t.Setenv("STAINICH_WEBDAV_PASS_FILE", secretPath)

	cfg, err := LoadEnvOnly()
	if err != nil {
		t.Fatalf("LoadEnvOnly: %v", err)
	}
	_, _, pass := cfg.GetWebDAV()
	if pass != "s3cret-pass" {
		t.Errorf("WebDAV pass = %q, want the file content with CR/LF trimmed", pass)
	}
}

// TestSecretEnvConflict refuses NAME and NAME_FILE together, naming both
// variables without ever printing the secret value.
func TestSecretEnvConflict(t *testing.T) {
	t.Setenv("STAINICH_STORAGE_PATH", t.TempDir())
	t.Setenv("STAINICH_WEBDAV_PASS", "supersecretvalue")
	t.Setenv("STAINICH_WEBDAV_PASS_FILE", filepath.Join(t.TempDir(), "pass"))

	_, err := LoadEnvOnly()
	if err == nil {
		t.Fatal("LoadEnvOnly accepted STAINICH_WEBDAV_PASS and STAINICH_WEBDAV_PASS_FILE together")
	}
	for _, want := range []string{"STAINICH_WEBDAV_PASS", "STAINICH_WEBDAV_PASS_FILE"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not name %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "supersecretvalue") {
		t.Fatal("error echoes the secret value")
	}
}

// TestSecretEnvFileUnreadable fails startup naming the _FILE variable when the
// mounted secret cannot be read.
func TestSecretEnvFileUnreadable(t *testing.T) {
	t.Setenv("STAINICH_STORAGE_PATH", t.TempDir())
	t.Setenv("STAINICH_OAUTH_CLIENT_SECRET_FILE", filepath.Join(t.TempDir(), "missing"))

	_, err := LoadEnvOnly()
	if err == nil {
		t.Fatal("LoadEnvOnly accepted an unreadable STAINICH_OAUTH_CLIENT_SECRET_FILE")
	}
	if !strings.Contains(err.Error(), "STAINICH_OAUTH_CLIENT_SECRET_FILE") {
		t.Fatalf("error %q does not name the _FILE variable", err)
	}
}

// TestSecretNeverEchoed: a secret read from a file must not leak into an
// unrelated error message later in the same load.
func TestSecretNeverEchoed(t *testing.T) {
	t.Setenv("STAINICH_STORAGE_PATH", t.TempDir())
	secretPath := filepath.Join(t.TempDir(), "smtp.pass")
	if err := os.WriteFile(secretPath, []byte("file-secret-value\n"), 0o600); err != nil {
		t.Fatalf("write secret file: %v", err)
	}
	t.Setenv("STAINICH_SMTP_PASS_FILE", secretPath)
	t.Setenv("STAINICH_SMTP_PORT", "not-a-port")

	_, err := LoadEnvOnly()
	if err == nil {
		t.Fatal("LoadEnvOnly accepted an invalid STAINICH_SMTP_PORT")
	}
	if !strings.Contains(err.Error(), "STAINICH_SMTP_PORT") {
		t.Fatalf("error %q does not name the invalid variable", err)
	}
	if strings.Contains(err.Error(), "file-secret-value") {
		t.Fatal("error echoes a secret read from a _FILE variable")
	}
}

// TestApplyEnvInvalidValues: an unparseable or empty boolean/integer is a
// startup error naming the variable, never a silent fallback to the file value.
func TestApplyEnvInvalidValues(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"STAINICH_METRICS_ENABLED", "maybe"},
		{"STAINICH_METRICS_ENABLED", ""},
		{"STAINICH_OAUTH_ENABLED", "2"},
		{"STAINICH_SCAN_INTERVAL_MIN", "abc"},
		{"STAINICH_SCAN_INTERVAL_MIN", ""},
		{"STAINICH_SMTP_PORT", "25x"},
		{"STAINICH_SIDECAR_WRITE_BACK", "yep"},
		{"STAINICH_SMTP_IGNORE_CERT", ""},
	} {
		t.Run(tc.name+"="+tc.value, func(t *testing.T) {
			t.Setenv("STAINICH_STORAGE_PATH", t.TempDir())
			t.Setenv(tc.name, tc.value)
			_, err := LoadEnvOnly()
			if err == nil {
				t.Fatalf("LoadEnvOnly accepted %s=%q", tc.name, tc.value)
			}
			if !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("error %q does not name %q", err, tc.name)
			}
		})
	}
}

// TestEnvStorageConfigured pins the gate that decides whether a missing
// config file may boot env-only.
func TestEnvStorageConfigured(t *testing.T) {
	t.Setenv("STAINICH_STORAGE_PATH", "")
	t.Setenv("STAINICH_WEBDAV_BASE_URL", "")
	if EnvStorageConfigured() {
		t.Fatal("EnvStorageConfigured() = true with both storage variables empty")
	}
	t.Setenv("STAINICH_STORAGE_PATH", "  ")
	if EnvStorageConfigured() {
		t.Fatal("EnvStorageConfigured() = true for a whitespace-only storage path")
	}
	t.Setenv("STAINICH_STORAGE_PATH", "/mnt/photos")
	if !EnvStorageConfigured() {
		t.Fatal("EnvStorageConfigured() = false with STAINICH_STORAGE_PATH set")
	}
	t.Setenv("STAINICH_STORAGE_PATH", "")
	t.Setenv("STAINICH_WEBDAV_BASE_URL", "https://storage.example.com")
	if !EnvStorageConfigured() {
		t.Fatal("EnvStorageConfigured() = false with STAINICH_WEBDAV_BASE_URL set")
	}
}
