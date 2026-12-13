package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/restore"
)

// The restore commands exist because a database swap cannot happen inside the
// running service: SQLite holds its file open and the process cannot replace
// itself. `apply-staged-restore` is what the unit calls before ExecStart, and
// `restore` is the same steps for an operator with the service stopped.

func runMigrate(args []string) error {
	fs := flag.NewFlagSet("migrate", flag.ExitOnError)
	configPath := fs.String("config", "/etc/stainich/config.yml", "path to config.yml")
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
	users, err := st.CountUsers()
	if err != nil {
		return err
	}
	fmt.Printf("migrated %s (users=%d)\n", cfg.DBPath(), users)
	return nil
}

func runRestore(args []string) error {
	fs := flag.NewFlagSet("restore", flag.ExitOnError)
	configPath := fs.String("config", "/etc/stainich/config.yml", "path to config.yml")
	dataDir := fs.String("data-dir", "", "override the data directory from config")
	file := fs.String("file", "", "backup to restore (default: the newest in <data_dir>/backups)")
	verify := fs.Bool("verify", false, "also run PRAGMA integrity_check (slow: minutes on a large database)")
	fs.Parse(args)

	dir, err := resolveDataDir(*dataDir, *configPath)
	if err != nil {
		return err
	}
	src := strings.TrimSpace(*file)
	if src == "" {
		src, err = restore.NewestBackup(filepath.Join(dir, "backups"))
		if err != nil {
			return fmt.Errorf("restore: %w", err)
		}
	}
	// Say nothing until the backup is known to exist: an advisory line followed
	// by "no such file" reads like the restore started.
	if _, err := os.Stat(src); err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	fmt.Printf("stainich restore: replacing the database in %s with %s\n", dir, src)
	fmt.Println("stainich restore: the service must be stopped; the current database is kept as restore-backup-<time>.db")
	return restore.ApplyFile(dir, src, time.Now().UTC(), printfLog, restore.Options{FullCheck: *verify})
}

func runApplyStagedRestore(args []string) error {
	fs := flag.NewFlagSet("apply-staged-restore", flag.ExitOnError)
	configPath := fs.String("config", "/etc/stainich/config.yml", "path to config.yml")
	dataDir := fs.String("data-dir", "", "override the data directory from config")
	verify := fs.Bool("verify", false, "also run PRAGMA integrity_check (slow: minutes on a large database)")
	fs.Parse(args)

	dir, err := resolveDataDir(*dataDir, *configPath)
	if err != nil {
		return err
	}
	applied, err := restore.ApplyStaged(dir, time.Now().UTC(), printfLog, restore.Options{FullCheck: *verify})
	if err != nil {
		// Non-zero exit stops the unit from starting on a half-applied database,
		// which is the whole point of running this before ExecStart.
		return err
	}
	if applied {
		fmt.Println("stainich: applied the staged restore")
	}
	return nil
}

// resolveDataDir prefers the explicit flag so the unit can run this before the
// service starts, even if the config file itself is what broke.
func resolveDataDir(flagValue, configPath string) (string, error) {
	if dir := strings.TrimSpace(flagValue); dir != "" {
		return dir, nil
	}
	if strings.TrimSpace(configPath) == "" {
		return "", errors.New("restore: pass --data-dir or --config")
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return "", errors.New("restore: config has no data_dir; pass --data-dir")
	}
	return cfg.DataDir, nil
}

func printfLog(format string, args ...any) {
	fmt.Printf(format+"\n", args...)
}
