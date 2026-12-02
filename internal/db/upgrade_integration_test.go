package db

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"era/booru/internal/config"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvector "github.com/pgvector/pgvector-go"
)

func TestMigrateFromMainV6WithMismatchedVectorDims(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_DSN to an isolated test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(adminPool.Close)

	schema := fmt.Sprintf("v6_upgrade_%d", time.Now().UnixNano())
	if _, err := adminPool.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS vector`); err != nil {
		t.Fatal(err)
	}
	if _, err := adminPool.Exec(ctx, `CREATE SCHEMA `+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = adminPool.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+pgx.Identifier{schema}.Sanitize()+` CASCADE`)
	})

	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := parsed.Query()
	q.Set("search_path", schema+",public")
	parsed.RawQuery = q.Encode()
	isolatedDSN := parsed.String()

	// Seed the main (schema_version = 6) schema with both a valid 768-D vector and a mismatched-dimension vector,
	// single-column tag indexes, tag_review_changed deferred triggers, and classifier_pool_changed trigger.
	v6Pool, err := pgxpool.New(ctx, isolatedDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer v6Pool.Close()
	if _, err := v6Pool.Exec(ctx, `
CREATE TABLE schema_version (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), version integer NOT NULL);
INSERT INTO schema_version (singleton, version) VALUES (true, 6);
CREATE TABLE media (
	id text PRIMARY KEY, generation text NOT NULL,
	status text NOT NULL CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed')),
	error text, format text, width integer, height integer, duration integer,
	size bigint NOT NULL, uploaded_at timestamptz NOT NULL DEFAULT now(), original_name text NOT NULL DEFAULT ''
);
CREATE TABLE deleted_media (id text PRIMARY KEY, generation text NOT NULL, cleaned_at timestamptz);
CREATE TABLE tag (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name text NOT NULL UNIQUE, type text NOT NULL DEFAULT 'user_tag');
CREATE TABLE media_tag (media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE, tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE, PRIMARY KEY (media_id, tag_id));
CREATE INDEX media_tag_tag_id_idx ON media_tag(tag_id);
CREATE TABLE media_negative_tag (media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE, tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE, PRIMARY KEY (media_id, tag_id));
CREATE INDEX media_negative_tag_tag_id_idx ON media_negative_tag(tag_id);
CREATE TABLE media_date (media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE, name text NOT NULL, value date NOT NULL, PRIMARY KEY (media_id, name));
CREATE TABLE embedding_space (id text PRIMARY KEY, model text NOT NULL, dimensions integer NOT NULL, distance text NOT NULL);
INSERT INTO embedding_space (id, model, dimensions, distance) VALUES ('vision', 'siglip2-base', 768, 'inner_product');
CREATE TABLE media_embedding (
	media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE,
	space_id text NOT NULL REFERENCES embedding_space(id),
	generation text NOT NULL,
	status text NOT NULL CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed')),
	error text, value vector, profile text NOT NULL DEFAULT '',
	value_norm double precision GENERATED ALWAYS AS (vector_norm(value)) STORED,
	value_dimensions integer GENERATED ALWAYS AS (vector_dims(value)) STORED,
	PRIMARY KEY (media_id, space_id)
);
CREATE INDEX media_embedding_vision_hnsw_idx ON media_embedding USING hnsw ((value::vector(768)) vector_ip_ops) WHERE space_id = 'vision' AND status = 'ready';
CREATE INDEX media_embedding_sample ON media_embedding(space_id, profile, media_id) WHERE status='ready' AND value IS NOT NULL;
CREATE TABLE hidden_tag_filter (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, value text NOT NULL UNIQUE, created_at timestamptz NOT NULL DEFAULT now());
CREATE TABLE app_settings (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), active_hidden_filter_id bigint NOT NULL REFERENCES hidden_tag_filter(id));
CREATE TABLE tag_statistics (tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE, space_id text NOT NULL REFERENCES embedding_space(id), positive_sum vector, positive_count bigint NOT NULL DEFAULT 0, negative_sum vector, negative_count bigint NOT NULL DEFAULT 0, profile text NOT NULL DEFAULT '', PRIMARY KEY (tag_id, space_id, profile));
CREATE TABLE tag_statistics_state (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), initialized boolean NOT NULL DEFAULT true, rebuilt_at timestamptz, classifier_rebuild_id bigint, classifier_rebuilt_at timestamptz, pool_refreshed_at timestamptz NOT NULL DEFAULT now());
INSERT INTO tag_statistics_state (singleton, initialized) VALUES (true, true);
CREATE TABLE tag_classifier (
	tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE,
	space_id text NOT NULL REFERENCES embedding_space(id),
	profile text NOT NULL CHECK (profile <> ''),
	revision bigint NOT NULL DEFAULT 1,
	processed bigint NOT NULL DEFAULT 0,
	rebuild_target bigint NOT NULL DEFAULT 0,
	due_at timestamptz NOT NULL DEFAULT now(),
	last_error text,
	weights vector(768),
	bias double precision,
	model_version int,
	trained_at timestamptz,
	pool_refreshed_at timestamptz,
	positives int NOT NULL DEFAULT 0,
	rejections int NOT NULL DEFAULT 0,
	weak int NOT NULL DEFAULT 0,
	PRIMARY KEY (tag_id, space_id, profile)
);
CREATE TABLE classifier_pool_dirty (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton));
CREATE OR REPLACE FUNCTION mark_classifier_pool_dirty() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	RETURN NULL;
END $$;
CREATE TRIGGER classifier_pool_changed AFTER INSERT OR DELETE OR UPDATE OF status, value, profile ON media_embedding FOR EACH ROW EXECUTE FUNCTION mark_classifier_pool_dirty();
CREATE TABLE tag_review_state (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), revision bigint NOT NULL DEFAULT 0);
INSERT INTO tag_review_state(singleton) VALUES(true);
CREATE OR REPLACE FUNCTION invalidate_tag_review() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	UPDATE tag_review_state SET revision=revision+1 WHERE singleton;
	RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER tag_review_changed AFTER INSERT OR UPDATE OR DELETE ON media_embedding
	DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION invalidate_tag_review();
