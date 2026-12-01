package db

import (
	"context"
	_ "embed"
	"errors"
	"slices"

	"era/booru/internal/tagmodel"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvector "github.com/pgvector/pgvector-go"
)

// Serialize background statistics publication, rebuilds, and classifier scheduling.
const (
	tagStatisticsWorkerLock int64 = 731926481
	dirtyTagBatchSize             = 128
)

var ErrInvalidTagFeedback = errors.New("invalid tag feedback")

func ensureTagStatisticsInitialized(ctx context.Context, pool *pgxpool.Pool) error {
	var initialized bool
	if err := pool.QueryRow(ctx, `SELECT initialized FROM tag_statistics_state`).Scan(&initialized); err != nil {
		return err
	}
	if !initialized {
		return RebuildTagStatistics(ctx, pool)
	}
	return nil
}

// RebuildTagStatistics replaces derived data atomically. Concurrent source
// edits retain their dirty markers for a later sync.
func RebuildTagStatistics(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := rebuildTagStatisticsTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func rebuildTagStatisticsTx(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, tagStatisticsWorkerLock); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
CREATE TEMP TABLE rebuilt_tag_statistics ON COMMIT DROP AS
WITH examples AS (
 SELECT media_id, tag_id, true AS positive FROM media_tag
 UNION ALL
 SELECT mn.media_id, mn.tag_id, false AS positive FROM media_negative_tag mn
 WHERE NOT EXISTS (
  SELECT 1 FROM media_tag mt WHERE mt.media_id=mn.media_id AND mt.tag_id=mn.tag_id
 )
)
SELECT x.tag_id, e.space_id,
 sum(e.value::vector(768)) FILTER (WHERE x.positive) AS positive_sum,
 count(*) FILTER (WHERE x.positive) AS positive_count,
 sum(e.value::vector(768)) FILTER (WHERE NOT x.positive) AS negative_sum,
 count(*) FILTER (WHERE NOT x.positive) AS negative_count, e.profile
FROM examples x JOIN tag t ON t.id=x.tag_id
JOIN media_embedding e ON e.media_id=x.media_id AND e.status='ready' AND e.value IS NOT NULL
WHERE t.name <> 'tagme' AND l2_norm(e.value) > 0
GROUP BY x.tag_id, e.space_id, e.profile;
DELETE FROM tag_statistics;
INSERT INTO tag_statistics SELECT * FROM rebuilt_tag_statistics;
UPDATE tag_statistics_state SET initialized=true, rebuilt_at=now();`)
	if err != nil {
		return err
	}
	return nil
}

type tagStatisticsKey struct {
	tagID   int64
	space   string
	profile string
}

type mediaTagExampleKey struct {
	mediaID string
	tagStatisticsKey
}

func mediaTagExamplesTx(ctx context.Context, tx pgx.Tx, mediaIDs []string) (map[mediaTagExampleKey]bool, error) {
	rows, err := tx.Query(ctx, `WITH examples AS (
 SELECT media_id, tag_id, true AS positive FROM media_tag WHERE media_id=ANY($1)
 UNION ALL
 SELECT media_id, tag_id, false FROM media_negative_tag n WHERE media_id=ANY($1)
 AND NOT EXISTS (SELECT FROM media_tag p WHERE p.media_id=n.media_id AND p.tag_id=n.tag_id)
)
SELECT x.media_id, x.tag_id, e.space_id, e.profile, x.positive
FROM examples x JOIN tag t ON t.id=x.tag_id
JOIN media_embedding e ON e.media_id=x.media_id
WHERE t.name<>'tagme' AND e.status='ready' AND e.value IS NOT NULL AND l2_norm(e.value)>0`, mediaIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	examples := make(map[mediaTagExampleKey]bool)
	for rows.Next() {
		var key mediaTagExampleKey
		var positive bool
		if err := rows.Scan(&key.mediaID, &key.tagID, &key.space, &key.profile, &positive); err != nil {
			return nil, err
		}
		examples[key] = positive
	}
	return examples, rows.Err()
}

const insertDirtyTagStatistics = `INSERT INTO dirty_tag_statistics (tag_id, space_id, profile) `
const updateDirtyTagStatistics = `
ON CONFLICT (tag_id, space_id, profile) DO UPDATE SET revision=dirty_tag_statistics.revision+1`

func markDirtyEmbeddingTagsTx(ctx context.Context, tx pgx.Tx, mediaID, space, profile string) error {
	_, err := tx.Exec(ctx, insertDirtyTagStatistics+`
SELECT t.id, $2, $3 FROM (
 SELECT tag_id FROM media_tag WHERE media_id=$1
 UNION
 SELECT tag_id FROM media_negative_tag WHERE media_id=$1
) x JOIN tag t ON t.id=x.tag_id
WHERE t.name<>'tagme'
ORDER BY t.id`+updateDirtyTagStatistics, mediaID, space, profile)
	return err
}

func withDirtyMediaTagsTx(ctx context.Context, tx pgx.Tx, mediaID string, mutate func() error) error {
	if err := LockMediaTx(ctx, tx, mediaID); err != nil {
		return err
	}
	return trackMediaTagChangesTx(ctx, tx, []string{mediaID}, mutate)
}

func trackMediaTagChangesTx(ctx context.Context, tx pgx.Tx, mediaIDs []string, mutate func() error) error {
	before, err := mediaTagExamplesTx(ctx, tx, mediaIDs)
	if err != nil {
		return err
	}
	if err := mutate(); err != nil {
		return err
	}
	after, err := mediaTagExamplesTx(ctx, tx, mediaIDs)
	if err != nil {
		return err
	}
	dirty := make(map[tagStatisticsKey]struct{})
	for key, positive := range before {
		if next, exists := after[key]; !exists || positive != next {
			dirty[key.tagStatisticsKey] = struct{}{}
		}
	}
	for key := range after {
		if _, exists := before[key]; !exists {
			dirty[key.tagStatisticsKey] = struct{}{}
		}
	}
	if len(dirty) == 0 {
		return nil
	}
	tagIDs := make([]int64, 0, len(dirty))
	spaces := make([]string, 0, len(dirty))
	profiles := make([]string, 0, len(dirty))
	for key := range dirty {
		tagIDs = append(tagIDs, key.tagID)
		spaces = append(spaces, key.space)
		profiles = append(profiles, key.profile)
	}
	_, err = tx.Exec(ctx, insertDirtyTagStatistics+`
SELECT d.tag_id, d.space_id, d.profile
FROM unnest($1::bigint[], $2::text[], $3::text[]) d(tag_id, space_id, profile)
ORDER BY d.tag_id, d.space_id, d.profile`+updateDirtyTagStatistics, tagIDs, spaces, profiles)
	return err
}

func HasDirtyTagStatistics(ctx context.Context, pool *pgxpool.Pool) (bool, error) {
	var pending bool
	err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM dirty_tag_statistics)`).Scan(&pending)
	return pending, err
}

