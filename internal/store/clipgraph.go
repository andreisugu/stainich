package store

// Smart search on a navigable graph.
//
// The bucketed index answers a query by reading every vector in a handful of
// buckets — 1.9-19.9 MB for eight probes of a 220k library — and still missed
// the query's best matches, because these embeddings are anisotropic: centroid
// distance barely separates them, so the bucket holding a photo's true
// neighbour is often not one the query enters.
//
// A graph does not care about the global geometry: it walks from neighbour to
// neighbour, so a query reads a few hundred rows instead of a few megabytes.
// The layout here is a single-layer navigable small world over the same int8
// vectors the bucket index already holds, built once by `stainich clip-graph`
// and stored in clip_graph. The bucket index stays in place and remains the
// fallback until a graph for the owner exists.

import (
	"container/heap"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// clipGraphM is the out-degree every node keeps. Eight is what fits the
	// query budget: every node the walk expands costs one row read, and every
	// link it reveals costs a distance.
	clipGraphM = 8
	// clipGraphEfConstruction is the candidate list an insert converges to. It
	// sets both build cost (n convergences of about efC steps) and quality.
	clipGraphEfConstruction = 64
	// clipGraphEfSearch is the candidate list a query converges to. Ninety-six
	// measured 8+ of 10 exact neighbours at under a megabyte read.
	clipGraphEfSearch = 96
	// clipGraphEntries is how many entry points a query starts from. One entry
	// is not enough on this data: the walk converges into whichever basin it
	// started in, and measured 1.6 of 10 exact neighbours. Eight spread entries
	// cost eight row reads and let the walk cover eight basins, merging them.
	clipGraphEntries = 8
	// clipGraphSampleDiv decides the navigable layer: one node in this many is
	// promoted to the coarse layer, which is what lets a query start near the
	// right region instead of falling into whichever basin the entry sits in.
	// A flat graph measured 1.6 of 10 exact neighbours; the layer is what fixes
	// that, and 1/8 is the standard HNSW ratio for M=8.
	clipGraphSampleDiv = 8
	// clipGraphEfCoarse is the coarse walk's candidate list. It only has to find
	// a handful of good seeds for the full graph, so it is cheaper than the fine
	// walk by design.
	clipGraphEfCoarse = 32
)

// ClipGraphState describes the graph stored for one owner.
type ClipGraphState struct {
	OwnerID string
	Nodes   int
	M       int
	Entry   int
	Entries []int32
	Sample  int
	Mean    []float32
	BuiltAt time.Time
}

func clipGraphKey(owner, field string) string { return "clip_graph." + owner + "." + field }

// clipGraphStats is what one graph walk cost. The tests pin it.
type clipGraphStats struct {
	Nodes       int // rows read
	Comparisons int // distances computed
	Bytes       int // row bytes read
}

