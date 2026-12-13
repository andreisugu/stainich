package store

// The resident matrix is a memory trade, so the tests that matter are the ones
// about the trade: that it is not loaded until a search asks for it, that a
// query still answers when the memory cannot be had, and that the answer is
// better than the bucket index it replaces.

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
)

// openFileStore opens a store on a real path so the matrix can live in a cache
// file beside it. The caller closes it: several of these tests reopen the same
// database to prove what survives a restart.
func openFileStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open(%q): %v", path, err)
	}
	return s
}

func TestClipMatrixRecallOnSyntheticLibrary(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, err := s.CreateUser("matrix@example.com", "Matrix", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	_, queries, exact := graphFixture(t, s, u.ID, 4000, 200)
	if _, err := s.BuildClipIndex(64, nil); err != nil {
		t.Fatalf("build clip index: %v", err)
	}
	// Lazy: nothing is resident until a search asks for it.
	if len(s.clipMat.matrices) != 0 {
		t.Fatalf("matrix loaded before any search")
	}

	recall := 0
	for q := range queries {
		ids, ok := s.SmartSearchResident(u.ID, queries[q], 10)
		if !ok {
			t.Fatalf("resident path unavailable")
		}
		if len(ids) == 0 {
			t.Fatalf("resident path returned nothing")
		}
		hit := map[string]bool{}
		for _, id := range ids {
			hit[id] = true
		}
		found := 0
		for _, id := range exact[q] {
			if hit[id] {
				found++
			}
		}
		recall += found
	}
	if recall < 40 {
		t.Fatalf("resident recall@10 = %d/50, want at least 40", recall)
	}
	if len(s.clipMat.matrices) != 1 {
		t.Fatalf("expected exactly one resident matrix, have %d", len(s.clipMat.matrices))
	}
	mat := s.clipMat.matrices[u.ID]
	if mat == nil || len(mat.vecs) != mat.n*mat.dims {
		t.Fatalf("matrix is not one flat allocation of n*dims")
	}
	// SmartSearch prefers the resident path.
	ids, err := s.SmartSearch(u.ID, queries[0], 10)
	if err != nil || len(ids) == 0 {
		t.Fatalf("smart search: %v (%d ids)", err, len(ids))
	}
}

// TestClipMatrixGuardrailFallsBack drives the memory guardrail by lowering the
// cap under the matrix's own size: the load must refuse, say why, and leave the
// search answering from the bucket index.
func TestClipMatrixGuardrailFallsBack(t *testing.T) {
	s := newTestStore(t)
	defer s.Close()
	u, err := s.CreateUser("guard@example.com", "Guard", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	_, queries, _ := graphFixture(t, s, u.ID, 1200, 60)
	if _, err := s.BuildClipIndex(16, nil); err != nil {
		t.Fatalf("build clip index: %v", err)
	}

	restore := clipMatrixLimit
	clipMatrixLimit = 1
	defer func() { clipMatrixLimit = restore }()

	if _, ok := s.SmartSearchResident(u.ID, queries[0], 10); ok {
		t.Fatalf("resident path served a query under a one-byte cap")
	}
	if why := s.clipMat.disabled[u.ID]; why == "" {
		t.Fatalf("no reason recorded for the disabled matrix")
	}
	// The guardrail runs before the cache file is opened or built, so a refused
	// matrix costs no disk either.
	if matches, err := filepath.Glob(filepath.Join(filepath.Dir(s.path), "clip-matrix-*.bin")); err != nil || len(matches) != 0 {
		t.Fatalf("the refused load created %d cache files (err=%v)", len(matches), err)
	}
	// The service still answers, from the bucket index.
	ids, err := s.SmartSearch(u.ID, queries[0], 10)
	if err != nil {
		t.Fatalf("smart search with no matrix: %v", err)
	}
	if len(ids) == 0 {
		t.Fatalf("smart search returned nothing with no matrix")
	}
}

// TestClipMatrixCacheFileIsMapped: on a file-backed store the resident matrix is
// a read-only mapping of a flat cache file, not a heap allocation, and the
// mapping holds exactly what the heap path would have. The layout matters beyond
// memory: vecs has to stay one contiguous n*dims run, which is what the scan
// streams and what the existing assertions on len(mat.vecs) check.
func TestClipMatrixCacheFileIsMapped(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "clip.db")
	s := openFileStore(t, dbPath)
	u, err := s.CreateUser("mapped@example.com", "Mapped", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	_, queries, exact := graphFixture(t, s, u.ID, 2000, 100)
	if _, err := s.BuildClipIndex(32, nil); err != nil {
		t.Fatalf("build clip index: %v", err)
	}

	ids, ok := s.SmartSearchResident(u.ID, queries[0], 10)
	if !ok {
		t.Fatalf("resident path unavailable")
	}
	if len(ids) == 0 {
		t.Fatalf("resident path returned nothing")
	}
	mat := s.clipMat.matrices[u.ID]
	if mat == nil {
		t.Fatalf("no resident matrix")
	}
	if mat.mapped == nil {
		t.Fatalf("matrix is not mapped from a cache file")
	}
	if len(mat.vecs) != mat.n*mat.dims {
		t.Fatalf("vecs is not one flat n*dims view: %d != %d*%d", len(mat.vecs), mat.n, mat.dims)
	}

	// The file exists, is exactly the size the header says, and its header
	// describes the index that was just built.
	cachePath := clipMatrixCachePath(filepath.Dir(dbPath), u.ID)
	if mat.path != cachePath {
		t.Fatalf("matrix came from %q, want %q", mat.path, cachePath)
	}
	info, err := os.Stat(cachePath)
	if err != nil {
		t.Fatalf("stat cache file: %v", err)
	}
	if want := clipMatrixSize(mat.n, mat.dims); info.Size() != want {
		t.Fatalf("cache file is %d bytes, want %d", info.Size(), want)
	}
	raw, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatalf("read cache file: %v", err)
	}
	n, dims, builtAt, ok := decodeClipMatrixHeader(raw)
	if !ok || n != mat.n || dims != mat.dims {
		t.Fatalf("header says n=%d dims=%d ok=%v, matrix says n=%d dims=%d", n, dims, ok, mat.n, mat.dims)
	}
	if state, exists, err := s.ClipIndexState(); err != nil || !exists || builtAt != state.BuiltAt.UnixNano() {
		t.Fatalf("header built_at=%d does not describe the index (exists=%v err=%v)", builtAt, exists, err)
	}

	// The mapping reproduces the heap path exactly: same ids, same vectors, in
	// the same order. That is what makes the cache a cache and not a rewrite.
	heapMat, why := s.heapClipMatrix(u.ID, mat.n, mat.dims)
	if heapMat == nil {
		t.Fatalf("heap read: %s", why)
	}
	for i := 0; i < mat.n; i++ {
		if got, want := mat.idAt(i), heapMat.idAt(i); got != want {
			t.Fatalf("id %d is %q, heap read gives %q", i, got, want)
		}
		if !slices.Equal(mat.vecAt(i), heapMat.vecAt(i)) {
			t.Fatalf("vector %d differs from the heap read", i)
		}
	}

	// And it answers the question the bucket index only approximates.
	recall, hits := 0, 0
	for q := range queries {
		got, ok := s.SmartSearchResident(u.ID, queries[q], 10)
		if !ok || len(got) == 0 {
			t.Fatalf("query %d: resident path answered nothing", q)
		}
		for _, want := range exact[q] {
			if slices.Contains(got, want) {
				recall++
			}
		}
		hits++
	}
	if hits != len(queries) {
		t.Fatalf("answered %d of %d queries", hits, len(queries))
	}
	if recall < 40 {
		t.Fatalf("mapped recall@10 = %d/%d, want at least 40", recall, 10*len(queries))
	}

	// Close unmaps: the slices the scan used are gone, and the matrix names no
	// mapping to hand back twice.
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if mat.mapped != nil || mat.ids != nil || mat.vecs != nil {
		t.Fatalf("Close left the matrix mapped (mapped=%v ids=%d vecs=%d)",
			mat.mapped != nil, len(mat.ids), len(mat.vecs))
	}
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("Close removed the cache file: %v", err)
	}
}