// SyncDirtyTagStatistics recomputes dirty aggregates in batches until no more
// work can be published, returning the number of synced tag cohorts.
func SyncDirtyTagStatistics(ctx context.Context, pool *pgxpool.Pool) (int, error) {
	if err := ensureTagStatisticsInitialized(ctx, pool); err != nil {
		return 0, err
	}
	total := 0
	for {
		synced, err := syncDirtyTagBatch(ctx, pool, dirtyTagBatchSize)
		total += synced
		if err != nil || synced == 0 {
			return total, err
		}
	}
}

func syncDirtyTagBatch(ctx context.Context, pool *pgxpool.Pool, limit int) (int, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, tagStatisticsWorkerLock); err != nil {
		return 0, err
	}
	var pending bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM dirty_tag_statistics)`).Scan(&pending); err != nil || !pending {
		return 0, err
	}
	if err := computeDirtyTagBatch(ctx, tx, limit); err != nil {
		return 0, err
	}
	synced, err := publishDirtyTagBatch(ctx, tx)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return synced, nil
}

// Capture versions and source rows in the same statement snapshot. Writers can
// update dirty rows while the database scans and aggregates the embeddings.
func computeDirtyTagBatch(ctx context.Context, tx pgx.Tx, limit int) error {
	_, err := tx.Exec(ctx, `CREATE TEMP TABLE pending_tag_statistics ON COMMIT DROP AS
