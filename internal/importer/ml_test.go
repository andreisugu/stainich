package importer

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/store"
)

// fakeCLIPWriter answers like a store that knows one checksum ("known") and
// already holds one embedding ("existing"), so the summary arithmetic in
// ImportCLIPCSV can be checked without a database.
type fakeCLIPWriter struct {
	batches [][]string
	replace bool
}

func (f *fakeCLIPWriter) ImportCLIPBatch(rows []store.CLIPImportRow, replace bool) (store.CLIPImportResult, error) {
	f.replace = replace
	batch := make([]string, 0, len(rows))
	var out store.CLIPImportResult
	for _, row := range rows {
		batch = append(batch, row.Checksum)
		switch row.Checksum {
		case "known":
			if replace {
				out.Replaced++
			} else {
				out.Imported++
			}
		case "existing":
			out.SkippedExisting++
		default:
			out.SkippedUnknown++
		}
	}
	f.batches = append(f.batches, batch)
	return out, nil
}

func TestParseVectorText(t *testing.T) {
	vec, err := parseVectorText("[3,4]", 2)
	if err != nil {
		t.Fatalf("parse [3,4]: %v", err)
	}
	if len(vec) != 2 || vec[0] != 3 || vec[1] != 4 {
		t.Fatalf("parse [3,4] = %v", vec)
	}
	if vec, err := parseVectorText(" [1, -0.5] ", 2); err != nil || vec[1] != -0.5 {
		t.Fatalf("parse with padding = %v, %v", vec, err)
	}
	// pgvector prints small components in exponent form.
	if vec, err := parseVectorText("[1.5e-05,2]", 2); err != nil || vec[0] != 1.5e-05 {
		t.Fatalf("parse exponent = %v, %v", vec, err)
	}
	for _, bad := range []string{
		"", "[]", "1,0", "[1,0", "[1]", "[1,2,3]", "[1,]", "[NaN,0]", "[+Inf,0]", "[a,0]", "[1,0]x",
	} {
		if _, err := parseVectorText(bad, 2); err == nil {
			t.Fatalf("parse %q: want error", bad)
		}
	}
}

func TestImportCLIPCSVCountsEveryRow(t *testing.T) {
	csv := strings.Join([]string{
		`known,"[1,0]"`,
		`existing,"[0,1]"`,
		`unknown,"[0.5,0.5]"`,
		`,""`,                  // NULL embedding
		`short,"[1]"`,          // wrong dimension
		`garbage,"notavector"`, // not a vector at all
		`nan,"[NaN,0]"`,        // parses as a float, must not be stored
		`zero,"[0,0]"`,         // no direction: useless for a cosine ranking
		`known2,"[0.6,0.8]"`,
	}, "\n")

	w := &fakeCLIPWriter{}
	sum, err := ImportCLIPCSV(context.Background(), strings.NewReader(csv), w,
		MLOptions{Batch: 2, Dims: 2})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	want := MLSummary{Rows: 9, Imported: 1, SkippedExisting: 1, SkippedUnknown: 2, Bad: 5}
	if sum != want {
		t.Fatalf("summary = %+v, want %+v", sum, want)
	}
	// Three storable rows in batches of two: two transactions.
	if len(w.batches) != 2 {
		t.Fatalf("batches = %v, want 2", w.batches)
	}
	if got := strings.Join(w.batches[0], ","); got != "known,existing" {
		t.Fatalf("first batch = %q", got)
	}
	if w.replace {
		// Replace must default to off: the importer is a no-op for rows that exist.
		t.Fatalf("replace was passed on without Replace")
	}
}

func TestImportCLIPCSVReplacePassesThrough(t *testing.T) {
	w := &fakeCLIPWriter{}
	sum, err := ImportCLIPCSV(context.Background(), strings.NewReader(`known,"[1,0]"`), w,
		MLOptions{Batch: 10, Dims: 2, Replace: true})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if sum.Replaced != 1 || sum.Imported != 0 {
		t.Fatalf("summary with --replace = %+v", sum)
	}
	if !w.replace {
		t.Fatalf("Replace was not passed to the batch writer")
	}
}

func TestImportCLIPCSVRejectsWrongDim(t *testing.T) {
	w := &fakeCLIPWriter{}
	if _, err := ImportCLIPCSV(context.Background(), strings.NewReader(`known,"[1,0]"`), w,
		MLOptions{Batch: 10, Dims: 0}); err == nil {
		t.Fatalf("Dims 0: want error")
	}
}

// busyCLIPWriter fails the first attempts with the store's busy sentinel, the
// way a live service holding SQLite's writer lock does.
type busyCLIPWriter struct {
	fails  int
	calls  int
	fake   fakeCLIPWriter
	stored bool
}

func (b *busyCLIPWriter) ImportCLIPBatch(rows []store.CLIPImportRow, replace bool) (store.CLIPImportResult, error) {
	b.calls++
	if b.calls <= b.fails {
		return store.CLIPImportResult{}, fmt.Errorf("store: import clip row: %w: database is locked (5)", store.ErrBusy)
	}
	b.stored = true
	return b.fake.ImportCLIPBatch(rows, replace)
}

func TestImportCLIPCSVRetriesBusyWriter(t *testing.T) {
	w := &busyCLIPWriter{fails: 2}
	sum, err := ImportCLIPCSV(context.Background(), strings.NewReader(`known,"[1,0]"`), w,
		MLOptions{Batch: 10, Dims: 2, BusyDelay: time.Millisecond})
	if err != nil {
		t.Fatalf("import: %v", err)
	}
	if w.calls != 3 || !w.stored || sum.Imported != 1 {
		t.Fatalf("calls = %d, stored = %t, summary = %+v", w.calls, w.stored, sum)
	}
}

func TestImportCLIPCSVDoesNotRetryOtherErrors(t *testing.T) {
	w := &errCLIPWriter{err: errors.New("disk on fire")}
	if _, err := ImportCLIPCSV(context.Background(), strings.NewReader(`known,"[1,0]"`), w,
		MLOptions{Batch: 10, Dims: 2, BusyDelay: time.Millisecond}); err == nil {
		t.Fatalf("want the write error back")
	}
	if w.calls != 1 {
		t.Fatalf("retried a non-busy error %d times", w.calls)
	}
}

type errCLIPWriter struct {
	err   error
	calls int
}

func (e *errCLIPWriter) ImportCLIPBatch([]store.CLIPImportRow, bool) (store.CLIPImportResult, error) {
	e.calls++
	return store.CLIPImportResult{}, e.err
}
