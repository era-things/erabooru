package search

import (
	"context"

	"era/booru/internal/db"
	"github.com/jackc/pgx/v5"
)

// collectMediaPage owns row cleanup and the extra-row pagination convention.
// Each query supplies its projection and the cursor for its ordering, so time
// and distance searches share pagination without changing their SQL plans.
func collectMediaPage[C any](rows pgx.Rows, limit int, scan func(pgx.Row, *db.Media) (C, error)) ([]db.Media, string, error) {
	items, cursors, hasMore, err := collectMediaRows(rows, limit, scan)
	if err != nil || !hasMore {
		return items, "", err
	}
	return items, encodeCursor(cursors[limit-1]), nil
}

// queryVectorShortlist uses HNSW for a single set of results. An approximate
// result cannot supply a cursor for a complete traversal of the exact ordering.
func queryVectorShortlist(
	ctx context.Context,
	tx pgx.Tx,
	limit int,
	knnSQL string,
	exactSQL string,
	args []any,
	scan func(pgx.Row, *db.Media) (vectorCursor, error),
) ([]db.Media, error) {
	if err := db.ConfigureVectorScan(ctx, tx, max(100, limit*3)); err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, knnSQL, args...)
	if err != nil {
		return nil, err
	}
	items, cursors, hasMore, err := collectMediaRows(rows, limit, scan)
	if err != nil {
		return nil, err
	}
	if hasMore && cursors[limit-1].Distance != cursors[limit].Distance {
		return items, nil
	}
	// A selective filter can exhaust the HNSW scan budget. Exact ordering
	// also handles ties at the cutoff without relying on HNSW's tie order.
	rows, err = tx.Query(ctx, exactSQL, args...)
	if err != nil {
		return nil, err
	}
	items, _, err = collectMediaPage(rows, limit, scan)
	return items, err
}

func collectMediaRows[C any](rows pgx.Rows, limit int, scan func(pgx.Row, *db.Media) (C, error)) ([]db.Media, []C, bool, error) {
	defer rows.Close()
	items := []db.Media{}
	if limit <= 0 {
		return items, nil, false, nil
	}
	cursors := make([]C, 0, limit+1)
	for rows.Next() {
		var item db.Media
		cursor, err := scan(rows, &item)
		if err != nil {
			return nil, nil, false, err
		}
		items = append(items, item)
		cursors = append(cursors, cursor)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, false, err
	}
	if len(items) > limit {
		return items[:limit], cursors, true, nil
	}
	return items, cursors, false, nil
}
