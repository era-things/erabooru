package db

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"era/booru/internal/config"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvector "github.com/pgvector/pgvector-go"
	pgxvec "github.com/pgvector/pgvector-go/pgx"
)

var ErrDefaultFilter = errors.New("cannot delete the default hidden tag filter")

type Media struct {
	ID           string
	OriginalName string
	Generation   string
	Status       string
	Error        *string
	Format       string
	Width        int
	Height       int
	Duration     *int
	VipsPreview  bool
	Size         int64
	UploadedAt   time.Time
	Tags         []Tag
	Dates        []DateValue
	Embeddings   []Embedding
}

type Tag struct {
	ID    int64
	Name  string
	Count int
}

type DateValue struct {
	Name  string
	Value time.Time
}

type Embedding struct {
	Space  string
	Status string
	Error  *string
	Value  pgvector.Vector
}

const (
	DefaultEmbeddingSpace = "vision"
	EmbeddingDimensions   = 768
	currentSchemaVersion  = 10
)

var iterativeScanCache sync.Map // map[string]bool keyed by host:port/database

type connConfigurer interface {
	Config() *pgx.ConnConfig
}

type poolConfigurer interface {
	Config() *pgxpool.Config
}

func dbCacheKey(q any) string {
	switch v := q.(type) {
	case pgx.Tx:
		cfg := v.Conn().Config()
		return fmt.Sprintf("%s:%d/%s", cfg.Host, cfg.Port, cfg.Database)
	case connConfigurer:
		cfg := v.Config()
		return fmt.Sprintf("%s:%d/%s", cfg.Host, cfg.Port, cfg.Database)
	case poolConfigurer:
		cfg := v.Config().ConnConfig
		return fmt.Sprintf("%s:%d/%s", cfg.Host, cfg.Port, cfg.Database)
	default:
		return ""
	}
}

// parsePgvectorIterativeScan parses a pgvector extversion string and reports
// whether it is >= 0.8 (where hnsw.iterative_scan was introduced).
func parsePgvectorIterativeScan(extversion string) (bool, error) {
	parts := strings.Split(strings.TrimSpace(extversion), ".")
	if len(parts) < 2 {
		return false, fmt.Errorf("unexpected pgvector version %q", extversion)
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return false, fmt.Errorf("invalid pgvector major version %q: %w", extversion, err)
	}
	minorPart := parts[1]
	for i, r := range minorPart {
		if r < '0' || r > '9' {
			minorPart = minorPart[:i]
			break
		}
	}
	minor, err := strconv.Atoi(minorPart)
	if err != nil {
		return false, fmt.Errorf("invalid pgvector minor version %q: %w", extversion, err)
	}
	return major > 0 || minor >= 8, nil
}

// ConfigureVectorScan sets transaction-local HNSW search parameters for the
// current read transaction, enabling iterative scans when pgvector >= 0.8 is installed.
func ConfigureVectorScan(ctx context.Context, tx pgx.Tx, efSearch int) error {
	iterativeScanOK, err := SupportsIterativeScan(ctx, tx)
	if err != nil {
		return err
	}
	efSearch = max(40, efSearch)
	if iterativeScanOK {
		_, err := tx.Exec(ctx, `SELECT set_config('hnsw.ef_search', $1, true), set_config('hnsw.iterative_scan', 'strict_order', true)`, strconv.Itoa(efSearch))
		return err
	}
	_, err = tx.Exec(ctx, `SELECT set_config('hnsw.ef_search', $1, true)`, strconv.Itoa(efSearch))
	return err
}

// SupportsIterativeScan reports whether the connected database's installed
// pgvector extension version supports hnsw.iterative_scan (>= 0.8).
func SupportsIterativeScan(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) (bool, error) {
	key := dbCacheKey(q)
	if key != "" {
		if cached, ok := iterativeScanCache.Load(key); ok {
			return cached.(bool), nil
		}
	}
	var extversion string
	if err := q.QueryRow(ctx, `SELECT extversion FROM pg_extension WHERE extname = 'vector'`).Scan(&extversion); err != nil {
		return false, fmt.Errorf("query pgvector version: %w", err)
	}
	supported, err := parsePgvectorIterativeScan(extversion)
	if err != nil {
		return false, err
	}
	if key != "" {
		iterativeScanCache.Store(key, supported)
	}
	return supported, nil
}

