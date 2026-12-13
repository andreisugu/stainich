// Package scanner keeps the Stainich catalogue in sync with the configured
// WebDAV libraries. It depends on narrow interfaces instead of concrete clients
// so it can run against *store.Store / *storage.Client in production and
// against tiny mocks in tests.
package scanner

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"mime"
	"path"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/geodata"
	"github.com/andreisugu/stainich/internal/media"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// Store is the subset of *store.Store required by the scanner.
type Store interface {
	ListUsers() ([]store.User, error)
	PathSizesInDir(dir string) (map[string]int64, error)
	GetPathMeta(origPath string) (store.PathMeta, error)
	UpsertAsset(a *store.Asset) error
	UpdateEncodedVideoPath(assetID, encPath string) error
}

// WebDAV is the subset of *storage.Client required by the scanner.
type WebDAV interface {
	ListDirFunc(ctx context.Context, relDir string, fn func(storage.Entry) error) error
	ReadRange(ctx context.Context, relPath string, offset, length int64) ([]byte, int64, error)
}

// Status is a JSON-friendly snapshot of the most recent scan. LastStart and
// LastFinish are pointers so a server that has never scanned omits them: a
// zero time.Time serializes as "0001-01-01T00:00:00Z" however it is tagged,
// and the admin page rendered that as "Jan 1, 1".
type Status struct {
	Running          bool       `json:"running"`
	LastStart        *time.Time `json:"lastStart,omitempty"`
	LastFinish       *time.Time `json:"lastFinish,omitempty"`
	ScannedFiles     int        `json:"scannedFiles"`
	AddedAssets      int        `json:"addedAssets"`
	SkippedUnchanged int        `json:"skippedUnchanged"`
	EncodedMapped    int        `json:"encodedMapped"`
	Errors           int        `json:"errors"`
	LastError        string     `json:"lastError,omitempty"`
}

// ErrAlreadyRunning is returned when a synchronous scan is requested while
// another scan (sync or async) is still in flight.
var ErrAlreadyRunning = errors.New("scanner: scan already running")

const headProbeBytes = 65536

var encodedUUIDRe = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)

// Scanner walks the configured libraries and incrementally indexes media.
type Scanner struct {
	st      Store
	dav     WebDAV
	cfg     *config.Config
	workers int
	// geo is the optional reverse geocoder that names a geotagged file on save.
	// It is read under mu because SetGeocoder runs from the CLI or a reload
	// while a periodic scan may already be walking.
	geo Geocoder

	running atomic.Bool

	mu         sync.Mutex
	lastStart  time.Time
	lastFinish time.Time
	lastError  string

	scanned  atomic.Int64
	added    atomic.Int64
	skipped  atomic.Int64
	encoded  atomic.Int64
	errCount atomic.Int64
}

// New builds a Scanner over the given store, WebDAV client and config. The
// worker count comes from scan_workers and bounds concurrent per-file reads;
// the directory walk itself stays on one goroutine.
func New(st Store, dav WebDAV, cfg *config.Config) *Scanner {
	workers := 1
	if cfg != nil {
		workers = cfg.GetScanWorkers()
	}
	return &Scanner{st: st, dav: dav, cfg: cfg, workers: workers}
}

// Workers reports the bounded pool size used for file reads.
func (s *Scanner) Workers() int { return s.workers }

// Geocoder turns a coordinate pair into a place name and reports whether there
// is a place within its own radius. *geodata.Index is the production
// implementation; the interface keeps the scanner testable without a geodata
// file on disk.
type Geocoder interface {
	ReverseGeocode(lat, lon float64) (geodata.Place, bool)
}

// SetGeocoder installs the optional reverse geocoder. A nil value turns naming
// off again. It is separate from New so deployments without a geodata file pay
// nothing and no existing caller has to change.
func (s *Scanner) SetGeocoder(geo Geocoder) {
	s.mu.Lock()
	s.geo = geo
	s.mu.Unlock()
}

// geocoder returns the installed geocoder, if any.
func (s *Scanner) geocoder() Geocoder {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.geo
}

