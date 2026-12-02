package db

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"era/booru/internal/tagmodel"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvector "github.com/pgvector/pgvector-go"
)

func embeddingProfile(profile []string) string {
	if len(profile) == 1 {
		return profile[0]
	}
	return ""
}

// Seed new models and refresh the contrast pool at most once every six hours.
// A manual rebuild also captures its target revisions in this transaction.
func scheduleClassifiers(ctx context.Context, tx pgx.Tx, rebuild bool) error {
	_, err := tx.Exec(ctx, `INSERT INTO tag_classifier(tag_id,space_id,profile)
 SELECT tag_id,space_id,profile FROM tag_statistics WHERE space_id=$1 AND profile<>''
 AND positive_count >= $2 ORDER BY tag_id,space_id,profile ON CONFLICT DO NOTHING`, DefaultEmbeddingSpace, tagmodel.MinimumPositives)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE tag_classifier c SET revision=revision+1, due_at=now(),last_error=NULL,
 rebuild_target=CASE WHEN $1 THEN revision+1 ELSE rebuild_target END
 WHERE $1 OR EXISTS(SELECT FROM tag_statistics s WHERE (s.tag_id,s.space_id,s.profile)=(c.tag_id,c.space_id,c.profile)
 AND s.positive_count >= $2)`, rebuild, tagmodel.MinimumPositives)
	return err
}

func RefreshClassifierPool(ctx context.Context, pool *pgxpool.Pool) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var due bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM classifier_pool_dirty) AND pool_refreshed_at <= now()-interval '6 hours' FROM tag_statistics_state`).Scan(&due); err != nil || !due {
		return err
	}
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, tagStatisticsWorkerLock); err != nil {
		return err
	}
	res, err := tx.Exec(ctx, `UPDATE tag_statistics_state SET pool_refreshed_at=now()
 WHERE pool_refreshed_at <= now()-interval '6 hours'`)
	if err != nil || res.RowsAffected() == 0 {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM classifier_pool_dirty`); err != nil {
		return err
	}
	if err = scheduleClassifiers(ctx, tx, false); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func BeginClassifierRebuild(ctx context.Context, pool *pgxpool.Pool, id int64, legacyProfile string, legacyDims int) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Serialize the rebuild with incremental statistics publication.
	if _, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, tagStatisticsWorkerLock); err != nil {
		return err
	}
	var started bool
	if err = tx.QueryRow(ctx, `SELECT classifier_rebuild_id IS NOT DISTINCT FROM $1 FROM tag_statistics_state FOR UPDATE`, id).Scan(&started); err != nil || started {
		return err
	}
	if legacyProfile != "" {
		if err = adoptLegacyProfileTx(ctx, tx, legacyProfile, legacyDims); err != nil {
			return err
		}
	}
	if err = rebuildTagStatisticsTx(ctx, tx); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM classifier_pool_dirty`); err != nil {
		return err
	}
	if err = scheduleClassifiers(ctx, tx, true); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE tag_statistics_state SET classifier_rebuild_id=$1,pool_refreshed_at=now()`, id); err != nil {
		return err
	}
	// Publish the scorer revision after all statistics and classifier locks are acquired.
	if err = bumpTagScorerRevisionTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func adoptLegacyProfileTx(ctx context.Context, tx pgx.Tx, legacyProfile string, legacyDims int) error {
	// Serialize profile changes with tag edits so each dirty marker points
	// to the profile the edit actually changed.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, legacyProfileLock); err != nil {
		return err
	}
	expectedDims, err := resolveProfileDimensionsTx(ctx, tx, legacyProfile, legacyDims)
	if err != nil {
		return err
	}
	if expectedDims <= 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `UPDATE media_embedding
SET value=NULL, status='failed',
 error='Legacy embedding dimension does not match the active model. Use Repair media processing in Settings to regenerate it.'
WHERE profile='' AND space_id='vision' AND status='ready' AND value IS NOT NULL AND vector_dims(value)<>$1`, expectedDims); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE media_embedding SET profile=$1
WHERE profile='' AND space_id='vision' AND status='ready' AND value IS NOT NULL AND vector_dims(value)=$2`, legacyProfile, expectedDims)
	return err
}