// TestClipMatrixCacheFileReusedWithoutRescan: a second process over the same
// database maps the cache file instead of reading 221k blobs out of SQLite. The
// guard is the statement count, not the clock: zero SELECT asset_id, vector FROM
// clip_index statements is a fact about the code path, a millisecond count is not.
func TestClipMatrixCacheFileReusedWithoutRescan(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "clip.db")
	queries := installQueryCounter(t)
	s := openFileStore(t, dbPath)
	u, err := s.CreateUser("reuse@example.com", "Reuse", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	_, probeQueries, _ := graphFixture(t, s, u.ID, 1200, 60)
	if _, err := s.BuildClipIndex(16, nil); err != nil {
		t.Fatalf("build clip index: %v", err)
	}
	// First search: nothing is cached yet, so this is the build.
	if _, ok := s.SmartSearchResident(u.ID, probeQueries[0], 10); !ok {
		t.Fatalf("resident path unavailable on the first search")
	}
	if queries.count("asset_id, vector FROM clip_index") == 0 {
		t.Fatalf("the first search did not read clip_index, so there was nothing to cache")
	}
	cachePath := clipMatrixCachePath(filepath.Dir(dbPath), u.ID)
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("first search left no cache file: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close first store: %v", err)
	}

	queries.reset()
	reopened := openFileStore(t, dbPath)
	defer reopened.Close()
	ids, ok := reopened.SmartSearchResident(u.ID, probeQueries[0], 10)
	if !ok || len(ids) == 0 {
		t.Fatalf("reopened store did not answer from the cache file")
	}
	if got := queries.count("asset_id, vector FROM clip_index"); got != 0 {
		t.Fatalf("reusing the cache file still scanned clip_index %d times", got)
	}
	mat := reopened.clipMat.matrices[u.ID]
	if mat == nil || mat.mapped == nil {
		t.Fatalf("reopened store is not serving a mapped matrix")
	}
}