// Status returns a race-free snapshot of the current scan state.
func (s *Scanner) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := Status{
		Running:          s.running.Load(),
		ScannedFiles:     int(s.scanned.Load()),
		AddedAssets:      int(s.added.Load()),
		SkippedUnchanged: int(s.skipped.Load()),
		EncodedMapped:    int(s.encoded.Load()),
		Errors:           int(s.errCount.Load()),
		LastError:        s.lastError,
	}
	// Only a scan that happened gets a timestamp; the zero value means "never",
	// and the JSON field is omitted for it.
	if !s.lastStart.IsZero() {
		start := s.lastStart
		st.LastStart = &start
	}
	if !s.lastFinish.IsZero() {
		finish := s.lastFinish
		st.LastFinish = &finish
	}
	return st
}

// TriggerAsync starts a background scan when idle. It returns false when a scan
// is already running.
func (s *Scanner) TriggerAsync(force bool) bool {
	if !s.running.CompareAndSwap(false, true) {
		return false
	}
	s.reset()
	go func() {
		defer s.finish()
		if err := s.scan(context.Background(), force); err != nil {
			s.markFailed(err)
		}
	}()
	return true
}

// ScanSync runs a scan in the caller's goroutine. It returns ErrAlreadyRunning
// when another scan is in flight.
func (s *Scanner) ScanSync(ctx context.Context, force bool) error {
	if !s.running.CompareAndSwap(false, true) {
		return ErrAlreadyRunning
	}
	defer s.finish()
	s.reset()

	if err := s.scan(ctx, force); err != nil {
		s.markFailed(err)
		return err
	}
	return nil
}

func (s *Scanner) reset() {
	s.scanned.Store(0)
	s.added.Store(0)
	s.skipped.Store(0)
	s.encoded.Store(0)
	s.errCount.Store(0)

	s.mu.Lock()
	s.lastStart = time.Now().UTC()
	s.lastError = ""
	s.mu.Unlock()
}

func (s *Scanner) finish() {
	s.mu.Lock()
	s.lastFinish = time.Now().UTC()
	s.mu.Unlock()
	s.running.Store(false)
}

// noteError counts a recoverable failure and remembers it. Every failure is
// counted exactly once, at the point it is detected.
func (s *Scanner) noteError(err error) {
	if err == nil {
		return
	}
	s.errCount.Add(1)
	s.markFailed(err)
}

// markFailed records the aggregate error a scan reports to its caller without
// counting it again.
func (s *Scanner) markFailed(err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	s.lastError = err.Error()
	s.mu.Unlock()
}

type scanRun struct {
	force        bool
	external     bool
	uploadPrefix string
	ownerByLabel map[string]string
	defaultOwner string
}

func (s *Scanner) scan(ctx context.Context, force bool) error {
	users, err := s.st.ListUsers()
	if err != nil {
		err = fmt.Errorf("list users: %w", err)
		s.noteError(err)
		return err
	}
	ownerByLabel, defaultOwner := resolveOwners(users)

	// A library that fails somewhere must not stop the others: each walk
	// contributes its own failures to this list.
	var walkErrs []error
	for _, lib := range s.cfg.Libraries {
		prefix := strings.Trim(lib.Prefix, "/")
		if prefix == "" {
			continue
		}
		run := &scanRun{
			force:        force,
			external:     lib.IsExternal,
			uploadPrefix: s.cfg.UploadPrefix,
			ownerByLabel: ownerByLabel,
			defaultOwner: defaultOwner,
		}
		if err := s.scanLibrary(ctx, run, prefix); err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			walkErrs = append(walkErrs, fmt.Errorf("scan library %q: %w", lib.Name, err))
		}
	}

	if encPrefix := strings.Trim(s.cfg.EncodedPrefix, "/"); encPrefix != "" {
		w := &walkState{ctx: ctx, dav: s.dav, tolerateMissingRoot: true}
		err := w.walk(encPrefix, true, func(job fileJob) error {
			s.mapEncoded(ctx, job.path)
			return nil
		})
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			return err
		}
		for _, failure := range w.failures {
			s.noteError(failure)
		}
		if len(w.failures) > 0 {
			walkErrs = append(walkErrs, fmt.Errorf("scan encoded videos: %w", errors.Join(w.failures...)))
		}
	}

	return errors.Join(walkErrs...)
}