WITH pending AS MATERIALIZED (
 SELECT tag_id, space_id, profile, revision FROM dirty_tag_statistics
 ORDER BY tag_id, space_id, profile LIMIT $1
),
examples AS (
 SELECT d.tag_id, d.space_id, d.profile, p.media_id, true AS positive
 FROM pending d JOIN media_tag p USING (tag_id)
 UNION ALL
 SELECT d.tag_id, d.space_id, d.profile, n.media_id, false AS positive
 FROM pending d JOIN media_negative_tag n USING (tag_id)
 WHERE NOT EXISTS (SELECT FROM media_tag p WHERE p.media_id=n.media_id AND p.tag_id=n.tag_id)
),
computed AS (
 SELECT x.tag_id, x.space_id, x.profile,
  sum(e.value::vector(768)) FILTER (WHERE x.positive) AS positive_sum,
  count(*) FILTER (WHERE x.positive) AS positive_count,
  sum(e.value::vector(768)) FILTER (WHERE NOT x.positive) AS negative_sum,
  count(*) FILTER (WHERE NOT x.positive) AS negative_count
 FROM examples x
 JOIN media_embedding e USING (media_id, space_id, profile)
 WHERE e.status='ready' AND e.value IS NOT NULL AND l2_norm(e.value)>0
 GROUP BY x.tag_id, x.space_id, x.profile
)
SELECT d.tag_id, d.space_id, d.profile, d.revision,
 c.positive_sum, coalesce(c.positive_count, 0) AS positive_count,
 c.negative_sum, coalesce(c.negative_count, 0) AS negative_count