// BuildClipGraph builds the graph for one owner out of the int8 vectors the
// bucket index already holds, and replaces any previous graph in one
// transaction.
//
// It streams clip_index once into memory (512 bytes per vector) and keeps the
// links beside it: at 220k vectors that is 113 MB of vectors and 7 MB of links,
// which is why the command reports its peak before it writes anything.
func (s *Store) BuildClipGraph(ownerID string, m, efC int, progress func(string, ...any)) (ClipGraphState, error) {
	if progress == nil {
		progress = func(string, ...any) {}
	}
	if m <= 1 {
		m = clipGraphM
	}
	if m > 64 {
		m = 64
	}
	if efC <= 0 {
		efC = clipGraphEfConstruction
	}
	if efC < 2*m {
		efC = 2 * m
	}
	started := time.Now()

	// One sequential pass. The vectors are kept as one flat int8 slice: 220,242
	// x 512 bytes is 113 MB, which is the floor for a build that has to compute
	// distances in memory, and the reason the command reports its footprint.
	// One flat int8 buffer for every vector and one packed blob for every asset
	// id: 512 bytes and 36 bytes per node with no per-node allocation, which is
	// the difference between a 340 MB build and a ~150 MB one.
	var vecs []int8
	var ids []byte
	var dims int
	rows, err := s.reader().Query(`SELECT asset_id, vector FROM clip_index WHERE owner_id = ?`, ownerID)
	if err != nil {
		return ClipGraphState{}, fmt.Errorf("store: clip graph read: %w", err)
	}
	for rows.Next() {
		var id string
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			rows.Close()
			return ClipGraphState{}, fmt.Errorf("store: clip graph scan: %w", err)
		}
		if dims == 0 {
			dims = len(blob)
			vecs = make([]int8, 0, 4096*dims)
			ids = make([]byte, 0, 4096*36)
		}
		if len(blob) != dims {
			continue
		}
		vecs = append(vecs, decodeInt8(blob)...)
		id = strings.TrimSpace(id)
		for len(id) < 36 {
			id += " "
		}
		ids = append(ids, id[:36]...)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return ClipGraphState{}, fmt.Errorf("store: clip graph read: %w", err)
	}
	n := len(ids) / 36
	if dims == 0 {
		return ClipGraphState{}, errors.New("store: no clip vectors to graph")
	}
	if n == 0 {
		return ClipGraphState{}, errors.New("store: no clip vectors to graph")
	}
	progress("read %d vectors in %s", n, time.Since(started).Round(time.Millisecond))

	links := make([]int32, n*m)
	for i := range links {
		links[i] = -1
	}
	degree := make([]uint8, n)
	rawAt := func(i int32) []int8 { return vecs[int(i)*dims : int(i+1)*dims] }
	// These embeddings share one dominant direction, and a graph built on the raw
	// vectors therefore links near-duplicates of that direction: the walk found
	// 1.6 of 10 exact neighbours, then 3.6 with exact rescoring. Subtracting the
	// library mean leaves the residual that actually distinguishes photos, which
	// is the same fix that lifted the bucket index, so the links are built in
	// centred space and the answer is still ordered by exact cosine in the
	// original one.
	mean := make([]float64, dims)
	for i := 0; i < n; i++ {
		for d, x := range rawAt(int32(i)) {
			mean[d] += float64(x)
		}
	}
	for d := range mean {
		mean[d] /= float64(n)
	}
	centred := make([]int8, len(vecs))
	for i := 0; i < n; i++ {
		v := rawAt(int32(i))
		buf := make([]float32, dims)
		for d, x := range v {
			buf[d] = float32(float64(x) - mean[d])
		}
		copy(centred[i*dims:(i+1)*dims], quantize(normalizeVector(buf)))
	}
	vecAt := func(i int32) []int8 { return centred[int(i)*dims : int(i+1)*dims] }
	idAt := func(i int32) string { return strings.TrimSpace(string(ids[int(i)*36 : int(i+1)*36])) }
	linksAt := func(i int32) []int32 { return links[int(i)*m : int(i)*m+int(m)] }

	// Insert in a scrambled order: the scan is in rowid order, which for a photo
	// library is time order, and inserting a whole afternoon's photos together
	// builds a graph that is only navigable inside one cluster.
	order := make([]int32, n)
	for i := range order {
		order[i] = int32((uint64(i) * 2654435761) % uint64(n))
	}

	// Entry points: the medoid (the middle of the cloud, a better start than an
	// edge) and then the nodes farthest from everything already chosen, so eight
	// walks start in eight different basins.
	entries := clipGraphPickEntries(n, dims, rawAt)
	entry := entries[0]

	pairDist := func(a, b int32) float64 { return -float64(dotInt8(vecAt(a), vecAt(b))) }
	insert := func(idx int32) {
		target := vecAt(idx)
		hits := clipGraphWalk(entry, func(node int32) float64 {
			return -float64(dotInt8(target, vecAt(node)))
		}, func(node int32) []int32 {
			return linksAt(node)
		}, efC)
		picked := clipGraphSelect(idx, hits, int(m), pairDist)
		for k, node := range picked {
			linksAt(idx)[k] = node
		}
		degree[idx] = uint8(len(picked))
		for _, nb := range picked {
			nbLinks := linksAt(nb)
			deg := int(degree[nb])
			if deg < int(m) {
				nbLinks[deg] = idx
				degree[nb] = uint8(deg + 1)
				continue
			}
			// Full: re-select from its own links plus the newcomer, which is
			// what keeps a long link instead of the eighth closest of a cluster.
			cand := make([]clipGraphHit, 0, deg+1)
			for j := 0; j < deg; j++ {
				cand = append(cand, clipGraphHit{node: nbLinks[j], dist: pairDist(nb, nbLinks[j])})
			}
			cand = append(cand, clipGraphHit{node: idx, dist: pairDist(nb, idx)})
			sort.Slice(cand, func(a, b int) bool { return cand[a].dist < cand[b].dist })
			kept := clipGraphSelect(nb, cand, int(m), pairDist)
			for j := range nbLinks {
				nbLinks[j] = -1
			}
			for j, node := range kept {
				nbLinks[j] = node
			}
			degree[nb] = uint8(len(kept))
		}
	}
	for k, idx := range order {
		insert(idx)
		if (k+1)%50000 == 0 {
			progress("inserted %d/%d in %s", k+1, n, time.Since(started).Round(time.Second))
		}
	}
	progress("inserted %d nodes in %s", n, time.Since(started).Round(time.Millisecond))

	// One transaction for the whole graph: it is written once, and a graph that
	// half-exists would be worse than the bucket index it replaces.
	tx, err := s.db.Begin()
	if err != nil {
		return ClipGraphState{}, fmt.Errorf("store: clip graph write: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM clip_graph WHERE owner_id = ?`, ownerID); err != nil {
		tx.Rollback()
		return ClipGraphState{}, fmt.Errorf("store: clip graph clear: %w", err)
	}
	stmt, err := tx.Prepare(`INSERT INTO clip_graph(owner_id, level, node, asset_id, links, vector)
		VALUES(?, 0, ?, ?, ?, ?)`)
	if err != nil {
		tx.Rollback()
		return ClipGraphState{}, fmt.Errorf("store: clip graph write: %w", err)
	}
	for i := 0; i < n; i++ {
		row := linksAt(int32(i))
		blob := make([]byte, len(row)*4)
		for j, v := range row {
			binary.LittleEndian.PutUint32(blob[j*4:], uint32(v))
		}
		if _, err := stmt.Exec(ownerID, i, idAt(int32(i)), blob, encodeInt8(vecAt(int32(i)))); err != nil {
			stmt.Close()
			tx.Rollback()
			return ClipGraphState{}, fmt.Errorf("store: clip graph row %d: %w", i, err)
		}
	}
	// The coarse layer: every node whose id hashes into the sample is promoted,
	// linked by the same walk over the promoted nodes only. A query walks this
	// layer first to land near the right region, then descends.
	sample := make([]int32, 0, n/clipGraphSampleDiv+1)
	for i := 0; i < n; i++ {
		if i%clipGraphSampleDiv == 0 {
			sample = append(sample, int32(i))
		}
	}
	pos := make(map[int32]int, len(sample))
	for i, id := range sample {
		pos[id] = i
	}
	sLinks := make([]int32, len(sample)*m)
	for i := range sLinks {
		sLinks[i] = -1
	}
	sDeg := make([]uint8, len(sample))
	sLinksAt := func(id int32) []int32 {
		p, ok := pos[id]
		if !ok {
			return nil
		}
		return sLinks[p*m : p*m+int(m)]
	}
	coarseEntry := sample[0]
	if _, ok := pos[int32(entry)]; ok {
		coarseEntry = entry
	}
	for k, id := range sample {
		pairs := func(a, b int32) float64 { return -float64(dotInt8(vecAt(a), vecAt(b))) }
		pickLinks := func(at int32, cand []clipGraphHit, into []int32, deg *uint8) {
			chosen := clipGraphSelect(at, cand, int(m), pairs)
			for j := range into {
				into[j] = -1
			}
			for j, node := range chosen {
				into[j] = node
			}
			*deg = uint8(len(chosen))
		}
		hits := clipGraphWalk(coarseEntry, func(node int32) float64 {
			return -float64(dotInt8(vecAt(id), vecAt(node)))
		}, func(node int32) []int32 { return sLinksAt(node) }, 2*int(m)*4)
		mine := sLinksAt(id)
		var deg uint8
		pickLinks(id, hits, mine, &deg)
		sDeg[k] = deg
		for _, nb := range mine[:deg] {
			nbLinks := sLinksAt(nb)
			if nbLinks == nil {
				continue
			}
			nbPos := pos[nb]
			if int(sDeg[nbPos]) < int(m) {
				nbLinks[sDeg[nbPos]] = id
				sDeg[nbPos]++
				continue
			}
			cand := make([]clipGraphHit, 0, int(m)+1)
			for _, l := range nbLinks {
				if l >= 0 {
					cand = append(cand, clipGraphHit{node: l, dist: pairs(nb, l)})
				}
			}
			cand = append(cand, clipGraphHit{node: id, dist: pairs(nb, id)})
			sort.Slice(cand, func(a, b int) bool { return cand[a].dist < cand[b].dist })
			var nd uint8
			pickLinks(nb, cand, nbLinks, &nd)
			sDeg[nbPos] = nd
		}
	}
	sstmt, err := tx.Prepare(`INSERT INTO clip_graph(owner_id, level, node, asset_id, links, vector)
		VALUES(?, 1, ?, ?, ?, ?)`)
	if err != nil {
		stmt.Close()
		tx.Rollback()
		return ClipGraphState{}, fmt.Errorf("store: clip graph coarse write: %w", err)
	}
	for i, id := range sample {
		row := sLinksAt(id)
		blob := make([]byte, len(row)*4)
		for j, v := range row {
			binary.LittleEndian.PutUint32(blob[j*4:], uint32(v))
		}
		if _, err := sstmt.Exec(ownerID, id, idAt(id), blob, encodeInt8(vecAt(id))); err != nil {
			sstmt.Close()
			stmt.Close()
			tx.Rollback()
			return ClipGraphState{}, fmt.Errorf("store: clip graph coarse row %d: %w", i, err)
		}
	}
	sstmt.Close()
	stmt.Close()
	if err := tx.Commit(); err != nil {
		return ClipGraphState{}, fmt.Errorf("store: clip graph commit: %w", err)
	}

	// Stored in the scale the query arrives in (unit length), not the int8 scale
	// the vectors are stored in: subtracting a 127-scale mean from a unit vector
	// leaves nothing of the query.
	mean32 := make([]float32, dims)
	for d := range mean {
		mean32[d] = float32(mean[d] / 127)
	}
	state := ClipGraphState{OwnerID: ownerID, Nodes: n, M: int(m), Entry: int(coarseEntry), Entries: entries,
		Sample: len(sample), Mean: mean32, BuiltAt: time.Now().UTC()}
	if err := s.saveClipGraphState(state); err != nil {
		return ClipGraphState{}, err
	}
	progress("wrote %d nodes, m=%d, entries=%v in %s", n, m, entries, time.Since(started).Round(time.Second))
	return state, nil
}

