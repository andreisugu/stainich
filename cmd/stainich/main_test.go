package main

// Shutdown behaviour under a connected client, the healthcheck exit-code
// contract, and the config-path resolution every command shares.

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestShutdownCancelsInFlightRequests pins the BaseContext wiring. On the
// deployment host stainich logged "graceful shutdown: context deadline
// exceeded" whenever a client sat on an open Socket.IO long-poll or sync
// stream: the handler waited on a request context nothing ever cancelled, so
// Shutdown burned its whole 20s deadline. With BaseContext the process context
// cancels in-flight requests and Shutdown returns as soon as the handlers do.
func TestShutdownCancelsInFlightRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	started := make(chan struct{})
	released := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/socket.io/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=UTF-8")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		close(started)
		<-r.Context().Done() // the long-poll waits here instead of answering
		close(released)
	})

	srv := newHTTPServer(ctx, "127.0.0.1:0", mux)
	listener, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- srv.Serve(listener) }()

	resp, err := http.Get("http://" + listener.Addr().String() + "/api/socket.io/?EIO=4&transport=polling")
	if err != nil {
		t.Fatalf("GET socket.io: %v", err)
	}
	defer resp.Body.Close()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("handler never started")
	}

	cancel() // the signal handler cancel, which is what SIGTERM does
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		t.Fatalf("Shutdown while a long-poll is still connected: %v", err)
	}
	select {
	case <-released:
	case <-time.After(time.Second):
		t.Fatal("handler still running after Shutdown; the request context was not cancelled")
	}
	select {
	case err := <-served:
		if err != nil && err != http.ErrServerClosed {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve never returned after Shutdown")
	}
}

// TestHealthcheckExitCodes pins the Docker HEALTHCHECK contract: exit 0 only
// on HTTP 200, exit 1 on any other status or on an unreachable target, with
// --url and STAINICH_HEALTHCHECK_URL both able to point the probe elsewhere.
func TestHealthcheckExitCodes(t *testing.T) {
	healthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer healthy.Close()
	unhealthy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer unhealthy.Close()

	t.Run("200 exits 0", func(t *testing.T) {
		if code := run([]string{"healthcheck", "--url", healthy.URL}); code != 0 {
			t.Fatalf("run(healthcheck --url 200) = %d, want 0", code)
		}
	})
	t.Run("503 exits 1", func(t *testing.T) {
		if code := run([]string{"healthcheck", "--url", unhealthy.URL}); code != 1 {
			t.Fatalf("run(healthcheck --url 503) = %d, want 1", code)
		}
	})
	t.Run("unreachable exits 1", func(t *testing.T) {
		// A listener closed before the probe refuses the connection at once,
		// which is the fast unreachable case a stopped container produces.
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen: %v", err)
		}
		addr := l.Addr().String()
		l.Close()
		if code := run([]string{"healthcheck", "--url", "http://" + addr + "/health"}); code != 1 {
			t.Fatalf("run(healthcheck --url unreachable) = %d, want 1", code)
		}
	})
	t.Run("STAINICH_HEALTHCHECK_URL overrides the default", func(t *testing.T) {
		t.Setenv("STAINICH_HEALTHCHECK_URL", healthy.URL)
		if code := run([]string{"healthcheck"}); code != 0 {
			t.Fatalf("run(healthcheck) with env URL = %d, want 0", code)
		}
	})
	t.Run("--url wins over STAINICH_HEALTHCHECK_URL", func(t *testing.T) {
		t.Setenv("STAINICH_HEALTHCHECK_URL", unhealthy.URL)
		if code := run([]string{"healthcheck", "--url", healthy.URL}); code != 0 {
			t.Fatalf("run(healthcheck --url) with env set = %d, want 0", code)
		}
	})
}

