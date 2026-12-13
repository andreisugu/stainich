package api

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/andreisugu/stainich/internal/config"
	"github.com/andreisugu/stainich/internal/storage"
	"github.com/andreisugu/stainich/internal/store"
)

// Streaming DB-vs-storage integrity reports.
//
// The question is simple — does every row have its file, and does every file
// have its row — and the naive answers are all wrong for a 220k asset library:
// collecting the storage tree costs the whole library in the heap, and one query
// per file costs a query per file. So the walk is breadth-first over
// directories, one directory at a time: list it on storage, ask the database
// what it expects there (PathSizesInDir, one index seek), compare the two sets,
// and keep only the findings. A directory with 40k photos costs one listing and
// one seek.
//
// The findings themselves are bounded because the failure this reports on most
// often is a mount that did not come up: that answers "everything is missing",
// and an unbounded report would fill the disk with the news. Counts are exact
// and the stored items stop at maxIntegrityFindings, which is what lets an
// operator see the size of the problem without the report becoming the next one.
const (
	integrityMissingFile      = "missing_file"
	integrityUntrackedFile    = "untracked_file"
	integrityChecksumMismatch = "checksum_mismatch"

	// maxIntegrityFindings caps the items one report stores. The counts keep
	// counting past it.
	maxIntegrityFindings = 50000
	// maxIntegrityDirs caps the directories one walk visits, so a symlinked or
	// runaway tree cannot hold the walk open forever.
	maxIntegrityDirs = 200000
	// maxIntegrityDepth caps the tree depth. A photo library is nowhere near 32
	// levels; a loop created by a symlink is.
	maxIntegrityDepth = 32
	// maxIntegrityReports is how many reports are kept on disk.
	maxIntegrityReports = 5
)

// integrityReportID is the accepted report id shape. It is a whitelist, not a
// blacklist: the id is a file name on disk, so a traversal cannot be expressed
// in the first place.
var integrityReportID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// integrityFinding is one file that is on one side of the comparison and not
// the other.
type integrityFinding struct {
	Type string `json:"type"`
	Path string `json:"path"`
	Size int64  `json:"sizeBytes"`
}

// integrityReportMeta is what the list and summary endpoints answer. It is
// stored beside the findings rather than read out of them, so listing five
// reports never parses a quarter-million findings.
type integrityReportMeta struct {
	ID          string         `json:"id"`
	Type        string         `json:"type"`
	Status      string         `json:"status"`
	CreatedAt   string         `json:"createdAt"`
	DurationMs  int64          `json:"durationMs"`
	Directories int            `json:"directories"`
	Files       int            `json:"files"`
	Assets      int            `json:"assets"`
	Untracked   int            `json:"untrackedFiles"`
	Missing     int            `json:"missingFiles"`
	Checksums   int            `json:"checksumMismatches"`
	Truncated   bool           `json:"truncated"`
	Unreadable  int            `json:"unreadableDirectories"`
	Counts      map[string]int `json:"counts"`
}

// integrityReport is the stored file: the metadata plus the findings.
type integrityReport struct {
	integrityReportMeta
	Findings []integrityFinding `json:"findings"`
}

// ---- endpoints ----

// handleIntegritySummary answers GET /api/admin/integrity/summary from the
// metadata files, so it stays cheap no matter how large the last report was.
func (h *Handler) handleIntegritySummary(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	metas, err := h.integrityMetas()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read integrity reports")
		return
	}
	summary := map[string]any{
		// "running" is what a caller polls after a 202: the report appears in this
		// same summary as soon as the walk finishes.
		"running":            h.integrityRunning.Load() != 0,
		"reportCount":        len(metas),
		"lastReportAt":       "",
		"lastReportId":       "",
		"untrackedFiles":     0,
		"missingFiles":       0,
		"checksumMismatches": 0,
		"files":              0,
		"assets":             0,
		"directories":        0,
	}
	if len(metas) > 0 {
		latest := metas[0]
		summary["lastReportAt"] = latest.CreatedAt
		summary["lastReportId"] = latest.ID
		summary["untrackedFiles"] = latest.Untracked
		summary["missingFiles"] = latest.Missing
		summary["checksumMismatches"] = latest.Checksums
		summary["files"] = latest.Files
		summary["assets"] = latest.Assets
		summary["directories"] = latest.Directories
	}
	writeJSON(w, http.StatusOK, summary)
}

// handleIntegrityReportList answers GET /api/admin/integrity/report with the
// stored reports, newest first.
func (h *Handler) handleIntegrityReportList(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	metas, err := h.integrityMetas()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "could not read integrity reports")
		return
	}
	if metas == nil {
		metas = []integrityReportMeta{}
	}
	writeJSON(w, http.StatusOK, metas)
}