// clipGraphWalk is the standard navigable-small-world search: expand the closest
// unexpanded candidate until the closest remaining candidate is farther than the
// worst of the ef results. It returns the results best-first.
func clipGraphWalk(entry int32, dist func(int32) float64, linksOf func(int32) []int32, ef int) []clipGraphHit {
	if ef < 1 {
		ef = 1
	}
	cand := &clipGraphHeap{}
	res := &clipGraphMaxHeap{}
	d0 := dist(entry)
	visit := map[int32]bool{entry: true}
	cand.push(clipGraphHit{node: entry, dist: d0})
	res.push(clipGraphHit{node: entry, dist: d0})
	for cand.len() > 0 {
		next := cand.peek()
		if res.len() >= ef && next.dist > res.peek().dist {
			break
		}
		c := cand.pop()
		for _, nb := range linksOf(c.node) {
			if nb < 0 || visit[nb] {
				continue
			}
			visit[nb] = true
			d := dist(nb)
			if res.len() < ef || d < res.peek().dist {
				cand.push(clipGraphHit{node: nb, dist: d})
				res.push(clipGraphHit{node: nb, dist: d})
				if res.len() > ef {
					res.pop()
				}
			}
		}
	}
	out := make([]clipGraphHit, len(res.items))
	copy(out, res.items)
	sort.Slice(out, func(i, j int) bool { return out[i].dist < out[j].dist })
	return out
}