func resolveProfileDimensionsTx(ctx context.Context, tx pgx.Tx, profile string, requestedDims int) (int, error) {
	var existingDims int
	err := tx.QueryRow(ctx, `SELECT dimensions FROM embedding_profile WHERE space_id=$1 AND profile=$2`, DefaultEmbeddingSpace, profile).Scan(&existingDims)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	if err == nil {
		if requestedDims > 0 && requestedDims != existingDims {
			return 0, fmt.Errorf("profile %q requires %d dimensions, got %d", profile, existingDims, requestedDims)
		}
		return existingDims, nil
	}
	if requestedDims > 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO embedding_profile (space_id, profile, dimensions)
VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, DefaultEmbeddingSpace, profile, requestedDims); err != nil {
			return 0, err
		}
		return resolveProfileDimensionsTx(ctx, tx, profile, 0)
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT vector_dims(value) FROM media_embedding
WHERE space_id=$1 AND profile='' AND status='ready' AND value IS NOT NULL LIMIT 2`, DefaultEmbeddingSpace)
	if err != nil {
		return 0, err
	}
	dims, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return 0, err
	}
	if len(dims) == 0 {
		return 0, nil
	}
	if len(dims) > 1 {
		return 0, errors.New("legacy embeddings have multiple dimensions; specify the active profile width")
	}
	if _, err := tx.Exec(ctx, `INSERT INTO embedding_profile (space_id, profile, dimensions)
VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, DefaultEmbeddingSpace, profile, dims[0]); err != nil {
		return 0, err
	}
	return resolveProfileDimensionsTx(ctx, tx, profile, 0)
}

func FinishClassifierRebuild(ctx context.Context, pool *pgxpool.Pool, id int64) (bool, error) {
	res, err := pool.Exec(ctx, `UPDATE tag_statistics_state SET classifier_rebuilt_at=now()
 WHERE classifier_rebuild_id=$1 AND NOT EXISTS(SELECT FROM tag_classifier WHERE processed<rebuild_target)`, id)
	return err == nil && res.RowsAffected() == 1, err
}

// NextClassifierWorkAt reports the earliest timestamp when a pending classifier
// or dirty contrast pool refresh becomes due, or nil when all work is caught up.
func NextClassifierWorkAt(ctx context.Context, pool *pgxpool.Pool) (*time.Time, error) {
	var next *time.Time
	err := pool.QueryRow(ctx, `SELECT LEAST(
 (SELECT min(due_at) FROM tag_classifier WHERE space_id=$1 AND processed<revision),
 (SELECT CASE WHEN EXISTS(SELECT FROM classifier_pool_dirty)
  THEN pool_refreshed_at + interval '6 hours' END FROM tag_statistics_state)
)`, DefaultEmbeddingSpace).Scan(&next)
	return next, err
}

type classifierSnapshot struct {
	tagID, revision int64
	profile         string
	poolRefreshed   time.Time
	data            tagmodel.Dataset
	initial         []float64
}

func weakSampleCursor(tagID int64, profile string) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%d:%s", tagID, profile))
	return hex.EncodeToString(sum[:16])
}