`); err != nil {
		t.Fatal(err)
	}

	valid := make([]float32, 768)
	valid[0] = 3
	valid[1] = 4
	if _, err := v6Pool.Exec(ctx, `
INSERT INTO media (id, generation, status, format, width, height, size) VALUES
 ('valid-id', 'g1', 'ready', 'png', 10, 10, 10),
 ('bad-id', 'g2', 'ready', 'png', 10, 10, 10);`); err != nil {
		t.Fatal(err)
	}
	if _, err := v6Pool.Exec(ctx, `
INSERT INTO media_embedding (media_id, space_id, generation, status, value, profile) VALUES
 ('valid-id', 'vision', 'g1', 'ready', $1::text::vector, 'p1'),
 ('bad-id', 'vision', 'g2', 'failed', $2::text::vector, 'p1')`, pgvector.NewVector(valid).String(), "[1,2]"); err != nil {
		t.Fatal(err)
	}
	if _, err := v6Pool.Exec(ctx, `
INSERT INTO tag (name) VALUES ('v6-tag');
INSERT INTO media_tag (media_id, tag_id) SELECT 'valid-id', id FROM tag WHERE name = 'v6-tag';
INSERT INTO tag_statistics (tag_id, space_id, profile, positive_count, positive_sum)
SELECT t.id, e.space_id, e.profile, 1, e.value
FROM tag t CROSS JOIN media_embedding e WHERE t.name = 'v6-tag' AND e.media_id = 'valid-id';
INSERT INTO tag_classifier (tag_id, space_id, profile, revision, processed)
SELECT id, 'vision', 'p1', 1, 1 FROM tag WHERE name = 'v6-tag';`); err != nil {
		t.Fatal(err)
	}

	upgraded, err := Open(ctx, &config.Config{PostgresDSN: isolatedDSN})
	if err != nil {
		t.Fatalf("main v6 upgrade failed: %v", err)
	}
	defer upgraded.Close()

	var status, failure string
	var isNull bool
	if err := upgraded.QueryRow(ctx, `SELECT status, value IS NULL, error FROM media_embedding WHERE media_id = 'bad-id'`).Scan(&status, &isNull, &failure); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || !isNull || !strings.Contains(failure, "Repair media processing") {
		t.Fatalf("bad-dim embedding lifecycle: status=%q isNull=%v error=%q", status, isNull, failure)
	}
	var norm float64
	if err := upgraded.QueryRow(ctx, `SELECT l2_norm(value)::float8 FROM media_embedding WHERE media_id = 'valid-id'`).Scan(&norm); err != nil {
		t.Fatal(err)
	}
	if norm < 0.99 || norm > 1.01 {
		t.Fatalf("upgraded valid vector not normalized: norm=%v", norm)
	}
	var statsMatch, refitPending bool
	if err := upgraded.QueryRow(ctx, `
