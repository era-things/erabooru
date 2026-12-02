package db

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"era/booru/internal/tagmodel"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvector "github.com/pgvector/pgvector-go"
)

type scorerLoadCall struct {
	done      chan struct{}
	scorer    *tagmodel.Scorer
	loadedRev int64
	err       error
}

// TagScorer caches per-profile in-memory tag scoring matrices synchronized with
// committed database revisions in tag_scorer_state.
type TagScorer struct {
	pool *pgxpool.Pool

	mu       sync.RWMutex
	revision int64
	profiles map[string]*tagmodel.Scorer

	loadMu sync.Mutex
	loads  map[string]*scorerLoadCall
}

// NewTagScorer creates an in-memory recommendation scorer backed by pool.
func NewTagScorer(pool *pgxpool.Pool) *TagScorer {
	return &TagScorer{
		pool:     pool,
		revision: -1,
	}
}

func bumpTagScorerRevisionTx(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `UPDATE tag_scorer_state SET revision = revision + 1`)
	return err
}

// ScanTagModelRow decodes one tag_statistics + tag_classifier row into tagmodel.TagInput.
func ScanTagModelRow(row pgx.Row) (tagmodel.TagInput, error) {
	var (
		in           tagmodel.TagInput
		posSum       *pgvector.Vector
		negSum       *pgvector.Vector
		weights      *pgvector.Vector
		bias         *float64
		modelVersion *int
	)
	if err := row.Scan(
		&in.TagID, &in.Name, &posSum, &in.PositiveCount, &negSum, &in.NegativeCount,
		&weights, &bias, &modelVersion,
	); err != nil {
		return tagmodel.TagInput{}, err
	}
	if posSum != nil {
		in.PositiveSum = posSum.Slice()
	}
	if negSum != nil {
		in.NegativeSum = negSum.Slice()
	}
	if weights != nil {
		in.Weights = weights.Slice()
	}
	if bias != nil {
		in.Bias = *bias
	}
	if modelVersion != nil {
		in.ModelVersion = *modelVersion
	}
	return in, nil
}

// LoadTagModelInput loads statistics and classifier state for one tag and profile.
func LoadTagModelInput(ctx context.Context, tx pgx.Tx, tag, profile string) (tagmodel.TagInput, bool, error) {
	row := tx.QueryRow(ctx, `SELECT s.tag_id, t.name, s.positive_sum, s.positive_count, s.negative_sum, s.negative_count,
       c.weights, c.bias, c.model_version
FROM tag t
JOIN tag_statistics s ON s.tag_id = t.id
LEFT JOIN tag_classifier c ON c.tag_id = s.tag_id AND c.space_id = s.space_id AND c.profile = s.profile
WHERE t.name = $1 AND t.name <> 'tagme'
  AND s.space_id = $2 AND s.profile = $3 AND s.profile <> ''
  AND s.positive_count > 0`, tag, DefaultEmbeddingSpace, profile)
	in, err := ScanTagModelRow(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return tagmodel.TagInput{}, false, nil
	}
	if err != nil {
		return tagmodel.TagInput{}, false, fmt.Errorf("tag review model: %w", err)
	}
	return in, true, nil
}

// Invalidate drops all cached profile scorers so subsequent calls reload from PostgreSQL.
func (s *TagScorer) Invalidate() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.revision = -1
	s.profiles = nil
	s.mu.Unlock()
}

