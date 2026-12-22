package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// This file layers STAINICH_* environment variables on top of config.yml so a
// container can be configured with no file at all, and reads secrets from
// *_FILE companions the way Docker secrets are mounted.
//
// Semantics, identical for every variable:
//   - a variable that is present in the environment wins over the file value;
//     for plain strings and lists a present but empty value clears the field,
//     which is how an environment switches a file-configured deployment from
//     webdav_base_url to storage_path (set the other one to empty);
//   - a boolean or integer that is present but empty or unparseable is a
//     startup error naming the variable, never a silent fallback;
//   - a secret accepts NAME or NAME_FILE, never both: NAME_FILE reads the
//     value from that file with trailing CR/LF trimmed, and an unreadable
//     file or a NAME+NAME_FILE conflict is a startup error that names the
//     variables without ever printing the secret value.
//
// After the overrides are applied the configuration is re-normalised and
// re-validated exactly like a freshly parsed file.

// EnvStorageConfigured reports whether the environment names a storage
// backend. It is what makes a config-file-less boot possible: without one of
// these two variables the defaults alone would fail validation.
func EnvStorageConfigured() bool {
	return strings.TrimSpace(os.Getenv("STAINICH_STORAGE_PATH")) != "" ||
		strings.TrimSpace(os.Getenv("STAINICH_WEBDAV_BASE_URL")) != ""
}

// LoadEnvOnly builds a complete configuration from the built-in defaults plus
// the STAINICH_* environment overrides, for booting with no config file and no
// secrets file at all. public_url falls back to the listen address so the
// server still advertises a coherent origin; set STAINICH_PUBLIC_URL to
// override the fallback.
func LoadEnvOnly() (*Config, error) {
	cfg := defaultConfig("")
	if err := cfg.ApplyEnv(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.PublicURL) == "" {
		cfg.PublicURL = "http://" + cfg.ListenAddr
	}
	return cfg, nil
}

// ApplyEnv overlays the STAINICH_* environment variables on top of the
// configuration as loaded, then re-normalises and re-validates the result.
// The environment wins over both config.yml and the secrets file.
func (c *Config) ApplyEnv() error {
	// Core.
	stringEnv("STAINICH_LISTEN_ADDR", &c.ListenAddr)
	stringEnv("STAINICH_PUBLIC_URL", &c.PublicURL)
	stringEnv("STAINICH_DATA_DIR", &c.DataDir)
	stringEnv("STAINICH_STORAGE_PATH", &c.StoragePath)
	stringEnv("STAINICH_WEBDAV_BASE_URL", &c.WebDAVBaseURL)
	stringEnv("STAINICH_WEBDAV_USER", &c.secrets.WebDAVUser)
	if err := secretEnv("STAINICH_WEBDAV_PASS", &c.secrets.WebDAVPass); err != nil {
		return err
	}
	listEnv("STAINICH_TRUSTED_PROXIES", &c.TrustedProxies)
	listEnv("STAINICH_ALLOWED_ORIGINS", &c.AllowedOrigins)
	if err := intEnv("STAINICH_SCAN_INTERVAL_MIN", &c.ScanIntervalMin); err != nil {
		return err
	}
	if err := boolEnv("STAINICH_METRICS_ENABLED", &c.MetricsEnabled); err != nil {
		return err
	}
	if err := boolEnv("STAINICH_SIDECAR_WRITE_BACK", &c.SidecarWriteBack); err != nil {
		return err
	}

	// OpenID Connect.
	if err := boolEnv("STAINICH_OAUTH_ENABLED", &c.OAuth.Enabled); err != nil {
		return err
	}
	stringEnv("STAINICH_OAUTH_ISSUER_URL", &c.OAuth.IssuerURL)
	stringEnv("STAINICH_OAUTH_CLIENT_ID", &c.OAuth.ClientID)
	if err := secretEnv("STAINICH_OAUTH_CLIENT_SECRET", &c.secrets.OAuthClientSecret); err != nil {
		return err
	}
	stringEnv("STAINICH_OAUTH_SCOPE", &c.OAuth.Scope)
	stringEnv("STAINICH_OAUTH_BUTTON_TEXT", &c.OAuth.ButtonText)
	if err := boolEnv("STAINICH_OAUTH_AUTO_REGISTER", &c.OAuth.AutoRegister); err != nil {
		return err
	}
	if err := boolEnv("STAINICH_OAUTH_AUTO_LAUNCH", &c.OAuth.AutoLaunch); err != nil {
		return err
	}

	// SMTP.
	if err := boolEnv("STAINICH_SMTP_ENABLED", &c.SMTP.Enabled); err != nil {
		return err
	}
	stringEnv("STAINICH_SMTP_HOST", &c.SMTP.Host)
	if err := intEnv("STAINICH_SMTP_PORT", &c.SMTP.Port); err != nil {
		return err
	}
	stringEnv("STAINICH_SMTP_FROM", &c.SMTP.From)
	stringEnv("STAINICH_SMTP_USER", &c.SMTP.Username)
	if err := secretEnv("STAINICH_SMTP_PASS", &c.secrets.SMTPPassword); err != nil {
		return err
	}
	if err := boolEnv("STAINICH_SMTP_IGNORE_CERT", &c.SMTP.IgnoreCert); err != nil {
		return err
	}

	c.normalize()
	if err := c.validate(); err != nil {
		return fmt.Errorf("invalid configuration after STAINICH_* environment overrides: %w", err)
	}
	return nil
}

