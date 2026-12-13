package store

// Smart search on the whole quantised library held in memory.
//
// The bucket index reads 6-20 MB per query and still misses the query's best
// matches; the graph reads 0.3 MB and misses more of them (docs/ml-parity.md).
// Both are approximations over a library whose top-10 differs by about 0.001 of
// cosine, which is finer than the int8 codes they search. What is left is to
// stop approximating the scan: hold all 220k vectors resident (112.8 MB) and
// score every one per query — 113M multiply-adds, a few hundred milliseconds —
// then order the shortlist by exact float32 cosine, which is the only part that
// decides the answer.
//
// That is a memory trade, not a free win, so this file is mostly guardrails:
//
//   - the matrix is allocated once, on the first smart search, never at boot,
//     and sized exactly from a COUNT before the read so the fill cannot double
//     the allocation while it grows;
//   - on a file-backed store the matrix is not on the Go heap at all. It is a
//     read-only mapping of clip-matrix-<owner>.bin beside the database, built
//     once and reused while the index it describes is unchanged: 121 MB of page
//     cache costs no GOMEMLIMIT pressure and no GC, and a restart maps it in
//     milliseconds instead of re-reading 221k blobs off SQLite (255 s measured);
//   - if it cannot be loaded, the search falls back to the bucket index and says
//     so in one line — a query never fails because the cache did;
//   - if the process reaches clipMatrixLimit (90% of the unit's cap) the
//     matrix is dropped and the resident path is disabled for the life of the
//     process, with the reason logged. The cap exists so the box survives, and
//     an OOM is worse than 5/10 recall.

import (
	"container/heap"
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unsafe"
)

// The cache file is a flat little-endian image of one owner's matrix. Splitting
// ids from vectors instead of interleaving them keeps mat.vecs one contiguous
// n*dims run, which is what the scan streams, and putting both behind a 64-byte
// header starts each at a cache-line-aligned offset:
//
//	[0:8]   magic "PCLMAT01"
//	[8:12]  uint32 n
//	[12:16] uint32 dims
//	[16:24] int64  built_at of clip_index_state, 0 when there is none
//	[24:28] uint32 id stride (36)
//	[28:64] reserved zeros
//	[64 : 64+n*36]                   ids, space padded right
//	[64+n*36 : 64+n*36+n*dims]       vectors, flat int8
const (
	// clipMatrixShortlist is how many candidates are rescored exactly. The scan
	// nominates them from int8 codes; the answer is then ordered by float32
	// cosine, so the shortlist only has to contain the true top-10 — 128 does.
	clipMatrixShortlist = 128

	clipMatrixMagic      = "PCLMAT01"
	clipMatrixHeaderSize = 64
	clipMatrixIDStride   = 36
	// clipMatrixBuildBatch bounds what a build holds before it writes it out:
	// 1024 ids (36 KiB) plus 1024 vectors of dims bytes each, so peak RAM during
	// a build of the whole 221k library stays near half a megabyte instead of
	// one allocation the size of the finished matrix.
	clipMatrixBuildBatch = 1024

	// clipMatrixNoVectors is the one disable reason a clip index rebuild lifts:
	// it records an empty index, not a decision about memory. It is compared
	// exactly, so the guardrail's reasons stay a one-way door.
	clipMatrixNoVectors = "no vectors"
)

// clipMatrixLimit is where the resident path gives the memory back: 90% of the
// service's 402,653,184-byte MemoryMax. A var so the guardrail can be tested
// without waiting for a box to fill up.
var clipMatrixLimit int64 = 360 << 20

// clipMatrix is one owner's quantised vectors, flat: dims bytes per vector, 36
// bytes per asset id. On a heap load those are two allocations for the whole
// library; on a mapped one they are two slices of a single read-only mapping.
type clipMatrix struct {
	owner string
	n     int
	dims  int
	ids   []byte
	vecs  []int8
	// mapped is the file mapping ids and vecs alias, or nil for a heap matrix,
	// and path is the cache file it came from. mu guards them against release():
	// a scan holds the read side, and unmapping takes the write side, so no scan
	// can be reading pages that were handed back to the kernel.
	mapped []byte
	path   string
	mu     sync.RWMutex
}