// TestResolveConfigPath pins the config-path precedence: an explicit --config
// wins, then STAINICH_CONFIG, then the well-known default path, and only the
// default path counts as not explicit (an explicit missing path must fail
// rather than boot env-only).
func TestResolveConfigPath(t *testing.T) {
	t.Setenv("STAINICH_CONFIG", "/env/config.yml")

	path, explicit := resolveConfigPath("/flag/config.yml")
	if path != "/flag/config.yml" || !explicit {
		t.Errorf("resolveConfigPath(flag) = %q, %t; want /flag/config.yml, true", path, explicit)
	}
	path, explicit = resolveConfigPath("")
	if path != "/env/config.yml" || !explicit {
		t.Errorf("resolveConfigPath(empty) = %q, %t; want the STAINICH_CONFIG path, true", path, explicit)
	}
	t.Setenv("STAINICH_CONFIG", "")
	path, explicit = resolveConfigPath("")
	if path != defaultConfigPath || explicit {
		t.Errorf("resolveConfigPath(neither) = %q, %t; want %q, false", path, explicit, defaultConfigPath)
	}
}

// TestLoadConfigEnvOnlyBoot is the zero-config container boot through the same
// entry point every command uses: no --config, no STAINICH_CONFIG, no file at
// the default path, and the environment names the storage backend.
func TestLoadConfigEnvOnlyBoot(t *testing.T) {
	if _, err := os.Stat(defaultConfigPath); err == nil {
		t.Skipf("%s exists on this machine, so the missing-default-path branch cannot be exercised", defaultConfigPath)
	}
	storage := t.TempDir()
	t.Setenv("STAINICH_CONFIG", "")
	t.Setenv("STAINICH_WEBDAV_BASE_URL", "")
	t.Setenv("STAINICH_STORAGE_PATH", storage)
	t.Setenv("STAINICH_DATA_DIR", t.TempDir())

	cfg, sec, err := loadConfig("", "")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.StoragePath != storage {
		t.Errorf("StoragePath = %q, want %q", cfg.StoragePath, storage)
	}
	if cfg.PublicURL != "http://127.0.0.1:2283" {
		t.Errorf("PublicURL = %q, want the listen-address fallback", cfg.PublicURL)
	}
	if sec == nil {
		t.Fatal("loadConfig returned a nil secrets overlay")
	}
}

// TestLoadConfigExplicitMissingPathFails: an explicitly passed --config path
// that does not exist still fails with the file error, even when the
// environment could have booted env-only.
func TestLoadConfigExplicitMissingPathFails(t *testing.T) {
	t.Setenv("STAINICH_STORAGE_PATH", t.TempDir())
	missing := filepath.Join(t.TempDir(), "no-such-config.yml")
	if _, _, err := loadConfig(missing, ""); err == nil {
		t.Fatal("loadConfig accepted an explicitly passed missing config path")
	} else if !strings.Contains(err.Error(), missing) {
		t.Fatalf("error %q does not name the missing path", err)
	}
}

// TestLoadConfigEnvWinsOverYAML pins the precedence through loadConfig: the
// file loads, STAINICH_CONFIG names it when --config is omitted, and the
// environment overlays what the file says.
func TestLoadConfigEnvWinsOverYAML(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yml")
	body := "storage_path: \"" + dir + "\"\nlisten_addr: \"127.0.0.1:9999\"\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("STAINICH_CONFIG", cfgPath)
	t.Setenv("STAINICH_LISTEN_ADDR", "0.0.0.0:2283")
	t.Setenv("STAINICH_METRICS_ENABLED", "true")

	cfg, _, err := loadConfig("", "")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if cfg.ListenAddr != "0.0.0.0:2283" {
		t.Errorf("ListenAddr = %q, want the env value to win over YAML", cfg.ListenAddr)
	}
	if !cfg.MetricsEnabled {
		t.Error("MetricsEnabled = false, want true from the environment")
	}
	if cfg.StoragePath != dir {
		t.Errorf("StoragePath = %q, want the YAML value %q kept", cfg.StoragePath, dir)
	}
}
