// Command stainich runs the ultra-light Immich v3.4.2-compatible photo server.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/andreisugu/stainich/internal/api"
	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/importer"
	"github.com/andreisugu/stainich/internal/mailer"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/oidc"
	"github.com/andreisugu/stainich/internal/scanner"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
	"github.com/andreisugu/stainich/internal/web"
)

// version is stamped at build time with -X main.version=<value>; it falls back
// to the release the binary was compiled from.
var version = api.StainichVersion

func main() {
	log.SetFlags(log.LstdFlags)
	os.Exit(run(os.Args[1:]))
}

// run dispatches one command and returns the process exit code. Keeping the
// dispatch out of main makes the exit-code contract of commands like
// healthcheck (0 on healthy, 1 otherwise) testable in-process.
func run(args []string) int {
	if len(args) == 0 {
		usage(os.Stderr)
		return 2
	}

	var err error
	switch args[0] {
	case "serve":
		err = runServe(args[1:])
	case "scan":
		err = runScan(args[1:])
	case "import-immich":
		err = runImport(args[1:])
	case "user":
		err = runUser(args[1:])
	case "apikey":
		err = runAPIKey(args[1:])
	case "backup":
		err = runBackup(args[1:])
	case "clip-index":
		err = runClipIndex(args[1:])
	case "import-ml":
		err = runImportML(args[1:])
	case "clip-graph":
		err = runClipGraph(args[1:])
	case "migrate":
		err = runMigrate(args[1:])
	case "geodata-update":
		err = runGeodataUpdate(args[1:])
	case "geodata-backfill":
		err = runGeodataBackfill(args[1:])
	case "find-duplicates":
		err = runFindDuplicates(args[1:])
	case "restore":
		err = runRestore(args[1:])
	case "apply-staged-restore":
		err = runApplyStagedRestore(args[1:])
	case "healthcheck":
		err = runHealthcheck(args[1:])
	case "version", "-version", "--version":
		fmt.Println(versionLine())
	case "help", "-h", "--help":
		usage(os.Stdout)
	default:
		fmt.Fprintf(os.Stderr, "stainich: unknown command %q\n\n", args[0])
		usage(os.Stderr)
		return 2
	}
	if err != nil {
		log.Printf("stainich: %v", err)
		return 1
	}
	return 0
}

func versionLine() string {
	return fmt.Sprintf("Stainich %s (Immich API v%d.%d.%d compatible)",
		version, api.ImmichMajor, api.ImmichMinor, api.ImmichPatch)
}

func usage(w io.Writer) {
	fmt.Fprintf(w, `%s

Usage:
  stainich serve          [--config /etc/stainich/config.yml] [--secrets /etc/stainich/secrets.yml]
  stainich scan           [--config ...] [--secrets ...] [--force]
  stainich import-immich  [--config ...] --file /path/to/dump.sql.gz [--database immich] [--dry-run]
  stainich import-immich  [--config ...] --file -          # stream .sql/.sql.gz from stdin
  stainich user add       [--config ...] --email ... --name ... --password ... [--admin] [--storage-label ...]
  stainich user passwd    [--config ...] --email ... --password ...
  stainich user list      [--config ...]
  stainich apikey add     [--config ...] --email ... --name ...
  stainich import-ml      [--config ...] --kind clip --file /path/to/smart_search.csv.gz [--replace]
  stainich clip-index     [--config ...] [--buckets N] [--quiet]
  stainich clip-graph     [--config ...] [--m N] [--ef-construction N] [--quiet]
  stainich backup         [--config ...] [--secrets ...] [--out /path/or/webdav/path]
  stainich migrate        [--config ...]
  stainich geodata-update [--config ... | --data-dir ...] [--dataset cities500|cities5000]
  stainich geodata-backfill [--config ... | --data-dir ...] [--batch N] [--limit N] [--dry-run]
  stainich find-duplicates [--config ... | --data-dir ...] [--hamming 6] [--clip-cosine 0.97] [--hash-cache]
  stainich restore        [--config ... | --data-dir ...] [--file /path/to/backup[.gz]]
  stainich apply-staged-restore [--data-dir ... | --config ...]
  stainich healthcheck    [--url http://127.0.0.1:2283/health]
  stainich version

Notes:
  --config defaults to $STAINICH_CONFIG, then /etc/stainich/config.yml. Every
  command applies the STAINICH_* environment variables on top of the file, and
  when no file exists at all a deployment boots from the environment alone as
  long as STAINICH_STORAGE_PATH or STAINICH_WEBDAV_BASE_URL is set; secret
  variables also accept a *_FILE companion that reads the value from a file,
  the way Docker secrets are mounted. An explicitly passed --config path that
  does not exist still fails.
  healthcheck GETs --url (default $STAINICH_HEALTHCHECK_URL or
  http://127.0.0.1:2283/health) with a 3 second timeout and exits 0 only on
  HTTP 200, so a scratch or alpine image needs neither curl nor wget for its
  HEALTHCHECK.
  --file accepts both a plain pg_dump of one database and a pg_dumpall cluster
  dump; a cluster dump imports only its immich database section (fallback:
  public, override with --database) and fails if the section is missing.
  --out /absolute/path, ./relative or ~/path writes a local file.
  Any other --out value (or an omitted --out) uploads to the WebDAV backup
  path from config.yml (default: backups/stainich.db.gz).
  restore and apply-staged-restore replace the database file, so the service
  must be stopped. apply-staged-restore applies restore-pending.json, which the
  admin API writes; the unit runs it before ExecStart. --file defaults to the
  newest backup in <data_dir>/backups and accepts gzipped dumps.
  geodata-update builds <data_dir>/geodata.db from the public GeoNames dump;
  serve and scan use it when it exists and skip reverse geocoding when it does
  not. geodata-backfill names the geotagged assets that have no city yet.
  find-duplicates hashes cached 250px thumbnails (never the originals) and
  records the perceptual near-duplicate groups /api/duplicates then lists.
`, versionLine())
}

