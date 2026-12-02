package search

import (
	"cmp"
	"container/heap"
	"context"
	"math"
	"slices"
	"sync"

	"era/booru/internal/db"

	"github.com/jackc/pgx/v5"
	pgvector "github.com/pgvector/pgvector-go"
	"gonum.org/v1/gonum/blas/blas32"
)

type spaceProfileKey struct {
	space   string
	profile string
	dims    int
}

type mediaSpaceKey struct {
	mediaID string
	space   string
}

type vectorLoc struct {
	key spaceProfileKey
	pos int
}

type profileSlab struct {
	dims int
	ids  []string
	data []float32 // len(ids) * dims, expanded from the stored half vectors
}

// VectorStore caches ready embeddings per space, profile and dimension.
type VectorStore struct {
	mu       sync.RWMutex
	snapshot string
	slabs    map[spaceProfileKey]*profileSlab
	locs     map[mediaSpaceKey]vectorLoc
}

func NewVectorStore() *VectorStore {
	return &VectorStore{
		slabs: make(map[spaceProfileKey]*profileSlab),
		locs:  make(map[mediaSpaceKey]vectorLoc),
	}
}

// readSnapshot keeps scoring on the same repeatable-read snapshot as filters
// and hydration. Score callbacks only read the cache and do not query PostgreSQL.
func (s *VectorStore) readSnapshot(ctx context.Context, tx pgx.Tx, score func(*VectorStore)) error {
	var snapshot string
	if err := tx.QueryRow(ctx, "SELECT pg_current_snapshot()::text").Scan(&snapshot); err != nil {
		return err
	}

	s.mu.RLock()
	if s.snapshot == snapshot {
		defer s.mu.RUnlock()
		score(s)
		return nil
	}
	s.mu.RUnlock()

	s.mu.Lock()
	if s.snapshot != "" && s.snapshot != snapshot {
		var isNewer bool
		err := tx.QueryRow(ctx, `SELECT pg_snapshot_xmax($1::pg_snapshot) >= pg_snapshot_xmax($2::pg_snapshot)
AND NOT EXISTS (
 SELECT FROM pg_snapshot_xip($1::pg_snapshot) AS pending(xid)
 WHERE pg_visible_in_snapshot(pending.xid, $2::pg_snapshot)
)`, snapshot, s.snapshot).Scan(&isNewer)
		if err != nil {
			s.mu.Unlock()
			return err
		}
		if !isNewer {
			// A later request advanced the shared cache while this transaction
			// was open. Read the older snapshot without replacing the cache.
			s.mu.Unlock()
			isolated := NewVectorStore()
			if err := isolated.load(ctx, tx, ""); err != nil {
				return err
			}
			score(isolated)
			return nil
		}
	}
	defer s.mu.Unlock()
	if s.snapshot != snapshot {
		if err := s.load(ctx, tx, s.snapshot); err != nil {
			return err
		}
		s.snapshot = snapshot
	}
	score(s)
	return nil
}