// handleIntegrityReportRun answers POST /api/admin/integrity/report.
//
// The walk runs in the background and answers 202 at once: a 221k-file check
// takes far longer than the 100 s a Cloudflare proxy allows, so a synchronous
// answer could only ever be a proxy timeout on the library it is meant to audit.
// Only one runs at a time — two walks over the same tree double the I/O to
// answer a question one of them already answers — and a second trigger answers
// 409. Progress is observable through the summary, which reports "running", and
// the walk is tied to the handler's lifecycle so a shutdown stops it.
//
// ?sync=true keeps the old blocking answer, which is what a test or a small
// library wants.
func (h *Handler) handleIntegrityReportRun(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	if h.dav == nil || h.cfg == nil || h.st == nil {
		writeError(w, http.StatusBadRequest, "Storage is not configured")
		return
	}
	sync := false
	if value := strings.TrimSpace(r.URL.Query().Get("sync")); value != "" {
		if parsed, err := strconv.ParseBool(value); err == nil {
			sync = parsed
		}
	}
	if !h.integrityRunning.CompareAndSwap(0, 1) {
		writeError(w, http.StatusConflict, "An integrity check is already running")
		return
	}
	if !sync {
		go h.runIntegrityInBackground()
		writeJSON(w, http.StatusAccepted, map[string]any{"running": true, "started": true})
		return
	}
	defer h.integrityRunning.Store(0)
	report, err := h.runIntegrityCheck(r.Context())
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// The client went away; there is nobody to answer.
			return
		}
		log.Printf("api: integrity check: %v", err)
		writeError(w, http.StatusInternalServerError, "could not complete the integrity check")
		return
	}
	writeJSON(w, http.StatusCreated, report.integrityReportMeta)
}

// runIntegrityInBackground runs one check under the handler lifecycle and clears
// the running flag whatever happens, so a failed walk cannot wedge the endpoint
// into 409 forever.
func (h *Handler) runIntegrityInBackground() {
	defer h.integrityRunning.Store(0)
	report, err := h.runIntegrityCheck(h.Lifecycle())
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			log.Printf("api: integrity check cancelled by shutdown")
			return
		}
		log.Printf("api: integrity check: %v", err)
		return
	}
	log.Printf("api: integrity report %s finished: %d files, %d missing, %d mismatched",
		report.ID, report.Files, report.Missing, report.Checksums)
}

