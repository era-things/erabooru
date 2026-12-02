package search

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	"era/booru/internal/config"
	"era/booru/internal/db"
	"github.com/jackc/pgx/v5"
	pgvector "github.com/pgvector/pgvector-go"
)

// Run with an isolated pgvector database. ERABOORU_BENCH_VECTORS can override
// the default collection size, and a fixed -benchtime (such as 30x) gives each
// implementation the same number of queries.
func BenchmarkVectorSearch(b *testing.B) {
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		b.Skip("set TEST_DATABASE_DSN to an isolated test database")
	}
	count := 100_000
	if raw := os.Getenv("ERABOORU_BENCH_VECTORS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1000 {
			b.Fatal("ERABOORU_BENCH_VECTORS must be an integer of at least 1000")
		}
		count = n
	}
	const dims = 768
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	pool, err := db.Open(ctx, &config.Config{PostgresDSN: dsn})
	if err != nil {
		b.Fatal(err)
	}
	defer pool.Close()
	profile := fmt.Sprintf("bench-vectors-%d", time.Now().UnixNano())
	tag := profile + "-tag"
	mediaID := func(i int) string { return fmt.Sprintf("%s-%08d", profile, i) }
	defer pool.Exec(context.WithoutCancel(ctx), "DELETE FROM media WHERE id LIKE $1", profile+"-%")
	defer pool.Exec(context.WithoutCancel(ctx), "DELETE FROM tag WHERE name=$1", tag)

	rng := rand.New(rand.NewPCG(2, 42))
	randomVector := func(buf []float32) {
		var squared float64
		for i := range buf {
			v := rng.NormFloat64()
			buf[i] = float32(v)
			squared += v * v
		}
		scale := float32(1 / math.Sqrt(squared))
		for i := range buf {
			buf[i] *= scale
		}
	}
	query := make([]float32, dims)
	randomVector(query)
	if _, err := pool.CopyFrom(ctx, pgx.Identifier{"media"},
		[]string{"id", "generation", "status", "format", "width", "height", "size"},
		pgx.CopyFromSlice(count, func(i int) ([]any, error) {
			return []any{mediaID(i), "gen", "ready", "png", 640, 480, int64(1024)}, nil
		})); err != nil {
		b.Fatal(err)
	}
	vector := make([]float32, dims)
	if _, err := pool.CopyFrom(ctx, pgx.Identifier{"media_embedding"},
		[]string{"media_id", "space_id", "generation", "status", "profile", "value"},
		pgx.CopyFromSlice(count, func(i int) ([]any, error) {
			randomVector(vector)
			return []any{mediaID(i), db.DefaultEmbeddingSpace, "gen", "ready", profile, pgvector.NewHalfVector(vector)}, nil
		})); err != nil {
		b.Fatal(err)
	}
	var tagID int64
	if err := pool.QueryRow(ctx, "INSERT INTO tag (name) VALUES ($1) RETURNING id", tag).Scan(&tagID); err != nil {
		b.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_tag (media_id,tag_id)
SELECT id,$1 FROM media WHERE id LIKE $2 AND right(id,8)::integer % 100 = 0`, tagID, profile+"-%"); err != nil {
		b.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "ANALYZE"); err != nil {
		b.Fatal(err)
	}
	if err := db.RebuildTagStatistics(ctx, pool); err != nil {
		b.Fatal(err)
	}

	type scenario struct {
		name   string
		filter string
		review bool
		writes bool
		cold   bool
	}
	for _, workload := range []scenario{
		{name: "warm"},
		{name: "selective", filter: tag},
		{name: "broad", filter: "-" + tag},
		{name: "tag_review", review: true},
		{name: "committing_updates", writes: true},
		{name: "first_query", cold: true},
	} {
		for _, memory := range []bool{false, true} {
			backend := "postgres"
			if memory {
				backend = "memory"
			}
			b.Run(workload.name+"/"+backend, func(b *testing.B) {
				var cache *VectorStore
				if memory {
					cache = NewVectorStore()
				}
				run := func() ([]db.Media, error) {
					if workload.review {
						var out []db.Media
						err := db.WithReadTx(ctx, pool, func(tx pgx.Tx) error {
							reps, items, _, err := cache.TagReviewPage(ctx, tx, tag, profile, workload.filter, 4, 40, "")
							out = append(reps, items...)
							return err
						})
						return out, err
					}
					if cache != nil {
						if workload.cold {
							cache = NewVectorStore()
						}
						items, _, err := cache.SimilarMedia(ctx, pool, db.DefaultEmbeddingSpace, query, []string{profile}, 60, "", "", workload.filter)
						return items, err
					}
					items, _, err := SimilarMediaByVector(ctx, pool, db.DefaultEmbeddingSpace, query, []string{profile}, 60, "", "", workload.filter)
					return items, err
				}

				var retained uint64
				if !workload.cold {
					runtime.GC()
					var before, after runtime.MemStats
					runtime.ReadMemStats(&before)
					items, err := run()
					if err != nil || len(items) == 0 {
						b.Fatalf("warm-up returned %d results: %v", len(items), err)
					}
					runtime.GC()
					runtime.ReadMemStats(&after)
					if memory && after.HeapAlloc > before.HeapAlloc {
						retained = after.HeapAlloc - before.HeapAlloc
					}
				}
				var writer chan error
				stopWriter := func() {}
				if workload.writes {
					var writerCtx context.Context
					writerCtx, stopWriter = context.WithCancel(ctx)
					defer stopWriter()
					writer = make(chan error, 1)
					go func() {
						ticker := time.NewTicker(10 * time.Millisecond)
						defer ticker.Stop()
						for i := 1; ; i++ {
							select {
							case <-writerCtx.Done():
								writer <- nil
								return
							case <-ticker.C:
								_, err := pool.Exec(writerCtx, "UPDATE media_embedding SET value=$2 WHERE media_id=$1",
									mediaID(i%count), pgvector.NewHalfVector(query))
								if err != nil {
									if writerCtx.Err() != nil {
										err = nil
									}
									writer <- err
									return
								}
							}
						}
					}()
				}
				latencies := make([]time.Duration, 0)
				for b.Loop() {
					start := time.Now()
					items, err := run()
					elapsed := time.Since(start)
					if err != nil || len(items) == 0 {
						b.Fatalf("search returned %d results: %v", len(items), err)
					}
					latencies = append(latencies, elapsed)
				}
				stopWriter()
				if writer != nil {
					if err := <-writer; err != nil {
						b.Fatal(err)
					}
				}
				slices.Sort(latencies)
				millis := func(p float64) float64 {
					i := int(math.Ceil(p*float64(len(latencies)))) - 1
					return float64(latencies[i]) / float64(time.Millisecond)
				}
				b.ReportMetric(millis(.50), "p50-ms")
				b.ReportMetric(millis(.95), "p95-ms")
				if retained > 0 {
					b.ReportMetric(float64(retained)/(1<<20), "retained-MiB")
				}
			})
		}
	}
}
