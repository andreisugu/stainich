package importer

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

// Importing machine-learning output that only the old Immich database still
// holds.
//
// Immich stored one 512-dimensional CLIP vector per asset in smart_search. What
// comes out of it is a CSV of (checksum, pgvector text) pairs, exported with
//
//	COPY (SELECT encode(a.checksum, 'base64'), s.embedding::text
//	      FROM asset a JOIN smart_search s ON s."assetId" = a.id)
//	TO STDOUT WITH (FORMAT csv)
//
// Two things matter and are easy to get wrong:
//
// The rows carry checksums, not asset ids. The identifier for a photo in the
// old database is its base64 SHA-1, so the importer resolves the checksum
// against live assets and drops anything this database does not have — an
// embedding for a photo that was deleted on the way over is worthless.
//
// The file is large: 220k rows of 512 floats is about 1.4 GB of text. So the
// whole path streams — one record at a time out of encoding/csv with
// ReuseRecord, one batch of parsed vectors at a time into the store, and one
// transaction per batch. Peak memory is the batch, roughly 1 MB, plus the
// reader's 256 KB buffer; nothing ever holds the table.

const (
	// mlDefaultBatch bounds one transaction. Five hundred 512-dim vectors are
	// about a megabyte live, and a commit that small does not hold SQLite's
	// single writer lock long enough to stall the API or a worker finishing a
	// job. Larger batches import faster and block longer.
	mlDefaultBatch = 500
	mlMaxBatch     = 5000
	// mlProgressEvery is how many rows go by between progress callbacks: a
	// 220k-row import takes minutes, and a silent process is indistinguishable
	// from a hung one.
	mlProgressEvery = 20000
	// mlMaxDims bounds the vector the parser will accept, so a corrupt row
	// cannot ask for an arbitrary allocation.
	mlMaxDims = 4096
	// mlBusyRetries and mlBusyCeiling bound how long a batch waits for SQLite's
	// single writer lock. The import runs beside the live service, which claims
	// and completes jobs continuously; a batch that loses the lock is retried
	// with a doubling delay for about half a minute before the run gives up.
	// Without this a 441-batch run dies at the first busy second.
	mlBusyRetries = 10
	mlBusyCeiling = 5 * time.Second
)

// CLIPWriter is the store surface the CSV importer needs. *store.Store
// implements it; a test can supply a fake.
type CLIPWriter interface {
	ImportCLIPBatch(rows []store.CLIPImportRow, replace bool) (store.CLIPImportResult, error)
}

// MLOptions bounds one import.
type MLOptions struct {
	// Replace overwrites an embedding that already exists. Without it the
	// importer is a no-op for rows this database already has.
	Replace bool
	// Batch is the number of rows per transaction.
	Batch int
	// Dims is the vector dimension to accept; the model that wrote the file
	// decides it, and a row of another size is counted as bad.
	Dims int
	// Progress, when set, is called every few thousand rows with the number of
	// rows read so far.
	Progress func(rows int)
	// BusyDelay is the first delay between retries of a batch that lost the
	// writer lock; it doubles up to five seconds. Zero means 250 ms, and a test
	// passes something short.
	BusyDelay time.Duration
}

// MLSummary is a run's arithmetic. Every row read lands in exactly one
// counter, so the totals always reconcile.
type MLSummary struct {
	Rows            int // rows read from the file
	Imported        int // stored as a new embedding
	Replaced        int // existing embedding overwritten (Replace only)
	SkippedExisting int // embedding already present, left alone
	SkippedUnknown  int // no live asset with that checksum
	Bad             int // unparseable row: wrong shape, wrong size, or not finite
}

