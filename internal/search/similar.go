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

func SimilarMediaByVector(ctx context.Context, pool *pgxpool.Pool, vectorName string, query []float32, profiles []string, limit int, cursor, excludeID, filterExpr string) ([]db.Media, string, error) {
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

	norm, queryNorm := db.NormalizeVector(query)
	if queryNorm == 0 {
		return []db.Media{}, "", nil
	}
	args := []any{pgvector.NewHalfVector(norm), vectorName, len(norm)}
	distExpr := "CASE WHEN vector_dims(me.value) = $3 THEN me.value <#> $1::halfvec END"
	conditions := []string{
		"me.space_id = $2",
		"me.status = 'ready'",
		"m.status = 'ready'",
		"me.value IS NOT NULL",
		"vector_dims(me.value) = $3",
	}
	if len(profiles) > 0 {
		args = append(args, profiles)
		conditions = append(conditions, fmt.Sprintf("me.profile = ANY($%d)", len(args)))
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
		conditions = append(conditions, fmt.Sprintf("(%s, m.id) > ($%d, $%d)", distExpr, len(args)-1, len(args)))
	}
	args = append(args, limit+1)
	conditionSQL := " WHERE " + strings.Join(conditions, " AND ")
	limitPlaceholder := fmt.Sprintf("$%d", len(args))

	exactSQL := fmt.Sprintf(`SELECT m.id, m.generation, m.original_name, m.format, m.width, m.height, m.duration, m.size, m.uploaded_at,
       %s AS distance
FROM media_embedding me JOIN media m ON m.id = me.media_id%s
ORDER BY distance, m.id LIMIT %s`, distExpr, conditionSQL, limitPlaceholder)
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