func (s *classifierSnapshot) read(ctx context.Context, tx pgx.Tx, rebuild bool) error {
	var prev *pgvector.Vector
	var bias *float64
	var count int
	err := tx.QueryRow(ctx, `SELECT c.tag_id,c.profile,c.revision,
 CASE WHEN c.model_version=$3 THEN c.weights END,c.bias,coalesce(s.positive_count,0),(SELECT pool_refreshed_at FROM tag_statistics_state)
 FROM tag_classifier c LEFT JOIN tag_statistics s USING(tag_id,space_id,profile)
 WHERE c.space_id=$1 AND c.processed<c.revision
 AND (CASE WHEN $2 THEN c.processed<c.rebuild_target ELSE c.due_at<=now() END)
 ORDER BY c.due_at,c.tag_id,c.profile LIMIT 1`, DefaultEmbeddingSpace, rebuild, tagmodel.Version).Scan(&s.tagID, &s.profile, &s.revision, &prev, &bias, &count, &s.poolRefreshed)
	if err != nil || count < tagmodel.MinimumPositives {
		return err
	}
	if prev != nil && bias != nil {
		for _, v := range prev.Slice() {
			s.initial = append(s.initial, float64(v))
		}
		s.initial = append(s.initial, *bias)
	}
	// Deterministic tag-seeded wrap-around seek over the profile index gives each
	// tag a distinct, reproducible unlabeled contrast sample without sorting all rows.
	rows, err := tx.Query(ctx, `WITH confirmed AS (
 SELECT media_id,0 AS source FROM media_tag WHERE tag_id=$1
 UNION ALL SELECT n.media_id,1 FROM media_negative_tag n WHERE n.tag_id=$1
 AND NOT EXISTS (SELECT FROM media_tag p WHERE p.media_id=n.media_id AND p.tag_id=n.tag_id)
 ), weak_head AS (
 SELECT e.media_id,2 AS source FROM media_embedding e
 WHERE e.space_id=$2 AND e.profile=$3 AND e.status='ready' AND e.value IS NOT NULL
 AND l2_norm(e.value)>0 AND e.media_id >= $5
 AND NOT EXISTS(SELECT FROM confirmed c WHERE c.media_id=e.media_id)
 ORDER BY e.media_id LIMIT $4
 ), weak_tail AS (
 SELECT e.media_id,2 AS source FROM media_embedding e
 WHERE e.space_id=$2 AND e.profile=$3 AND e.status='ready' AND e.value IS NOT NULL
 AND l2_norm(e.value)>0 AND e.media_id < $5
 AND NOT EXISTS(SELECT FROM confirmed c WHERE c.media_id=e.media_id)
 ORDER BY e.media_id LIMIT $4
 ), weak AS (
 SELECT media_id, source FROM (
  SELECT media_id, source, 0 AS part FROM weak_head
  UNION ALL
  SELECT media_id, source, 1 AS part FROM weak_tail
 ) w
 ORDER BY part, media_id LIMIT $4
 )
 SELECT x.source,e.value FROM (SELECT * FROM confirmed UNION ALL SELECT * FROM weak) x
 JOIN media_embedding e ON e.media_id=x.media_id AND e.space_id=$2 AND e.profile=$3
 WHERE e.status='ready' AND e.value IS NOT NULL AND l2_norm(e.value)>0
 ORDER BY x.source,x.media_id`, s.tagID, DefaultEmbeddingSpace, s.profile, min(tagmodel.WeakLimit, 4*count), weakSampleCursor(s.tagID, s.profile))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var source int
		var v pgvector.HalfVector
		if err := rows.Scan(&source, &v); err != nil {
			return err
		}
		if err := s.data.Add(v.Slice(), tagmodel.Source(source)); err != nil {
			return err
		}
	}
	return rows.Err()
}

// ClassifierLeaseLock serializes classifier fitting across background workers.
const ClassifierLeaseLock int64 = 731926482

var ErrClassifierBusy = errors.New("classifier fit already in progress")

// FitNextClassifier holds only a worker lease during optimization. Source
// transactions remain independent. Publication compares the captured revision.
func FitNextClassifier(ctx context.Context, pool *pgxpool.Pool, rebuild bool) (bool, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Release()
	var locked bool
	if err = conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, ClassifierLeaseLock).Scan(&locked); err != nil {
		return false, err
	}
	if !locked {
		return false, ErrClassifierBusy
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := conn.Exec(cleanup, `SELECT pg_advisory_unlock($1)`, ClassifierLeaseLock); err != nil {
			conn.Hijack().Close(cleanup)
		}
	}()
	var s classifierSnapshot
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	err = s.read(ctx, tx, rebuild)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err = tx.Commit(ctx); err != nil {
		return false, err
	}
	var weights *pgvector.Vector
	var bias float64
	if s.data.Eligible() {
		params, fitErr := s.data.Fit(ctx, s.initial)
		if fitErr != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			_, err = conn.Exec(ctx, `UPDATE tag_classifier SET last_error=$4,due_at=now()+interval '15 minutes'
   WHERE tag_id=$1 AND space_id='vision' AND profile=$2 AND revision=$3`, s.tagID, s.profile, s.revision, fitErr.Error())
			return false, errors.Join(fitErr, err)
		}
		w := make([]float32, s.data.Dimensions())
		for j := range w {
			w[j] = float32(params[j])
		}
		v := pgvector.NewVector(w)
		weights = &v
		bias = params[len(w)]
	}
	pubTx, err := conn.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer pubTx.Rollback(ctx)
	res, err := pubTx.Exec(ctx, `UPDATE tag_classifier SET processed=revision,weights=$4,bias=$5,model_version=$6,
 trained_at=now(),positives=$7,rejections=$8,weak=$9,pool_refreshed_at=$10,last_error=NULL
 WHERE tag_id=$1 AND space_id='vision' AND profile=$2 AND revision=$3`, s.tagID, s.profile, s.revision,
		weights, bias, tagmodel.Version, s.data.Counts[0], s.data.Counts[1], s.data.Counts[2], s.poolRefreshed)
	if err != nil {
		return false, err
	}
	if res.RowsAffected() > 0 {
		if err := bumpTagScorerRevisionTx(ctx, pubTx); err != nil {
			return false, err
		}
	}
	if err := pubTx.Commit(ctx); err != nil {
		return false, err
	}
	return true, nil
}
