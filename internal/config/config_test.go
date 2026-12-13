package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testStorage is the minimal storage declaration. Load requires exactly one
// backend, so every config written to exercise an unrelated key carries it.
const testStorage = "webdav_base_url: \"https://storage.example.com\"\n"

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

// TestLoadDefaultStreamMode pins the configured default stream mode: it is
// normalised, defaults to auto, and an unknown value fails startup instead of
// silently behaving like auto.
func TestLoadDefaultStreamMode(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{name: "unset defaults to auto", yaml: testStorage + "listen_addr: 127.0.0.1:1\n", want: "auto"},
		{name: "proxy survives load", yaml: testStorage + "default_stream_mode: proxy\n", want: "proxy"},
		{name: "redirect survives load", yaml: testStorage + "default_stream_mode: redirect\n", want: "redirect"},
		{name: "auto survives load", yaml: testStorage + "default_stream_mode: auto\n", want: "auto"},
		{name: "case and spaces normalised", yaml: testStorage + "default_stream_mode: \"  PROXY  \"\n", want: "proxy"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, tc.yaml))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.GetDefaultStreamMode(); got != tc.want {
				t.Fatalf("GetDefaultStreamMode() = %q, want %q", got, tc.want)
			}
			if cfg.DefaultStreamMode != tc.want {
				t.Fatalf("DefaultStreamMode = %q, want %q", cfg.DefaultStreamMode, tc.want)
			}
		})
	}

	t.Run("unknown value fails startup", func(t *testing.T) {
		_, err := Load(writeConfig(t, testStorage+"default_stream_mode: sidechannel\n"))
		if err == nil {
			t.Fatal("Load accepted default_stream_mode: sidechannel")
		}
		for _, want := range []string{"default_stream_mode", "sidechannel", "auto", "redirect", "proxy"} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("error %q does not mention %q", err, want)
			}
		}
	})
}

func readOnlyTestConfig() *Config {
	return &Config{
		Libraries: []LibraryConfig{
			{Name: "Immich", Prefix: "immich/library"},
			{Name: "External", Prefix: "external", IsExternal: true, ReadOnly: true},
			{Name: "ExternalSub", Prefix: "external/nsfw", IsExternal: true, ReadOnly: true},
			{Name: "Docs", Prefix: "docs", ReadOnly: true},
		},
	}
}

