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

func TestMigrateV6ToV7WithMismatchedVectorDims(t *testing.T) {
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

	// Seed a minimal v6 schema with both a valid 768-D vector and a mismatched-dimension vector,
	// plus the deferred tag_review_changed trigger and classifier_pool_changed trigger.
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
CREATE TABLE media_negative_tag (media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE, tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE, PRIMARY KEY (media_id, tag_id));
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
CREATE TABLE hidden_tag_filter (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, value text NOT NULL UNIQUE, created_at timestamptz NOT NULL DEFAULT now());
CREATE TABLE app_settings (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), active_hidden_filter_id bigint NOT NULL REFERENCES hidden_tag_filter(id));
CREATE TABLE tag_statistics (tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE, space_id text NOT NULL REFERENCES embedding_space(id), positive_sum vector, positive_count bigint NOT NULL DEFAULT 0, negative_sum vector, negative_count bigint NOT NULL DEFAULT 0, profile text NOT NULL DEFAULT '', PRIMARY KEY (tag_id, space_id, profile));
CREATE TABLE tag_statistics_state (singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton), initialized boolean NOT NULL DEFAULT true, rebuilt_at timestamptz);
INSERT INTO tag_statistics_state (singleton, initialized) VALUES (true, true);
`); err != nil {
		t.Fatal(err)
	}
	if _, err := v6Pool.Exec(ctx, classifierSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := v6Pool.Exec(ctx, `
CREATE TABLE IF NOT EXISTS tag_review_state (
	singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
	revision bigint NOT NULL DEFAULT 0
);
INSERT INTO tag_review_state(singleton) VALUES(true) ON CONFLICT DO NOTHING;
CREATE OR REPLACE FUNCTION invalidate_tag_review() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	UPDATE tag_review_state SET revision=revision+1 WHERE singleton;
	RETURN NULL;
END;
$$;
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
	// The v6 HNSW index already enforces dimensions on ready vision rows.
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

	// Upgrade via db.Open must succeed even when mismatched vectors trigger tag_review_changed.
	upgraded, err := Open(ctx, &config.Config{PostgresDSN: isolatedDSN})
	if err != nil {
		t.Fatalf("v6 -> v7 upgrade failed: %v", err)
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
	var reviewTable, dirtyTable *string
	if err := upgraded.QueryRow(ctx, `SELECT to_regclass('tag_review_state')::text, to_regclass('dirty_tag_statistics')::text`).Scan(&reviewTable, &dirtyTable); err != nil {
		t.Fatal(err)
	}
	if reviewTable != nil {
		t.Fatalf("legacy tag_review_state table still exists: %q", *reviewTable)
	}
	if dirtyTable == nil {
		t.Fatalf("dirty_tag_statistics table missing after upgrade")
	}

	// Recreate the v8 queue with pending work and a stale aggregate.
	if _, err := upgraded.Exec(ctx, `
DROP TABLE dirty_tag_statistics;
CREATE TABLE dirty_tag_statistics (tag_id bigint PRIMARY KEY REFERENCES tag(id) ON DELETE CASCADE);
INSERT INTO dirty_tag_statistics SELECT id FROM tag WHERE name='v6-tag';
UPDATE tag_statistics SET positive_sum=NULL;
UPDATE schema_version SET version=8;`); err != nil {
		t.Fatal(err)
	}
	cohortUpgrade, err := Open(ctx, &config.Config{PostgresDSN: isolatedDSN})
	if err != nil {
		t.Fatalf("v8 upgrade failed: %v", err)
	}
	defer cohortUpgrade.Close()
	if err := cohortUpgrade.QueryRow(ctx, `
SELECT s.positive_sum=e.value::vector, EXISTS (
 SELECT FROM dirty_tag_statistics d
 WHERE (d.tag_id,d.space_id,d.profile)=(s.tag_id,s.space_id,s.profile)
)
FROM tag_statistics s JOIN tag t ON t.id=s.tag_id
JOIN media_embedding e ON e.space_id=s.space_id AND e.profile=s.profile
WHERE t.name='v6-tag' AND e.media_id='valid-id'`).Scan(&statsMatch, &refitPending); err != nil || !statsMatch || !refitPending {
		t.Fatalf("v8 upgrade lost statistics or pending work: statsMatch=%v pending=%v err=%v", statsMatch, refitPending, err)
	}
	var vipsPreview bool
	if err := cohortUpgrade.QueryRow(ctx, `SELECT vips_preview FROM media WHERE id='valid-id'`).Scan(&vipsPreview); err != nil || vipsPreview {
		t.Fatalf("existing previews should retain their FFmpeg provenance: vips=%v err=%v", vipsPreview, err)
	}
}