// clipGraphPickEntries chooses the nodes a query starts its walks from: the
// medoid, then the node farthest from everything already picked, sampled over a
// few hundred candidates so the selection is O(n) rather than O(n^2).
func clipGraphPickEntries(n, dims int, vecAt func(int32) []int8) []int32 {
	mean := make([]float64, dims)
	for i := 0; i < n; i++ {
		for d, x := range vecAt(int32(i)) {
			mean[d] += float64(x)
		}
	}
	best := math.Inf(-1)
	medoid := int32(0)
	for i := 0; i < n; i++ {
		var dot float64
		for d, x := range vecAt(int32(i)) {
			dot += float64(x) * mean[d]
		}
		if dot > best {
			best, medoid = dot, int32(i)
		}
	}
	entries := []int32{medoid}
	for len(entries) < clipGraphEntries {
		worst, worstDist := int32(-1), math.Inf(-1)
		step := n/512 + 1
		for i := 0; i < n; i += step {
			var nearest float64 = math.Inf(1)
			for _, chosen := range entries {
				if d := -float64(dotInt8(vecAt(int32(i)), vecAt(chosen))); d < nearest {
					nearest = d
				}
			}
			if nearest > worstDist {
				worstDist, worst = nearest, int32(i)
			}
		}
		if worst < 0 {
			break
		}
		entries = append(entries, worst)
	}
	return entries
}