// stringEnv applies the named variable to dst when it is present in the
// environment. A present but empty value clears the field, so the environment
// stays fully authoritative over the file.
func stringEnv(name string, dst *string) {
	if v, ok := os.LookupEnv(name); ok {
		*dst = v
	}
}

// listEnv applies a comma-separated variable to dst when present, trimming
// each entry and dropping the empty ones.
func listEnv(name string, dst *[]string) {
	v, ok := os.LookupEnv(name)
	if !ok {
		return
	}
	var out []string
	for _, entry := range strings.Split(v, ",") {
		if entry = strings.TrimSpace(entry); entry != "" {
			out = append(out, entry)
		}
	}
	*dst = out
}

// boolEnv applies a boolean variable when present. Accepted true values are
// 1/true/yes/on and false values 0/false/no/off, case-insensitive; anything
// else, including an empty value, is an error naming the variable.
func boolEnv(name string, dst *bool) error {
	v, ok := os.LookupEnv(name)
	if !ok {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		*dst = true
	case "0", "false", "no", "off":
		*dst = false
	case "":
		return fmt.Errorf("%s: empty value, want a boolean such as true or false", name)
	default:
		return fmt.Errorf("%s: invalid boolean %q, want true/false, 1/0, yes/no", name, v)
	}
	return nil
}

// intEnv applies an integer variable when present; an unparseable or empty
// value is an error naming the variable.
func intEnv(name string, dst *int) error {
	v, ok := os.LookupEnv(name)
	if !ok {
		return nil
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return fmt.Errorf("%s: invalid integer %q, want a whole number", name, v)
	}
	*dst = n
	return nil
}

// secretEnv reads a secret from the named variable or its _FILE companion and
// applies it to dst. Both together is a conflict, and an unreadable file is an
// error; neither message ever contains the secret value itself, only the
// variable names and the file path.
func secretEnv(name string, dst *string) error {
	fileName := name + "_FILE"
	direct, directSet := os.LookupEnv(name)
	filePath, fileSet := os.LookupEnv(fileName)
	switch {
	case directSet && fileSet:
		return fmt.Errorf("%s and %s are both set; set exactly one of them", name, fileName)
	case fileSet:
		raw, err := os.ReadFile(filePath)
		if err != nil {
			return fmt.Errorf("read %s (%s): %w", fileName, filePath, err)
		}
		*dst = strings.TrimRight(string(raw), "\r\n")
	case directSet:
		*dst = direct
	}
	return nil
}