SELECT s.positive_count = 1 AND s.positive_sum = e.value::vector, c.processed < c.revision
FROM tag_statistics s JOIN tag t ON t.id = s.tag_id
JOIN tag_classifier c USING (tag_id, space_id, profile)
JOIN media_embedding e ON e.space_id = s.space_id AND e.profile = s.profile
WHERE t.name = 'v6-tag' AND e.media_id = 'valid-id'`).Scan(&statsMatch, &refitPending); err != nil {
		t.Fatal(err)
	}
	if !statsMatch || !refitPending {
		t.Fatalf("migrated tag state: statsMatch=%v refitPending=%v", statsMatch, refitPending)
	}
	var reviewTable, dirtyTable, hnswIndex *string
	if err := upgraded.QueryRow(ctx, `SELECT to_regclass('tag_review_state')::text, to_regclass('dirty_tag_statistics')::text, to_regclass('media_embedding_vision_hnsw_idx')::text`).Scan(&reviewTable, &dirtyTable, &hnswIndex); err != nil {
		t.Fatal(err)
	}
	if reviewTable != nil {
		t.Fatalf("legacy tag_review_state table still exists: %q", *reviewTable)
	}
	if dirtyTable == nil {
		t.Fatalf("dirty_tag_statistics table missing after upgrade")
	}
	if hnswIndex != nil {
		t.Fatalf("legacy HNSW index still exists: %q", *hnswIndex)
	}
	var valueType, weightsType string
	if err := upgraded.QueryRow(ctx, `