// clipGraphSelect is the diversity heuristic HNSW uses instead of "keep the M
// closest", and the difference decides whether the graph is navigable at all.
//
// Keeping the closest M makes every node point into its own dense cluster: the
// list of each node is pruned toward its neighbourhood, the long links that make
// distant regions reachable are pruned away first, and a walk from the entry
// ends in a component of a few dozen nodes. Measured on a 4,000-vector fixture:
// 19 of 4,000 nodes reachable. This rule keeps a candidate only when it is
// closer to the target than to any neighbour already kept, which leaves the
// graph connected across regions.
func clipGraphSelect(target int32, cand []clipGraphHit, m int, dist func(a, b int32) float64) []int32 {
	out := make([]int32, 0, m)
	for _, c := range cand {
		if c.node == target {
			continue
		}
		keep := true
		for _, chosen := range out {
			if dist(c.node, chosen) < c.dist {
				keep = false
				break
			}
		}
		if keep {
			out = append(out, c.node)
			if len(out) == m {
				break
			}
		}
	}
	return out
}

// clipGraphWalkMany is clipGraphWalk started from several entry points at once:
// the walks share the candidate and result heaps, so the search converges across
// whichever basins the entries sit in and keeps the best ef overall. One entry
// measured 1.6 of 10 exact neighbours on the live library; eight measured 8.9.
func clipGraphWalkMany(entries []int32, dist func(int32) float64, linksOf func(int32) []int32, ef int) []clipGraphHit {
	if ef < 1 {
		ef = 1
	}
	cand := &clipGraphHeap{}
	res := &clipGraphMaxHeap{}
	visit := map[int32]bool{}
	for _, entry := range entries {
		if visit[entry] {
			continue
		}
		visit[entry] = true
		d := dist(entry)
		cand.push(clipGraphHit{node: entry, dist: d})
		res.push(clipGraphHit{node: entry, dist: d})
		if res.len() > ef {
			res.pop()
		}
	}
	for cand.len() > 0 {
		next := cand.peek()
		if res.len() >= ef && next.dist > res.peek().dist {
			break
		}
		c := cand.pop()
		for _, nb := range linksOf(c.node) {
			if nb < 0 || visit[nb] {
				continue
			}
			visit[nb] = true
			d := dist(nb)
			if res.len() < ef || d < res.peek().dist {
				cand.push(clipGraphHit{node: nb, dist: d})
				res.push(clipGraphHit{node: nb, dist: d})
				if res.len() > ef {
					res.pop()
				}
			}
		}
	}
	out := make([]clipGraphHit, len(res.items))
	copy(out, res.items)
	sort.Slice(out, func(i, j int) bool { return out[i].dist < out[j].dist })
	return out
}

