package scanner

import (
	"context"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// poolStore is a concurrency-safe Store for the worker-pool tests.
type poolStore struct {
	mu      sync.Mutex
	users   []store.User
	assets  []*store.Asset
	paths   map[string]int
	upserts int
}

func newPoolStore() *poolStore {
	return &poolStore{users: testUsers(), paths: map[string]int{}}
}

func (p *poolStore) ListUsers() ([]store.User, error) { return p.users, nil }

func (p *poolStore) PathSizesInDir(string) (map[string]int64, error) {
	return map[string]int64{}, nil
}

func (p *poolStore) GetPathMeta(string) (store.PathMeta, error) {
	return store.PathMeta{}, store.ErrNotFound
}

func (p *poolStore) UpsertAsset(a *store.Asset) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.assets = append(p.assets, a)
	p.paths[a.OriginalPath]++
	p.upserts++
	return nil
}

func (p *poolStore) UpdateEncodedVideoPath(string, string) error { return nil }

func (p *poolStore) snapshot() (paths map[string]int, upserts int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]int, len(p.paths))
	for k, v := range p.paths {
		out[k] = v
	}
	return out, p.upserts
}

// poolDAV is a configurable fake: failing directories, read latency, and live
// in-flight counters so the pool bound can be asserted instead of assumed.
type poolDAV struct {
	dirs     map[string][]storage.Entry
	files    map[string][]byte
	failList map[string]int

	delay time.Duration

	inFlight        atomic.Int64
	maxInFlight     atomic.Int64
	listInFlight    atomic.Int64
	maxListInFlight atomic.Int64

	blockUntilCtx   bool
	readStarted     chan struct{}
	readStartedOnce sync.Once
}

func newPoolDAV() *poolDAV {
	return &poolDAV{
		dirs:     map[string][]storage.Entry{},
		files:    map[string][]byte{},
		failList: map[string]int{},
	}
}