// fileJob is one file handed from the directory walker to the worker pool,
// with the size the catalogue already has for that path so the worker can skip
// an unchanged file without another query.
type fileJob struct {
	path     string
	entry    storage.Entry
	prevSize int64
	hadPrev  bool
}

// scanLibrary walks prefix on one goroutine while a bounded pool of workers
// probes files. The walker blocks on a small buffered channel, so memory stays
// proportional to the worker count instead of the library size. The pool is
// always fully drained before this returns, which keeps shutdown leak-free.
func (s *Scanner) scanLibrary(ctx context.Context, run *scanRun, prefix string) error {
	workers := s.workers
	if workers < 1 {
		workers = 1
	}
	jobs := make(chan fileJob, workers)
	walked := make(chan *walkState, 1)

	go func() {
		w := &walkState{ctx: ctx, dav: s.dav, st: s.st}
		err := w.walk(prefix, true, func(job fileJob) error {
			select {
			case jobs <- job:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		if err != nil {
			w.fatal = err
		}
		close(jobs)
		walked <- w
	}()

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				if ctx.Err() != nil {
					continue
				}
				s.processFile(ctx, run, job)
			}
		}()
	}
	wg.Wait()

	w := <-walked
	for _, failure := range w.failures {
		s.noteError(failure)
	}
	if w.fatal != nil {
		return w.fatal
	}
	return errors.Join(w.failures...)
}

// walkState is one recursive tree walk. A directory that cannot be listed is
// recorded and skipped: its siblings are still visited. Only context
// cancellation and callback errors are fatal.
type walkState struct {
	ctx                 context.Context
	dav                 WebDAV
	st                  Store // nil when the walk only maps encoded videos
	tolerateMissingRoot bool
	failures            []error
	fatal               error
}

// walk lists one directory as a stream and processes its files before
// descending into its subdirectories. Entries are only held for the duration of
// one directory, never one library; the response body itself is decoded
// incrementally by the storage client, so a directory with tens of thousands of
// entries costs a slice of parsed entries rather than a copy of the XML.
func (w *walkState) walk(dir string, root bool, fn func(job fileJob) error) error {
	dir = strings.Trim(dir, "/")
	if dir == "" {
		return nil
	}
	if err := w.ctx.Err(); err != nil {
		return err
	}
	// Only this directory's known sizes are materialised, never the library's.
	var sizes map[string]int64
	if w.st != nil {
		known, err := w.st.PathSizesInDir(dir)
		if err != nil {
			w.failures = append(w.failures, fmt.Errorf("known sizes for %q: %w", dir, err))
			return nil
		}
		sizes = known
	}
	seen := make(map[string]struct{}, 64)
	files := make([]fileJob, 0, 32)
	subdirs := make([]string, 0, 8)
	err := w.dav.ListDirFunc(w.ctx, dir, func(entry storage.Entry) error {
		name := strings.Trim(strings.TrimSpace(entry.Name), "/")
		if name == "" || name == "." || name == ".." {
			return nil
		}
		if _, duplicate := seen[name]; duplicate {
			// A WebDAV server that repeats an entry must not produce two
			// assets for one path.
			return nil
		}
		seen[name] = struct{}{}
		relPath := path.Join(dir, name)
		if entry.IsDir {
			if !skipDirName(name) {
				subdirs = append(subdirs, relPath)
			}
			return nil
		}
		size, hadPrev := sizes[relPath]
		files = append(files, fileJob{path: relPath, entry: entry, prevSize: size, hadPrev: hadPrev})
		return nil
	})
	if err != nil {
		if ctxErr := w.ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if root && w.tolerateMissingRoot && errors.Is(err, storage.ErrNotFound) {
			// Optional derived media (encoded videos) may legitimately be
			// absent; that is not a scan failure.
			return nil
		}
		w.failures = append(w.failures, fmt.Errorf("list %q: %w", dir, err))
		return nil
	}
	for _, job := range files {
		if err := w.ctx.Err(); err != nil {
			return err
		}
		if err := fn(job); err != nil {
			return err
		}
	}
	for _, sub := range subdirs {
		if err := w.walk(sub, false, fn); err != nil {
			return err
		}
	}
	return nil
}