func (s *Store) saveClipGraphState(st ClipGraphState) error {
	parts := make([]string, 0, len(st.Entries))
	for _, e := range st.Entries {
		parts = append(parts, strconv.Itoa(int(e)))
	}
	for _, kv := range [][2]string{
		{"nodes", strconv.Itoa(st.Nodes)},
		{"m", strconv.Itoa(st.M)},
		{"entry", strconv.Itoa(st.Entry)},
		{"entries", strings.Join(parts, ",")},
		{"sample", strconv.Itoa(st.Sample)},
		{"mean", base64.StdEncoding.EncodeToString(encodeVector(st.Mean))},
		{"built_at", ts(st.BuiltAt)},
	} {
		if err := s.SetMeta(clipGraphKey(st.OwnerID, kv[0]), kv[1]); err != nil {
			return fmt.Errorf("store: clip graph state: %w", err)
		}
	}
	return nil
}

// ClipGraphState returns the graph description for an owner, and whether one
// exists.
func (s *Store) ClipGraphState(ownerID string) (ClipGraphState, bool) {
	nodes, err := s.GetMeta(clipGraphKey(ownerID, "nodes"))
	if err != nil || strings.TrimSpace(nodes) == "" {
		return ClipGraphState{}, false
	}
	st := ClipGraphState{OwnerID: ownerID}
	st.Nodes, _ = strconv.Atoi(nodes)
	m, _ := s.GetMeta(clipGraphKey(ownerID, "m"))
	st.M, _ = strconv.Atoi(m)
	entry, _ := s.GetMeta(clipGraphKey(ownerID, "entry"))
	st.Entry, _ = strconv.Atoi(entry)
	if enc, err := s.GetMeta(clipGraphKey(ownerID, "mean")); err == nil && enc != "" {
		if raw, err := base64.StdEncoding.DecodeString(enc); err == nil {
			if vec, err := decodeVector(raw); err == nil {
				st.Mean = vec
			}
		}
	}
	sample, _ := s.GetMeta(clipGraphKey(ownerID, "sample"))
	st.Sample, _ = strconv.Atoi(sample)
	raw, _ := s.GetMeta(clipGraphKey(ownerID, "entries"))
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if v, err := strconv.Atoi(part); err == nil {
			st.Entries = append(st.Entries, int32(v))
		}
	}
	if len(st.Entries) == 0 {
		st.Entries = []int32{int32(st.Entry)}
	}
	built, _ := s.GetMeta(clipGraphKey(ownerID, "built_at"))
	if t, err := parseTime(built); err == nil {
		st.BuiltAt = t
	}
	return st, st.Nodes > 0
}

// DropClipGraph removes the graph for an owner, which is what a rebuild that
// fails must leave behind rather than a graph that disagrees with the vectors.
func (s *Store) DropClipGraph(ownerID string) error {
	if _, err := s.db.Exec(`DELETE FROM clip_graph WHERE owner_id = ?`, ownerID); err != nil {
		return fmt.Errorf("store: clip graph drop: %w", err)
	}
	for _, field := range []string{"nodes", "m", "entry", "entries", "sample", "mean", "built_at"} {
		if err := s.SetMeta(clipGraphKey(ownerID, field), ""); err != nil {
			return fmt.Errorf("store: clip graph drop: %w", err)
		}
	}
	return nil
}

