package db

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"era/booru/internal/config"

	"github.com/jackc/pgx/v5"
	pgvector "github.com/pgvector/pgvector-go"
)

func TestCleanSchemaLifecycle(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_DSN to run the schema integration test")
	}

	ctx := context.Background()
	mediaID := fmt.Sprintf("schema-lifecycle-%d", time.Now().UnixNano())
	pool, err := Open(ctx, &config.Config{PostgresDSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	defer pool.Exec(context.Background(), `DELETE FROM media WHERE id=$1`, mediaID)

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	created, err := InsertQueuedMedia(ctx, tx, mediaID, "generation", "2026-11-09T13-04-05Z.png", 123, time.Now().UTC())
	if err != nil || !created {
		t.Fatalf("insert queued media: created=%v err=%v", created, err)
	}
	if err := CompleteIngestionTx(ctx, tx, Media{ID: mediaID, Generation: "generation", Format: "png", Width: 10, Height: 20, Size: 123}); err != nil {
		t.Fatal(err)
	}
	if _, err := QueueEmbeddingTx(ctx, tx, mediaID, "generation", DefaultEmbeddingSpace); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	started, err := StartEmbedding(ctx, pool, mediaID, "generation", DefaultEmbeddingSpace)
	if err != nil || !started {
		t.Fatalf("start embedding: started=%v err=%v", started, err)
	}
	vec := make([]float32, 768)
	vec[0] = 1
	if err := CompleteEmbedding(ctx, pool, mediaID, "generation", DefaultEmbeddingSpace, pgvector.NewVector(vec)); err != nil {
		t.Fatal(err)
	}
	if err := SetMediaTags(ctx, pool, mediaID, []string{"one", "two"}); err != nil {
		t.Fatal(err)
	}
	if err := SetMediaDates(ctx, pool, mediaID, []DateValue{{Name: "upload", Value: time.Now().UTC()}}); err != nil {
		t.Fatal(err)
	}

	item, err := GetMedia(ctx, pool, mediaID)
	if err != nil {
		t.Fatal(err)
	}
	if item.OriginalName != "2026-11-09T13-04-05Z.png" {
		t.Fatalf("original filename lost: %+v", item)
	}
	if len(item.Tags) != 2 || len(item.Embeddings) != 1 || item.Embeddings[0].Status != "ready" {
		t.Fatalf("unexpected media: %+v", item)
	}
}

func TestUpgradeV12PreservesCollection(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_DSN to run the schema integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool, err := Open(ctx, &config.Config{PostgresDSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.WithoutCancel(ctx))

	schema := pgx.Identifier{fmt.Sprintf("upgrade_v12_%d", time.Now().UnixNano())}.Sanitize()
	if _, err := tx.Exec(ctx, "CREATE SCHEMA "+schema+"; SET LOCAL search_path TO "+schema+", public"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, schemaSQL); err != nil {
		t.Fatal(err)
	}
	// Recreate the v12 schema differences touched by this migration.
	if _, err := tx.Exec(ctx, `
DROP TRIGGER media_embedding_change ON media_embedding;
DROP TRIGGER media_readiness_change ON media;
DROP TABLE embedding_change;
ALTER TABLE embedding_space ADD COLUMN model text NOT NULL DEFAULT 'siglip2-base',
 ADD COLUMN dimensions integer NOT NULL DEFAULT 768;
ALTER TABLE tag_statistics_state DROP COLUMN pool_dirty;
CREATE TABLE classifier_pool_dirty (singleton boolean PRIMARY KEY DEFAULT true);
INSERT INTO classifier_pool_dirty DEFAULT VALUES;
CREATE FUNCTION mark_classifier_pool_dirty() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RETURN NULL; END $$;
CREATE TRIGGER classifier_pool_changed AFTER INSERT ON media_embedding
 FOR EACH ROW EXECUTE FUNCTION mark_classifier_pool_dirty();
INSERT INTO schema_version (version) VALUES (12);
INSERT INTO media (id, generation, status, format, size, original_name) VALUES ('old', 'gen', 'ready', 'png', 1, 'old.png');
INSERT INTO tag (name) VALUES ('keep');
INSERT INTO media_tag (media_id,tag_id) SELECT 'old',id FROM tag WHERE name='keep';
INSERT INTO media_embedding (media_id,space_id,generation,status,value,profile)
VALUES ('old','vision','gen','ready','[1,0]','siglip2-old');
INSERT INTO hidden_tag_filter (value) VALUES ('-keep');
INSERT INTO app_settings (active_hidden_filter_id) SELECT id FROM hidden_tag_filter WHERE value='-keep';`); err != nil {
		t.Fatal(err)
	}
	if err := migrate(ctx, tx); err != nil {
		t.Fatal(err)
	}
	var version int
	var preserved, dirty bool
	if err := tx.QueryRow(ctx, `SELECT version, pool_dirty,
 EXISTS (SELECT FROM media m JOIN media_tag mt ON mt.media_id=m.id JOIN tag t ON t.id=mt.tag_id
 JOIN media_embedding e ON e.media_id=m.id
 WHERE m.original_name='old.png' AND t.name='keep' AND e.profile='siglip2-old' AND e.value::text='[1,0]')
 FROM schema_version CROSS JOIN tag_statistics_state`).Scan(&version, &dirty, &preserved); err != nil {
		t.Fatal(err)
	}
	filter, err := ActiveHiddenTagFilterValue(ctx, tx)
	if err != nil || version != currentSchemaVersion || !preserved || !dirty || filter != "-keep" {
		t.Fatalf("migration: version=%d preserved=%t dirty=%t filter=%q err=%v", version, preserved, dirty, filter, err)
	}
}