func (s *Scanner) processFile(ctx context.Context, run *scanRun, job fileJob) {
	if err := ctx.Err(); err != nil {
		return
	}
	relPath, entry := job.path, job.entry
	name := entry.Name
	if name == "" {
		name = path.Base(relPath)
	}
	mediaType, detectedMime, supported := media.ClassifyExt(name)
	if !supported || mediaType == "" {
		return
	}
	s.scanned.Add(1)

	if !run.force && job.hadPrev && job.prevSize == entry.Size {
		s.skipped.Add(1)
		return
	}
	var prev store.PathMeta
	hadPrev := job.hadPrev
	if hadPrev {
		known, err := s.st.GetPathMeta(relPath)
		switch {
		case err == nil:
			prev = known
		case errors.Is(err, store.ErrNotFound):
			hadPrev = false
		default:
			s.noteError(fmt.Errorf("load path meta %s: %w", relPath, err))
			return
		}
	}

	head, _, err := s.dav.ReadRange(ctx, relPath, 0, headProbeBytes)
	if err != nil {
		s.noteError(fmt.Errorf("read head %s: %w", relPath, err))
		return
	}

	meta := media.ProbeHeader(name, head)
	if detectedMime == "" || detectedMime == "application/octet-stream" {
		detectedMime = mimeFor(name)
	}

	sum := sha1.Sum([]byte("path:" + relPath))
	checksum := base64.StdEncoding.EncodeToString(sum[:])

	taken := time.Time{}
	if meta.DateTimeOriginal != nil && !meta.DateTimeOriginal.IsZero() {
		taken = meta.DateTimeOriginal.UTC()
	}
	if taken.IsZero() {
		if filenameDate := media.ParseFilenameDate(name); filenameDate != nil && !filenameDate.IsZero() {
			taken = filenameDate.UTC()
		}
	}
	if taken.IsZero() {
		taken = entry.ModTime
	}
	if taken.IsZero() {
		taken = time.Now().UTC()
	}
	modified := entry.ModTime
	if modified.IsZero() {
		modified = taken
	}

	owner := run.ownerFor(relPath)
	if owner == "" {
		s.noteError(fmt.Errorf("no owner for %s", relPath))
		return
	}

	assetID := store.NewUUIDv4()
	if hadPrev && prev.ID != "" {
		assetID = prev.ID
	}

	now := time.Now().UTC()
	asset := &store.Asset{
		ID:               assetID,
		OwnerID:          owner,
		DeviceAssetID:    relPath,
		DeviceID:         "stainich-scanner",
		Type:             mediaType,
		OriginalPath:     relPath,
		OriginalFileName: name,
		OriginalMimeType: detectedMime,
		Checksum:         checksum,
		FileCreatedAt:    taken,
		FileModifiedAt:   modified,
		LocalDateTime:    taken,
		SizeBytes:        entry.Size,
		IsExternal:       run.external,
		Visibility:       "timeline",
		CreatedAt:        now,
		UpdatedAt:        now,
		UpdateID:         store.NewUpdateID(),
	}
	if hadPrev {
		asset.EncodedVideoPath = prev.EncodedVideoPath
	}
	if meta.Width > 0 {
		width := meta.Width
		asset.Width = &width
	}
	if meta.Height > 0 {
		height := meta.Height
		asset.Height = &height
	}
	if meta.DurationMs != nil {
		duration := *meta.DurationMs
		asset.DurationMs = &duration
	}

	size := entry.Size
	takenCopy := taken
	modifiedCopy := modified
	exif := &store.AssetExif{
		AssetID:          assetID,
		FileSizeInByte:   &size,
		Orientation:      meta.Orientation,
		DateTimeOriginal: &takenCopy,
		ModifyDate:       &modifiedCopy,
		Latitude:         meta.Latitude,
		Longitude:        meta.Longitude,
		Make:             meta.Make,
		Model:            meta.Model,
		LensModel:        meta.LensModel,
		FNumber:          meta.FNumber,
		FocalLength:      meta.FocalLength,
		ISO:              meta.ISO,
		ExposureTime:     meta.ExposureTime,
		FPS:              meta.FPS,
		UpdatedAt:        now,
		UpdateID:         store.NewUpdateID(),
	}
	if meta.Width > 0 {
		width := meta.Width
		exif.ExifImageWidth = &width
	}
	if meta.Height > 0 {
		height := meta.Height
		exif.ExifImageHeight = &height
	}
	// A geotagged file gains its place name here rather than in a second pass,
	// so a fresh import is already searchable by city. The geocoder is optional:
	// with none, the EXIF row keeps the coordinates and no place name.
	if geo := s.geocoder(); geo != nil && exif.Latitude != nil && exif.Longitude != nil {
		if place, ok := geo.ReverseGeocode(*exif.Latitude, *exif.Longitude); ok {
			exif.City, exif.State, exif.Country = place.City, place.State, place.Country
		}
	}
	asset.Exif = exif

	if err := s.st.UpsertAsset(asset); err != nil {
		s.noteError(fmt.Errorf("upsert %s: %w", relPath, err))
		return
	}
	s.added.Add(1)
}