// TestReadOnlyLibraryForResolvesPathPrefixes covers the path-to-library mapping
// that guards every WebDAV write. Matching must respect path boundaries so
// "external2" is not mistaken for the read-only External.
func TestReadOnlyLibraryForResolvesPathPrefixes(t *testing.T) {
	cfg := readOnlyTestConfig()
	cases := []struct {
		path     string
		wantName string
		want     bool
	}{
		{"external/2020/a.jpg", "External", true},
		{"external/2020/nested/b.jpg", "External", true},
		{"external/nsfw/c.jpg", "ExternalSub", true},
		{"external", "External", true},
		{"/external/2020/a.jpg", "External", true},
		{"external2/d.jpg", "", false},
		{"immich/library/u/2026/e.jpg", "", false},
		{"externalTwo/f.jpg", "", false},
		{"docs/g.pdf", "Docs", true},
		{"other/h.jpg", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		lib, ok := cfg.ReadOnlyLibraryFor(tc.path)
		if ok != tc.want || lib.Name != tc.wantName {
			t.Fatalf("ReadOnlyLibraryFor(%q) = (%q, %v), want (%q, %v)",
				tc.path, lib.Name, ok, tc.wantName, tc.want)
		}
	}
}

// TestRequireWritableBlocksOnlyReadOnlyLibraries is the single guard the API
// calls before touching the WebDAV host.
func TestRequireWritableBlocksOnlyReadOnlyLibraries(t *testing.T) {
	cfg := readOnlyTestConfig()

	if err := cfg.RequireWritable("immich/library/u/2026/a.jpg"); err != nil {
		t.Fatalf("RequireWritable(writable library) = %v, want nil", err)
	}
	if err := cfg.RequireWritable("unlisted/a.jpg"); err != nil {
		t.Fatalf("RequireWritable(unlisted prefix) = %v, want nil", err)
	}

	err := cfg.RequireWritable("external/2020/a.jpg")
	if err == nil {
		t.Fatal("RequireWritable(read-only library) = nil, want error")
	}
	if !IsReadOnlyLibraryError(err) {
		t.Fatalf("RequireWritable error = %v, want a read-only library error", err)
	}
	for _, want := range []string{"read-only", "External", "external/2020/a.jpg"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}

	if err := cfg.RequireWritable("external2/a.jpg"); err != nil {
		t.Fatalf("RequireWritable(prefix-lookalike) = %v, want nil", err)
	}
}

// TestLoadReadOnlyFlag keeps the YAML wiring honest: read_only is parsed and
// reaches the config the API consults.
func TestLoadReadOnlyFlag(t *testing.T) {
	cfg, err := Load(writeConfig(t, testStorage+`
libraries:
  - name: nsfw
    prefix: external/nsfw
    is_external: true
    read_only: true
  - name: library
    prefix: immich/library
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Libraries) != 2 {
		t.Fatalf("libraries = %d, want 2", len(cfg.Libraries))
	}
	if !cfg.Libraries[0].ReadOnly || cfg.Libraries[1].ReadOnly {
		t.Fatalf("ReadOnly flags = %v/%v, want true/false", cfg.Libraries[0].ReadOnly, cfg.Libraries[1].ReadOnly)
	}
	if _, ok := cfg.ReadOnlyLibraryFor("external/nsfw/x.jpg"); !ok {
		t.Fatal("read_only library from YAML is not enforced")
	}
}

// TestLoadRejectsOverlappingLibraries: nested prefixes would index the same
// file once per library, so they are refused at startup instead of producing
// duplicate assets.
func TestLoadRejectsOverlappingLibraries(t *testing.T) {
	_, err := Load(writeConfig(t, testStorage+`
libraries:
  - name: gallery
    prefix: external
  - name: nsfw
    prefix: external/nsfw
`))
	if err == nil {
		t.Fatal("Load accepted nested library prefixes")
	}
	for _, want := range []string{"overlap", "external", "external/nsfw"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}

	if _, err := Load(writeConfig(t, testStorage+`
libraries:
  - name: a
    prefix: external
  - name: b
    prefix: external2
`)); err != nil {
		t.Fatalf("Load rejected sibling prefixes: %v", err)
	}
}

// TestGetScanWorkers covers the concurrency knob's defaults and clamps.
func TestGetScanWorkers(t *testing.T) {
	cases := []struct {
		workers int
		want    int
	}{
		{workers: 0, want: DefaultScanWorkers},
		{workers: 1, want: 1},
		{workers: 8, want: 8},
		{workers: 1000, want: MaxScanWorkers},
	}
	for _, tc := range cases {
		cfg := &Config{ScanWorkers: tc.workers}
		if got := cfg.GetScanWorkers(); got != tc.want {
			t.Fatalf("GetScanWorkers(%d) = %d, want %d", tc.workers, got, tc.want)
		}
	}
}

// TestLoadStreamSignPath keeps the signed prefix configurable and defaults it
// to the historical "/stream/" so an existing deployment is unaffected.
func TestLoadStreamSignPath(t *testing.T) {
	cases := []struct {
		name string
		yaml string
		want string
	}{
		{name: "unset uses the historical default", yaml: testStorage + "listen_addr: 127.0.0.1:1\n", want: "/stream/"},
		{name: "custom prefix survives load", yaml: testStorage + "stream_sign_path: /stainich-stream/\n", want: "/stainich-stream/"},
		{name: "missing slashes are completed", yaml: testStorage + "stream_sign_path: signed\n", want: "/signed/"},
		{name: "surrounding space is trimmed", yaml: testStorage + "stream_sign_path: \"  /media/  \"\n", want: "/media/"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeConfig(t, tc.yaml))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.GetStreamSignPath(); got != tc.want {
				t.Fatalf("GetStreamSignPath() = %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("ambiguous prefix fails startup", func(t *testing.T) {
		for _, bad := range []string{"\"/a?b/\"", "\"/a#b/\"", "\"/a/../b/\"", "\"//a//\""} {
			_, err := Load(writeConfig(t, testStorage+"stream_sign_path: "+bad+"\n"))
			if err == nil {
				t.Fatalf("Load accepted stream_sign_path: %s", bad)
			}
			if !strings.Contains(err.Error(), "stream_sign_path") {
				t.Fatalf("error %q does not mention stream_sign_path", err)
			}
		}
	})
}

// TestExampleConfigLoads keeps config.example.yml honest: it must parse and
// validate, and its explicit values must match the documented defaults.
func TestExampleConfigLoads(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "config.example.yml"))
	if err != nil {
		t.Fatalf("Load(config.example.yml): %v", err)
	}
	if cfg.UploadPrefix != DefaultUploadPrefix {
		t.Errorf("upload_prefix = %q, want %q", cfg.UploadPrefix, DefaultUploadPrefix)
	}
	if cfg.EncodedPrefix != DefaultEncodedPrefix {
		t.Errorf("encoded_video_prefix = %q, want %q", cfg.EncodedPrefix, DefaultEncodedPrefix)
	}
	if cfg.BackupNASPath != DefaultBackupPath {
		t.Errorf("backup_nas_path = %q, want %q", cfg.BackupNASPath, DefaultBackupPath)
	}
	if len(cfg.Libraries) != 2 {
		t.Errorf("libraries = %d, want 2", len(cfg.Libraries))
	}
}

// TestPathPrefixesAreTrimmed pins the normalisation of path_prefixes values so
// an entry written with a leading or trailing slash still maps cleanly.
func TestPathPrefixesAreTrimmed(t *testing.T) {
	cfg, err := Load(writeConfig(t, testStorage+`
path_prefixes:
  "/mnt/photos": "/external/"
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.PathPrefixes["/mnt/photos"]; got != "external" {
		t.Fatalf("path_prefixes[/mnt/photos] = %q, want %q", got, "external")
	}
}

// TestLoadAllowedOrigins pins the browser allowlist normalisation: entries are
// trimmed and lose a trailing slash, an empty entry is kept as it is (the API
// drops it), and the list is not otherwise rewritten.
func TestLoadAllowedOrigins(t *testing.T) {
	cfg, err := Load(writeConfig(t, testStorage+"allowed_origins:\n"+
		"  - \"  https://App.Example.com/  \"\n"+
		"  - \"http://localhost:8080/\"\n"+
		"  - \"\"\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	want := []string{"https://App.Example.com", "http://localhost:8080", ""}
	if len(cfg.AllowedOrigins) != len(want) {
		t.Fatalf("AllowedOrigins = %#v, want %d entries", cfg.AllowedOrigins, len(want))
	}
	for i := range want {
		if cfg.AllowedOrigins[i] != want[i] {
			t.Fatalf("AllowedOrigins[%d] = %q, want %q", i, cfg.AllowedOrigins[i], want[i])
		}
	}

	// Unset stays nil, which the API treats as "only same-origin and public_url".
	empty, err := Load(writeConfig(t, testStorage+"listen_addr: 127.0.0.1:1\n"))
	if err != nil {
		t.Fatalf("Load empty: %v", err)
	}
	if len(empty.AllowedOrigins) != 0 {
		t.Fatalf("AllowedOrigins = %#v, want none", empty.AllowedOrigins)
	}
}

// TestDBPathPrefersTheLegacyDatabase pins the upgrade path. A fresh data
// directory gets DBName, while a deployment that still holds the pre-rename
// LegacyDBName keeps opening that file rather than silently starting on an
// empty database. Once the new file exists it wins, so the legacy file is only
// ever a fallback.
func TestDBPathPrefersTheLegacyDatabase(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{DataDir: dir}

	if got, want := cfg.DBPath(), filepath.Join(dir, DBName); got != want {
		t.Fatalf("fresh DBPath = %q, want %q", got, want)
	}

	legacy := filepath.Join(dir, LegacyDBName)
	if err := os.WriteFile(legacy, []byte("x"), 0o600); err != nil {
		t.Fatalf("write legacy database: %v", err)
	}
	if got := cfg.DBPath(); got != legacy {
		t.Fatalf("DBPath = %q, want the legacy file %q", got, legacy)
	}

	current := filepath.Join(dir, DBName)
	if err := os.WriteFile(current, []byte("x"), 0o600); err != nil {
		t.Fatalf("write current database: %v", err)
	}
	if got := cfg.DBPath(); got != current {
		t.Fatalf("DBPath = %q, want %q", got, current)
	}
}

// TestLoadStoragePathOnly pins the local-filesystem backend: storage_path on its
// own is a complete configuration. No WebDAV host is named, the value is trimmed,
// and a secrets file that is configured but absent is not a startup failure
// because there are no credentials to read.
func TestLoadStoragePathOnly(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(writeConfig(t, "storage_path: \"  "+dir+"  \"\n"+
		"secrets_file: \""+filepath.Join(dir, "missing-secrets.yml")+"\"\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.StoragePath != dir {
		t.Fatalf("StoragePath = %q, want %q", cfg.StoragePath, dir)
	}
	if cfg.WebDAVBaseURL != "" {
		t.Fatalf("WebDAVBaseURL = %q, want empty", cfg.WebDAVBaseURL)
	}
	if !cfg.UsesLocalStorage() {
		t.Fatal("UsesLocalStorage() = false for a storage_path config")
	}
	_, user, pass := cfg.GetWebDAV()
	if user != "" || pass != "" {
		t.Fatalf("credentials = %q/%q, want none", user, pass)
	}
}

// TestLoadWebDAVOnlyIsNotLocal keeps the existing shape: a config that names a
// WebDAV host has no local root, so the WebDAV client is the one built.
func TestLoadWebDAVOnlyIsNotLocal(t *testing.T) {
	cfg, err := Load(writeConfig(t, testStorage))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.UsesLocalStorage() {
		t.Fatal("UsesLocalStorage() = true for a webdav_base_url config")
	}
	if cfg.StoragePath != "" {
		t.Fatalf("StoragePath = %q, want empty", cfg.StoragePath)
	}
}

// TestLoadRequiresExactlyOneStorageBackend: two backends would answer for the
// same prefix and none leaves nothing to serve, so both are startup errors that
// name the keys the operator has to change.
func TestLoadRequiresExactlyOneStorageBackend(t *testing.T) {
	dir := t.TempDir()

	_, err := Load(writeConfig(t, testStorage+"storage_path: \""+dir+"\"\n"))
	if err == nil {
		t.Fatal("Load accepted webdav_base_url and storage_path together")
	}
	for _, want := range []string{"webdav_base_url", "storage_path", "exactly one"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}

	_, err = Load(writeConfig(t, "listen_addr: 127.0.0.1:1\n"))
	if err == nil {
		t.Fatal("Load accepted a config with no storage backend")
	}
	for _, want := range []string{"webdav_base_url", "storage_path"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not mention %q", err, want)
		}
	}
}

// TestLoadRejectsRelativeStoragePath: a relative root would resolve against the
// service's working directory, which is not the one an operator tested in.
func TestLoadRejectsRelativeStoragePath(t *testing.T) {
	_, err := Load(writeConfig(t, "storage_path: \"srv/photos\"\n"))
	if err == nil {
		t.Fatal("Load accepted a relative storage_path")
	}
	if !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("error %q does not mention an absolute path", err)
	}
}

// TestLoadSMTPDefaults: an enabled relay without a port submits on 587, and a
// disabled block changes nothing else.
func TestLoadSMTPDefaults(t *testing.T) {
	cfg, err := Load(writeConfig(t, testStorage+`
smtp:
  enabled: true
  host: "mail.example.com"
  from: "photos@example.com"
  username: "stainich"
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.SMTP.Enabled {
		t.Fatal("smtp.enabled was not loaded")
	}
	if cfg.SMTP.Port != DefaultSMTPPort {
		t.Fatalf("smtp.port = %d, want %d", cfg.SMTP.Port, DefaultSMTPPort)
	}
	if cfg.SMTP.Host != "mail.example.com" || cfg.SMTP.From != "photos@example.com" {
		t.Fatalf("smtp = %#v", cfg.SMTP)
	}
	if cfg.SMTP.IgnoreCert {
		t.Fatal("ignore_cert defaulted to true")
	}

	// A port that is set is kept: 465 is the implicit-TLS spelling.
	cfg, err = Load(writeConfig(t, testStorage+`
smtp:
  enabled: true
  host: "mail.example.com"
  port: 465
  from: "photos@example.com"
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SMTP.Port != 465 {
		t.Fatalf("smtp.port = %d, want 465", cfg.SMTP.Port)
	}

	// Disabled: no defaulting happens, so the block stays as written.
	cfg, err = Load(writeConfig(t, testStorage+`
smtp:
  enabled: false
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SMTP.Port != 0 {
		t.Fatalf("disabled smtp.port = %d, want 0", cfg.SMTP.Port)
	}
}

// TestLoadSMTPValidation: an enabled relay with no host, or no sender, is a
// configuration that would never work, so it fails startup the way oauth does.
func TestLoadSMTPValidation(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{
			name: "no host",
			body: "smtp:\n  enabled: true\n  from: \"photos@example.com\"\n",
			want: "smtp.host",
		},
		{
			name: "no from",
			body: "smtp:\n  enabled: true\n  host: \"mail.example.com\"\n",
			want: "smtp.from",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, testStorage+tc.body))
			if err == nil {
				t.Fatal("Load accepted an enabled smtp block that cannot work")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}

	// A disabled block with neither value is fine: it is the default state.
	if _, err := Load(writeConfig(t, testStorage+"smtp:\n  enabled: false\n")); err != nil {
		t.Fatalf("Load rejected a disabled smtp block: %v", err)
	}
}

// TestGetSMTPPassword: the password comes from the secrets file, never from
// config.yml, and an absent one reads as empty rather than as an error.
func TestGetSMTPPassword(t *testing.T) {
	dir := t.TempDir()
	secretsPath := filepath.Join(dir, "secrets.yml")
	if err := os.WriteFile(secretsPath,
		[]byte("webdav_user: u\nwebdav_pass: p\nsmtp_password: relay-secret\n"), 0o600); err != nil {
		t.Fatalf("write secrets: %v", err)
	}
	cfg, err := Load(writeConfig(t, testStorage+`
secrets_file: "`+secretsPath+`"
smtp:
  enabled: true
  host: "mail.example.com"
  from: "photos@example.com"
`))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.GetSMTPPassword(); got != "relay-secret" {
		t.Fatalf("GetSMTPPassword() = %q, want %q", got, "relay-secret")
	}

	cfg, err = Load(writeConfig(t, testStorage))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.GetSMTPPassword(); got != "" {
		t.Fatalf("GetSMTPPassword() with no secrets file = %q, want empty", got)
	}
}