// release hands the matrix back: the mapping is unmapped and the slices dropped.
// It waits for any scan still reading the matrix, which is what makes an unmap
// safe while a search is in flight.
func (m *clipMatrix) release() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.mapped != nil {
		if err := munmapBytes(m.mapped); err != nil {
			log.Printf("smart search: unmap %s: %v", m.path, err)
		}
		m.mapped = nil
	}
	m.ids, m.vecs = nil, nil
}

func (m *clipMatrix) idAt(i int) string {
	return strings.TrimSpace(string(m.ids[i*clipMatrixIDStride : (i+1)*clipMatrixIDStride]))
}

func (m *clipMatrix) vecAt(i int) []int8 {
	return m.vecs[i*m.dims : (i+1)*m.dims]
}

// clipMatrixState is the cache and its one-way door, kept beside the store so
// every handler shares it.
type clipMatrixState struct {
	mu       sync.Mutex
	matrices map[string]*clipMatrix
	disabled map[string]string
}

// processRSS reports this process's resident pages, or 0 when it cannot be read.
func processRSS() int64 {
	raw, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 2 {
		return 0
	}
	pages, err := strconv.ParseInt(fields[1], 10, 64)
	if err != nil {
		return 0
	}
	return pages * int64(os.Getpagesize())
}

// floatMB formats bytes for the log lines.
func floatMB(n int64) string { return fmt.Sprintf("%.1f MB", float64(n)/(1<<20)) }

// loadClipMatrix prepares one owner's resident matrix and enforces the memory
// guardrail. It returns nil and a reason when the matrix must not be kept.
//
// The shape comes first, before anything is opened or built: the guardrail has
// to refuse an oversized matrix without first creating a cache file for it.
func (s *Store) loadClipMatrix(ownerID string) (*clipMatrix, string) {
	n, dims, why := s.clipMatrixShape(ownerID)
	if why != "" {
		return nil, why
	}
	mat, why := s.readClipMatrix(ownerID, n, dims)
	if mat == nil {
		return nil, why
	}
	// The read itself can push the process past the cap; check with the matrix
	// resident and drop it if it did.
	if rss := processRSS(); rss > clipMatrixLimit {
		mat.release()
		return nil, fmt.Sprintf("resident RSS %s is over the %s limit", floatMB(rss), floatMB(clipMatrixLimit))
	}
	log.Printf("smart search: resident int8 matrix %s, %d vectors of %d dims",
		floatMB(int64(mat.n*mat.dims)), mat.n, mat.dims)
	return mat, ""
}

// clipMatrixShape counts the owner's vectors and applies the up-front
// guardrail: what the matrix needs on top of the current RSS has to fit under
// the cap, or the load is refused before it allocates anything.
func (s *Store) clipMatrixShape(ownerID string) (n, dims int, why string) {
	if err := s.reader().QueryRow(`SELECT COUNT(*), COALESCE(MIN(LENGTH(vector)), 0)
		FROM clip_index WHERE owner_id = ?`, ownerID).Scan(&n, &dims); err != nil {
		return 0, 0, fmt.Sprintf("count failed: %v", err)
	}
	if n == 0 || dims == 0 {
		return 0, 0, clipMatrixNoVectors
	}
	want := int64(n*dims) + int64(n*clipMatrixIDStride)
	if rss := processRSS(); rss > 0 && rss+want > clipMatrixLimit {
		return 0, 0, fmt.Sprintf("would need %s on top of %s", floatMB(want), floatMB(rss))
	}
	return n, dims, ""
}

