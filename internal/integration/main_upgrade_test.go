package integration_test

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"era/booru/internal/db"
	"era/booru/internal/integration/common"
	"era/booru/internal/server"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
	"github.com/riverqueue/river/rivermigrate"
)

//go:embed testdata/schema_v6.sql
var mainSchema string

func TestUpgradeFromMain(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_DSN to an isolated pgvector server with permission to create test databases")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { admin.Close(context.Background()) })
	cfg := common.SetupEnv(t, createTestDatabase(t, ctx, admin, dsn))
	cfg.VectorSearchCache = true
	seedMainDatabase(t, ctx, cfg.PostgresDSN)

	const original = "main original"
	const preview = "main preview"
	id := fmt.Sprintf("%032x", 1)
	for dir, contents := range map[string]string{"originals": original, "previews": preview} {
		path := filepath.Join(cfg.MediaRoot, dir)
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, id), []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Verify that the upgrade fits the same startup entry point and can be
	// repeated without converting the vectors or rescheduling the fits again.
	for range 2 {
		pool, err := db.Open(ctx, cfg)
		if err != nil {
			t.Fatalf("migrate main schema: %v", err)
		}
		t.Cleanup(pool.Close)
		checkMainUpgrade(t, ctx, pool, id)
		pool.Close()
	}

	srv, err := server.New(ctx, cfg)
	if err != nil {
		t.Fatalf("start server on upgraded database and storage: %v", err)
	}
	defer srv.Close()

	request := func(path string) *httptest.ResponseRecorder {
		t.Helper()
		response := httptest.NewRecorder()
		srv.Router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, response.Code, response.Body)
		}
		return response
	}
	if got := request("/files/originals/" + id).Body.String(); got != original {
		t.Fatalf("migrated original = %q", got)
	}
	if got := request("/files/previews/" + id).Body.String(); got != preview {
		t.Fatalf("migrated preview = %q", got)
	}
	result := request("/api/media/previews?vector_q=media:vision:" + id)
	var page struct {
		Media []struct{ ID string } `json:"media"`
	}
	if err := json.Unmarshal(result.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Media) != 1 || page.Media[0].ID != fmt.Sprintf("%032x", 2) {
		t.Fatalf("search on migrated embeddings: %s", result.Body)
	}

	var oldFitRetired, mediaJobsKept bool
	if err := srv.DBPool.QueryRow(ctx, `SELECT
 EXISTS (SELECT FROM river_job WHERE kind='fit_tag_classifiers' AND state='cancelled' AND finalized_at IS NOT NULL),
 (SELECT count(*)=3 FROM river_job WHERE kind IN ('process_media','embed_media','cleanup_media') AND state='scheduled')`).
		Scan(&oldFitRetired, &mediaJobsKept); err != nil {
		t.Fatal(err)
	}
	if !oldFitRetired || !mediaJobsKept {
		t.Fatalf("queue upgrade: retired old fit=%t, preserved media jobs=%t", oldFitRetired, mediaJobsKept)
	}
}