// defaultConfigPath is where every command looks for config.yml when neither
// --config nor STAINICH_CONFIG names a file.
const defaultConfigPath = "/etc/stainich/config.yml"

// loadConfig reads config.yml, overlays an optional secrets.yml, and finally
// applies the STAINICH_* environment variables, so the environment wins over
// both files. With no --config it falls back to STAINICH_CONFIG and then to
// defaultConfigPath; when that file does not exist and the environment names
// a storage backend (STAINICH_STORAGE_PATH or STAINICH_WEBDAV_BASE_URL), the
// built-in defaults plus the environment are a complete configuration and
// neither config.yml nor secrets.yml is required. An explicitly passed
// --config path that does not exist still fails with the file error.
func loadConfig(path, secretsPath string) (*config.Config, *config.Secrets, error) {
	resolved, explicit := resolveConfigPath(path)
	cfg, err := config.Load(resolved)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) && (!explicit || resolved == defaultConfigPath) && config.EnvStorageConfigured() {
			cfg, err = config.LoadEnvOnly()
			if err != nil {
				return nil, nil, err
			}
			return cfg, secretsFromConfig(cfg), nil
		}
		return nil, nil, err
	}

	if strings.TrimSpace(secretsPath) != "" {
		raw, err := os.ReadFile(secretsPath)
		if err != nil {
			// A local-storage deployment has no WebDAV credentials to load, so a
			// missing file named only by a shared unit is not a startup failure.
			if !errors.Is(err, os.ErrNotExist) || cfg.StoragePath == "" {
				return nil, nil, fmt.Errorf("read secrets %s: %w", secretsPath, err)
			}
		} else {
			var fileSec config.Secrets
			if err := yaml.Unmarshal(raw, &fileSec); err != nil {
				return nil, nil, fmt.Errorf("parse secrets %s: %w", secretsPath, err)
			}
			// Every secret the process needs starts from what config.Load already
			// read out of the configured secrets_file: this overlay names a second
			// file, and an entry it omits must not be wiped by the SaveSecrets below.
			sec := secretsFromConfig(cfg)
			if fileSec.WebDAVUser != "" {
				sec.WebDAVUser = fileSec.WebDAVUser
			}
			if fileSec.WebDAVPass != "" {
				sec.WebDAVPass = fileSec.WebDAVPass
			}
			if fileSec.InternalToken != "" {
				sec.InternalToken = fileSec.InternalToken
			}
			if fileSec.OAuthClientSecret != "" {
				sec.OAuthClientSecret = fileSec.OAuthClientSecret
			}
			if fileSec.SMTPPassword != "" {
				sec.SMTPPassword = fileSec.SMTPPassword
			}
			cfg.SecretsFile = ""
			if err := cfg.SaveSecrets(*sec); err != nil {
				return nil, nil, fmt.Errorf("apply secrets: %w", err)
			}
		}
	}

	if err := cfg.ApplyEnv(); err != nil {
		return nil, nil, err
	}
	return cfg, secretsFromConfig(cfg), nil
}

