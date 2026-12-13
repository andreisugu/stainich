package main

import (
	"flag"
	"fmt"
	"log"
)

// clip-index rebuilds the bucketed smart-search index from the stored CLIP
// embeddings. It is a separate command rather than something the server does at
// startup: training centroids over a 200k library is minutes of CPU, and the
// service runs under a 192 MB cap on a two-core host.
//
// Run it after a batch of embeddings lands. Queries keep working meanwhile — a
// search uses whatever index exists and falls back to scanning the float32
// vectors when there is none.
func runClipIndex(args []string) error {
	fs := flag.NewFlagSet("clip-index", flag.ExitOnError)
	configPath := fs.String("config", "/etc/stainich/config.yml", "path to config.yml")
	secretsPath := fs.String("secrets", "", "optional path to secrets.yml")
	buckets := fs.Int("buckets", 0, "centroids to train (default: sized for the library)")
	quiet := fs.Bool("quiet", false, "only print the summary")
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

	progress := func(format string, a ...any) { log.Printf(format, a...) }
	if *quiet {
		progress = func(string, ...any) {}
	}
	state, err := st.BuildClipIndex(*buckets, progress)
	if err != nil {
		return err
	}
	fmt.Printf("clip index: %d vectors in %d buckets of %d dims, built %s\n",
		state.Indexed, state.Buckets, state.Dims, state.BuiltAt.Format("2006-01-02 15:04:05"))
	return nil
}