func seedMainDatabase(t *testing.T, ctx context.Context, dsn string) {
	t.Helper()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(ctx, mainSchema); err != nil {
		t.Fatalf("initialize main schema: %v", err)
	}
	// The first six upstream River migrations are the same in main's v0.23.1.
	migrator, err := rivermigrate.New(riverpgxv5.New(pool), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := migrator.Migrate(ctx, rivermigrate.DirectionUp, &rivermigrate.MigrateOpts{TargetVersion: 6}); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
INSERT INTO media (id,generation,status,format,width,height,size,original_name)
SELECT lpad(to_hex(n),32,'0'), 'g', CASE WHEN n=5 THEN 'queued' ELSE 'ready' END, 'png', 10, 10, 20, 'main.png'
FROM generate_series(1,5) AS n;
INSERT INTO media_embedding (media_id,space_id,generation,status,value,profile) VALUES
 (lpad('1',32,'0'),'vision','g','ready',('[3,4' || repeat(',0',766) || ']')::vector,'siglip2-main'),
 (lpad('2',32,'0'),'vision','g','ready',('[0,5' || repeat(',0',766) || ']')::vector,'siglip2-main'),
 (lpad('3',32,'0'),'vision','g','ready',('[0' || repeat(',0',767) || ']')::vector,'siglip2-main'),
 (lpad('4',32,'0'),'vision','g','failed','[1,2]','siglip2-main'),
 (lpad('5',32,'0'),'vision','g','queued',NULL,'');
INSERT INTO deleted_media (id,generation,cleaned_at) VALUES (lpad('6',32,'0'),'old',now());
INSERT INTO tag (name) VALUES ('keep');
INSERT INTO media_tag (media_id,tag_id) SELECT lpad('1',32,'0'),id FROM tag WHERE name='keep';
INSERT INTO media_negative_tag (media_id,tag_id) SELECT lpad('2',32,'0'),id FROM tag WHERE name='keep';
INSERT INTO media_date (media_id,name,value) VALUES (lpad('1',32,'0'),'upload','2025-03-04');
INSERT INTO hidden_tag_filter (value) VALUES (''),('-hidden');
INSERT INTO app_settings (active_hidden_filter_id) SELECT id FROM hidden_tag_filter WHERE value='-hidden';
INSERT INTO tag_statistics (tag_id,space_id,profile,positive_sum,positive_count)
SELECT t.id,e.space_id,e.profile,e.value,1 FROM tag t JOIN media_embedding e ON e.media_id=lpad('1',32,'0');
UPDATE tag_statistics_state SET initialized=true;
INSERT INTO tag_classifier (tag_id,space_id,profile,weights,bias,model_version,processed)
SELECT t.id,e.space_id,e.profile,e.value,0.25,1,1 FROM tag t JOIN media_embedding e ON e.media_id=lpad('1',32,'0');
INSERT INTO river_job (kind,queue,state,args,max_attempts,scheduled_at) VALUES
 ('fit_tag_classifiers','maintenance','available','{}',3,now()),
 ('process_media','process','scheduled',jsonb_build_object('key',lpad('5',32,'0'),'generation','g'),3,now()+interval '1 day'),
 ('embed_media','embed','scheduled',jsonb_build_object('key',lpad('5',32,'0'),'generation','g','space','vision'),3,now()+interval '1 day'),
 ('cleanup_media','process','scheduled',jsonb_build_object('key',lpad('6',32,'0'),'generation','old'),25,now()+interval '1 day');`); err != nil {
		t.Fatalf("seed main database: %v", err)
	}
}

func checkMainUpgrade(t *testing.T, ctx context.Context, pool *pgxpool.Pool, id string) {
	t.Helper()
	var version, dims, revision int
	var norm float64
	var metadata, stats, repairable bool
	err := pool.QueryRow(ctx, `SELECT
 (SELECT version FROM schema_version),
 p.dimensions, l2_norm(e.value), c.revision,
 m.original_name='main.png' AND d.value='2025-03-04'
   AND (SELECT count(*)=1 FROM deleted_media WHERE cleaned_at IS NOT NULL)
   AND (SELECT count(*)=1 FROM media_negative_tag),
 s.positive_count=1 AND s.negative_count=1 AND s.positive_sum=e.value::vector
   AND c.bias=0.25 AND vector_dims(c.weights)=768 AND c.processed=1,
 (SELECT count(*)=2 FROM media_embedding WHERE status='failed' AND value IS NULL AND error LIKE '%Repair media processing%')
   AND (SELECT count(*)=1 FROM media_embedding WHERE status='queued')
FROM media m JOIN media_embedding e ON e.media_id=m.id
 JOIN embedding_profile p USING (space_id,profile)
 JOIN media_tag mt ON mt.media_id=m.id JOIN tag_statistics s USING (tag_id,space_id,profile)
 JOIN tag_classifier c USING (tag_id,space_id,profile)
 JOIN media_date d ON d.media_id=m.id AND d.name='upload'
WHERE m.id=$1 AND e.profile='siglip2-main'`, id).Scan(&version, &dims, &norm, &revision, &metadata, &stats, &repairable)
	if err != nil {
		t.Fatal(err)
	}
	filter, err := db.ActiveHiddenTagFilterValue(ctx, pool)
	if err != nil || version != 14 || dims != 768 || math.Abs(norm-1) > 0.001 || revision != 2 || !metadata || !stats || !repairable || filter != "-hidden" {
		t.Fatalf("upgrade: version=%d dims=%d norm=%f revision=%d metadata=%t stats=%t repairable=%t filter=%q err=%v",
			version, dims, norm, revision, metadata, stats, repairable, filter, err)
	}
}