// WithReadTx runs fn inside a read-only transaction, reusing tx if q is already
// a pgx.Tx or opening one from a *pgxpool.Pool.
func WithReadTx(ctx context.Context, q any, fn func(pgx.Tx) error) error {
	if tx, ok := q.(pgx.Tx); ok {
		return fn(tx)
	}
	pool, ok := q.(*pgxpool.Pool)
	if !ok {
		return fmt.Errorf("unsupported query runner %T", q)
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// NormalizeVector returns a unit-length copy of v and its finite positive L2
// norm (0 if v is zero, NaN, or Inf).
func NormalizeVector(v []float32) ([]float32, float64) {
	out := make([]float32, len(v))
	var sumSq float64
	for _, x := range v {
		sumSq += float64(x) * float64(x)
	}
	if sumSq <= 0 || math.IsInf(sumSq, 0) || math.IsNaN(sumSq) {
		return out, 0
	}
	norm := math.Sqrt(sumSq)
	scale := 1 / norm
	for i, x := range v {
		out[i] = float32(float64(x) * scale)
	}
	return out, norm
}

func toStoredHalfVector(v pgvector.Vector) pgvector.HalfVector {
	norm, _ := NormalizeVector(v.Slice())
	return pgvector.NewHalfVector(norm)
}

type HiddenTagFilter struct {
	ID        int64
	Value     string
	CreatedAt time.Time
}

func Open(ctx context.Context, cfg *config.Config) (*pgxpool.Pool, error) {
	poolCfg, err := pgxpool.ParseConfig(cfg.PostgresDSN)
	if err != nil {
		return nil, err
	}
	// Ensure the pgvector extension exists once before building the pool so
	// pooled connections only need to register codecs in AfterConnect.
	bootstrap, err := pgx.ConnectConfig(ctx, poolCfg.ConnConfig.Copy())
	if err != nil {
		return nil, err
	}
	if _, err := bootstrap.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS vector`); err != nil {
		_ = bootstrap.Close(ctx)
		return nil, err
	}
	_ = bootstrap.Close(ctx)

	poolCfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		return pgxvec.RegisterTypes(ctx, conn)
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, err
	}
	if err := migrate(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	if _, err := SupportsIterativeScan(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}

func migrate(ctx context.Context, pool *pgxpool.Pool) error {
	var incompatible bool
	if err := pool.QueryRow(ctx, `SELECT to_regclass('media') IS NOT NULL AND NOT EXISTS (
		SELECT 1 FROM pg_attribute
		WHERE attrelid = to_regclass('media') AND attname = 'generation' AND NOT attisdropped
	)`).Scan(&incompatible); err != nil {
		return err
	}
	if incompatible {
		return errors.New("database uses the previous schema; reset the PostgreSQL volume before starting this version")
	}

	var existingVersion int
	if err := pool.QueryRow(ctx, `SELECT COALESCE((
		SELECT version FROM schema_version WHERE singleton
	), 0)`).Scan(&existingVersion); err != nil {
		// schema_version may not exist on a fresh database.
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42P01" {
			return err
		}
	}
	if existingVersion >= currentSchemaVersion {
		return ensureTagStatisticsInitialized(ctx, pool)
	}

	_, err := pool.Exec(ctx, `
CREATE EXTENSION IF NOT EXISTS vector;

CREATE TABLE IF NOT EXISTS schema_version (
	singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
	version integer NOT NULL
);

CREATE TABLE IF NOT EXISTS media (
    id text PRIMARY KEY,
	generation text NOT NULL,
	status text NOT NULL CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed')),
	error text,
    format text,
    width integer CHECK (width > 0),
    height integer CHECK (height > 0),
    duration integer CHECK (duration >= 0),
    vips_preview boolean NOT NULL DEFAULT false,
    size bigint NOT NULL CHECK (size >= 0),
    uploaded_at timestamptz NOT NULL DEFAULT now(),
    original_name text NOT NULL DEFAULT ''
);

-- Existing media has no recoverable filename. Preserve its content and leave the name empty.
ALTER TABLE media ADD COLUMN IF NOT EXISTS original_name text NOT NULL DEFAULT '';
ALTER TABLE media ADD COLUMN IF NOT EXISTS vips_preview boolean NOT NULL DEFAULT false;

-- Upgrade existing installations without resetting their media.
ALTER TABLE media DROP CONSTRAINT IF EXISTS media_status_check;
ALTER TABLE media ADD CONSTRAINT media_status_check
    CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed'));
CREATE INDEX IF NOT EXISTS media_ready_uploaded_idx
    ON media (uploaded_at DESC, id DESC) WHERE status = 'ready';

-- Retained after cleanup so repair cannot resurrect intentionally deleted files.
CREATE TABLE IF NOT EXISTS deleted_media (
    id text PRIMARY KEY,
    generation text NOT NULL,
    cleaned_at timestamptz
);

CREATE TABLE IF NOT EXISTS tag (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name text NOT NULL UNIQUE,
    type text NOT NULL DEFAULT 'user_tag' CHECK (type IN ('user_tag', 'meta_tag'))
);
CREATE INDEX IF NOT EXISTS tag_name_pattern_idx ON tag (name text_pattern_ops);

CREATE TABLE IF NOT EXISTS media_tag (
    media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE,
    PRIMARY KEY (media_id, tag_id)
);
DROP INDEX IF EXISTS media_tag_tag_id_idx;
CREATE INDEX IF NOT EXISTS media_tag_tag_id_idx ON media_tag(tag_id, media_id);

CREATE TABLE IF NOT EXISTS media_date (
    media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    name text NOT NULL,
    value date NOT NULL,
    PRIMARY KEY (media_id, name)
);

CREATE TABLE IF NOT EXISTS embedding_space (
	id text PRIMARY KEY,
	model text NOT NULL,
	dimensions integer NOT NULL CHECK (dimensions > 0),
	distance text NOT NULL CHECK (distance IN ('cosine', 'inner_product', 'l2'))
);
INSERT INTO embedding_space (id, model, dimensions, distance)
VALUES ('vision', 'siglip2-base', 768, 'inner_product') ON CONFLICT (id) DO NOTHING;

CREATE TABLE IF NOT EXISTS media_embedding (
    media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE,
	space_id text NOT NULL REFERENCES embedding_space(id),
	generation text NOT NULL,
	status text NOT NULL CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed')),
	error text,
    value halfvec(768),
    profile text NOT NULL DEFAULT '',
    PRIMARY KEY (media_id, space_id)
);
ALTER TABLE media_embedding ADD COLUMN IF NOT EXISTS profile text NOT NULL DEFAULT '';
DO $$
BEGIN
    IF EXISTS (
        SELECT 1 FROM pg_attribute a
        JOIN pg_type t ON t.oid = a.atttypid
        WHERE a.attrelid = 'media_embedding'::regclass
          AND a.attname = 'value'
          AND NOT a.attisdropped
          AND t.typname <> 'halfvec'
    ) THEN
        DROP INDEX IF EXISTS media_embedding_vision_hnsw_idx;
        DROP INDEX IF EXISTS media_embedding_sample;
        DROP TRIGGER IF EXISTS classifier_pool_changed ON media_embedding;
        ALTER TABLE media_embedding
            DROP COLUMN IF EXISTS value_norm,
            DROP COLUMN IF EXISTS value_dimensions;
        UPDATE media_embedding
            SET value = NULL, status = 'failed',
                error = 'Legacy embedding has invalid dimensions. Use Repair media processing in Settings to regenerate it.'
            WHERE value IS NOT NULL AND vector_dims(value) <> 768;
        -- Flush any deferred tag_review_changed events queued by the UPDATE above
        -- before altering the table structure.
        SET CONSTRAINTS ALL IMMEDIATE;
        ALTER TABLE media_embedding
            ALTER COLUMN value TYPE halfvec(768) USING (
                CASE
                    WHEN value IS NOT NULL AND vector_norm(value) > 0
                        THEN l2_normalize(value::vector(768))::halfvec(768)
                    ELSE value::vector(768)::halfvec(768)
                END
            );
        IF to_regclass('tag_statistics_state') IS NOT NULL THEN
            UPDATE tag_statistics_state SET initialized = false;
        END IF;
        IF to_regclass('tag_classifier') IS NOT NULL THEN
            UPDATE tag_classifier SET revision = revision + 1, due_at = now(), last_error = NULL;
        END IF;
    END IF;
END $$;
ALTER TABLE media_embedding DROP CONSTRAINT IF EXISTS media_embedding_status_check;
ALTER TABLE media_embedding ADD CONSTRAINT media_embedding_status_check
    CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed'));
CREATE INDEX IF NOT EXISTS media_embedding_vision_hnsw_idx
    ON media_embedding USING hnsw (value halfvec_ip_ops)
	WHERE space_id = 'vision' AND status = 'ready';

CREATE TABLE IF NOT EXISTS hidden_tag_filter (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    value text NOT NULL UNIQUE CHECK (length(value) <= 1024),
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS app_settings (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    active_hidden_filter_id bigint NOT NULL REFERENCES hidden_tag_filter(id)
);
`)
	if err != nil {
		return err
	}
	if err := migrateTagStatistics(ctx, pool); err != nil {
		return err
	}
	if _, err := pool.Exec(ctx, `DO $$
DECLARE tbl text;
BEGIN
	FOREACH tbl IN ARRAY ARRAY['media', 'media_embedding', 'media_tag', 'media_negative_tag', 'tag', 'tag_statistics', 'tag_classifier'] LOOP
		IF to_regclass(tbl) IS NOT NULL THEN
			EXECUTE format('DROP TRIGGER IF EXISTS tag_review_changed ON %I', tbl);
		END IF;
	END LOOP;
END $$;
DROP FUNCTION IF EXISTS invalidate_tag_review();
DROP TABLE IF EXISTS tag_review_state;`); err != nil {
		return err
	}
	if err := EnsureHiddenTagDefaults(ctx, pool); err != nil {
		return err
	}
	_, err = pool.Exec(ctx, `INSERT INTO schema_version (singleton, version) VALUES (true, $1)
ON CONFLICT (singleton) DO UPDATE SET version = EXCLUDED.version`, currentSchemaVersion)
	return err
}

func IsConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func InsertQueuedMedia(ctx context.Context, tx pgx.Tx, id, generation, originalName string, size int64, uploadedAt time.Time) (bool, error) {
	result, err := tx.Exec(ctx, `INSERT INTO media (id, generation, original_name, status, size, uploaded_at)
VALUES ($1, $2, $3, 'queued', $4, $5) ON CONFLICT (id) DO NOTHING`, id, generation, originalName, size, uploadedAt)
	return err == nil && result.RowsAffected() == 1, err
}

func StartIngestion(ctx context.Context, pool *pgxpool.Pool, id, generation string) (bool, error) {
	result, err := pool.Exec(ctx, `UPDATE media SET status = 'processing', error = NULL
WHERE id = $1 AND generation = $2 AND status IN ('queued', 'processing', 'retrying')`, id, generation)
	return err == nil && result.RowsAffected() == 1, err
}

func RecordIngestionError(ctx context.Context, pool *pgxpool.Pool, id, generation, status string, cause error) error {
	_, err := pool.Exec(ctx, `UPDATE media SET status = $3, error = $4
WHERE id = $1 AND generation = $2 AND status IN ('queued', 'processing', 'retrying')`, id, generation, status, cause.Error())
	return err
}

func CompleteIngestionTx(ctx context.Context, tx pgx.Tx, item Media) error {
	result, err := tx.Exec(ctx, `UPDATE media SET status = 'ready', error = NULL,
format = $3, width = $4, height = $5, duration = $6, size = $7, vips_preview = $8
WHERE id = $1 AND generation = $2 AND status IN ('queued', 'processing', 'retrying')`, item.ID, item.Generation, item.Format, item.Width, item.Height, item.Duration, item.Size, item.VipsPreview)
	if err != nil {
		return err
	}
	if result.RowsAffected() != 1 {
		return pgx.ErrNoRows
	}
	var tagID int64
	err = tx.QueryRow(ctx, `SELECT id FROM tag WHERE name = 'tagme'`).Scan(&tagID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `INSERT INTO tag (name) VALUES ('tagme')
ON CONFLICT (name) DO UPDATE SET name = EXCLUDED.name RETURNING id`).Scan(&tagID)
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO media_tag (media_id, tag_id) VALUES ($1, $2)
ON CONFLICT DO NOTHING`, item.ID, tagID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO media_date (media_id, name, value)
SELECT id, 'upload', uploaded_at FROM media WHERE id = $1 ON CONFLICT DO NOTHING`, item.ID); err != nil {
		return err
	}
	return nil
}

// QueueEmbeddingTx preserves an already-ready vector for this media generation.
func QueueEmbeddingTx(ctx context.Context, tx pgx.Tx, mediaID, generation, space string) (bool, error) {
	if err := LockMediaTx(ctx, tx, mediaID); err != nil {
		return false, err
	}
	var queued bool
	var oldProfile *string
	err := tx.QueryRow(ctx, `WITH previous AS (
 SELECT profile FROM media_embedding WHERE media_id=$1 AND space_id=$2
 AND status='ready' AND value IS NOT NULL AND l2_norm(value)>0
), queued AS (
 INSERT INTO media_embedding (media_id, space_id, generation, status)
VALUES ($1, $2, $3, 'queued')
ON CONFLICT (media_id, space_id) DO UPDATE
SET generation = EXCLUDED.generation, status = 'queued', error = NULL, value = NULL, profile = ''
WHERE media_embedding.generation <> EXCLUDED.generation OR media_embedding.status <> 'ready'
 RETURNING 1
)
SELECT EXISTS (SELECT FROM queued), (SELECT profile FROM previous)`, mediaID, space, generation).Scan(&queued, &oldProfile)
	if err != nil {
		return false, err
	}
	if queued && oldProfile != nil {
		return true, markDirtyEmbeddingTagsTx(ctx, tx, mediaID, space, *oldProfile)
	}
	return queued, nil
}

// ImportEmbeddingTx records a supplied vector before metadata ingestion completes.
func ImportEmbeddingTx(ctx context.Context, tx pgx.Tx, mediaID, generation string, value pgvector.Vector, profile ...string) error {
	if err := LockMediaTx(ctx, tx, mediaID); err != nil {
		return err
	}
	var usable bool
	activeProfile := embeddingProfile(profile)
	err := tx.QueryRow(ctx, `INSERT INTO media_embedding (media_id, space_id, generation, status, value, profile)
SELECT id, $3, generation, 'ready', $4, $5 FROM media WHERE id=$1 AND generation=$2
RETURNING l2_norm(value)>0`, mediaID, generation, DefaultEmbeddingSpace, toStoredHalfVector(value), activeProfile).Scan(&usable)
	if err != nil {
		return err
	}
	if !usable {
		return nil
	}
	return markDirtyEmbeddingTagsTx(ctx, tx, mediaID, DefaultEmbeddingSpace, activeProfile)
}

func StartEmbedding(ctx context.Context, pool *pgxpool.Pool, mediaID, generation, space string) (bool, error) {
	result, err := pool.Exec(ctx, `UPDATE media_embedding e SET status = 'processing', error = NULL
FROM media m WHERE e.media_id = m.id AND e.media_id = $1 AND e.space_id = $2
AND e.generation = $3 AND m.generation = $3 AND m.status = 'ready' AND e.status IN ('queued', 'processing', 'retrying')`, mediaID, space, generation)
	return err == nil && result.RowsAffected() == 1, err
}

func RecordEmbeddingError(ctx context.Context, pool *pgxpool.Pool, mediaID, generation, space, status string, cause error) error {
	_, err := pool.Exec(ctx, `UPDATE media_embedding SET status = $4, error = $5
WHERE media_id = $1 AND space_id = $2 AND generation = $3
AND status IN ('queued', 'processing', 'retrying')`, mediaID, space, generation, status, cause.Error())
	return err
}

func CompleteEmbedding(ctx context.Context, pool *pgxpool.Pool, mediaID, generation, space string, value pgvector.Vector, profile ...string) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := LockMediaTx(ctx, tx, mediaID); err != nil {
		return err
	}
	var usable bool
	activeProfile := embeddingProfile(profile)
	err = tx.QueryRow(ctx, `UPDATE media_embedding e SET status = 'ready', error = NULL, value = $4, profile = $5
FROM media m WHERE e.media_id = m.id AND e.media_id = $1 AND e.space_id = $2
AND e.generation = $3 AND m.generation = $3 AND m.status = 'ready' AND e.status IN ('queued', 'processing', 'retrying')
RETURNING l2_norm(e.value)>0`, mediaID, space, generation, toStoredHalfVector(value), activeProfile).Scan(&usable)
	if err != nil {
		return err
	}
	if usable {
		if err := markDirtyEmbeddingTagsTx(ctx, tx, mediaID, space, activeProfile); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func MediaExists(ctx context.Context, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id string) (bool, error) {
	var exists bool
	err := pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM media WHERE id = $1)`, id).Scan(&exists)
	return exists, err
}

func MediaLifecycle(ctx context.Context, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id string) (generation, status string, err error) {
	err = pool.QueryRow(ctx, `SELECT generation, status FROM media WHERE id = $1`, id).Scan(&generation, &status)
	return
}

func RequeueIngestionTx(ctx context.Context, tx pgx.Tx, id, generation string) error {
	_, err := tx.Exec(ctx, `UPDATE media SET status = 'queued', error = NULL WHERE id = $1 AND generation = $2`, id, generation)
	return err
}

func EmbeddingLifecycle(ctx context.Context, pool interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, mediaID, space string) (status string, err error) {
	err = pool.QueryRow(ctx, `SELECT status FROM media_embedding WHERE media_id = $1 AND space_id = $2`, mediaID, space).Scan(&status)
	return
}

func GetMedia(ctx context.Context, pool *pgxpool.Pool, id string) (Media, error) {
	return getMedia(ctx, pool, id, true)
}

func GetMediaDetail(ctx context.Context, pool *pgxpool.Pool, id string) (Media, error) {
	return getMedia(ctx, pool, id, false)
}

func getMedia(ctx context.Context, pool *pgxpool.Pool, id string, readyOnly bool) (Media, error) {
	var item Media
	err := pool.QueryRow(ctx, `SELECT id, original_name, generation, status, error, COALESCE(format, ''), COALESCE(width, 0), COALESCE(height, 0), duration, size, uploaded_at, vips_preview
FROM media WHERE id = $1 AND (NOT $2 OR status = 'ready')`, id, readyOnly).
		Scan(&item.ID, &item.OriginalName, &item.Generation, &item.Status, &item.Error, &item.Format, &item.Width, &item.Height, &item.Duration, &item.Size, &item.UploadedAt, &item.VipsPreview)
	if err != nil {
		return Media{}, err
	}
	tagRows, err := pool.Query(ctx, `SELECT t.id, t.name, (SELECT count(*)::int FROM media_tag all_mt WHERE all_mt.tag_id = t.id)
FROM tag t JOIN media_tag mt ON mt.tag_id = t.id WHERE mt.media_id = $1 ORDER BY t.name`, id)
	if err != nil {
		return Media{}, err
	}
	item.Tags, err = pgx.CollectRows(tagRows, pgx.RowToStructByPos[Tag])
	if err != nil {
		return Media{}, err
	}

	dateRows, err := pool.Query(ctx, `SELECT name, value FROM media_date WHERE media_id = $1 ORDER BY name`, id)
	if err != nil {
		return Media{}, err
	}
	item.Dates, err = pgx.CollectRows(dateRows, pgx.RowToStructByPos[DateValue])
	if err != nil {
		return Media{}, err
	}

	embeddingRows, err := pool.Query(ctx, `SELECT space_id, status, error FROM media_embedding WHERE media_id = $1 ORDER BY space_id`, id)
	if err != nil {
		return Media{}, err
	}
	item.Embeddings, err = pgx.CollectRows(embeddingRows, func(row pgx.CollectableRow) (Embedding, error) {
		var embedding Embedding
		err := row.Scan(&embedding.Space, &embedding.Status, &embedding.Error)
		return embedding, err
	})
	if err != nil {
		return Media{}, err
	}
	return item, nil
}

func GetMediaVector(ctx context.Context, pool *pgxpool.Pool, mediaID, space string) ([]float32, string, error) {
	if space == "" {
		space = DefaultEmbeddingSpace
	}
	var vector pgvector.HalfVector
	err := pool.QueryRow(ctx, `SELECT value FROM media_embedding
WHERE media_id = $1 AND space_id = $2 AND status = 'ready' AND value IS NOT NULL`, mediaID, space).Scan(&vector)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, space, nil
	}
	if err != nil {
		return nil, "", err
	}
	return vector.Slice(), space, nil
}

func SetMediaTags(ctx context.Context, pool *pgxpool.Pool, mediaID string, names []string) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	err = withDirtyMediaTagsTx(ctx, tx, mediaID, func() error {
		exists, err := MediaExists(ctx, tx, mediaID)
		if err != nil {
			return err
		}
		if !exists {
			return pgx.ErrNoRows
		}
		return setMediaTagsTx(ctx, tx, mediaID, names)
	})
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func scanTagIDs(rows pgx.Rows, dst map[string]int64) error {
	defer rows.Close()
	for rows.Next() {
		var name string
		var id int64
		if err := rows.Scan(&name, &id); err != nil {
			return err
		}
		dst[name] = id
	}
	return rows.Err()
}

func replaceTagLinksTx(ctx context.Context, tx pgx.Tx, table, mediaID string, names []string) error {
	if table != "media_tag" && table != "media_negative_tag" {
		return fmt.Errorf("invalid tag link table %q", table)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE media_id=$1`, mediaID); err != nil {
		return err
	}
	if len(names) == 0 {
		return nil
	}
	byName := make(map[string]int64, len(names))
	unique := make([]string, 0, len(names))
	for _, name := range names {
		if _, seen := byName[name]; !seen {
			byName[name] = 0
			unique = append(unique, name)
		}
	}
	rows, err := tx.Query(ctx, `SELECT name, id FROM tag WHERE name = ANY($1)`, unique)
	if err != nil {
		return err
	}
	if err := scanTagIDs(rows, byName); err != nil {
		return err
	}

	missing := make([]string, 0)
	for _, name := range unique {
		if byName[name] == 0 {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		insRows, err := tx.Query(ctx, `INSERT INTO tag (name) SELECT unnest($1::text[]) ORDER BY 1
ON CONFLICT (name) DO UPDATE SET name = EXCLUDED.name RETURNING name, id`, missing)
		if err != nil {
			return err
		}
		if err := scanTagIDs(insRows, byName); err != nil {
			return err
		}
	}

	tagIDs := make([]int64, 0, len(unique))
	for _, name := range unique {
		tagIDs = append(tagIDs, byName[name])
	}
	_, err = tx.Exec(ctx, `INSERT INTO `+table+` (media_id, tag_id)
SELECT $1, unnest($2::bigint[]) ON CONFLICT DO NOTHING`, mediaID, tagIDs)
	return err
}

func setMediaTagsTx(ctx context.Context, tx pgx.Tx, mediaID string, names []string) error {
	if err := replaceTagLinksTx(ctx, tx, "media_tag", mediaID, names); err != nil {
		return err
	}
	if len(names) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `DELETE FROM media_negative_tag n USING media_tag p
WHERE n.media_id=$1 AND p.media_id=n.media_id AND p.tag_id=n.tag_id`, mediaID)
	return err
}

func SetMediaDates(ctx context.Context, pool *pgxpool.Pool, mediaID string, dates []DateValue) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Ingestion holds this lock before updating media and inserting its default
	// upload date. Acquire it first so an override cannot race that insertion or
	// lock media_date before media and deadlock with ingestion.
	if err := LockMediaTx(ctx, tx, mediaID); err != nil {
		return err
	}
	if err := setMediaDatesTx(ctx, tx, mediaID, dates); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func setMediaDatesTx(ctx context.Context, tx pgx.Tx, mediaID string, dates []DateValue) error {
	if _, err := tx.Exec(ctx, `DELETE FROM media_date WHERE media_id = $1`, mediaID); err != nil {
		return err
	}
	names := make([]string, len(dates))
	values := make([]time.Time, len(dates))
	var uploadedAt *time.Time
	for i, date := range dates {
		names[i] = date.Name
		values[i] = date.Value
		if date.Name == "upload" {
			value := date.Value
			uploadedAt = &value
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO media_date (media_id, name, value)
SELECT $1, input.name, input.value FROM unnest($2::text[], $3::timestamptz[]) AS input(name, value)`, mediaID, names, values); err != nil {
		return err
	}
	if uploadedAt != nil {
		if _, err := tx.Exec(ctx, `UPDATE media SET uploaded_at = $2 WHERE id = $1`, mediaID, *uploadedAt); err != nil {
			return err
		}
	}
	return nil
}

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func ListTags(ctx context.Context, pool *pgxpool.Pool, prefix string, limit int) ([]Tag, error) {
	args := []any{}
	where := ""
	if prefix != "" {
		args = append(args, likeEscaper.Replace(prefix)+"%")
		where = `WHERE t.name LIKE $1 ESCAPE '\'`
	}
	query := `SELECT t.id, t.name, count(mt.media_id)::int FROM tag t
LEFT JOIN media_tag mt ON mt.tag_id = t.id ` + where + ` GROUP BY t.id, t.name`
	if prefix != "" {
		query += ` HAVING count(mt.media_id) > 0`
	}
	query += ` ORDER BY count(mt.media_id) DESC, t.name ASC`
	if limit > 0 {
		args = append(args, limit)
		query += fmt.Sprintf(" LIMIT $%d", len(args))
	}
	rows, err := pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Tag])
}