// resolveConfigPath turns the --config flag value into the file to load. An
// empty flag falls back to STAINICH_CONFIG and then to defaultConfigPath; the
// second return value reports whether a path was explicitly named, because an
// explicit path that does not exist must fail instead of booting env-only.
func resolveConfigPath(flagValue string) (path string, explicit bool) {
	if path = strings.TrimSpace(flagValue); path != "" {
		return path, true
	}
	if path = strings.TrimSpace(os.Getenv("STAINICH_CONFIG")); path != "" {
		return path, true
	}
	return defaultConfigPath, false
}

// secretsFromConfig copies the credentials out of the live Config, so the
// secrets a command works with and the config getters always agree.
func secretsFromConfig(cfg *config.Config) *config.Secrets {
	_, user, pass := cfg.GetWebDAV()
	return &config.Secrets{
		WebDAVUser:        user,
		WebDAVPass:        pass,
		InternalToken:     cfg.GetInternalToken(),
		OAuthClientSecret: cfg.GetOAuthClientSecret(),
		SMTPPassword:      cfg.GetSMTPPassword(),
	}
}

func openStore(cfg *config.Config) (*store.Store, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	return store.Open(cfg.DBPath())
}

// openDAV opens the one storage handle every command works through. A
// storage_path deployment gets the local backend and needs no credentials; the
// signing configuration is applied either way, so redirects behave the same.
func openDAV(cfg *config.Config, sec *config.Secrets) (*storage.Client, error) {
	ttl := time.Duration(cfg.StreamTTLSeconds) * time.Second
	var (
		dav *storage.Client
		err error
	)
	if cfg.StoragePath != "" {
		dav, err = storage.NewLocal(cfg.StoragePath, cfg.StreamBaseURL, cfg.GetStreamSecret(), ttl)
	} else {
		dav, err = storage.NewClient(cfg.WebDAVBaseURL, sec.WebDAVUser, sec.WebDAVPass,
			cfg.StreamBaseURL, cfg.GetStreamSecret(), ttl)
	}
	if err != nil {
		return nil, err
	}
	if err := dav.SetStreamSignPath(cfg.GetStreamSignPath()); err != nil {
		return nil, err
	}
	return dav, nil
}

// openOIDC builds the OpenID Connect client for the configured provider. Nil,
// nil means no provider is configured: nothing is constructed, no discovery is
// fetched and the /api/oauth routes keep refusing.
func openOIDC(cfg *config.Config) (*oidc.Client, error) {
	if !cfg.OAuth.Enabled {
		return nil, nil
	}
	client, err := oidc.New(oidc.Config{
		IssuerURL:    cfg.OAuth.IssuerURL,
		ClientID:     cfg.OAuth.ClientID,
		ClientSecret: cfg.GetOAuthClientSecret(),
		Scope:        cfg.OAuthScope(),
	})
	if err != nil {
		return nil, fmt.Errorf("oauth: %w", err)
	}
	return client, nil
}

// openMailer builds the SMTP relay configuration for the API. Nil means the
// operator configured no relay: the email feature flag then says false and the
// test-email route refuses, so a deployment without mail pays nothing and
// promises nothing.
func openMailer(cfg *config.Config) *mailer.Config {
	if cfg == nil || !cfg.SMTP.Enabled {
		return nil
	}
	return &mailer.Config{
		Host:       cfg.SMTP.Host,
		Port:       cfg.SMTP.Port,
		Username:   cfg.SMTP.Username,
		Password:   cfg.GetSMTPPassword(),
		From:       cfg.SMTP.From,
		IgnoreCert: cfg.SMTP.IgnoreCert,
	}
}

