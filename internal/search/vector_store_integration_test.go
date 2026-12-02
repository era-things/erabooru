package search

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"era/booru/internal/config"
	"era/booru/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestVectorStoreCommitVisibility(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("set TEST_DATABASE_DSN to an isolated test database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool, err := db.Open(ctx, &config.Config{PostgresDSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	prefix := fmt.Sprintf("vector-visibility-%d-", time.Now().UnixNano())
	first, second, wider := prefix+"first", prefix+"second", prefix+"wider"
	defer pool.Exec(context.WithoutCancel(ctx), "DELETE FROM media WHERE id = ANY($1)", []string{first, second, wider})
	_, err = pool.Exec(ctx, `INSERT INTO media (id, generation, status, format, size)
SELECT unnest($1::text[]), 'gen', 'ready', 'png', 1`, []string{first, second, wider})
	if err != nil {
		t.Fatal(err)
	}
	const insert = `INSERT INTO media_embedding (media_id, space_id, generation, status, value)
VALUES ($1, 'vision', 'gen', 'ready', $2::text::halfvec)`

	store := NewVectorStore()
	check := func(tx pgx.Tx, width int, want ...string) {
		t.Helper()
		if err := store.readSnapshot(ctx, tx, func(snapshot *VectorStore) {
			query := make([]float32, width)
			query[0] = 1
			candidates, _ := snapshot.topCandidates(scoreOpts{
				space: "vision", profiles: []string{""}, query: query, limit: 3,
				allowed: map[string]struct{}{first: {}, second: {}, wider: {}},
			})
			var got []string
			for _, candidate := range candidates {
				got = append(got, candidate.id)
			}
			if !slices.Equal(got, want) {
				t.Errorf("width %d: got %v, want %v", width, got, want)
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
	read := func(width int, want ...string) {
		t.Helper()
		if err := db.WithReadTx(ctx, pool, func(tx pgx.Tx) error {
			check(tx, width, want...)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	read(2)
	writer, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback(context.WithoutCancel(ctx))
	if _, err := writer.Exec(ctx, insert, first, "[1,0]"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, insert, second, "[0,1]"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, insert, wider, "[1,0,0]"); err != nil {
		t.Fatal(err)
	}

	// With one connection, all reads and synchronization must share the tx.
	cfg := pool.Config()
	cfg.MaxConns = 1
	single, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer single.Close()
	old, err := single.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		t.Fatal(err)
	}
	defer old.Rollback(context.WithoutCancel(ctx))
	check(old, 2, second)
	check(old, 3, wider)

	if err := writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	read(2, first, second)
	check(old, 2, second)
	read(2, first, second)
	if _, err := pool.Exec(ctx, "UPDATE media SET status='failed' WHERE id=$1", first); err != nil {
		t.Fatal(err)
	}
	read(2, second)
	if _, err := pool.Exec(ctx, "DELETE FROM media WHERE id=$1", second); err != nil {
		t.Fatal(err)
	}
	read(2)
}