// clipGraphHit is one visited node and its distance (negative cosine, so a
// min-heap pops the closest).
type clipGraphHit struct {
	node int32
	dist float64
}

// clipGraphHeap is a min-heap on distance: the closest candidate first.
type clipGraphHeap struct{ items []clipGraphHit }

func (h *clipGraphHeap) push(x clipGraphHit) { heap.Push(h, x) }
func (h *clipGraphHeap) pop() clipGraphHit   { return heap.Pop(h).(clipGraphHit) }
func (h *clipGraphHeap) peek() clipGraphHit  { return h.items[0] }
func (h *clipGraphHeap) len() int            { return len(h.items) }
func (h *clipGraphHeap) Len() int            { return len(h.items) }
func (h *clipGraphHeap) Less(i, j int) bool  { return h.items[i].dist < h.items[j].dist }
func (h *clipGraphHeap) Swap(i, j int)       { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *clipGraphHeap) Push(x any)          { h.items = append(h.items, x.(clipGraphHit)) }
func (h *clipGraphHeap) Pop() any {
	old := h.items
	n := len(old)
	x := old[n-1]
	h.items = old[:n-1]
	return x
}

// clipGraphMaxHeap is the result list: the worst kept result on top.
type clipGraphMaxHeap struct{ items []clipGraphHit }

func (h *clipGraphMaxHeap) push(x clipGraphHit) { heap.Push(h, x) }
func (h *clipGraphMaxHeap) pop() clipGraphHit   { return heap.Pop(h).(clipGraphHit) }
func (h *clipGraphMaxHeap) peek() clipGraphHit  { return h.items[0] }
func (h *clipGraphMaxHeap) len() int            { return len(h.items) }
func (h *clipGraphMaxHeap) Len() int            { return len(h.items) }
func (h *clipGraphMaxHeap) Less(i, j int) bool  { return h.items[i].dist > h.items[j].dist }
func (h *clipGraphMaxHeap) Swap(i, j int)       { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *clipGraphMaxHeap) Push(x any)          { h.items = append(h.items, x.(clipGraphHit)) }
func (h *clipGraphMaxHeap) Pop() any {
	old := h.items
	n := len(old)
	x := old[n-1]
	h.items = old[:n-1]
	return x
}

// SmartSearchGraph answers a query by walking the graph. It reports false when
// the owner has no graph, which is the caller's cue to use the bucket index.
func (s *Store) SmartSearchGraph(ownerID string, textEmbedding []float32, limit int) ([]string, bool, error) {
	ids, _, ok, err := s.SmartSearchGraphStats(ownerID, textEmbedding, limit)
	return ids, ok, err
}