// ImportCLIPCSV reads (checksum, vector-as-text) pairs and writes them into
// asset_embeddings, one transaction per batch.
//
// A bad row is counted and the run continues: an export of a 220k-row table
// that has one broken vector in it must still import the other 219,999. Only an
// unreadable stream, a cancelled context, or a failing write stops the run.
func ImportCLIPCSV(ctx context.Context, r io.Reader, w CLIPWriter, opts MLOptions) (MLSummary, error) {
	var sum MLSummary
	if w == nil {
		return sum, errors.New("import clip: no writer")
	}
	if opts.Dims <= 0 || opts.Dims > mlMaxDims {
		return sum, fmt.Errorf("import clip: dimension %d is out of range 1-%d", opts.Dims, mlMaxDims)
	}
	batch := opts.Batch
	if batch <= 0 {
		batch = mlDefaultBatch
	}
	if batch > mlMaxBatch {
		batch = mlMaxBatch
	}

	cr := csv.NewReader(r)
	// A record is (checksum, vector) and nothing else; rows with another shape
	// are counted rather than aborting the file.
	cr.FieldsPerRecord = -1
	// LazyQuotes keeps a single stray quote in one field from ending the run.
	cr.LazyQuotes = true
	// ReuseRecord hands back the same two-element slice every time. The strings
	// in it are fresh allocations the reader makes per field, so keeping them is
	// safe, and this is what stops 220k rows allocating 220k slices.
	cr.ReuseRecord = true

	if opts.BusyDelay <= 0 {
		opts.BusyDelay = 250 * time.Millisecond
	}
	pending := make([]store.CLIPImportRow, 0, batch)
	flush := func() error {
		if len(pending) == 0 {
			return nil
		}
		res, err := importBatchWithRetry(w, pending, opts)
		if err != nil {
			return err
		}
		sum.Imported += res.Imported
		sum.Replaced += res.Replaced
		sum.SkippedExisting += res.SkippedExisting
		sum.SkippedUnknown += res.SkippedUnknown
		pending = pending[:0]
		return nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return sum, err
		}
		record, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return sum, fmt.Errorf("import clip: read row %d: %w", sum.Rows+1, err)
		}
		sum.Rows++
		if len(record) != 2 {
			sum.Bad++
			continue
		}
		vec, err := parseVectorText(record[1], opts.Dims)
		if err != nil {
			sum.Bad++
			continue
		}
		pending = append(pending, store.CLIPImportRow{Checksum: record[0], Vector: vec})
		if len(pending) >= batch {
			if err := flush(); err != nil {
				return sum, err
			}
		}
		if opts.Progress != nil && sum.Rows%mlProgressEvery == 0 {
			opts.Progress(sum.Rows)
		}
	}
	if err := flush(); err != nil {
		return sum, err
	}
	return sum, nil
}

// importBatchWithRetry hands one batch to the store, waiting out the live
// service's writes. Only a lost writer lock is retried: a real failure comes
// back immediately, because retrying it would hide a bug behind a delay.
func importBatchWithRetry(w CLIPWriter, rows []store.CLIPImportRow, opts MLOptions) (store.CLIPImportResult, error) {
	delay := opts.BusyDelay
	for attempt := 0; ; attempt++ {
		res, err := w.ImportCLIPBatch(rows, opts.Replace)
		if err == nil || !errors.Is(err, store.ErrBusy) || attempt >= mlBusyRetries {
			return res, err
		}
		time.Sleep(delay)
		if delay *= 2; delay > mlBusyCeiling {
			delay = mlBusyCeiling
		}
	}
}

// parseVectorText reads pgvector's text form — "[0.0054886783,0.02092595,...]"
// — into the float32 vector asset_embeddings stores.
//
// It is strict on purpose. A row of the wrong dimension would still be written
// by the store and silently skipped by every ranking pass, and a NaN component
// would poison the index quantiser; both are counted as bad and left out.
func parseVectorText(s string, dims int) ([]float32, error) {
	s = strings.TrimSpace(s)
	if len(s) < 3 || s[0] != '[' || s[len(s)-1] != ']' {
		return nil, errors.New("not a pgvector literal")
	}
	parts := strings.Split(s[1:len(s)-1], ",")
	if len(parts) != dims {
		return nil, fmt.Errorf("has %d dimensions, want %d", len(parts), dims)
	}
	vec := make([]float32, dims)
	var norm float64
	for i, part := range parts {
		f, err := strconv.ParseFloat(strings.TrimSpace(part), 32)
		if err != nil {
			return nil, fmt.Errorf("component %d: %w", i, err)
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("component %d is not finite", i)
		}
		vec[i] = float32(f)
		norm += f * f
	}
	if norm <= 0 || math.IsInf(norm, 0) {
		return nil, errors.New("has no direction")
	}
	return vec, nil
}
