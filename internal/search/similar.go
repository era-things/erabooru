package search

import (
	"context"
	"fmt"
	"strings"

	"era/booru/internal/db"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgvector "github.com/pgvector/pgvector-go"
)

func SimilarMediaByVector(ctx context.Context, pool *pgxpool.Pool, vectorName string, query []float32, limit int, cursor, excludeID, filterExpr string) ([]db.Media, string, error) {
	return similarMediaByVector(ctx, pool, vectorName, query, limit, cursor, excludeID, filterExpr, false)
}

// ApproximateSimilarMediaByVector returns a single shortlist without a cursor.
func ApproximateSimilarMediaByVector(ctx context.Context, pool *pgxpool.Pool, vectorName string, query []float32, limit int, excludeID, filterExpr string) ([]db.Media, error) {
	items, _, err := similarMediaByVector(ctx, pool, vectorName, query, limit, "", excludeID, filterExpr, true)
	return items, err
}

func similarMediaByVector(ctx context.Context, pool *pgxpool.Pool, vectorName string, query []float32, limit int, cursor, excludeID, filterExpr string, approximate bool) ([]db.Media, string, error) {
	if limit <= 0 || len(query) == 0 {
		return []db.Media{}, "", nil
	}
	if vectorName == "" {
		vectorName = db.DefaultEmbeddingSpace
	}
	position, err := decodeCursor[vectorCursor](cursor)
	if err != nil {
		return nil, "", err
	}

	norm, _ := db.NormalizeVector(query)
	args := []any{pgvector.NewHalfVector(norm)}
	conditions := []string{"me.status = 'ready'", "m.status = 'ready'", "me.value IS NOT NULL"}
	useVisionIndex := vectorName == db.DefaultEmbeddingSpace
	if useVisionIndex {
		// Literal space_id lets PostgreSQL match media_embedding_vision_hnsw_idx.
		conditions = append(conditions, "me.space_id = 'vision'")
	} else {
		args = append(args, vectorName)
		conditions = append(conditions, fmt.Sprintf("me.space_id = $%d", len(args)))
	}
	if excludeID != "" {
		args = append(args, excludeID)
		conditions = append(conditions, fmt.Sprintf("m.id <> $%d", len(args)))
	}
	where, filterArgs := WhereSQL(filterExpr, len(args)+1)
	args = append(args, filterArgs...)
	if where != "" {
		conditions = append(conditions, where)
	}
	if position.ID != "" {
		args = append(args, position.Distance, position.ID)
		conditions = append(conditions, fmt.Sprintf("(me.value <#> $1::halfvec(768), m.id) > ($%d, $%d)", len(args)-1, len(args)))
	}
	args = append(args, limit+1)
	conditionSQL := " WHERE " + strings.Join(conditions, " AND ")
	limitPlaceholder := fmt.Sprintf("$%d", len(args))

	// Adding zero to the sort expression keeps PostgreSQL from matching the
	// approximate index, including when it can incrementally sort by ID.
	exactSQL := fmt.Sprintf(`SELECT m.id, m.generation, m.original_name, m.format, m.width, m.height, m.duration, m.size, m.uploaded_at,
       me.value <#> $1::halfvec(768) AS distance
FROM media_embedding me JOIN media m ON m.id = me.media_id%s
ORDER BY (me.value <#> $1::halfvec(768)) + 0, m.id LIMIT %s`, conditionSQL, limitPlaceholder)
	if approximate && useVisionIndex {
		knnSQL := fmt.Sprintf(`WITH knn AS MATERIALIZED (
	SELECT m.id, m.generation, m.original_name, m.format, m.width, m.height, m.duration, m.size, m.uploaded_at,
	       (me.value <#> $1::halfvec(768)) AS distance
	FROM media_embedding me JOIN media m ON m.id = me.media_id%s
	ORDER BY me.value <#> $1::halfvec(768) LIMIT %s
)
SELECT id, generation, original_name, format, width, height, duration, size, uploaded_at, distance
FROM knn ORDER BY distance, id`, conditionSQL, limitPlaceholder)
		var items []db.Media
		err := db.WithReadTx(ctx, pool, func(tx pgx.Tx) error {
			var err error
			items, err = queryVectorShortlist(ctx, tx, limit, knnSQL, exactSQL, args, scanSimilarRow)
			return err
		})
		return items, "", err
	}
	rows, err := pool.Query(ctx, exactSQL, args...)
	if err != nil {
		return nil, "", err
	}
	return collectMediaPage(rows, limit, scanSimilarRow)
}

func scanSimilarRow(row pgx.Row, item *db.Media) (vectorCursor, error) {
	var distance float64
	err := row.Scan(&item.ID, &item.Generation, &item.OriginalName, &item.Format, &item.Width, &item.Height, &item.Duration, &item.Size, &item.UploadedAt, &distance)
	return vectorCursor{Distance: distance, ID: item.ID}, err
}