// readClipMatrix serves the matrix from the cache file when the store has one,
// and falls back to a heap read of clip_index when it cannot: a cache that
// fails must never fail the query.
func (s *Store) readClipMatrix(ownerID string, n, dims int) (*clipMatrix, string) {
	if dir := s.clipMatrixCacheDir(); dir != "" && clipMatrixFileCache {
		mat, why := s.mappedClipMatrix(ownerID, dir, n, dims)
		if mat != nil {
			return mat, ""
		}
		log.Printf("smart search: no cache file for %s (%s), reading the index", ownerID, why)
	}
	return s.heapClipMatrix(ownerID, n, dims)
}

// heapClipMatrix reads one owner's vectors into one allocation.
func (s *Store) heapClipMatrix(ownerID string, n, dims int) (*clipMatrix, string) {
	mat := &clipMatrix{owner: ownerID, n: n, dims: dims,
		ids:  make([]byte, n*clipMatrixIDStride),
		vecs: make([]int8, n*dims),
	}
	rows, err := s.reader().Query(`SELECT asset_id, vector FROM clip_index WHERE owner_id = ?`, ownerID)
	if err != nil {
		return nil, fmt.Sprintf("read failed: %v", err)
	}
	defer rows.Close()
	i := 0
	for rows.Next() {
		if i >= n {
			break
		}
		var id string
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, fmt.Sprintf("scan failed: %v", err)
		}
		if len(blob) != dims {
			continue
		}
		id = strings.TrimSpace(id)
		for len(id) < clipMatrixIDStride {
			id += " "
		}
		copy(mat.ids[i*clipMatrixIDStride:], id[:clipMatrixIDStride])
		// Decoded straight into the matrix: decodeInt8 built a 512-byte slice per
		// row, so a 221k-vector load allocated and threw away 221k of them.
		vec := mat.vecs[i*dims : (i+1)*dims]
		for j, b := range blob {
			vec[j] = int8(b)
		}
		i++
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Sprintf("read failed: %v", err)
	}
	if i != n {
		// The count and the read disagree (an index rebuild landed between them):
		// hand the memory back rather than keep a short matrix.
		mat.ids, mat.vecs = nil, nil
		return nil, fmt.Sprintf("read %d of %d vectors", i, n)
	}
	return mat, ""
}

// clipMatrixCacheDir is where this store keeps its cache file, or "" when it has
// no directory of its own: an in-memory database has nothing to cache, and a
// "file:" DSN is a connection string rather than a path.
func (s *Store) clipMatrixCacheDir() string {
	if s.path == "" || s.path == ":memory:" || strings.HasPrefix(s.path, "file:") {
		return ""
	}
	return filepath.Dir(s.path)
}

// clipMatrixCachePath names the cache file for one owner beside the database.
func clipMatrixCachePath(dir, ownerID string) string {
	return filepath.Join(dir, "clip-matrix-"+sanitizeOwnerForFile(ownerID)+".bin")
}

// sanitizeOwnerForFile turns an owner id into a filename-safe token. Ids are
// uuids in practice; anything else is folded to [A-Za-z0-9._-] and pinned to a
// short hash of the original when that folding loses information, so two owners
// can never share one cache file.
func sanitizeOwnerForFile(ownerID string) string {
	const maxLen = 64
	var b strings.Builder
	lossy := ownerID == ""
	for i := 0; i < len(ownerID) && b.Len() < maxLen; i++ {
		switch c := ownerID[i]; {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '-', c == '_', c == '.':
			b.WriteByte(c)
		default:
			b.WriteByte('_')
			lossy = true
		}
	}
	if len(ownerID) > maxLen {
		lossy = true
	}
	if lossy {
		return b.String() + "-" + sha256Hex(ownerID)[:12]
	}
	return b.String()
}

// clipMatrixSize is the exact byte length of a cache file for n vectors of dims.
func clipMatrixSize(n, dims int) int64 {
	return int64(clipMatrixHeaderSize) + int64(n)*clipMatrixIDStride + int64(n)*int64(dims)
}

