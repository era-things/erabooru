package search

import (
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