// ---------------- serve ----------------

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	configPath := fs.String("config", "", "path to config.yml (default: $STAINICH_CONFIG or /etc/stainich/config.yml)")
	secretsPath := fs.String("secrets", "", "optional path to secrets.yml")
	fs.Parse(args)

	debug.SetGCPercent(50)
	debug.SetMemoryLimit(96 << 20)

	cfg, sec, err := loadConfig(*configPath, *secretsPath)
	if err != nil {
		return err
	}
	st, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer st.Close()

	dav, err := openDAV(cfg, sec)
	if err != nil {
		return err
	}
	defer dav.CloseIdleConnections()

	if err := os.MkdirAll(cfg.ThumbsDir(), 0o755); err != nil {
		return fmt.Errorf("create thumb cache: %w", err)
	}
	if err := os.MkdirAll(cfg.AvatarsDir(), 0o755); err != nil {
		return fmt.Errorf("create avatar dir: %w", err)
	}

	thumbs := media.NewThumbCache(cfg.ThumbsDir())
	if cfg.ThumbCacheMaxGB > 0 {
		thumbs.SetMaxBytes(int64(cfg.ThumbCacheMaxGB) << 30)
	}
	sc := scanner.New(st, dav, cfg)
	// Reverse geocoding is on only when the operator has built the dataset: the
	// file is 13 MiB on disk and nothing is paged in until the first lookup, so
	// a deployment without it pays no memory and no I/O.
	geo, err := openGeodata(cfg.DataDir)
	if err != nil {
		return err
	}
	if geo != nil {
		defer geo.Close()
		sc.SetGeocoder(geo)
	}
	// The OpenID Connect client exists only when a provider is configured: with
	// oauth.enabled false nothing is built, so the feature costs no memory and
	// the /api/oauth routes keep refusing instead of pretending.
	oidcClient, err := openOIDC(cfg)
	if err != nil {
		return err
	}
	handler := api.New(api.Deps{
		Config:  cfg,
		Secrets: sec,
		Store:   st,
		Storage: dav,
		Thumbs:  thumbs,
		Scanner: sc,
		Geo:     geo,
		OIDC:    oidcClient,
		Mailer:  openMailer(cfg),
		WebUI:   web.Handler(),
	})
	handler.SetMetricsEnabled(cfg.MetricsEnabled)
	// The Socket.IO long-poll blocks for up to 20 seconds, so the hub is closed
	// on both paths out: the deferred close covers an early return, and the one
	// before Shutdown releases the open polls before the server waits for them.
	defer handler.Close()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if cfg.ScanIntervalMin > 0 {
		go periodicScans(ctx, sc, time.Duration(cfg.ScanIntervalMin)*time.Minute)
	}

	srv := newHTTPServer(ctx, cfg.ListenAddr, handler)

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	log.Printf("%s listening on %s", versionLine(), cfg.ListenAddr)

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("http server: %w", err)
		}
	case <-ctx.Done():
		log.Printf("stainich: shutting down")
		// Release every blocked Socket.IO poll first: Shutdown waits for active
		// requests, and a 20 second long-poll would otherwise hold the signal
		// for its whole window.
		handler.Close()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		shutdownErr := srv.Shutdown(shutdownCtx)
		cancel()
		if shutdownErr != nil {
			_ = srv.Close()
		}
		serveErr := <-errCh
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			return fmt.Errorf("http server: %w", serveErr)
		}
		if shutdownErr != nil {
			return fmt.Errorf("graceful shutdown: %w", shutdownErr)
		}
	}
	return nil
}

// newHTTPServer builds the API server. WriteTimeout stays 0 because uploads,
// downloads and sync streams legitimately run long.
//
// BaseContext hands every request a context derived from the process context,
// so SIGTERM/SIGINT cancels in-flight long-poll and streaming handlers the
// moment shutdown starts. Without it those handlers only noticed a dead client,
// and Shutdown sat on its 20s deadline logging "graceful shutdown: context
// deadline exceeded" whenever a phone kept a Socket.IO long-poll open.
func newHTTPServer(ctx context.Context, addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 15 * time.Second,
		WriteTimeout:      0, // streaming uploads, downloads and sync must not be cut off
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
}

func periodicScans(ctx context.Context, sc *scanner.Scanner, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !sc.TriggerAsync(false) {
				log.Printf("stainich: scan skipped, previous scan still running")
			}
		}
	}
}

// ---------------- scan ----------------