// encodeClipMatrixHeader writes the 64-byte header, zeroing the reserved bytes.
func encodeClipMatrixHeader(dst []byte, n, dims int, builtAt int64) {
	for i := 0; i < clipMatrixHeaderSize; i++ {
		dst[i] = 0
	}
	copy(dst[0:8], clipMatrixMagic)
	binary.LittleEndian.PutUint32(dst[8:12], uint32(n))
	binary.LittleEndian.PutUint32(dst[12:16], uint32(dims))
	binary.LittleEndian.PutUint64(dst[16:24], uint64(builtAt))
	binary.LittleEndian.PutUint32(dst[24:28], uint32(clipMatrixIDStride))
}

// decodeClipMatrixHeader reads back what encodeClipMatrixHeader wrote. It reports
// false for anything it does not recognise, which is what makes a truncated or
// foreign file a rebuild rather than a misread.
func decodeClipMatrixHeader(src []byte) (n, dims int, builtAt int64, ok bool) {
	if len(src) < clipMatrixHeaderSize || string(src[0:8]) != clipMatrixMagic {
		return 0, 0, 0, false
	}
	if binary.LittleEndian.Uint32(src[24:28]) != clipMatrixIDStride {
		return 0, 0, 0, false
	}
	n = int(binary.LittleEndian.Uint32(src[8:12]))
	dims = int(binary.LittleEndian.Uint32(src[12:16]))
	builtAt = int64(binary.LittleEndian.Uint64(src[16:24]))
	return n, dims, builtAt, true
}

// mappedClipMatrix maps the owner's cache file, building it first when it is
// missing or describes a different index. A nil matrix means "no cache file",
// with the reason in the second return for the log.
func (s *Store) mappedClipMatrix(ownerID, dir string, n, dims int) (*clipMatrix, string) {
	builtAt := int64(0)
	if state, ok, err := s.ClipIndexState(); err == nil && ok {
		builtAt = state.BuiltAt.UnixNano()
	}
	path := clipMatrixCachePath(dir, ownerID)
	size := clipMatrixSize(n, dims)
	if mat := openMappedClipMatrix(ownerID, path, n, dims, builtAt, size); mat != nil {
		return mat, ""
	}
	if why := s.buildClipMatrixFile(ownerID, path, n, dims, builtAt, size); why != "" {
		return nil, why
	}
	if mat := openMappedClipMatrix(ownerID, path, n, dims, builtAt, size); mat != nil {
		return mat, ""
	}
	return nil, "the rebuilt cache file did not map"
}

// openMappedClipMatrix maps path when its size and header describe exactly this
// index, and returns nil for anything else.
func openMappedClipMatrix(owner, path string, n, dims int, builtAt, size int64) *clipMatrix {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() != size {
		return nil
	}
	mapped, err := mmapFile(f, size)
	if err != nil {
		return nil
	}
	hn, hd, hb, ok := decodeClipMatrixHeader(mapped)
	if !ok || hn != n || hd != dims || hb != builtAt {
		_ = munmapBytes(mapped)
		return nil
	}
	vecOff := clipMatrixHeaderSize + n*clipMatrixIDStride
	mat := &clipMatrix{owner: owner, n: n, dims: dims, mapped: mapped, path: path}
	mat.ids = mapped[clipMatrixHeaderSize:vecOff]
	if n*dims > 0 {
		// Zero copy: vecs is one flat n*dims view of the mapping, so the scan
		// streams the same contiguous run a heap matrix would have given it.
		mat.vecs = unsafe.Slice((*int8)(unsafe.Pointer(&mapped[vecOff])), n*dims)
	}
	return mat
}