SELECT format_type(a1.atttypid, a1.atttypmod), format_type(a2.atttypid, a2.atttypmod)
FROM pg_attribute a1, pg_attribute a2
WHERE a1.attrelid = 'media_embedding'::regclass AND a1.attname = 'value'
  AND a2.attrelid = 'tag_classifier'::regclass AND a2.attname = 'weights'`).Scan(&valueType, &weightsType); err != nil {
		t.Fatal(err)
	}
	if valueType != "halfvec" || weightsType != "vector" {
		t.Fatalf("expected untyped vector columns after upgrade, got value=%q weights=%q", valueType, weightsType)
	}
	var vipsPreview bool
	if err := upgraded.QueryRow(ctx, `SELECT vips_preview FROM media WHERE id='valid-id'`).Scan(&vipsPreview); err != nil || vipsPreview {
		t.Fatalf("existing previews should retain their FFmpeg provenance: vips=%v err=%v", vipsPreview, err)
	}
}

func TestMigrateFromV10ToV12PreservesVectors(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_DSN to an isolated test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(adminPool.Close)

	schema := fmt.Sprintf("v10_upgrade_%d", time.Now().UnixNano())
	if _, err := adminPool.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS vector`); err != nil {
		t.Fatal(err)
	}
	if _, err := adminPool.Exec(ctx, `CREATE SCHEMA `+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = adminPool.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+pgx.Identifier{schema}.Sanitize()+` CASCADE`)
	})

	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := parsed.Query()
	q.Set("search_path", schema+",public")
	parsed.RawQuery = q.Encode()
	isolatedDSN := parsed.String()

	v10Pool, err := pgxpool.New(ctx, isolatedDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer v10Pool.Close()

	if _, err := v10Pool.Exec(ctx, `
CREATE TABLE schema_version (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), version integer NOT NULL);
INSERT INTO schema_version (singleton, version) VALUES (true, 10);
CREATE TABLE media (
	id text PRIMARY KEY, generation text NOT NULL,
	status text NOT NULL CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed')),
	error text, format text, width integer, height integer, duration integer,
	vips_preview boolean NOT NULL DEFAULT false,
	size bigint NOT NULL, uploaded_at timestamptz NOT NULL DEFAULT now(), original_name text NOT NULL DEFAULT ''
);
CREATE TABLE deleted_media (id text PRIMARY KEY, generation text NOT NULL, cleaned_at timestamptz);
CREATE TABLE tag (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name text NOT NULL UNIQUE, type text NOT NULL DEFAULT 'user_tag');
CREATE TABLE media_tag (media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE, tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE, PRIMARY KEY (media_id, tag_id));
CREATE INDEX media_tag_tag_id_idx ON media_tag(tag_id, media_id);
CREATE TABLE media_negative_tag (media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE, tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE, PRIMARY KEY (media_id, tag_id));
CREATE INDEX media_negative_tag_examples_idx ON media_negative_tag(tag_id, media_id);
CREATE TABLE media_date (media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE, name text NOT NULL, value date NOT NULL, PRIMARY KEY (media_id, name));
CREATE TABLE embedding_space (id text PRIMARY KEY, model text NOT NULL, dimensions integer NOT NULL, distance text NOT NULL);
INSERT INTO embedding_space (id, model, dimensions, distance) VALUES ('vision', 'siglip2-base', 768, 'inner_product');
CREATE TABLE media_embedding (
	media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE,
	space_id text NOT NULL REFERENCES embedding_space(id),
	generation text NOT NULL,
	status text NOT NULL CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed')),
	error text, value halfvec(768), profile text NOT NULL DEFAULT '',
	PRIMARY KEY (media_id, space_id)
);
CREATE INDEX media_embedding_vision_hnsw_idx ON media_embedding USING hnsw (value halfvec_ip_ops) WHERE space_id = 'vision' AND status = 'ready';
CREATE INDEX media_embedding_sample ON media_embedding(space_id, profile, media_id) WHERE status='ready' AND value IS NOT NULL;
CREATE TABLE hidden_tag_filter (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, value text NOT NULL UNIQUE, created_at timestamptz NOT NULL DEFAULT now());
CREATE TABLE app_settings (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), active_hidden_filter_id bigint NOT NULL REFERENCES hidden_tag_filter(id));
CREATE TABLE tag_statistics (tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE, space_id text NOT NULL REFERENCES embedding_space(id), positive_sum vector, positive_count bigint NOT NULL DEFAULT 0, negative_sum vector, negative_count bigint NOT NULL DEFAULT 0, profile text NOT NULL DEFAULT '', PRIMARY KEY (tag_id, space_id, profile));
CREATE TABLE tag_statistics_state (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), initialized boolean NOT NULL DEFAULT true, rebuilt_at timestamptz, classifier_rebuild_id bigint, classifier_rebuilt_at timestamptz, pool_refreshed_at timestamptz NOT NULL DEFAULT now());
INSERT INTO tag_statistics_state (singleton, initialized) VALUES (true, true);
CREATE TABLE tag_classifier (
	tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE,
	space_id text NOT NULL REFERENCES embedding_space(id),
	profile text NOT NULL CHECK (profile <> ''),
	revision bigint NOT NULL DEFAULT 1,
	processed bigint NOT NULL DEFAULT 1,
	rebuild_target bigint NOT NULL DEFAULT 0,
	due_at timestamptz NOT NULL DEFAULT now(),
	last_error text,
	weights vector(768),
	bias double precision,
	model_version int,
	trained_at timestamptz,
	pool_refreshed_at timestamptz,
	positives int NOT NULL DEFAULT 0,
	rejections int NOT NULL DEFAULT 0,
	weak int NOT NULL DEFAULT 0,
	PRIMARY KEY (tag_id, space_id, profile)
);
CREATE TABLE classifier_pool_dirty (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton));
CREATE FUNCTION mark_classifier_pool_dirty() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF TG_OP <> 'INSERT' AND OLD.space_id = 'vision' AND OLD.status = 'ready' AND OLD.profile <> '' THEN
		INSERT INTO classifier_pool_dirty DEFAULT VALUES ON CONFLICT DO NOTHING;
	END IF;
	IF TG_OP <> 'DELETE' AND NEW.space_id = 'vision' AND NEW.status = 'ready' AND NEW.profile <> '' THEN
		INSERT INTO classifier_pool_dirty DEFAULT VALUES ON CONFLICT DO NOTHING;
	END IF;
	RETURN NULL;
END $$;
CREATE TRIGGER classifier_pool_changed
	AFTER INSERT OR DELETE OR UPDATE OF status, value, profile ON media_embedding
	FOR EACH ROW EXECUTE FUNCTION mark_classifier_pool_dirty();
CREATE TABLE dirty_tag_statistics (tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE, space_id text NOT NULL REFERENCES embedding_space(id), profile text NOT NULL, revision bigint NOT NULL DEFAULT 1, PRIMARY KEY (tag_id, space_id, profile));
`); err != nil {
		t.Fatal(err)
	}

	vec := make([]float32, 768)
	vec[0] = 1
	weights := make([]float32, 768)
	weights[0] = 2
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO media (id, generation, status, format, width, height, size) VALUES
 ('m-tagged', 'g1', 'ready', 'png', 10, 10, 10),
 ('m-target', 'g2', 'ready', 'png', 10, 10, 10)`, nil},
		{`INSERT INTO media_embedding (media_id, space_id, generation, status, value, profile) VALUES
 ('m-tagged', 'vision', 'g1', 'ready', $1, 'v10-profile'),
 ('m-target', 'vision', 'g2', 'ready', $1, 'v10-profile')`, []any{pgvector.NewHalfVector(vec)}},
		{`INSERT INTO tag (name) VALUES ('v10-tag')`, nil},
		{`INSERT INTO media_tag (media_id, tag_id) SELECT 'm-tagged', id FROM tag WHERE name = 'v10-tag'`, nil},
		{`INSERT INTO tag_statistics (tag_id, space_id, profile, positive_count, positive_sum)
SELECT id, 'vision', 'v10-profile', 1, $1 FROM tag WHERE name = 'v10-tag'`, []any{pgvector.NewVector(vec)}},
		{`INSERT INTO tag_classifier (tag_id, space_id, profile, revision, processed, weights, bias, model_version)
SELECT id, 'vision', 'v10-profile', 1, 1, $1, 0.25, 1 FROM tag WHERE name = 'v10-tag'`, []any{pgvector.NewVector(weights)}},
	} {
		if _, err := v10Pool.Exec(ctx, stmt.query, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}

	upgraded, err := Open(ctx, &config.Config{PostgresDSN: isolatedDSN})
	if err != nil {
		t.Fatalf("v10 upgrade failed: %v", err)
	}
	defer upgraded.Close()

	var version int
	var hnswIndex *string
	var valueType, weightsType string
	var registeredDims int
	if err := upgraded.QueryRow(ctx, `
SELECT (SELECT version FROM schema_version WHERE singleton),
       to_regclass('media_embedding_vision_hnsw_idx')::text,
       format_type(a1.atttypid, a1.atttypmod),
       format_type(a2.atttypid, a2.atttypmod),
       (SELECT dimensions FROM embedding_profile WHERE space_id='vision' AND profile='v10-profile')
FROM pg_attribute a1, pg_attribute a2
WHERE a1.attrelid = 'media_embedding'::regclass AND a1.attname = 'value'
  AND a2.attrelid = 'tag_classifier'::regclass AND a2.attname = 'weights'`).Scan(
		&version, &hnswIndex, &valueType, &weightsType, &registeredDims,
	); err != nil {
		t.Fatal(err)
	}
	if version != currentSchemaVersion || hnswIndex != nil || valueType != "halfvec" || weightsType != "vector" || registeredDims != 768 {
		t.Fatalf("unexpected v12 state: version=%d hnsw=%v value=%q weights=%q profileDims=%d", version, hnswIndex, valueType, weightsType, registeredDims)
	}

	stored, _, profile, err := GetMediaVector(ctx, upgraded, "m-tagged", DefaultEmbeddingSpace)
	if err != nil || profile != "v10-profile" || len(stored) != 768 || stored[0] != 1 {
		t.Fatalf("preserved vector lost during upgrade: profile=%q len=%d v0=%v err=%v", profile, len(stored), stored, err)
	}
	var w pgvector.Vector
	if err := upgraded.QueryRow(ctx, `SELECT weights FROM tag_classifier WHERE profile='v10-profile'`).Scan(&w); err != nil || len(w.Slice()) != 768 || w.Slice()[0] != 2 {
		t.Fatalf("preserved classifier weights lost: len=%d err=%v", len(w.Slice()), err)
	}

	recs, err := RecommendTags(ctx, upgraded, "m-target")
	if err != nil || !recs.EmbeddingReady || len(recs.LowEvidence) != 1 || recs.LowEvidence[0].Name != "v10-tag" {
		t.Fatalf("unexpected recommendations on upgraded v10 data: %+v err=%v", recs, err)
	}

	if _, err := upgraded.Exec(ctx, `DELETE FROM classifier_pool_dirty`); err != nil {
		t.Fatal(err)
	}
	if _, err := upgraded.Exec(ctx, `UPDATE media_embedding SET value = value WHERE media_id='m-target'`); err != nil {
		t.Fatal(err)
	}
	var poolDirty bool
	if err := upgraded.QueryRow(ctx, `SELECT EXISTS (SELECT FROM classifier_pool_dirty)`).Scan(&poolDirty); err != nil || !poolDirty {
		t.Fatalf("updating an embedding after upgrade should mark the classifier pool dirty: dirty=%v err=%v", poolDirty, err)
	}

	// New profiles with different widths now work alongside preserved 768-D v10 profiles.
	if err := SetMediaTags(ctx, upgraded, "m-target", []string{"v10-tag"}); err != nil {
		t.Fatal(err)
	}
	v4 := make([]float32, 4)
	v4[0] = 1
	if _, err := upgraded.Exec(ctx, `UPDATE media_embedding SET status='queued' WHERE media_id='m-target'`); err != nil {
		t.Fatal(err)
	}
	if err := CompleteEmbedding(ctx, upgraded, "m-target", "g2", DefaultEmbeddingSpace, pgvector.NewVector(v4), "v11-4d"); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateFromV11ToV12DropsScorerTriggersAndAddsProfileTable(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_DSN to an isolated test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	adminPool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(adminPool.Close)

	schema := fmt.Sprintf("v11_upgrade_%d", time.Now().UnixNano())
	if _, err := adminPool.Exec(ctx, `CREATE EXTENSION IF NOT EXISTS vector`); err != nil {
		t.Fatal(err)
	}
	if _, err := adminPool.Exec(ctx, `CREATE SCHEMA `+pgx.Identifier{schema}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = adminPool.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+pgx.Identifier{schema}.Sanitize()+` CASCADE`)
	})

	parsed, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := parsed.Query()
	q.Set("search_path", schema+",public")
	parsed.RawQuery = q.Encode()
	isolatedDSN := parsed.String()

	v11Pool, err := pgxpool.New(ctx, isolatedDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer v11Pool.Close()

	if _, err := v11Pool.Exec(ctx, `
CREATE TABLE schema_version (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), version integer NOT NULL);
INSERT INTO schema_version (singleton, version) VALUES (true, 11);
CREATE TABLE media (
	id text PRIMARY KEY, generation text NOT NULL,
	status text NOT NULL CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed')),
	error text, format text, width integer, height integer, duration integer,
	vips_preview boolean NOT NULL DEFAULT false,
	size bigint NOT NULL, uploaded_at timestamptz NOT NULL DEFAULT now(), original_name text NOT NULL DEFAULT ''
);
CREATE TABLE deleted_media (id text PRIMARY KEY, generation text NOT NULL, cleaned_at timestamptz);
CREATE TABLE tag (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, name text NOT NULL UNIQUE, type text NOT NULL DEFAULT 'user_tag');
CREATE TABLE media_tag (media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE, tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE, PRIMARY KEY (media_id, tag_id));
CREATE INDEX media_tag_tag_id_idx ON media_tag(tag_id, media_id);
CREATE TABLE media_negative_tag (media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE, tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE, PRIMARY KEY (media_id, tag_id));
CREATE INDEX media_negative_tag_examples_idx ON media_negative_tag(tag_id, media_id);
CREATE TABLE media_date (media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE, name text NOT NULL, value date NOT NULL, PRIMARY KEY (media_id, name));
CREATE TABLE embedding_space (id text PRIMARY KEY, model text NOT NULL, dimensions integer NOT NULL, distance text NOT NULL);
INSERT INTO embedding_space (id, model, dimensions, distance) VALUES ('vision', 'siglip2-base', 768, 'inner_product');
CREATE TABLE media_embedding (
	media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE,
	space_id text NOT NULL REFERENCES embedding_space(id),
	generation text NOT NULL,
	status text NOT NULL CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed')),
	error text, value halfvec, profile text NOT NULL DEFAULT '',
	PRIMARY KEY (media_id, space_id)
);
CREATE INDEX media_embedding_sample ON media_embedding(space_id, profile, media_id) WHERE status='ready' AND value IS NOT NULL;
CREATE TABLE hidden_tag_filter (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, value text NOT NULL UNIQUE, created_at timestamptz NOT NULL DEFAULT now());
CREATE TABLE app_settings (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), active_hidden_filter_id bigint NOT NULL REFERENCES hidden_tag_filter(id));
CREATE TABLE tag_statistics (tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE, space_id text NOT NULL REFERENCES embedding_space(id), positive_sum vector, positive_count bigint NOT NULL DEFAULT 0, negative_sum vector, negative_count bigint NOT NULL DEFAULT 0, profile text NOT NULL DEFAULT '', PRIMARY KEY (tag_id, space_id, profile));
CREATE TABLE tag_statistics_state (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), initialized boolean NOT NULL DEFAULT true, rebuilt_at timestamptz, classifier_rebuild_id bigint, classifier_rebuilt_at timestamptz, pool_refreshed_at timestamptz NOT NULL DEFAULT now());
INSERT INTO tag_statistics_state (singleton, initialized) VALUES (true, true);
CREATE TABLE tag_scorer_state (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), revision bigint NOT NULL DEFAULT 0);
INSERT INTO tag_scorer_state (singleton) VALUES (true);
CREATE FUNCTION bump_tag_scorer_revision() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	UPDATE tag_scorer_state SET revision = revision + 1;
	RETURN NULL;