// handleIntegrityReportFile answers GET /api/admin/integrity/report/{id}/file
// with the stored JSON document, as a download rather than an inline page.
func (h *Handler) handleIntegrityReportFile(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if !integrityReportID.MatchString(id) {
		writeError(w, http.StatusBadRequest, "Invalid report id")
		return
	}
	payload, err := os.ReadFile(filepath.Join(h.integrityDir(), id+".json"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, "Report not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "could not read the report")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="integrity-`+id+`.json"`)
	w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

// handleIntegrityReportCSV answers GET /api/admin/integrity/report/{type}/csv
// with the findings of one type out of the newest report. The type is the
// Immich IntegrityReport enum, and an unknown one is refused instead of served
// as an empty file.
func (h *Handler) handleIntegrityReportCSV(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	findingType := strings.TrimSpace(r.PathValue("type"))
	switch findingType {
	case integrityUntrackedFile, integrityMissingFile, integrityChecksumMismatch:
	default:
		writeError(w, http.StatusBadRequest, "Unknown integrity report type")
		return
	}

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="integrity-`+findingType+`.csv"`)
	w.WriteHeader(http.StatusOK)
	csvWriter := csv.NewWriter(w)
	defer csvWriter.Flush()
	_ = csvWriter.Write([]string{"type", "path", "sizeBytes"})

	metas, err := h.integrityMetas()
	if err != nil || len(metas) == 0 {
		return
	}
	report, err := h.loadIntegrityReport(metas[0].ID)
	if err != nil {
		return
	}
	for _, finding := range report.Findings {
		if finding.Type != findingType {
			continue
		}
		if err := csvWriter.Write([]string{
			finding.Type, finding.Path, strconv.FormatInt(finding.Size, 10),
		}); err != nil {
			return
		}
	}
}

// handleIntegrityReportDelete answers DELETE /api/admin/integrity/report/{id}.
func (h *Handler) handleIntegrityReportDelete(w http.ResponseWriter, r *http.Request) {
	if auth := h.requireAdmin(w, r); auth == nil {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	if !integrityReportID.MatchString(id) {
		writeError(w, http.StatusBadRequest, "Invalid report id")
		return
	}
	removed := false
	for _, suffix := range []string{".json", ".meta.json"} {
		err := os.Remove(filepath.Join(h.integrityDir(), id+suffix))
		switch {
		case err == nil:
			removed = true
		case errors.Is(err, os.ErrNotExist):
		default:
			writeError(w, http.StatusInternalServerError, "could not delete the report")
			return
		}
	}
	if !removed {
		writeError(w, http.StatusNotFound, "Report not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// ---- storage of reports ----

func (h *Handler) integrityDir() string {
	if h.cfg == nil || h.cfg.DataDir == "" {
		return filepath.Join(os.TempDir(), "stainich-integrity")
	}
	return filepath.Join(h.cfg.DataDir, "integrity")
}

// integrityMetas lists the stored reports newest first.
func (h *Handler) integrityMetas() ([]integrityReportMeta, error) {
	entries, err := os.ReadDir(h.integrityDir())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	metas := make([]integrityReportMeta, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".meta.json") {
			continue
		}
		payload, err := os.ReadFile(filepath.Join(h.integrityDir(), name))
		if err != nil {
			continue
		}
		var meta integrityReportMeta
		if err := json.Unmarshal(payload, &meta); err != nil || !integrityReportID.MatchString(meta.ID) {
			continue
		}
		metas = append(metas, meta)
	}
	// The id begins with a UTC timestamp, so ordering by id orders by age.
	sort.Slice(metas, func(i, j int) bool { return metas[i].ID > metas[j].ID })
	if len(metas) > maxIntegrityReports {
		metas = metas[:maxIntegrityReports]
	}
	return metas, nil
}

// loadIntegrityReport reads one stored report.
func (h *Handler) loadIntegrityReport(id string) (*integrityReport, error) {
	if !integrityReportID.MatchString(id) {
		return nil, errors.New("invalid report id")
	}
	payload, err := os.ReadFile(filepath.Join(h.integrityDir(), id+".json"))
	if err != nil {
		return nil, err
	}
	report := &integrityReport{}
	if err := json.Unmarshal(payload, report); err != nil {
		return nil, err
	}
	return report, nil
}

// writeIntegrityFile writes one document atomically: a reader either sees the
// previous file or the new one, never a half-written report.
func (h *Handler) writeIntegrityFile(name string, payload []byte) error {
	dir := h.integrityDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".report-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, filepath.Join(dir, name)); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// pruneIntegrityReports keeps the newest maxIntegrityReports and removes the
// rest, so an operator who runs a check a day does not accumulate a year of
// findings on a small disk.
func (h *Handler) pruneIntegrityReports() {
	entries, err := os.ReadDir(h.integrityDir())
	if err != nil {
		return
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".meta.json") {
			continue
		}
		id := strings.TrimSuffix(name, ".json")
		if integrityReportID.MatchString(id) {
			ids = append(ids, id)
		}
	}
	if len(ids) <= maxIntegrityReports {
		return
	}
	sort.Strings(ids)
	for _, id := range ids[:len(ids)-maxIntegrityReports] {
		_ = os.Remove(filepath.Join(h.integrityDir(), id+".json"))
		_ = os.Remove(filepath.Join(h.integrityDir(), id+".meta.json"))
	}
}

// ---- the walk ----

// runIntegrityCheck walks every configured tree, compares it with the database,
// stores the report and returns it.
func (h *Handler) runIntegrityCheck(ctx context.Context) (*integrityReport, error) {
	started := time.Now().UTC()
	report := &integrityReport{
		integrityReportMeta: integrityReportMeta{
			ID:        started.Format("20060102T150405-000"),
			Type:      "full",
			Status:    "completed",
			CreatedAt: isoTime(started),
			Counts:    map[string]int{},
		},
		Findings: make([]integrityFinding, 0, 64),
	}

	roots := integrityRoots(h.cfg)
	// visited records the directories that were listed. It holds directories,
	// not files: the asset pass below uses it to find an asset whose folder the
	// walk never reached, which is a missing file rather than a missing row.
	visited := make(map[string]struct{}, 256)
	type queueItem struct {
		dir   string
		depth int
	}
	queue := make([]queueItem, 0, len(roots)+16)
	for _, root := range roots {
		queue = append(queue, queueItem{dir: root, depth: 0})
	}

	for len(queue) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		item := queue[0]
		queue = queue[1:]
		if _, done := visited[item.dir]; done {
			continue
		}
		visited[item.dir] = struct{}{}
		if len(visited) > maxIntegrityDirs {
			break
		}

		expected, err := h.integrityExpected(item.dir)
		if err != nil {
			return nil, err
		}
		seen := make(map[string]struct{}, len(expected))
		listErr := h.dav.ListDirFunc(ctx, item.dir, func(entry storage.Entry) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if entry.IsDir {
				if item.depth < maxIntegrityDepth {
					queue = append(queue, queueItem{dir: entry.RelPath, depth: item.depth + 1})
				}
				return nil
			}
			report.Files++
			if _, ok := expected[entry.RelPath]; ok {
				seen[entry.RelPath] = struct{}{}
				return nil
			}
			report.add(integrityFinding{Type: integrityUntrackedFile, Path: entry.RelPath, Size: entry.Size})
			return nil
		})
		switch {
		case listErr == nil:
			report.Directories++
		case ctx.Err() != nil:
			return nil, ctx.Err()
		default:
			// A directory that vanished between the parent's listing and this
			// one is not an integrity problem, so it is counted and skipped
			// rather than answered with a directory full of false missing files.
			report.Unreadable++
			continue
		}
		for assetPath, size := range expected {
			if _, ok := seen[assetPath]; ok {
				continue
			}
			report.add(integrityFinding{Type: integrityMissingFile, Path: assetPath, Size: size})
		}
	}

	// The second pass: every asset whose folder the walk never listed is a file
	// the database promises and storage does not have. Streaming this keeps the
	// library off the heap; only the visited directory set is held, and there
	// are orders of magnitude fewer directories than files.
	err := h.st.ForEachAssetPath(func(originalPath string, size int64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !pathUnderAnyRoot(originalPath, roots) {
			// Outside every configured tree: not this report's subject.
			return nil
		}
		report.Assets++
		if _, ok := visited[store.AssetFolderPath(originalPath)]; ok {
			return nil
		}
		report.add(integrityFinding{Type: integrityMissingFile, Path: originalPath, Size: size})
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}

	report.DurationMs = time.Since(started).Milliseconds()
	report.Untracked = report.Counts[integrityUntrackedFile]
	report.Missing = report.Counts[integrityMissingFile]
	report.Checksums = report.Counts[integrityChecksumMismatch]
	report.Truncated = len(report.Findings) >= maxIntegrityFindings

	full, err := json.Marshal(report)
	if err != nil {
		return nil, err
	}
	meta, err := json.Marshal(report.integrityReportMeta)
	if err != nil {
		return nil, err
	}
	if err := h.writeIntegrityFile(report.ID+".json", full); err != nil {
		return nil, err
	}
	if err := h.writeIntegrityFile(report.ID+".meta.json", meta); err != nil {
		return nil, err
	}
	h.pruneIntegrityReports()
	return report, nil
}

// integrityExpected asks the database what dir should hold. The root has no
// prefix to range over, so it has its own query.
func (h *Handler) integrityExpected(dir string) (map[string]int64, error) {
	if strings.Trim(strings.TrimSpace(dir), "/") == "" {
		return h.st.PathSizesAtRoot()
	}
	return h.st.PathSizesInDir(dir)
}

// add records one finding. The counts are exact; the stored items stop at
// maxIntegrityFindings, which is what keeps a missing mount from filling the
// disk with the news.
func (r *integrityReport) add(finding integrityFinding) {
	r.Counts[finding.Type]++
	if len(r.Findings) >= maxIntegrityFindings {
		return
	}
	r.Findings = append(r.Findings, finding)
}

// integrityRoots is the set of directories one walk covers: every configured
// library prefix, or the upload prefix when no library is declared, or the
// storage root when neither is set.
func integrityRoots(cfg *config.Config) []string {
	if cfg == nil {
		return nil
	}
	out := make([]string, 0, len(cfg.Libraries)+1)
	seen := make(map[string]struct{}, len(cfg.Libraries))
	for _, library := range cfg.Libraries {
		trimmed := strings.Trim(strings.TrimSpace(library.Prefix), "/")
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	if len(out) > 0 {
		return out
	}
	if upload := strings.Trim(strings.TrimSpace(cfg.UploadPrefix), "/"); upload != "" {
		return []string{upload}
	}
	return []string{""}
}

// pathUnderAnyRoot reports whether a storage-relative path belongs to one of the
// walked trees. An empty root is the whole storage, which also makes it the
// answer for any path the walk could reach at all.
func pathUnderAnyRoot(originalPath string, roots []string) bool {
	cleaned := strings.Trim(strings.TrimSpace(originalPath), "/")
	for _, root := range roots {
		if root == "" {
			return true
		}
		if cleaned == root || strings.HasPrefix(cleaned, root+"/") {
			return true
		}
	}
	return false
}