// TestClipMatrixCacheRebuiltAfterBuildClipIndex: a rebuilt index invalidates both
// the resident matrix and the file, and the next search starts clean instead of
// serving vectors that were replaced.
func TestClipMatrixCacheRebuiltAfterBuildClipIndex(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "clip.db")
	s := openFileStore(t, dbPath)
	defer s.Close()
	u, err := s.CreateUser("rebuild@example.com", "Rebuild", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	_, queries, _ := graphFixture(t, s, u.ID, 900, 40)
	if _, err := s.BuildClipIndex(16, nil); err != nil {
		t.Fatalf("build clip index: %v", err)
	}
	if _, ok := s.SmartSearchResident(u.ID, queries[0], 10); !ok {
		t.Fatalf("resident path unavailable")
	}
	cachePath := clipMatrixCachePath(filepath.Dir(dbPath), u.ID)
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("stat cache file: %v", err)
	}
	first := s.clipMat.matrices[u.ID]
	if first == nil || first.mapped == nil {
		t.Fatalf("no mapped matrix before the rebuild")
	}

	if _, err := s.BuildClipIndex(8, nil); err != nil {
		t.Fatalf("rebuild clip index: %v", err)
	}
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("the cache file survived a rebuild (err=%v)", err)
	}
	if len(s.clipMat.matrices) != 0 {
		t.Fatalf("a resident matrix survived a rebuild")
	}
	if first.mapped != nil {
		t.Fatalf("the stale matrix was not unmapped")
	}

	ids, ok := s.SmartSearchResident(u.ID, queries[0], 10)
	if !ok || len(ids) == 0 {
		t.Fatalf("resident path did not rebuild after the index was rebuilt")
	}
	second := s.clipMat.matrices[u.ID]
	if second == nil || second.mapped == nil {
		t.Fatalf("the rebuilt matrix is not mapped from a cache file")
	}
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("the rebuild wrote no cache file: %v", err)
	}
}

// TestClipMatrixInvalidateReleasesEveryOwner: a rebuild belongs to one owner but
// moves clip_index_state for all of them, so every resident matrix has to go,
// not just the one that was rebuilt.
func TestClipMatrixInvalidateReleasesEveryOwner(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "clip.db")
	s := openFileStore(t, dbPath)
	defer s.Close()
	u, err := s.CreateUser("invalidate@example.com", "Invalidate", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	_, queries, _ := graphFixture(t, s, u.ID, 400, 16)
	if _, err := s.BuildClipIndex(8, nil); err != nil {
		t.Fatalf("build clip index: %v", err)
	}
	if _, ok := s.SmartSearchResident(u.ID, queries[0], 10); !ok {
		t.Fatalf("resident path unavailable")
	}
	mat := s.clipMat.matrices[u.ID]
	if mat == nil || mat.mapped == nil {
		t.Fatalf("no mapped matrix to invalidate")
	}
	dir := filepath.Dir(dbPath)
	cachePath := clipMatrixCachePath(dir, u.ID)
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("stat cache file: %v", err)
	}

	s.invalidateClipMatrices()
	if mat.mapped != nil {
		t.Fatalf("invalidate did not unmap the resident matrix")
	}
	if len(s.clipMat.matrices) != 0 {
		t.Fatalf("invalidate left %d matrices resident", len(s.clipMat.matrices))
	}
	if _, err := os.Stat(cachePath); !os.IsNotExist(err) {
		t.Fatalf("invalidate left the cache file behind (err=%v)", err)
	}
	if matches, err := filepath.Glob(filepath.Join(dir, "clip-matrix-*.bin")); err != nil || len(matches) != 0 {
		t.Fatalf("invalidate left %d cache files behind (err=%v)", len(matches), err)
	}
}