func runScan(args []string) error {
	fs := flag.NewFlagSet("scan", flag.ExitOnError)
	configPath := fs.String("config", "", "path to config.yml (default: $STAINICH_CONFIG or /etc/stainich/config.yml)")
	secretsPath := fs.String("secrets", "", "optional path to secrets.yml")
	force := fs.Bool("force", false, "re-read every file instead of skipping unchanged paths")
	fs.Parse(args)

	cfg, sec, err := loadConfig(*configPath, *secretsPath)
	if err != nil {
		return err
	}
	st, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer st.Close()
	dav, err := openDAV(cfg, sec)
	if err != nil {
		return err
	}
	defer dav.CloseIdleConnections()

	sc := scanner.New(st, dav, cfg)
	if geo, err := openGeodata(cfg.DataDir); err != nil {
		return err
	} else if geo != nil {
		defer geo.Close()
		sc.SetGeocoder(geo)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := sc.ScanSync(ctx, *force); err != nil {
		return err
	}
	return printJSON(sc.Status())
}

// ---------------- import-immich ----------------

func runImport(args []string) error {
	fs := flag.NewFlagSet("import-immich", flag.ExitOnError)
	configPath := fs.String("config", "", "path to config.yml (default: $STAINICH_CONFIG or /etc/stainich/config.yml)")
	secretsPath := fs.String("secrets", "", "optional path to secrets.yml")
	file := fs.String("file", "", "path to an Immich pg_dump/pg_dumpall (.sql/.sql.gz), or - to read stdin")
	database := fs.String("database", "", "database section to import from a pg_dumpall cluster dump (default: immich, then public)")
	dryRun := fs.Bool("dry-run", false, "parse and count without writing to SQLite")
	fs.Parse(args)
	if strings.TrimSpace(*file) == "" {
		return errors.New("import-immich: --file is required (use - for stdin)")
	}

	cfg, _, err := loadConfig(*configPath, *secretsPath)
	if err != nil {
		return err
	}
	st, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer st.Close()

	var src io.Reader
	if *file == "-" {
		src = os.Stdin
	} else {
		f, err := os.Open(*file)
		if err != nil {
			return fmt.Errorf("open dump: %w", err)
		}
		defer f.Close()
		src = f
	}

	br := bufio.NewReaderSize(src, 256*1024)
	isGzip := false
	if magic, err := br.Peek(2); err == nil && len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		isGzip = true
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	summary, err := importer.ImportImmichDump(ctx, br, isGzip, st, importer.Options{
		PathPrefixes: importPathPrefixes(cfg),
		DryRun:       *dryRun,
		Database:     *database,
	})
	if err != nil {
		return err
	}
	out := map[string]any{
		"users":         summary.Users,
		"assets":        summary.Assets,
		"exifs":         summary.Exifs,
		"albums":        summary.Albums,
		"albumUsers":    summary.AlbumUsers,
		"albumAssets":   summary.AlbumAssets,
		"people":        summary.People,
		"faces":         summary.Faces,
		"encodedMapped": summary.EncodedMapped,
		"skippedTables": summary.SkippedTables,
		"errors":        summary.Errors,
	}
	if summary.Database != "" {
		out["database"] = summary.Database
	}
	if *dryRun {
		out["dryRun"] = 1
	}
	return printJSON(out)
}

// importPathPrefixes merges the configured WebDAV trees with any explicit
// path_prefixes entries from config.yml. Explicit entries win.
func importPathPrefixes(cfg *config.Config) map[string]string {
	prefixes := importer.DefaultPathPrefixes(cfg.UploadPrefix, cfg.EncodedPrefix)
	for from, to := range cfg.PathPrefixes {
		from = strings.TrimSpace(from)
		if from == "" || to == "" {
			continue
		}
		prefixes[from] = to
	}
	return prefixes
}

// ---------------- user ----------------

func runUser(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: stainich user <add|passwd|list> [flags]")
	}
	switch args[0] {
	case "add":
		return runUserAdd(args[1:])
	case "passwd":
		return runUserPasswd(args[1:])
	case "list":
		return runUserList(args[1:])
	default:
		return fmt.Errorf("user: unknown subcommand %q", args[0])
	}
}

func runUserAdd(args []string) error {
	fs := flag.NewFlagSet("user add", flag.ExitOnError)
	configPath := fs.String("config", "", "path to config.yml (default: $STAINICH_CONFIG or /etc/stainich/config.yml)")
	secretsPath := fs.String("secrets", "", "optional path to secrets.yml")
	email := fs.String("email", "", "account email")
	name := fs.String("name", "", "display name (defaults to the email local part)")
	password := fs.String("password", "", "initial password")
	admin := fs.Bool("admin", false, "grant administrator rights")
	storageLabel := fs.String("storage-label", "", "optional storage label")
	fs.Parse(args)

	if strings.TrimSpace(*email) == "" || *password == "" {
		return errors.New("user add: --email and --password are required")
	}
	displayName := strings.TrimSpace(*name)
	if displayName == "" {
		displayName = strings.SplitN(*email, "@", 2)[0]
	}

	cfg, _, err := loadConfig(*configPath, *secretsPath)
	if err != nil {
		return err
	}
	st, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer st.Close()

	u, err := st.CreateUser(strings.TrimSpace(*email), displayName, *password, *admin, *storageLabel)
	if err != nil {
		return err
	}
	fmt.Printf("created user %s <%s> (admin=%t)\n", u.ID, u.Email, u.IsAdmin)
	return nil
}