FROM pending d LEFT JOIN computed c USING (tag_id, space_id, profile)`, limit)
	return err
}

func publishDirtyTagBatch(ctx context.Context, tx pgx.Tx) (int, error) {
	var synced int
	err := tx.QueryRow(ctx, `WITH publishable AS MATERIALIZED (
 SELECT d.tag_id, d.space_id, d.profile
 FROM dirty_tag_statistics d JOIN pending_tag_statistics p USING (tag_id, space_id, profile, revision)
 ORDER BY d.tag_id, d.space_id, d.profile
 FOR UPDATE OF d SKIP LOCKED
),
consumed AS (
 DELETE FROM dirty_tag_statistics d USING publishable p
 WHERE (d.tag_id, d.space_id, d.profile)=(p.tag_id, p.space_id, p.profile)
 RETURNING d.tag_id, d.space_id, d.profile
),
computed AS MATERIALIZED (
 SELECT p.* FROM pending_tag_statistics p JOIN consumed USING (tag_id, space_id, profile)
),
deleted AS (
 DELETE FROM tag_statistics s USING computed c
 WHERE (s.tag_id, s.space_id, s.profile)=(c.tag_id, c.space_id, c.profile)
 AND c.positive_count=0 AND c.negative_count=0
),
upserted AS (
 INSERT INTO tag_statistics (tag_id, space_id, profile, positive_sum, positive_count, negative_sum, negative_count)
 SELECT tag_id, space_id, profile, positive_sum, positive_count, negative_sum, negative_count
 FROM computed WHERE positive_count>0 OR negative_count>0
 ON CONFLICT (tag_id, space_id, profile) DO UPDATE SET
  positive_sum=EXCLUDED.positive_sum,
  positive_count=EXCLUDED.positive_count,
  negative_sum=EXCLUDED.negative_sum,
  negative_count=EXCLUDED.negative_count
 WHERE tag_statistics.positive_count IS DISTINCT FROM EXCLUDED.positive_count
  OR tag_statistics.negative_count IS DISTINCT FROM EXCLUDED.negative_count
  OR tag_statistics.positive_sum IS DISTINCT FROM EXCLUDED.positive_sum
  OR tag_statistics.negative_sum IS DISTINCT FROM EXCLUDED.negative_sum
),
cleared_classifiers AS (
 UPDATE tag_classifier c
 SET revision=c.revision+1, processed=c.revision+1, weights=NULL, bias=0, model_version=0, last_error=NULL
 FROM computed p
 WHERE (c.tag_id, c.space_id, c.profile)=(p.tag_id, p.space_id, p.profile)
  AND p.positive_count < $2
  AND (c.processed < c.revision OR c.weights IS NOT NULL OR c.model_version <> 0 OR c.last_error IS NOT NULL)
),
queued_classifiers AS (
 INSERT INTO tag_classifier (tag_id, space_id, profile, due_at)
 SELECT tag_id, space_id, profile, now() + interval '10 seconds'
 FROM computed WHERE space_id=$1 AND profile<>'' AND positive_count >= $2
 ON CONFLICT (tag_id, space_id, profile) DO UPDATE SET
  revision=tag_classifier.revision+1,
  due_at=EXCLUDED.due_at,
  last_error=NULL
)
SELECT count(*) FROM consumed`, DefaultEmbeddingSpace, tagmodel.MinimumPositives).Scan(&synced)
	return synced, err
}

// SetTagFeedback accepts one tag without overwriting concurrent edits to others.
// Removing a positive tag does not imply negative feedback.
func SetTagFeedback(ctx context.Context, pool *pgxpool.Pool, mediaID, name, action string) error {
	results, err := SetTagFeedbackBatch(ctx, pool, []string{mediaID}, name, action)
	if err == nil && !results[0].Found {
		return pgx.ErrNoRows
	}
	return err
}

type TagFeedbackResult struct {
	ID         string `json:"id"`
	Found      bool   `json:"found"`
	TagAdded   bool   `json:"tag_added"`
	TagRemoved bool   `json:"tag_removed"`
}

// SetTagFeedbackBatch applies one action to all existing IDs in one transaction.
// Missing media are reported individually. An unexpected error rolls back the batch.
func SetTagFeedbackBatch(ctx context.Context, pool *pgxpool.Pool, mediaIDs []string, name, action string) ([]TagFeedbackResult, error) {
	if name == "" || name == "tagme" || (action != "accept" && action != "reject" && action != "clear") {
		return nil, ErrInvalidTagFeedback
	}
	ids := slices.Clone(mediaIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	tx, err := pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := LockMediaBatchTx(ctx, tx, ids); err != nil {
		return nil, err
	}
	var tagID int64
	if err := tx.QueryRow(ctx, `SELECT id FROM tag WHERE name=$1`, name).Scan(&tagID); err != nil {
		return nil, err
	}
	// Each action writes to a given link table at most once. RETURNING supplies
	// the actual changes for both the client and the statistics queue.
	rows, err := tx.Query(ctx, `WITH targets AS (
 SELECT id FROM media WHERE id=ANY($1)
), accepted AS (
 INSERT INTO media_tag (media_id,tag_id) SELECT id,$2 FROM targets WHERE $3='accept'
 ON CONFLICT DO NOTHING RETURNING media_id
), untagged AS (
 DELETE FROM media_tag WHERE $3='reject' AND tag_id=$2 AND media_id IN (SELECT id FROM targets)
 RETURNING media_id
), rejected AS (
 INSERT INTO media_negative_tag (media_id,tag_id) SELECT id,$2 FROM targets WHERE $3='reject'
 ON CONFLICT DO NOTHING RETURNING media_id
), cleared AS (
 DELETE FROM media_negative_tag WHERE $3<>'reject' AND tag_id=$2 AND media_id IN (SELECT id FROM targets)
 RETURNING media_id
), changed AS (
 SELECT media_id FROM accepted UNION SELECT media_id FROM untagged
 UNION SELECT media_id FROM rejected UNION SELECT media_id FROM cleared
), dirty AS (`+insertDirtyTagStatistics+`
 SELECT DISTINCT $2::bigint, e.space_id, e.profile FROM changed JOIN media_embedding e USING (media_id)
 WHERE e.status='ready' AND e.value IS NOT NULL AND l2_norm(e.value)>0
 ORDER BY e.space_id, e.profile`+updateDirtyTagStatistics+`
)
SELECT requested.id, t.id IS NOT NULL, a.media_id IS NOT NULL, u.media_id IS NOT NULL
FROM unnest($1::text[]) WITH ORDINALITY AS requested(id, position)
LEFT JOIN targets t ON t.id=requested.id
LEFT JOIN accepted a ON a.media_id=requested.id
LEFT JOIN untagged u ON u.media_id=requested.id
ORDER BY requested.position`, ids, tagID, action)
	if err != nil {
		return nil, err
	}
	results, err := pgx.CollectRows(rows, pgx.RowToStructByPos[TagFeedbackResult])
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return results, nil
}

type RecommendedTag struct {
	Name     string  `json:"name"`
	Score    float64 `json:"score"`
	Examples int64   `json:"examples"`
	Muted    bool    `json:"muted,omitempty"`
}

type TagRecommendations struct {
	Recommended    []RecommendedTag `json:"recommended"`
	LowEvidence    []RecommendedTag `json:"low_evidence"`
	Negative       []string         `json:"negative"`
	EmbeddingReady bool             `json:"embedding_ready"`
}

const minimumRecommendationExamples = tagmodel.MinimumPositives

func RecommendTags(ctx context.Context, pool *pgxpool.Pool, mediaID string) (TagRecommendations, error) {
	out := TagRecommendations{Recommended: []RecommendedTag{}, LowEvidence: []RecommendedTag{}, Negative: []string{}}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, err
	}
	defer tx.Rollback(ctx)
	exists, err := MediaExists(ctx, tx, mediaID)
	if err != nil {
		return out, err
	}
	if !exists {
		return out, pgx.ErrNoRows
	}
	rows, err := tx.Query(ctx, `SELECT t.name FROM media_negative_tag n JOIN tag t ON t.id=n.tag_id WHERE n.media_id=$1 AND t.name<>'tagme' ORDER BY t.name`, mediaID)
	if err != nil {
		return out, err
	}
	negative, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return out, err
	}
	out.Negative = negative
	var profile string
	var targetVec pgvector.Vector
	err = tx.QueryRow(ctx, `SELECT profile, l2_normalize(value::vector(768))