END $$;
CREATE TABLE tag_classifier (
	tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE,
	space_id text NOT NULL REFERENCES embedding_space(id),
	profile text NOT NULL CHECK (profile <> ''),
	revision bigint NOT NULL DEFAULT 1,
	processed bigint NOT NULL DEFAULT 1,
	rebuild_target bigint NOT NULL DEFAULT 0,
	due_at timestamptz NOT NULL DEFAULT now(),
	last_error text,
	weights vector,
	bias double precision,
	model_version int,
	trained_at timestamptz,
	pool_refreshed_at timestamptz,
	positives int NOT NULL DEFAULT 0,
	rejections int NOT NULL DEFAULT 0,
	weak int NOT NULL DEFAULT 0,
	PRIMARY KEY (tag_id, space_id, profile)
);
CREATE TRIGGER tag_statistics_scorer_changed AFTER INSERT OR UPDATE OR DELETE ON tag_statistics FOR EACH STATEMENT EXECUTE FUNCTION bump_tag_scorer_revision();
CREATE TRIGGER tag_classifier_scorer_changed AFTER UPDATE OF weights, bias, model_version OR DELETE ON tag_classifier FOR EACH STATEMENT EXECUTE FUNCTION bump_tag_scorer_revision();
CREATE TABLE classifier_pool_dirty (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton));
CREATE TABLE dirty_tag_statistics (tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE, space_id text NOT NULL REFERENCES embedding_space(id), profile text NOT NULL, revision bigint NOT NULL DEFAULT 1, PRIMARY KEY (tag_id, space_id, profile));
`); err != nil {
		t.Fatal(err)
	}

	vec := make([]float32, 768)
	vec[0] = 1
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO media (id, generation, status, format, width, height, size) VALUES
 ('m-tagged', 'g1', 'ready', 'png', 10, 10, 10),
 ('m-target', 'g2', 'ready', 'png', 10, 10, 10)`, nil},
		{`INSERT INTO media_embedding (media_id, space_id, generation, status, value, profile) VALUES
 ('m-tagged', 'vision', 'g1', 'ready', $1, 'v11-profile'),
 ('m-target', 'vision', 'g2', 'ready', $1, 'v11-profile')`, []any{pgvector.NewHalfVector(vec)}},
		{`INSERT INTO tag (name) VALUES ('v11-tag')`, nil},
		{`INSERT INTO media_tag (media_id, tag_id) SELECT 'm-tagged', id FROM tag WHERE name = 'v11-tag'`, nil},
		{`INSERT INTO tag_statistics (tag_id, space_id, profile, positive_count, positive_sum)
SELECT id, 'vision', 'v11-profile', 1, $1 FROM tag WHERE name = 'v11-tag'`, []any{pgvector.NewVector(vec)}},
		{`INSERT INTO tag_statistics (tag_id, space_id, profile, positive_count, positive_sum)
SELECT id, 'vision', '', 1, $1 FROM tag WHERE name = 'v11-tag'`, []any{pgvector.NewVector(vec)}},
		{`INSERT INTO dirty_tag_statistics (tag_id, space_id, profile)
SELECT id, 'vision', '' FROM tag WHERE name = 'v11-tag'`, nil},
	} {
		if _, err := v11Pool.Exec(ctx, stmt.query, stmt.args...); err != nil {
			t.Fatal(err)
		}
	}

	upgraded, err := Open(ctx, &config.Config{PostgresDSN: isolatedDSN})
	if err != nil {
		t.Fatalf("v11 upgrade failed: %v", err)
	}
	defer upgraded.Close()

	var version, triggerCount, fnCount, staleStats, staleDirty, profileDims int
	if err := upgraded.QueryRow(ctx, `
SELECT (SELECT version FROM schema_version WHERE singleton),
       (SELECT count(*) FROM pg_trigger t JOIN pg_class c ON c.oid=t.tgrelid JOIN pg_namespace n ON n.oid=c.relnamespace
        WHERE n.nspname=current_schema() AND t.tgname IN ('tag_statistics_scorer_changed', 'tag_classifier_scorer_changed')),
       (SELECT count(*) FROM pg_proc p JOIN pg_namespace n ON n.oid=p.pronamespace
        WHERE n.nspname=current_schema() AND p.proname='bump_tag_scorer_revision'),
       (SELECT count(*) FROM tag_statistics WHERE profile=''),
       (SELECT count(*) FROM dirty_tag_statistics WHERE profile=''),
       (SELECT dimensions FROM embedding_profile WHERE space_id='vision' AND profile='v11-profile')`).Scan(
		&version, &triggerCount, &fnCount, &staleStats, &staleDirty, &profileDims,
	); err != nil {
		t.Fatal(err)
	}
	if version != currentSchemaVersion || triggerCount != 0 || fnCount != 0 || staleStats != 0 || staleDirty != 0 || profileDims != 768 {
		t.Fatalf("unexpected v12 state: version=%d triggers=%d fn=%d staleStats=%d staleDirty=%d profileDims=%d",
			version, triggerCount, fnCount, staleStats, staleDirty, profileDims)
	}

	// New profile-width trigger rejects conflicting widths on the preserved v11 profile.
	v4 := make([]float32, 4)
	v4[0] = 1
	if _, err := upgraded.Exec(ctx, `UPDATE media_embedding SET status='queued' WHERE media_id='m-target'`); err != nil {
		t.Fatal(err)
	}
	if err := CompleteEmbedding(ctx, upgraded, "m-target", "g2", DefaultEmbeddingSpace, pgvector.NewVector(v4), "v11-profile"); err == nil {
		t.Fatal("expected migrated v11 profile to enforce 768 dimensions")
	}
}