func (s *Scanner) mapEncoded(ctx context.Context, relPath string) {
	if err := ctx.Err(); err != nil {
		return
	}
	assetID := encodedUUIDRe.FindString(path.Base(relPath))
	if assetID == "" {
		return
	}
	if err := s.st.UpdateEncodedVideoPath(strings.ToLower(assetID), relPath); err != nil {
		s.noteError(fmt.Errorf("map encoded video %s: %w", relPath, err))
		return
	}
	s.encoded.Add(1)
}

func (r *scanRun) ownerFor(relPath string) string {
	prefix := strings.Trim(r.uploadPrefix, "/")
	if prefix == "" {
		return r.defaultOwner
	}
	p := strings.Trim(relPath, "/")
	if !strings.HasPrefix(p, prefix+"/") {
		return r.defaultOwner
	}
	rest := strings.TrimPrefix(p, prefix+"/")
	label := rest
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		label = rest[:i]
	}
	if id, ok := r.ownerByLabel[label]; ok {
		return id
	}
	return r.defaultOwner
}

func resolveOwners(users []store.User) (map[string]string, string) {
	byLabel := make(map[string]string, len(users))
	first := ""
	for i := range users {
		u := &users[i]
		if u.ID == "" || u.DeletedAt != nil {
			continue
		}
		if first == "" {
			first = u.ID
		}
		if u.StorageLabel != "" {
			if _, exists := byLabel[u.StorageLabel]; !exists {
				byLabel[u.StorageLabel] = u.ID
			}
		}
	}
	defaultOwner := ""
	for i := range users {
		u := &users[i]
		if u.ID != "" && u.DeletedAt == nil && u.IsAdmin {
			defaultOwner = u.ID
			break
		}
	}
	if defaultOwner == "" {
		defaultOwner = first
	}
	return byLabel, defaultOwner
}

func skipDirName(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if n == "" {
		return false
	}
	if strings.HasPrefix(n, ".") {
		return true
	}
	switch n {
	case "@eadir", "#recycle", "thumbs", "backups", "$recycle.bin", "system volume information":
		return true
	}
	return false
}

func mimeFor(name string) string {
	if mt := mime.TypeByExtension(path.Ext(name)); mt != "" {
		return mt
	}
	return "application/octet-stream"
}