FROM media_embedding WHERE media_id=$1 AND space_id=$2 AND status='ready' AND value IS NOT NULL AND l2_norm(value)>0`,
		mediaID, DefaultEmbeddingSpace).Scan(&profile, &targetVec)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, err
	}
	out.EmbeddingReady = err == nil
	if out.EmbeddingReady && profile != "" {
		score := (tagmodel.ScoreSQL{
			Value: "$3::vector(768)", ValueNorm: "1::float8",
			Positive: "positive_sum", PositiveNorm: "vector_norm(positive_sum)",
			Negative: "negative_sum", NegativeNorm: "vector_norm(negative_sum)", NegativeCount: "negative_count",
			Classifier: "main", Weights: "weights", Bias: "bias",
		}).Expression()
		rows, err = tx.Query(ctx, `WITH candidates AS (
 SELECT t.name,s.positive_count,s.positive_sum,s.negative_count,s.negative_sum,
 c.weights,c.bias,(s.positive_count >= $4 AND c.weights IS NOT NULL AND c.model_version=$5) AS main
 FROM tag_statistics s
 JOIN tag t ON t.id=s.tag_id LEFT JOIN tag_classifier c USING(tag_id,space_id,profile)
 WHERE s.space_id=$2 AND s.profile=$7 AND s.positive_count>0 AND t.name<>'tagme'
 AND NOT EXISTS (SELECT FROM media_tag mt WHERE mt.media_id=$1 AND mt.tag_id=t.id)
 AND NOT EXISTS (SELECT FROM media_negative_tag n WHERE n.media_id=$1 AND n.tag_id=t.id)
 ), scored AS (
 SELECT name,positive_count,main,
 `+score+` AS score FROM candidates
 ), ranked AS (
 SELECT *,row_number() OVER(PARTITION BY main ORDER BY score DESC,name) AS pos
 FROM scored WHERE score IS NOT NULL AND (main OR score > 0)
 )
 SELECT name,score,positive_count,main,main AND score < $6::float8 FROM ranked
 WHERE (main AND (score >= $6 OR pos <= 6)) OR (NOT main AND pos <= 10)
 ORDER BY main DESC,score DESC,name`, mediaID, DefaultEmbeddingSpace, targetVec, minimumRecommendationExamples, tagmodel.Version, tagmodel.Margin, profile)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var tag RecommendedTag
			var main bool
			if err := rows.Scan(&tag.Name, &tag.Score, &tag.Examples, &main, &tag.Muted); err != nil {
				rows.Close()
				return out, err
			}
			if main {
				out.Recommended = append(out.Recommended, tag)
			} else {
				out.LowEvidence = append(out.LowEvidence, tag)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return out, err
		}
	}
	return out, tx.Commit(ctx)
}