// buildClipMatrixFile writes the cache file from clip_index and swaps it into
// place atomically, so an interrupted build leaves no half-written file for the
// next start to map. Rows stream in clipMatrixBuildBatch at a time, which is
// what keeps a 121 MB matrix from also needing 121 MB to build.
func (s *Store) buildClipMatrixFile(ownerID, path string, n, dims int, builtAt, size int64) string {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Sprintf("cache dir: %v", err)
	}
	tmp, err := os.CreateTemp(dir, ".clip-matrix-*.tmp")
	if err != nil {
		return fmt.Sprintf("cache temp: %v", err)
	}
	tmpPath := tmp.Name()
	discard := func() {
		tmp.Close()
		os.Remove(tmpPath)
	}
	if err := tmp.Truncate(size); err != nil {
		discard()
		return fmt.Sprintf("cache truncate: %v", err)
	}
	header := make([]byte, clipMatrixHeaderSize)
	encodeClipMatrixHeader(header, n, dims, builtAt)
	if _, err := tmp.WriteAt(header, 0); err != nil {
		discard()
		return fmt.Sprintf("cache header: %v", err)
	}

	rows, err := s.reader().Query(`SELECT asset_id, vector FROM clip_index WHERE owner_id = ?`, ownerID)
	if err != nil {
		discard()
		return fmt.Sprintf("cache read: %v", err)
	}
	ids := make([]byte, 0, clipMatrixBuildBatch*clipMatrixIDStride)
	vecs := make([]byte, 0, clipMatrixBuildBatch*dims)
	seen, batch := 0, 0
	// flush writes the rows buffered so far at their final offsets: ids at the
	// start of the id block, vectors past all of it.
	flush := func() string {
		if batch == 0 {
			return ""
		}
		start := int64(seen - batch)
		idOff := int64(clipMatrixHeaderSize) + start*clipMatrixIDStride
		vecOff := int64(clipMatrixHeaderSize) + int64(n)*clipMatrixIDStride + start*int64(dims)
		if _, err := tmp.WriteAt(ids, idOff); err != nil {
			return fmt.Sprintf("cache ids: %v", err)
		}
		if _, err := tmp.WriteAt(vecs, vecOff); err != nil {
			return fmt.Sprintf("cache vectors: %v", err)
		}
		ids, vecs, batch = ids[:0], vecs[:0], 0
		return ""
	}
	for rows.Next() {
		if seen >= n {
			break
		}
		var id string
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			rows.Close()
			discard()
			return fmt.Sprintf("cache scan: %v", err)
		}
		if len(blob) != dims {
			continue
		}
		id = strings.TrimSpace(id)
		for len(id) < clipMatrixIDStride {
			id += " "
		}
		ids = append(ids, id[:clipMatrixIDStride]...)
		vecs = append(vecs, blob...)
		seen++
		if batch++; batch == clipMatrixBuildBatch {
			if why := flush(); why != "" {
				rows.Close()
				discard()
				return why
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		discard()
		return fmt.Sprintf("cache read: %v", err)
	}
	if err := rows.Close(); err != nil {
		discard()
		return fmt.Sprintf("cache read: %v", err)
	}
	if why := flush(); why != "" {
		discard()
		return why
	}
	if seen != n {
		discard()
		return fmt.Sprintf("cache built %d of %d vectors", seen, n)
	}
	if err := tmp.Sync(); err != nil {
		discard()
		return fmt.Sprintf("cache sync: %v", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Sprintf("cache close: %v", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		os.Remove(tmpPath)
		return fmt.Sprintf("cache chmod: %v", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return fmt.Sprintf("cache rename: %v", err)
	}
	log.Printf("smart search: wrote %s, %d vectors of %d dims", path, n, dims)
	return ""
}

// clipMatrix returns the resident matrix for an owner, loading it on first use.
// A disabled owner stays disabled: the reason is logged once and remembered.
func (s *Store) clipMatrix(ownerID string) *clipMatrix {
	if s.clipMat == nil {
		return nil
	}
	// TryLock, not Lock: the load reads 121 MB off this box's disk and measured
	// 255 s on a restart. Holding the mutex for that would park every other
	// smart search behind it; instead the first query pays, and the rest answer
	// from the bucket index until the matrix exists.
	if !s.clipMat.mu.TryLock() {
		return nil
	}
	defer s.clipMat.mu.Unlock()
	if _, ok := s.clipMat.disabled[ownerID]; ok {
		return nil
	}
	if mat, ok := s.clipMat.matrices[ownerID]; ok {
		return mat
	}
	mat, why := s.loadClipMatrix(ownerID)
	if mat == nil {
		s.clipMat.disabled[ownerID] = why
		log.Printf("smart search: resident matrix unavailable for %s (%s), using the bucket index", ownerID, why)
		return nil
	}
	s.clipMat.matrices[ownerID] = mat
	return mat
}

// dropClipMatrix gives the memory back and disables the resident path for this
// owner, recording why. It is the guardrail's second half: reaching the cap is a
// reason to stop, not to try again on the next query.
func (s *Store) dropClipMatrix(ownerID, why string) {
	if s.clipMat == nil {
		return
	}
	s.clipMat.mu.Lock()
	mat := s.clipMat.matrices[ownerID]
	delete(s.clipMat.matrices, ownerID)
	s.clipMat.disabled[ownerID] = why
	s.clipMat.mu.Unlock()
	// Outside the state lock: release waits for any scan still reading the
	// matrix, and holding the map lock through that wait would stall every other
	// owner's search behind one eviction.
	if mat != nil {
		mat.release()
	}
	log.Printf("smart search: resident matrix dropped for %s (%s); the bucket index answers from here", ownerID, why)
	freeProcessMemory()
}

// invalidateClipMatrices drops every resident matrix and every cache file beside
// the database. A rebuilt clip_index changes both the ids and the vectors, so
// the in-process matrices and the on-disk images of them go stale together.
//
// An owner disabled for having no vectors is re-enabled here: searching a library
// before the first clip index was built is a normal cold start, and the rebuild
// is exactly what makes that owner loadable. Every other reason is a guardrail
// decision — the process is out of memory headroom, not out of vectors — and
// stays a one-way door for the life of the process.
func (s *Store) invalidateClipMatrices() {
	if s.clipMat == nil {
		return
	}
	s.clipMat.mu.Lock()
	stale := s.clipMat.matrices
	s.clipMat.matrices = map[string]*clipMatrix{}
	for ownerID, why := range s.clipMat.disabled {
		if why == clipMatrixNoVectors {
			delete(s.clipMat.disabled, ownerID)
		}
	}
	s.clipMat.mu.Unlock()
	for _, mat := range stale {
		mat.release()
	}
	// Any owner's rebuild moves clip_index_state.built_at, which invalidates every
	// owner's file, so they all go: the next search rebuilds the one it needs.
	if dir := s.clipMatrixCacheDir(); dir != "" {
		paths, err := filepath.Glob(filepath.Join(dir, "clip-matrix-*.bin"))
		if err != nil {
			log.Printf("smart search: list cache files in %s: %v", dir, err)
			return
		}
		for _, path := range paths {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				log.Printf("smart search: remove cache file %s: %v", path, err)
			}
		}
	}
}

// closeClipMatrices unmaps every resident matrix so Close returns with nothing
// mapped. Without it a shutdown would leave mappings behind in a process that is
// still finishing in-flight requests.
func (s *Store) closeClipMatrices() {
	if s.clipMat == nil {
		return
	}
	s.clipMat.mu.Lock()
	held := s.clipMat.matrices
	s.clipMat.matrices = map[string]*clipMatrix{}
	s.clipMat.mu.Unlock()
	for _, mat := range held {
		mat.release()
	}
}

// SmartSearchResident scores every resident vector for this owner and orders the
// shortlist by exact cosine. It reports false when the resident path is
// unavailable, which is the caller's cue to use the bucket index.
func (s *Store) SmartSearchResident(ownerID string, textEmbedding []float32, limit int) ([]string, bool) {
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	mat := s.clipMatrix(ownerID)
	if mat == nil || len(textEmbedding) != mat.dims {
		return nil, false
	}
	query := quantize(normalizeVector(textEmbedding))

	// One pass over the whole library: 512 int8 multiply-adds per vector, keeping
	// the best clipMatrixShortlist in a bounded heap. The read lock is what keeps
	// this scan off a mapping an eviction or a rebuild is about to unmap: release
	// takes the write side and so waits for the scan instead of freeing pages
	// under it.
	mat.mu.RLock()
	if mat.n == 0 || len(mat.vecs) != mat.n*mat.dims {
		// Released between clipMatrix() handing it over and this lock: answer from
		// the bucket index rather than a matrix that has no data left.
		mat.mu.RUnlock()
		return nil, false
	}
	best := &clipScoreHeap{}
	for i := 0; i < mat.n; i++ {
		score := dotInt8(query, mat.vecAt(i))
		if best.len() < clipMatrixShortlist {
			heap.Push(best, clipScored{score: score, index: i})
			continue
		}
		if score > best.peek().score {
			best.items[0] = clipScored{score: score, index: i}
			heap.Fix(best, 0)
		}
	}
	cands := make([]clipCandidate, 0, best.len())
	for _, item := range best.items {
		cands = append(cands, clipCandidate{assetID: mat.idAt(item.index), score: item.score})
	}
	mat.mu.RUnlock()

	if ids, err := s.rescoreClipCandidates(cands, textEmbedding, limit); err == nil && len(ids) > 0 {
		s.checkClipMatrixRSS(ownerID)
		return ids, true
	}
	// The shortlist could not be rescored: answer from the quantised order rather
	// than fail, and let the guardrail decide whether the matrix stays.
	sortScoredCandidates(cands)
	out := make([]string, 0, limit)
	for _, c := range cands {
		out = append(out, c.assetID)
		if len(out) == limit {
			break
		}
	}
	s.checkClipMatrixRSS(ownerID)
	return out, true
}

// checkClipMatrixRSS is the cheap half of the guardrail, run after each resident
// query: RSS is one file read, and crossing the limit drops the matrix.
func (s *Store) checkClipMatrixRSS(ownerID string) {
	rss := processRSS()
	if rss <= 0 || rss < clipMatrixLimit {
		return
	}
	s.dropClipMatrix(ownerID, fmt.Sprintf("resident RSS %s reached the %s limit", floatMB(rss), floatMB(clipMatrixLimit)))
}

// clipScored is one shortlisted vector: its int8 score and where it lives.
type clipScored struct {
	score int32
	index int
}

// clipScoreHeap keeps the best scores on top as a min-heap: the smallest of the
// kept shortlist is what a new score has to beat.
type clipScoreHeap struct{ items []clipScored }

func (h *clipScoreHeap) Len() int           { return len(h.items) }
func (h *clipScoreHeap) Less(i, j int) bool { return h.items[i].score < h.items[j].score }
func (h *clipScoreHeap) Swap(i, j int)      { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *clipScoreHeap) Push(x any)         { h.items = append(h.items, x.(clipScored)) }
func (h *clipScoreHeap) len() int           { return len(h.items) }
func (h *clipScoreHeap) peek() clipScored   { return h.items[0] }
func (h *clipScoreHeap) Pop() any {
	old := h.items
	n := len(old)
	x := old[n-1]
	h.items = old[:n-1]
	return x
}

// sortScoredCandidates orders the quantised shortlist best-first, which is the
// fallback when the float32 vectors cannot be read.
func sortScoredCandidates(c []clipCandidate) {
	sort.Slice(c, func(i, j int) bool { return c[i].score > c[j].score })
}

// freeProcessMemory returns the dropped matrix to the operating system, so a
// process that hit its cap actually shrinks rather than holding a 113 MB hole.
func freeProcessMemory() {
	runtime.GC()
	debug.FreeOSMemory()
}
