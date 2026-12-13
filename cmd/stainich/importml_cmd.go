package main

import (
	"bufio"
	"compress/gzip"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/andreisugu/stainich/internal/importer"
)

// import-ml loads machine-learning output that the old Immich database still
// holds but this one lost: embeddings computed by the model Immich actually
// ran, joined back to assets by checksum.
//
// It is a separate command, and a streaming one, because the export is a
// gigabyte of text and the database is 1.4 GB: the service must keep serving
// while it runs, and a batch at a time is all it takes.
func runImportML(args []string) error {
	fs := flag.NewFlagSet("import-ml", flag.ExitOnError)
	configPath := fs.String("config", "/etc/stainich/config.yml", "path to config.yml")
	secretsPath := fs.String("secrets", "", "optional path to secrets.yml")
	kind := fs.String("kind", "clip", "what the CSV holds: clip = (checksum, vector text) pairs")
	file := fs.String("file", "", "path to a CSV export (.csv/.csv.gz), or - to read stdin")
	replace := fs.Bool("replace", false, "overwrite an embedding that already exists")
	batch := fs.Int("batch", 500, "rows per transaction")
	dims := fs.Int("dims", 512, "vector dimension to accept")
	fs.Parse(args)

	if strings.TrimSpace(*kind) != "clip" {
		return fmt.Errorf("import-ml: unknown --kind %q (only clip)", *kind)
	}
	if strings.TrimSpace(*file) == "" {
		return errors.New("import-ml: --file is required (use - for stdin)")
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
			return fmt.Errorf("open export: %w", err)
		}
		defer f.Close()
		src = f
	}
	br := bufio.NewReaderSize(src, 256*1024)
	reader, err := maybeGunzip(br)
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	start := time.Now()
	summary, err := importer.ImportCLIPCSV(ctx, reader, st, importer.MLOptions{
		Replace: *replace,
		Batch:   *batch,
		Dims:    *dims,
		Progress: func(rows int) {
			log.Printf("import-ml: %d rows read, %s elapsed", rows, time.Since(start).Round(time.Second))
		},
	})
	if err != nil {
		return err
	}
	out := map[string]any{
		"kind":            "clip",
		"rows":            summary.Rows,
		"imported":        summary.Imported,
		"replaced":        summary.Replaced,
		"skippedExisting": summary.SkippedExisting,
		"skippedUnknown":  summary.SkippedUnknown,
		"bad":             summary.Bad,
		"seconds":         time.Since(start).Seconds(),
	}
	return printJSON(out)
}

// maybeGunzip passes a plain stream through and unwraps a gzipped one, so a
// 1.4 GB CSV can travel as 300 MB without the caller saying which it is.
func maybeGunzip(br *bufio.Reader) (io.Reader, error) {
	magic, err := br.Peek(2)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read export: %w", err)
	}
	if len(magic) == 2 && magic[0] == 0x1f && magic[1] == 0x8b {
		gz, err := gzip.NewReader(br)
		if err != nil {
			return nil, fmt.Errorf("gzip export: %w", err)
		}
		return gz, nil
	}
	return br, nil
}