// Revision returns the last loaded database revision, or -1 if uninitialized.
func (s *TagScorer) Revision() int64 {
	if s == nil {
		return -1
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.revision
}

// Warm ensures each non-empty profile is loaded and up to date with the database revision.
func (s *TagScorer) Warm(ctx context.Context, profiles ...string) error {
	if s == nil || s.pool == nil {
		return nil
	}
	var nonEmpty []string
	seen := make(map[string]struct{}, len(profiles))
	for _, p := range profiles {
		if p == "" {
			continue
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		nonEmpty = append(nonEmpty, p)
	}
	if len(nonEmpty) == 0 {
		return nil
	}

	var rev int64
	if err := s.pool.QueryRow(ctx, `SELECT revision FROM tag_scorer_state`).Scan(&rev); err != nil {
		return err
	}
	for _, profile := range nonEmpty {
		if s.cached(rev, profile) != nil {
			continue
		}
		if _, err := s.loadProfileScorer(ctx, profile, rev); err != nil {
			return err
		}
	}
	return nil
}

func (s *TagScorer) cached(rev int64, profile string) *tagmodel.Scorer {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.revision != rev || s.profiles == nil {
		return nil
	}
	return s.profiles[profile]
}

func (s *TagScorer) store(rev int64, profile string, scorer *tagmodel.Scorer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if rev < s.revision {
		return
	}
	if rev > s.revision {
		s.revision = rev
		s.profiles = make(map[string]*tagmodel.Scorer)
	} else if s.profiles == nil {
		s.profiles = make(map[string]*tagmodel.Scorer)
	}
	s.profiles[profile] = scorer
}

func (s *TagScorer) loadProfileScorer(ctx context.Context, profile string, minRev int64) (*tagmodel.Scorer, error) {
	for {
		if cached := s.cached(minRev, profile); cached != nil {
			return cached, nil
		}

		s.loadMu.Lock()
		if call, inFlight := s.loads[profile]; inFlight {
			s.loadMu.Unlock()
			select {
			case <-call.done:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			if call.err != nil {
				return nil, call.err
			}
			if call.loadedRev >= minRev {
				return call.scorer, nil
			}
			continue
		}

		if s.loads == nil {
			s.loads = make(map[string]*scorerLoadCall)
		}
		call := &scorerLoadCall{done: make(chan struct{})}
		s.loads[profile] = call
		s.loadMu.Unlock()

		loadedRev, scorer, err := loadProfileScorerTx(ctx, s.pool, profile)
		if err == nil {
			s.store(loadedRev, profile, scorer)
		}
		call.loadedRev = loadedRev
		call.scorer = scorer
		call.err = err
		close(call.done)

		s.loadMu.Lock()
		delete(s.loads, profile)
		s.loadMu.Unlock()

		if err != nil {
			return nil, err
		}
		return scorer, nil
	}
}

func loadProfileScorerTx(ctx context.Context, pool *pgxpool.Pool, profile string) (int64, *tagmodel.Scorer, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return 0, nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))

	var revision int64
	if err := tx.QueryRow(ctx, `SELECT revision FROM tag_scorer_state`).Scan(&revision); err != nil {
		return 0, nil, err
	}

	// Skip transferring positive_sum/negative_sum when a valid classifier supplies the scoring vector.
	rows, err := tx.Query(ctx, `SELECT s.tag_id, t.name,
       CASE WHEN c.model_version = $3 AND s.positive_count >= $4 AND c.weights IS NOT NULL THEN NULL ELSE s.positive_sum END,
       s.positive_count,
       CASE WHEN c.model_version = $3 AND s.positive_count >= $4 AND c.weights IS NOT NULL THEN NULL ELSE s.negative_sum END,
       s.negative_count,
       c.weights, c.bias, c.model_version
FROM tag_statistics s
JOIN tag t ON t.id = s.tag_id
LEFT JOIN tag_classifier c USING (tag_id, space_id, profile)
WHERE s.space_id = $1 AND s.profile = $2 AND s.positive_count > 0 AND t.name <> 'tagme'`,
		DefaultEmbeddingSpace, profile, tagmodel.Version, tagmodel.MinimumPositives)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()

	var inputs []tagmodel.TagInput
	for rows.Next() {
		in, err := ScanTagModelRow(rows)
		if err != nil {
			return 0, nil, err
		}
		inputs = append(inputs, in)
	}
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, nil, err
	}
	return revision, tagmodel.NewScorer(0, inputs), nil
}

// RecommendTags scores candidate tags for mediaID in memory using cached profile matrices.
func (s *TagScorer) RecommendTags(ctx context.Context, mediaID string) (TagRecommendations, error) {
	out := TagRecommendations{Recommended: []RecommendedTag{}, LowEvidence: []RecommendedTag{}, Negative: []string{}}
	if s == nil || s.pool == nil {
		return out, errors.New("tag scorer pool is nil")
	}

	var (
		exists      bool
		negNames    []string
		excludedIDs []int64
		profile     *string
		targetVec   *pgvector.HalfVector
		rev         int64
	)
	err := s.pool.QueryRow(ctx, `SELECT
 m.id IS NOT NULL,
 COALESCE((SELECT ARRAY(
  SELECT t.name FROM media_negative_tag n JOIN tag t ON t.id = n.tag_id
  WHERE n.media_id = $1 AND t.name <> 'tagme' ORDER BY t.name
 )), '{}'::text[]),
 COALESCE((SELECT ARRAY(
  SELECT tag_id FROM media_tag WHERE media_id = $1
  UNION
  SELECT n.tag_id FROM media_negative_tag n JOIN tag t ON t.id = n.tag_id
  WHERE n.media_id = $1 AND t.name <> 'tagme'
 )), '{}'::bigint[]),
 e.profile,
 e.value,
 (SELECT revision FROM tag_scorer_state)
FROM (SELECT $1::text AS id) req
LEFT JOIN media m ON m.id = req.id
LEFT JOIN media_embedding e ON e.media_id = m.id AND e.space_id = $2
 AND e.status = 'ready' AND e.value IS NOT NULL`,
		mediaID, DefaultEmbeddingSpace).Scan(&exists, &negNames, &excludedIDs, &profile, &targetVec, &rev)
	if err != nil {
		return out, err
	}
	if !exists {
		return out, pgx.ErrNoRows
	}
	out.Negative = negNames
	out.EmbeddingReady = targetVec != nil
	if !out.EmbeddingReady || profile == nil || *profile == "" {
		return out, nil
	}

	excluded := make(map[int64]struct{}, len(excludedIDs))
	for _, tagID := range excludedIDs {
		excluded[tagID] = struct{}{}
	}
	scorer, err := s.loadProfileScorer(ctx, *profile, rev)
	if err != nil {
		return out, err
	}
	rec, low, err := scorer.Recommend(targetVec.Slice(), excluded)
	if err != nil {
		return out, err
	}
	for _, entry := range rec {
		out.Recommended = append(out.Recommended, RecommendedTag{
			Name:     entry.Name,
			Score:    entry.Score,
			Examples: entry.Examples,
			Muted:    entry.Muted,
		})
	}
	for _, entry := range low {
		out.LowEvidence = append(out.LowEvidence, RecommendedTag{
			Name:     entry.Name,
			Score:    entry.Score,
			Examples: entry.Examples,
			Muted:    entry.Muted,
		})
	}
	return out, nil
}
