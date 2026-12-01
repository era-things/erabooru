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
	"github.com/jackc/pgx/v5/pgtype"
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
	if err := bootstrapSchema(ctx, poolCfg.ConnConfig.Copy()); err != nil {
		return nil, err
	}
	poolCfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		return pgxvec.RegisterTypes(ctx, conn)
	}
	pool, err := pgxpool.NewWithConfig(ctx, poolCfg)
	if err != nil {
		return nil, err
	}
	if _, err := SupportsIterativeScan(ctx, pool); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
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
	tags, err := resolveTagIDsTx(ctx, tx, []string{"tagme"})
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO media_tag (media_id, tag_id) VALUES ($1, $2)
ON CONFLICT DO NOTHING`, item.ID, tags["tagme"]); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO media_date (media_id, name, value)
SELECT id, 'upload', (uploaded_at AT TIME ZONE 'UTC')::date FROM media WHERE id = $1 ON CONFLICT DO NOTHING`, item.ID); err != nil {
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
	var dateNames, embeddingSpaces, embeddingStates []string
	var dateValues []time.Time
	var embeddingErrors []*string
	err := pool.QueryRow(ctx, `SELECT m.id, m.original_name, m.generation, m.status, m.error,
 COALESCE(m.format, ''), COALESCE(m.width, 0), COALESCE(m.height, 0), m.duration, m.size, m.uploaded_at, m.vips_preview,
 COALESCE((SELECT jsonb_agg(jsonb_build_object('id', t.id, 'name', t.name, 'count',
   (SELECT count(*)::int FROM media_tag all_mt WHERE all_mt.tag_id=t.id)) ORDER BY t.name)
   FROM media_tag mt JOIN tag t ON t.id=mt.tag_id WHERE mt.media_id=m.id), '[]'::jsonb),
 ARRAY(SELECT name FROM media_date WHERE media_id=m.id ORDER BY name),
 ARRAY(SELECT value FROM media_date WHERE media_id=m.id ORDER BY name),
 ARRAY(SELECT space_id FROM media_embedding WHERE media_id=m.id ORDER BY space_id),
 ARRAY(SELECT status FROM media_embedding WHERE media_id=m.id ORDER BY space_id),
 ARRAY(SELECT error FROM media_embedding WHERE media_id=m.id ORDER BY space_id)
FROM media m WHERE m.id=$1 AND (NOT $2 OR m.status='ready')`, id, readyOnly).
		Scan(&item.ID, &item.OriginalName, &item.Generation, &item.Status, &item.Error, &item.Format,
			&item.Width, &item.Height, &item.Duration, &item.Size, &item.UploadedAt, &item.VipsPreview,
			&item.Tags, &dateNames, &dateValues, &embeddingSpaces, &embeddingStates, &embeddingErrors)
	if err != nil {
		return Media{}, err
	}
	item.Dates = make([]DateValue, len(dateNames))
	for i, name := range dateNames {
		item.Dates[i] = DateValue{Name: name, Value: dateValues[i]}
	}
	item.Embeddings = make([]Embedding, len(embeddingSpaces))
	for i, space := range embeddingSpaces {
		item.Embeddings[i] = Embedding{Space: space, Status: embeddingStates[i], Error: embeddingErrors[i]}
	}
	return item, nil
}

func GetMediaEmbedTarget(ctx context.Context, pool *pgxpool.Pool, id string) (Media, error) {
	var item Media
	err := pool.QueryRow(ctx, `SELECT COALESCE(format,''), duration, vips_preview
FROM media WHERE id=$1 AND status='ready'`, id).Scan(&item.Format, &item.Duration, &item.VipsPreview)
	return item, err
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
	byName, err := resolveTagIDsTx(ctx, tx, names)
	if err != nil {
		return err
	}
	var links mediaTagLinks
	links.add(mediaID, names, byName)
	return insertMediaTagLinksTx(ctx, tx, table, links)
}

func replaceMediaTagLinksTx(ctx context.Context, tx pgx.Tx, table string, ids []string, links mediaTagLinks) error {
	if len(ids) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `DELETE FROM `+table+` WHERE media_id=ANY($1)`, ids); err != nil {
		return err
	}
	return insertMediaTagLinksTx(ctx, tx, table, links)
}

func insertMediaTagLinksTx(ctx context.Context, tx pgx.Tx, table string, links mediaTagLinks) error {
	if len(links.mediaIDs) == 0 {
		return nil
	}
	_, err := tx.Exec(ctx, `INSERT INTO `+table+` (media_id, tag_id)
SELECT * FROM unnest($1::text[], $2::bigint[]) ON CONFLICT DO NOTHING`, links.mediaIDs, links.tagIDs)
	return err
}

func resolveTagIDsTx(ctx context.Context, tx pgx.Tx, names []string) (map[string]int64, error) {
	byName := make(map[string]int64, len(names))
	if len(names) == 0 {
		return byName, nil
	}
	rows, err := tx.Query(ctx, `SELECT name, id FROM tag WHERE name=ANY($1)`, names)
	if err != nil {
		return nil, err
	}
	if err := scanTagIDs(rows, byName); err != nil {
		return nil, err
	}
	var missing []string
	for _, name := range names {
		if _, exists := byName[name]; !exists {
			missing = append(missing, name)
			byName[name] = 0
		}
	}
	if len(missing) > 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO tag (name)
SELECT unnest($1::text[]) ORDER BY 1 ON CONFLICT DO NOTHING`, missing); err != nil {
			return nil, err
		}
		rows, err := tx.Query(ctx, `SELECT name, id FROM tag WHERE name=ANY($1)`, missing)
		if err != nil {
			return nil, err
		}
		if err := scanTagIDs(rows, byName); err != nil {
			return nil, err
		}
	}
	return byName, nil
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
	exists, err := MediaExists(ctx, tx, mediaID)
	if err != nil {
		return err
	}
	if !exists {
		return pgx.ErrNoRows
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
	if len(dates) == 0 {
		return nil
	}
	names := make([]string, len(dates))
	values := make([]pgtype.Date, len(dates))
	var uploadedAt *time.Time
	for i, date := range dates {
		names[i] = date.Name
		values[i] = calendarDate(date.Value)
		if date.Name == "upload" {
			value := date.Value
			uploadedAt = &value
		}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO media_date (media_id, name, value)
SELECT $1, input.name, input.value FROM unnest($2::text[], $3::date[]) AS input(name, value)`, mediaID, names, values); err != nil {
		return err
	}
	if uploadedAt != nil {
		if _, err := tx.Exec(ctx, `UPDATE media SET uploaded_at = $2 WHERE id = $1`, mediaID, *uploadedAt); err != nil {
			return err
		}
	}
	return nil
}

func calendarDate(at time.Time) pgtype.Date {
	year, month, day := at.UTC().Date()
	return pgtype.Date{Time: time.Date(year, month, day, 0, 0, 0, 0, time.UTC), Valid: true}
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