func (s *VectorStore) load(ctx context.Context, tx pgx.Tx, previous string) error {
	const full = `SELECT e.media_id, e.space_id, e.profile, e.value
FROM media_embedding e JOIN media m ON m.id=e.media_id
WHERE e.status='ready' AND m.status='ready' AND e.value IS NOT NULL`

	// Transaction IDs are assigned before commit. Include transactions that
	// were still active in the preceding snapshot as well as newly assigned IDs.
	const delta = `WITH touched AS (
 SELECT media_id, space_id FROM embedding_change WHERE xid >= pg_snapshot_xmax($1::pg_snapshot)
 UNION ALL
 SELECT media_id, space_id FROM embedding_change WHERE xid IN (SELECT pg_snapshot_xip($1::pg_snapshot))
), changed AS (
 SELECT media_id, space_id FROM touched WHERE space_id IS NOT NULL
 UNION
 SELECT t.media_id, spaces.space_id
 FROM touched t CROSS JOIN LATERAL (
  SELECT space_id FROM media_embedding WHERE media_id=t.media_id OFFSET 0
 ) AS spaces
 WHERE t.space_id IS NULL
)
SELECT c.media_id, c.space_id, COALESCE(current.profile, ''), current.value
FROM changed c
LEFT JOIN LATERAL (
 SELECT e.profile, e.value
 FROM media_embedding e JOIN media m ON m.id=e.media_id
 WHERE e.media_id=c.media_id AND e.space_id=c.space_id AND e.status='ready' AND m.status='ready'
 LIMIT 1
) AS current ON true`

	var rows pgx.Rows
	var err error
	if previous == "" {
		rows, err = tx.Query(ctx, full)
	} else {
		rows, err = tx.Query(ctx, delta, previous)
	}
	if err != nil {
		return err
	}
	defer rows.Close()

	// A failed read leaves the current snapshot intact. Initial loads can write
	// directly into fresh slabs without retaining a second copy of the vectors.
	type change struct {
		mediaID, space, profile string
		value                   []float32
	}
	var changes []change
	slabs, locs := s.slabs, s.locs
	if previous == "" {
		slabs = make(map[spaceProfileKey]*profileSlab)
		locs = make(map[mediaSpaceKey]vectorLoc)
	}
	for rows.Next() {
		var ch change
		var vec *pgvector.HalfVector
		if err := rows.Scan(&ch.mediaID, &ch.space, &ch.profile, &vec); err != nil {
			return err
		}
		if vec != nil {
			ch.value = vec.Slice()
		}
		if previous == "" {
			insertIntoSlabs(slabs, locs, ch.mediaID, ch.space, ch.profile, ch.value)
		} else {
			changes = append(changes, ch)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, ch := range changes {
		removeFromSlabs(slabs, locs, ch.mediaID, ch.space)
		insertIntoSlabs(slabs, locs, ch.mediaID, ch.space, ch.profile, ch.value)
	}
	s.slabs, s.locs = slabs, locs
	return nil
}

func insertIntoSlabs(slabs map[spaceProfileKey]*profileSlab, locs map[mediaSpaceKey]vectorLoc, mediaID, space, profile string, raw []float32) {
	if len(raw) == 0 {
		return
	}
	var usable bool
	for _, v := range raw {
		if v != 0 {
			usable = true
			break
		}
	}
	if !usable {
		return
	}
	key := spaceProfileKey{space: space, profile: profile, dims: len(raw)}
	slab := slabs[key]
	if slab == nil {
		slab = &profileSlab{dims: len(raw)}
		slabs[key] = slab
	}
	pos := len(slab.ids)
	slab.ids = append(slab.ids, mediaID)
	slab.data = append(slab.data, raw...)
	locs[mediaSpaceKey{mediaID: mediaID, space: space}] = vectorLoc{key: key, pos: pos}
}

func removeFromSlabs(slabs map[spaceProfileKey]*profileSlab, locs map[mediaSpaceKey]vectorLoc, mediaID, space string) {
	mk := mediaSpaceKey{mediaID: mediaID, space: space}
	loc, ok := locs[mk]
	if !ok {
		return
	}
	delete(locs, mk)
	slab := slabs[loc.key]
	if slab == nil {
		return
	}
	last := len(slab.ids) - 1
	if loc.pos != last {
		movedID := slab.ids[last]
		slab.ids[loc.pos] = movedID
		copy(slab.data[loc.pos*slab.dims:(loc.pos+1)*slab.dims], slab.data[last*slab.dims:(last+1)*slab.dims])
		locs[mediaSpaceKey{mediaID: movedID, space: space}] = vectorLoc{key: loc.key, pos: loc.pos}
	}
	slab.ids = slab.ids[:last]
	slab.data = slab.data[:last*slab.dims]
	if len(slab.ids) == 0 {
		delete(slabs, loc.key)
	}
}

type scoredCandidate struct {
	id       string
	distance float64
}

func compareCandidate(a, b scoredCandidate) int {
	return cmp.Or(cmp.Compare(a.distance, b.distance), cmp.Compare(a.id, b.id))
}

// maxCandidateHeap tracks the smallest top-K candidates in O(N log K).
type maxCandidateHeap []scoredCandidate

func (h maxCandidateHeap) Len() int           { return len(h) }
func (h maxCandidateHeap) Less(i, j int) bool { return compareCandidate(h[i], h[j]) > 0 }
func (h maxCandidateHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *maxCandidateHeap) Push(x any)        { *h = append(*h, x.(scoredCandidate)) }
func (h *maxCandidateHeap) Pop() any {
	old := *h
	n := len(old)
	item := old[n-1]
	*h = old[:n-1]
	return item
}

type scoreOpts struct {
	space          string
	profiles       []string
	query          []float32
	bias           float64
	requirePosDot  bool
	excludeID      string
	allowed        map[string]struct{}
	excluded       map[string]struct{}
	hasCursor      bool
	cursorDistance float64
	cursorID       string
	limit          int
}

// topCandidates scores only eligible rows. A small allowlist can look up rows
// directly, while broad queries traverse the slabs in memory order.
func (s *VectorStore) topCandidates(opts scoreOpts) ([]scoredCandidate, bool) {
	if opts.limit <= 0 || len(opts.query) == 0 {
		return nil, false
	}
	dims := len(opts.query)
	slabMatches := func(key spaceProfileKey) bool {
		return key.space == opts.space && key.dims == dims &&
			(len(opts.profiles) == 0 || slices.Contains(opts.profiles, key.profile))
	}
	k := opts.limit + 1
	h := make(maxCandidateHeap, 0, k)
	q := blas32.Vector{N: dims, Inc: 1, Data: opts.query}
	consider := func(id string, data []float32) {
		if id == opts.excludeID {
			return
		}
		if _, skip := opts.excluded[id]; skip {
			return
		}
		dot := float64(blas32.Dot(q, blas32.Vector{N: dims, Inc: 1, Data: data}))
		if math.IsNaN(dot) || math.IsInf(dot, 0) || (opts.requirePosDot && dot <= 0) {
			return
		}
		cand := scoredCandidate{id: id, distance: -dot - opts.bias}
		if opts.hasCursor && compareCandidate(cand, scoredCandidate{id: opts.cursorID, distance: opts.cursorDistance}) <= 0 {
			return
		}
		if len(h) < k {
			heap.Push(&h, cand)
		} else if compareCandidate(cand, h[0]) < 0 {
			h[0] = cand
			heap.Fix(&h, 0)
		}
	}

	if opts.allowed != nil && len(opts.allowed) <= len(s.locs)/4 {
		for id := range opts.allowed {
			if loc, ok := s.locs[mediaSpaceKey{mediaID: id, space: opts.space}]; ok && slabMatches(loc.key) {
				slab := s.slabs[loc.key]
				consider(id, slab.data[loc.pos*dims:(loc.pos+1)*dims])
			}
		}
	} else {
		for key, slab := range s.slabs {
			if !slabMatches(key) {
				continue
			}
			for i, id := range slab.ids {
				if opts.allowed != nil {
					if _, keep := opts.allowed[id]; !keep {
						continue
					}
				}
				consider(id, slab.data[i*dims:(i+1)*dims])
			}
		}
	}

	sorted := []scoredCandidate(h)
	slices.SortFunc(sorted, compareCandidate)
	hasMore := len(sorted) > opts.limit
	if hasMore {
		sorted = sorted[:opts.limit]
	}
	return sorted, hasMore
}

func queryAllowedIDs(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, filterExpr string) (map[string]struct{}, bool, error) {
	where, args := WhereSQL(filterExpr, 1)
	if where == "" {
		return nil, false, nil
	}
	if where == "FALSE" {
		return map[string]struct{}{}, true, nil
	}
	rows, err := q.Query(ctx, `SELECT m.id FROM media m WHERE m.status = 'ready' AND (`+where+`)`, args...)
	if err != nil {
		return nil, true, err
	}
	defer rows.Close()
	allowed := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, true, err
		}
		allowed[id] = struct{}{}
	}
	return allowed, true, rows.Err()
}

func hydrateMediaByIDs(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, candidates []scoredCandidate) ([]db.Media, error) {
	if len(candidates) == 0 {
		return []db.Media{}, nil
	}
	ids := make([]string, len(candidates))
	for i, c := range candidates {
		ids[i] = c.id
	}
	rows, err := q.Query(ctx, `SELECT m.id, m.generation, m.original_name, m.format, m.width, m.height, m.duration, m.size, m.uploaded_at
FROM media m WHERE m.id = ANY($1) AND m.status = 'ready'`, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := make(map[string]db.Media, len(ids))
	for rows.Next() {
		var m db.Media
		if err := rows.Scan(&m.ID, &m.Generation, &m.OriginalName, &m.Format, &m.Width, &m.Height, &m.Duration, &m.Size, &m.UploadedAt); err != nil {
			return nil, err
		}
		byID[m.ID] = m
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	items := make([]db.Media, 0, len(candidates))
	for _, c := range candidates {
		if m, ok := byID[c.id]; ok {
			items = append(items, m)
		}
	}
	return items, nil
}