func (m *poolDAV) enter() func() {
	cur := m.inFlight.Add(1)
	for {
		prev := m.maxInFlight.Load()
		if cur <= prev || m.maxInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	return func() { m.inFlight.Add(-1) }
}

func (m *poolDAV) ListDir(ctx context.Context, relDir string) ([]storage.Entry, error) {
	cur := m.listInFlight.Add(1)
	for {
		prev := m.maxListInFlight.Load()
		if cur <= prev || m.maxListInFlight.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer m.listInFlight.Add(-1)

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if remaining := m.failList[relDir]; remaining > 0 {
		m.failList[relDir] = remaining - 1
		return nil, fmt.Errorf("%w: pool webdav: %q unavailable", storage.ErrNotFound, relDir)
	}
	entries, ok := m.dirs[relDir]
	if !ok {
		return nil, fmt.Errorf("%w: pool webdav: no such directory %q", storage.ErrNotFound, relDir)
	}
	return entries, nil
}

func (m *poolDAV) ListDirFunc(ctx context.Context, relDir string, fn func(storage.Entry) error) error {
	entries, err := m.ListDir(ctx, relDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := fn(entry); err != nil {
			return err
		}
	}
	return nil
}

func (m *poolDAV) ReadRange(ctx context.Context, relPath string, offset, length int64) ([]byte, int64, error) {
	leave := m.enter()
	defer leave()

	if m.readStarted != nil {
		m.readStartedOnce.Do(func() { close(m.readStarted) })
	}
	if m.blockUntilCtx {
		<-ctx.Done()
		return nil, 0, ctx.Err()
	}
	if m.delay > 0 {
		select {
		case <-time.After(m.delay):
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
	}
	data, ok := m.files[relPath]
	if !ok {
		return nil, 0, fmt.Errorf("pool webdav: no such file %q", relPath)
	}
	if offset >= int64(len(data)) {
		return nil, int64(len(data)), nil
	}
	end := offset + length
	if end > int64(len(data)) {
		end = int64(len(data))
	}
	return data[offset:end], int64(len(data)), nil
}

func poolConfig(prefix string, workers int) *config.Config {
	return &config.Config{
		UploadPrefix:  prefix,
		EncodedPrefix: "",
		ScanWorkers:   workers,
		Libraries:     []config.LibraryConfig{{Name: "nsfw", Prefix: prefix, IsExternal: true}},
	}
}

// TestScanContinuesAfterDirectoryError pins defect 2 at the scanner level: one
// unreadable directory is recorded, but its siblings and the rest of the
// library are still indexed.
func TestScanContinuesAfterDirectoryError(t *testing.T) {
	root := "external"
	bad := root + "/broken"
	good := root + "/good"
	goodFile := good + "/b.jpg"
	dav := newPoolDAV()
	dav.dirs[root] = []storage.Entry{{Name: "broken", IsDir: true}, {Name: "good", IsDir: true}}
	dav.dirs[bad] = []storage.Entry{{Name: "a.jpg", Size: 10}}
	dav.dirs[good] = []storage.Entry{{Name: "b.jpg", Size: int64(len(tinyJPEG(t)))}}
	dav.files[goodFile] = tinyJPEG(t)
	// Fail the whole retry budget of the storage layer, i.e. a persistent 404.
	dav.failList[bad] = 99

	st := newPoolStore()
	s := New(st, dav, poolConfig(root, 4))

	err := s.ScanSync(context.Background(), false)
	if err == nil {
		t.Fatal("ScanSync = nil, want the failed directory reported")
	}
	if !strings.Contains(err.Error(), "broken") {
		t.Fatalf("ScanSync error = %v, want it to name the failed directory", err)
	}

	paths, upserts := st.snapshot()
	if upserts != 1 || paths[goodFile] != 1 {
		t.Fatalf("indexed = %v (upserts %d), want exactly %q", paths, upserts, goodFile)
	}
	status := s.Status()
	if status.Errors < 1 {
		t.Fatalf("status.Errors = %d, want >= 1", status.Errors)
	}
	if !strings.Contains(status.LastError, "broken") {
		t.Fatalf("status.LastError = %q, want the failed directory", status.LastError)
	}
}

// TestScanFileReadFailureDoesNotAbort pins the per-file half of defect 2: a
// single unreadable asset is counted and skipped, never fatal.
func TestScanFileReadFailureDoesNotAbort(t *testing.T) {
	root := "external"
	dav := newPoolDAV()
	dav.dirs[root] = []storage.Entry{{Name: "a.jpg", Size: 4}, {Name: "b.jpg", Size: int64(len(tinyJPEG(t)))}}
	dav.files[root+"/b.jpg"] = tinyJPEG(t)

	st := newPoolStore()
	s := New(st, dav, poolConfig(root, 2))

	if err := s.ScanSync(context.Background(), false); err != nil {
		t.Fatalf("ScanSync: %v", err)
	}
	paths, upserts := st.snapshot()
	if upserts != 1 || paths[root+"/b.jpg"] != 1 {
		t.Fatalf("indexed = %v (upserts %d), want only b.jpg", paths, upserts)
	}
	if status := s.Status(); status.Errors != 1 {
		t.Fatalf("status.Errors = %d, want 1", status.Errors)
	}
}

// TestScanWorkerPoolIsBounded proves concurrency is used and capped: the pool
// never exceeds its worker count, and every asset lands exactly once.
func TestScanWorkerPoolIsBounded(t *testing.T) {
	const (
		workers = 4
		files   = 24
	)
	root := "external"
	jpeg := tinyJPEG(t)
	dav := newPoolDAV()
	dav.delay = 6 * time.Millisecond
	entries := make([]storage.Entry, 0, files)
	want := map[string]bool{}
	for i := 0; i < files; i++ {
		name := fmt.Sprintf("p%02d.jpg", i)
		entries = append(entries, storage.Entry{Name: name, Size: int64(len(jpeg))})
		dav.files[root+"/"+name] = jpeg
		want[root+"/"+name] = true
	}
	dav.dirs[root] = entries

	st := newPoolStore()
	s := New(st, dav, poolConfig(root, workers))

	if err := s.ScanSync(context.Background(), false); err != nil {
		t.Fatalf("ScanSync: %v", err)
	}

	if peak := dav.maxInFlight.Load(); peak > workers {
		t.Fatalf("peak in-flight reads = %d, want <= %d workers", peak, workers)
	} else if peak < 2 {
		t.Fatalf("peak in-flight reads = %d, want > 1 (pool never parallelised)", peak)
	}
	if peak := dav.maxListInFlight.Load(); peak > 1 {
		t.Fatalf("peak concurrent PROPFINDs = %d, want 1 (directory walk stays serial)", peak)
	}

	paths, upserts := st.snapshot()
	if upserts != files {
		t.Fatalf("upserts = %d, want %d", upserts, files)
	}
	if len(paths) != files {
		t.Fatalf("distinct paths = %d, want %d: %v", len(paths), files, sortedKeys(paths))
	}
	for relPath, count := range paths {
		if !want[relPath] {
			t.Fatalf("unexpected asset %q", relPath)
		}
		if count != 1 {
			t.Fatalf("asset %q upserted %d times, want 1", relPath, count)
		}
	}
	if status := s.Status(); status.AddedAssets != files || status.Errors != 0 {
		t.Fatalf("status = %+v, want %d added and no errors", status, files)
	}
}

func TestScanWorkersOneIsStrictlySequential(t *testing.T) {
	const files = 8
	root := "external"
	jpeg := tinyJPEG(t)
	dav := newPoolDAV()
	dav.delay = time.Millisecond
	entries := make([]storage.Entry, 0, files)
	for i := 0; i < files; i++ {
		name := fmt.Sprintf("s%02d.jpg", i)
		entries = append(entries, storage.Entry{Name: name, Size: int64(len(jpeg))})
		dav.files[root+"/"+name] = jpeg
	}
	dav.dirs[root] = entries

	st := newPoolStore()
	s := New(st, dav, poolConfig(root, 1))
	if err := s.ScanSync(context.Background(), false); err != nil {
		t.Fatalf("ScanSync: %v", err)
	}
	if peak := dav.maxInFlight.Load(); peak != 1 {
		t.Fatalf("peak in-flight reads = %d, want 1 with scan_workers: 1", peak)
	}
	if _, upserts := st.snapshot(); upserts != files {
		t.Fatalf("upserts = %d, want %d", upserts, files)
	}
}

// TestScanCancelStopsWorkers proves clean shutdown: cancelling the context
// returns promptly and leaves no pool goroutines behind.
func TestScanCancelStopsWorkers(t *testing.T) {
	runtime.GC()
	before := runtime.NumGoroutine()

	root := "external"
	dav := newPoolDAV()
	dav.blockUntilCtx = true
	dav.readStarted = make(chan struct{})
	entries := make([]storage.Entry, 0, 16)
	for i := 0; i < 16; i++ {
		entries = append(entries, storage.Entry{Name: fmt.Sprintf("c%02d.jpg", i), Size: 8})
	}
	dav.dirs[root] = entries

	st := newPoolStore()
	s := New(st, dav, poolConfig(root, 4))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.ScanSync(ctx, false) }()

	select {
	case <-dav.readStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("scan never started a file read")
	}
	cancel()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("ScanSync = nil after cancellation")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ScanSync did not return after cancellation")
	}

	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > before+2 {
		if time.Now().After(deadline) {
			t.Fatalf("goroutines = %d, want <= %d after shutdown", runtime.NumGoroutine(), before+2)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func sortedKeys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