// TestClipMatrixUnmapWaitsForRunningScan: unmapping under a scan that is reading
// the pages is a segfault, so release has to wait for the scan. Searches run
// against invalidations here; every one must either answer from the matrix or
// fall back, and none may fault.
func TestClipMatrixUnmapWaitsForRunningScan(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "clip.db")
	s := openFileStore(t, dbPath)
	defer s.Close()
	u, err := s.CreateUser("race@example.com", "Race", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	_, queries, _ := graphFixture(t, s, u.ID, 3000, 150)
	if _, err := s.BuildClipIndex(64, nil); err != nil {
		t.Fatalf("build clip index: %v", err)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for q := 0; ; q++ {
				select {
				case <-stop:
					return
				default:
				}
				// Both outcomes are correct: a scan either reads the matrix or is
				// told to use the bucket index. A crash is the failure.
				s.SmartSearchResident(u.ID, queries[q%len(queries)], 10)
			}
		}(w)
	}
	for i := 0; i < 20; i++ {
		s.invalidateClipMatrices()
		if _, ok := s.SmartSearchResident(u.ID, queries[0], 10); ok {
			s.invalidateClipMatrices()
		}
	}
	close(stop)
	wg.Wait()
}

// TestClipMatrixRebuildReenablesEmptyOwner: a cold start searches before the
// first clip index exists, which disables the resident path for that owner with
// "no vectors". The rebuild that follows is exactly what makes the owner
// loadable, so it has to lift that reason and the next search has to map the
// matrix for real.
func TestClipMatrixRebuildReenablesEmptyOwner(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "clip.db")
	s := openFileStore(t, dbPath)
	defer s.Close()
	u, err := s.CreateUser("cold@example.com", "Cold", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	_, queries, _ := graphFixture(t, s, u.ID, 400, 16)

	// No clip index yet: this is the cold-start search that used to disable the
	// owner for the life of the process.
	if _, ok := s.SmartSearchResident(u.ID, queries[0], 10); ok {
		t.Fatalf("resident path served a query with no vectors indexed")
	}
	if why := s.clipMat.disabled[u.ID]; why != clipMatrixNoVectors {
		t.Fatalf("disable reason = %q, want %q", why, clipMatrixNoVectors)
	}

	if _, err := s.BuildClipIndex(16, nil); err != nil {
		t.Fatalf("build clip index: %v", err)
	}
	if why, disabled := s.clipMat.disabled[u.ID]; disabled {
		t.Fatalf("the rebuild left the owner disabled (%q)", why)
	}

	ids, ok := s.SmartSearchResident(u.ID, queries[0], 10)
	if !ok || len(ids) == 0 {
		t.Fatalf("resident path still unavailable after the rebuild (%d ids)", len(ids))
	}
	mat := s.clipMat.matrices[u.ID]
	if mat == nil {
		t.Fatalf("no resident matrix after the rebuild")
	}
	if clipMatrixFileCache && mat.mapped == nil {
		t.Fatalf("the re-enabled matrix is not a mapping of the cache file")
	}
	if _, err := os.Stat(clipMatrixCachePath(filepath.Dir(dbPath), u.ID)); err != nil {
		t.Fatalf("the re-enabled search wrote no cache file: %v", err)
	}
}

// TestClipMatrixRebuildKeepsGuardrailDisabled: the memory guardrail is not a
// cache entry. An owner dropped because the process is out of headroom stays
// dropped across a rebuild — the rebuild changes the vectors, not the cap, and
// re-trying on the next search would walk straight back into the OOM the
// guardrail exists to avoid.
func TestClipMatrixRebuildKeepsGuardrailDisabled(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "clip.db")
	s := openFileStore(t, dbPath)
	defer s.Close()
	u, err := s.CreateUser("capped@example.com", "Capped", "password123", false, "")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	_, queries, _ := graphFixture(t, s, u.ID, 400, 16)
	if _, err := s.BuildClipIndex(16, nil); err != nil {
		t.Fatalf("build clip index: %v", err)
	}

	restore := clipMatrixLimit
	clipMatrixLimit = 1
	if _, ok := s.SmartSearchResident(u.ID, queries[0], 10); ok {
		t.Fatalf("resident path served a query under a one-byte cap")
	}
	clipMatrixLimit = restore
	why := s.clipMat.disabled[u.ID]
	if why == "" || why == clipMatrixNoVectors {
		t.Fatalf("guardrail disable reason = %q, want a memory reason", why)
	}

	if _, err := s.BuildClipIndex(16, nil); err != nil {
		t.Fatalf("rebuild clip index: %v", err)
	}
	if got := s.clipMat.disabled[u.ID]; got != why {
		t.Fatalf("the rebuild changed the guardrail reason from %q to %q", why, got)
	}
	if _, ok := s.SmartSearchResident(u.ID, queries[0], 10); ok {
		t.Fatalf("the rebuild re-enabled an owner the guardrail dropped")
	}
}