const defaultHiddenFilter = ""

func EnsureHiddenTagDefaults(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, `WITH default_filter AS (
    INSERT INTO hidden_tag_filter (value) VALUES ('')
    ON CONFLICT (value) DO UPDATE SET value = EXCLUDED.value RETURNING id
)
INSERT INTO app_settings (singleton, active_hidden_filter_id)
SELECT true, id FROM default_filter ON CONFLICT (singleton) DO NOTHING`)
	return err
}

func ListHiddenTagFilters(ctx context.Context, pool *pgxpool.Pool) ([]HiddenTagFilter, error) {
	rows, err := pool.Query(ctx, `SELECT id, value, created_at FROM hidden_tag_filter ORDER BY created_at, id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[HiddenTagFilter])
}

func CreateHiddenTagFilter(ctx context.Context, pool *pgxpool.Pool, value string) (HiddenTagFilter, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return HiddenTagFilter{}, errors.New("hidden tag filter cannot be empty")
	}
	var item HiddenTagFilter
	err := pool.QueryRow(ctx, `INSERT INTO hidden_tag_filter (value) VALUES ($1) RETURNING id, value, created_at`, value).
		Scan(&item.ID, &item.Value, &item.CreatedAt)
	return item, err
}

func ActiveHiddenTagFilter(ctx context.Context, pool *pgxpool.Pool) (HiddenTagFilter, error) {
	var item HiddenTagFilter
	err := pool.QueryRow(ctx, `SELECT f.id, f.value, f.created_at FROM app_settings s
JOIN hidden_tag_filter f ON f.id = s.active_hidden_filter_id WHERE s.singleton`).
		Scan(&item.ID, &item.Value, &item.CreatedAt)
	return item, err
}

func ActiveHiddenTagFilterValue(ctx context.Context, pool *pgxpool.Pool) (string, error) {
	item, err := ActiveHiddenTagFilter(ctx, pool)
	return item.Value, err
}

func SetActiveHiddenTagFilter(ctx context.Context, pool *pgxpool.Pool, id int64) error {
	result, err := pool.Exec(ctx, `UPDATE app_settings SET active_hidden_filter_id = $1
WHERE singleton AND EXISTS (SELECT 1 FROM hidden_tag_filter WHERE id = $1)`, id)
	if err == nil && result.RowsAffected() == 0 {
		return pgx.ErrNoRows
	}
	return err
}

func DeleteHiddenTagFilter(ctx context.Context, pool *pgxpool.Pool, id int64) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var value string
	err = tx.QueryRow(ctx, `SELECT value FROM hidden_tag_filter WHERE id = $1`, id).Scan(&value)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if value == defaultHiddenFilter {
		return ErrDefaultFilter
	}
	var defaultID int64
	if err := tx.QueryRow(ctx, `SELECT id FROM hidden_tag_filter WHERE value = ''`).Scan(&defaultID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE app_settings SET active_hidden_filter_id = $1 WHERE active_hidden_filter_id = $2`, defaultID, id); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM hidden_tag_filter WHERE id = $1`, id); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