func runUserPasswd(args []string) error {
	fs := flag.NewFlagSet("user passwd", flag.ExitOnError)
	configPath := fs.String("config", "", "path to config.yml (default: $STAINICH_CONFIG or /etc/stainich/config.yml)")
	secretsPath := fs.String("secrets", "", "optional path to secrets.yml")
	email := fs.String("email", "", "account email")
	password := fs.String("password", "", "new password")
	fs.Parse(args)

	if strings.TrimSpace(*email) == "" || *password == "" {
		return errors.New("user passwd: --email and --password are required")
	}
	cfg, _, err := loadConfig(*configPath, *secretsPath)
	if err != nil {
		return err
	}
	st, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer st.Close()

	u, err := st.GetUserByEmail(strings.TrimSpace(*email))
	if err != nil {
		return fmt.Errorf("user %s: %w", *email, err)
	}
	if err := st.UpdateUserPassword(u.ID, *password); err != nil {
		return err
	}
	fmt.Printf("password updated for %s\n", u.Email)
	return nil
}

func runUserList(args []string) error {
	fs := flag.NewFlagSet("user list", flag.ExitOnError)
	configPath := fs.String("config", "", "path to config.yml (default: $STAINICH_CONFIG or /etc/stainich/config.yml)")
	secretsPath := fs.String("secrets", "", "optional path to secrets.yml")
	fs.Parse(args)

	cfg, _, err := loadConfig(*configPath, *secretsPath)
	if err != nil {
		return err
	}
	st, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer st.Close()

	users, err := st.ListUsers()
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tEMAIL\tNAME\tADMIN\tSTORAGE")
	for _, u := range users {
		admin := "no"
		if u.IsAdmin {
			admin = "yes"
		}
		storageLabel := u.StorageLabel
		if storageLabel == "" {
			storageLabel = "-"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", u.ID, u.Email, u.Name, admin, storageLabel)
	}
	return w.Flush()
}

// ---------------- apikey ----------------

func runAPIKey(args []string) error {
	if len(args) == 0 || args[0] != "add" {
		return errors.New("usage: stainich apikey add --config ... --email ... --name ...")
	}
	fs := flag.NewFlagSet("apikey add", flag.ExitOnError)
	configPath := fs.String("config", "", "path to config.yml (default: $STAINICH_CONFIG or /etc/stainich/config.yml)")
	secretsPath := fs.String("secrets", "", "optional path to secrets.yml")
	email := fs.String("email", "", "account email")
	name := fs.String("name", "", "key name")
	perms := fs.String("permissions", "all", "comma-separated permissions (e.g. worker.jobs)")
	fs.Parse(args[1:])

	if strings.TrimSpace(*email) == "" {
		return errors.New("apikey add: --email is required")
	}
	keyName := strings.TrimSpace(*name)
	if keyName == "" {
		keyName = "CLI key"
	}

	cfg, _, err := loadConfig(*configPath, *secretsPath)
	if err != nil {
		return err
	}
	st, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer st.Close()

	u, err := st.GetUserByEmail(strings.TrimSpace(*email))
	if err != nil {
		return fmt.Errorf("user %s: %w", *email, err)
	}
	permList := []string{}
	for _, p := range strings.Split(*perms, ",") {
		if p = strings.TrimSpace(p); p != "" {
			permList = append(permList, p)
		}
	}
	if len(permList) == 0 {
		permList = []string{"all"}
	}
	secret, ak, err := st.CreateAPIKey(u.ID, keyName, permList)
	if err != nil {
		return err
	}
	fmt.Println(secret)
	fmt.Fprintf(os.Stderr, "API key %q created for %s — copy it now, it will not be shown again.\n", ak.Name, u.Email)
	return nil
}

// ---------------- backup ----------------

func runBackup(args []string) error {
	fs := flag.NewFlagSet("backup", flag.ExitOnError)
	configPath := fs.String("config", "", "path to config.yml (default: $STAINICH_CONFIG or /etc/stainich/config.yml)")
	secretsPath := fs.String("secrets", "", "optional path to secrets.yml")
	out := fs.String("out", "", "local path, WebDAV path, or empty for the configured backup path")
	fs.Parse(args)

	cfg, sec, err := loadConfig(*configPath, *secretsPath)
	if err != nil {
		return err
	}
	st, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer st.Close()

	dest := strings.TrimSpace(*out)
	if dest == "" {
		dest = cfg.BackupNASPath
		if dest == "" {
			return errors.New("backup: no --out given and backup_nas_path is empty")
		}
	}

	// The snapshot is spooled to disk and streamed from there. Holding the
	// gzipped copy in memory was what pushed a 1 GiB host to ~900 MiB RSS and
	// got the backup killed; the file also gives the upload its Content-Length.
	if isLocalPath(dest) {
		local := expandHome(dest)
		dir := filepath.Dir(local)
		if dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return fmt.Errorf("create backup dir: %w", err)
			}
		}
		tmp, err := os.CreateTemp(dir, ".stainich-backup-*.db.gz")
		if err != nil {
			return fmt.Errorf("create backup file: %w", err)
		}
		tmpName := tmp.Name()
		defer os.Remove(tmpName)
		if err := st.SnapshotGzipTo(tmp); err != nil {
			tmp.Close()
			return err
		}
		info, err := tmp.Stat()
		if err != nil {
			tmp.Close()
			return fmt.Errorf("stat backup file: %w", err)
		}
		if err := tmp.Close(); err != nil {
			return fmt.Errorf("close backup file: %w", err)
		}
		if err := os.Rename(tmpName, local); err != nil {
			return fmt.Errorf("write snapshot: %w", err)
		}
		fmt.Printf("wrote %s (%s)\n", local, humanSize(info.Size()))
		return nil
	}

	rel := strings.TrimPrefix(dest, "webdav:")
	dav, err := openDAV(cfg, sec)
	if err != nil {
		return err
	}
	defer dav.CloseIdleConnections()

	tmp, err := os.CreateTemp("", ".stainich-backup-*.db.gz")
	if err != nil {
		return fmt.Errorf("create backup file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := st.SnapshotGzipTo(tmp); err != nil {
		tmp.Close()
		return err
	}
	info, err := tmp.Stat()
	if err != nil {
		tmp.Close()
		return fmt.Errorf("stat backup file: %w", err)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		tmp.Close()
		return fmt.Errorf("rewind backup file: %w", err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = dav.PutStream(ctx, rel, tmp, info.Size(), "application/gzip")
	tmp.Close()
	if err != nil {
		return fmt.Errorf("upload backup: %w", err)
	}
	fmt.Printf("uploaded %s (%s)\n", rel, humanSize(info.Size()))
	return nil
}

func isLocalPath(p string) bool {
	return strings.HasPrefix(p, "/") || strings.HasPrefix(p, "./") ||
		strings.HasPrefix(p, "../") || strings.HasPrefix(p, "~/")
}

func expandHome(p string) string {
	if !strings.HasPrefix(p, "~/") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(home, p[2:])
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// ---------------- healthcheck ----------------

// defaultHealthcheckURL is the probe a scratch or alpine image runs when
// neither --url nor STAINICH_HEALTHCHECK_URL overrides it.
const defaultHealthcheckURL = "http://127.0.0.1:2283/health"

// runHealthcheck is the tiny stdlib probe a Docker HEALTHCHECK uses when the
// image carries neither curl nor wget: GET the URL with a 3 second timeout,
// exit 0 on HTTP 200, exit 1 with a one-line reason on anything else.
func runHealthcheck(args []string) error {
	fs := flag.NewFlagSet("healthcheck", flag.ExitOnError)
	url := fs.String("url", "", "URL to probe (default: $STAINICH_HEALTHCHECK_URL or "+defaultHealthcheckURL+")")
	fs.Parse(args)

	target := strings.TrimSpace(*url)
	if target == "" {
		target = strings.TrimSpace(os.Getenv("STAINICH_HEALTHCHECK_URL"))
	}
	if target == "" {
		target = defaultHealthcheckURL
	}

	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(target)
	if err != nil {
		return fmt.Errorf("healthcheck %s: %w", target, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck %s: got %s, want 200 OK", target, resp.Status)
	}
	return nil
}
