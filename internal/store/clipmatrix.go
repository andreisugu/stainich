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
//   - if it cannot be loaded, the search falls back to the bucket index and says
//     so in one line — a query never fails because the cache did;
//   - if the process reaches clipMatrixLimit (90% of the unit's cap) the
//     matrix is dropped and the resident path is disabled for the life of the
//     process, with the reason logged. The cap exists so the box survives, and
//     an OOM is worse than 5/10 recall.

import (
	"container/heap"
	"fmt"
	"log"
	"os"
	"runtime"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
)

const (
	// clipMatrixShortlist is how many candidates are rescored exactly. The scan
	// nominates them from int8 codes; the answer is then ordered by float32
	// cosine, so the shortlist only has to contain the true top-10 — 128 does.
	clipMatrixShortlist = 128
)

// clipMatrixLimit is where the resident path gives the memory back: 90% of the
// service's 402,653,184-byte MemoryMax. A var so the guardrail can be tested
// without waiting for a box to fill up.
var clipMatrixLimit int64 = 360 << 20

// clipMatrix is one owner's quantised vectors, flat: dims bytes per vector, 36
// bytes per asset id, two allocations for the whole library.
type clipMatrix struct {
	owner string
	n     int
	dims  int
	ids   []byte
	vecs  []int8
}

func (m *clipMatrix) idAt(i int) string {
	return strings.TrimSpace(string(m.ids[i*36 : (i+1)*36]))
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

// loadClipMatrix reads one owner's vectors into one allocation and enforces the
// memory guardrail. It returns nil and a reason when the matrix must not be kept.
func (s *Store) loadClipMatrix(ownerID string) (*clipMatrix, string) {
	var n, dims int
	if err := s.reader().QueryRow(`SELECT COUNT(*), COALESCE(MIN(LENGTH(vector)), 0)
		FROM clip_index WHERE owner_id = ?`, ownerID).Scan(&n, &dims); err != nil {
		return nil, fmt.Sprintf("count failed: %v", err)
	}
	if n == 0 || dims == 0 {
		return nil, "no vectors"
	}
	want := int64(n*dims) + int64(n*36)
	if rss := processRSS(); rss > 0 && rss+want > clipMatrixLimit {
		return nil, fmt.Sprintf("would need %s on top of %s", floatMB(want), floatMB(rss))
	}

	mat := &clipMatrix{owner: ownerID, n: n, dims: dims,
		ids:  make([]byte, n*36),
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
		for len(id) < 36 {
			id += " "
		}
		copy(mat.ids[i*36:], id[:36])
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

	// The read itself can push the process past the cap; check with the matrix
	// resident and drop it if it did.
	if rss := processRSS(); rss > clipMatrixLimit {
		mat.ids, mat.vecs = nil, nil
		return nil, fmt.Sprintf("resident RSS %s is over the %s limit", floatMB(rss), floatMB(clipMatrixLimit))
	}
	log.Printf("smart search: resident int8 matrix %s, %d vectors of %d dims",
		floatMB(int64(len(mat.vecs))), mat.n, mat.dims)
	return mat, ""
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
	if mat, ok := s.clipMat.matrices[ownerID]; ok {
		mat.ids, mat.vecs = nil, nil
		delete(s.clipMat.matrices, ownerID)
	}
	s.clipMat.disabled[ownerID] = why
	s.clipMat.mu.Unlock()
	log.Printf("smart search: resident matrix dropped for %s (%s); the bucket index answers from here", ownerID, why)
	freeProcessMemory()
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
	// the best clipMatrixShortlist in a bounded heap.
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