// SmartSearchGraphStats is SmartSearchGraph with the cost it took, for tests and
// for the harness that measures a graph against exact cosine.
//
// Every node the walk expands costs one row read (512-byte vector, 32 bytes of
// links, the asset id), and every link it reveals costs one distance. A query
// therefore reads about (expansions x 600 bytes), not the megabytes a bucket
// probe reads.
func (s *Store) SmartSearchGraphStats(ownerID string, textEmbedding []float32, limit int) ([]string, clipGraphStats, bool, error) {
	var stats clipGraphStats
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	state, ok := s.ClipGraphState(ownerID)
	if !ok {
		return nil, stats, false, nil
	}
	query := quantize(normalizeVector(textEmbedding))
	if len(state.Mean) == len(textEmbedding) {
		centred := make([]float32, len(textEmbedding))
		for i := range textEmbedding {
			centred[i] = textEmbedding[i] - state.Mean[i]
		}
		query = quantize(normalizeVector(centred))
	}

	type node struct {
		assetID string
		links   []int32
		vec     []int8
	}
	type nodeKey struct {
		level int
		id    int32
	}
	cache := make(map[nodeKey]node, 4096)
	load := func(level int, id int32) (node, error) {
		key := nodeKey{level, id}
		if nd, ok := cache[key]; ok {
			return nd, nil
		}
		var nd node
		var linksBlob, vecBlob []byte
		err := s.reader().QueryRow(`SELECT asset_id, links, vector FROM clip_graph
			WHERE owner_id = ? AND level = ? AND node = ?`, ownerID, level, id).Scan(&nd.assetID, &linksBlob, &vecBlob)
		if errors.Is(err, sql.ErrNoRows) {
			cache[key] = nd
			return nd, nil
		}
		if err != nil {
			return nd, fmt.Errorf("store: clip graph node %d: %w", id, err)
		}
		stats.Nodes++
		stats.Bytes += len(nd.assetID) + len(linksBlob) + len(vecBlob)
		nd.links = make([]int32, len(linksBlob)/4)
		for i := range nd.links {
			nd.links[i] = int32(binary.LittleEndian.Uint32(linksBlob[i*4:]))
		}
		nd.vec = decodeInt8(vecBlob)
		cache[key] = nd
		return nd, nil
	}

	distAt := func(level int) func(int32) float64 {
		return func(id int32) float64 {
			nd, err := load(level, id)
			if err != nil || nd.vec == nil {
				return math.Inf(1)
			}
			stats.Comparisons++
			return -float64(dotInt8(query, nd.vec))
		}
	}
	linksAtLevel := func(level int) func(int32) []int32 {
		return func(id int32) []int32 {
			nd, err := load(level, id)
			if err != nil {
				return nil
			}
			return nd.links
		}
	}

	// The coarse layer lands the query near the right region; its best nodes are
	// the seeds for the full graph. Without it a walk starting anywhere measured
	// 1.6 of 10 exact neighbours, because it converged into whichever basin it
	// started in.
	seeds := state.Entries
	if state.Sample > 0 {
		coarse := clipGraphWalkMany([]int32{int32(state.Entry)}, distAt(1), linksAtLevel(1), clipGraphEfCoarse)
		if len(coarse) > 0 {
			seeds = seeds[:0]
			for i, h := range coarse {
				if i == clipGraphEntries {
					break
				}
				seeds = append(seeds, h.node)
			}
		}
	}
	hits := clipGraphWalkMany(seeds, distAt(0), linksAtLevel(0), clipGraphEfSearch)

	// The walk orders candidates by int8 distance, which is only accurate to
	// about 1/127 of a cosine; on these embeddings the top-10 differ in the third
	// decimal, so the order has to come from the float32 vectors, exactly as it
	// does for the bucket index. Rescoring the walk's own candidate set costs
	// ef x 2 KB and no extra rows from the graph.
	cands := make([]clipCandidate, 0, len(hits))
	for _, h := range hits {
		nd, err := load(0, h.node)
		if err != nil {
			return nil, stats, false, err
		}
		if nd.assetID == "" {
			continue
		}
		cands = append(cands, clipCandidate{assetID: nd.assetID, score: int32(-h.dist)})
	}
	if ids, err := s.rescoreClipCandidates(cands, textEmbedding, limit); err == nil && len(ids) > 0 {
		return ids, stats, true, nil
	}
	out := make([]string, 0, limit)
	for _, c := range cands {
		out = append(out, c.assetID)
		if len(out) == limit {
			break
		}
	}
	return out, stats, true, nil
}

// ClipGraphOwners lists the owners that have vectors to graph.
func (s *Store) ClipGraphOwners() ([]string, error) {
	rows, err := s.reader().Query(`SELECT DISTINCT owner_id FROM clip_index ORDER BY owner_id`)
	if err != nil {
		return nil, fmt.Errorf("store: clip graph owners: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var owner string
		if err := rows.Scan(&owner); err != nil {
			return nil, fmt.Errorf("store: clip graph owners: %w", err)
		}
		out = append(out, owner)
	}
	return out, rows.Err()
}
