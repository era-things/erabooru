package search

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"era/booru/internal/db"
	"era/booru/internal/tagmodel"
	"github.com/jackc/pgx/v5"
	pgvector "github.com/pgvector/pgvector-go"
)

// TagReviewMedia uses the same classifier and centroid fallback as tag recommendations.
// Representatives use the positive centroid alone, so they show typical tagged items.
func TagReviewMedia(ctx context.Context, pool any, tag, profile, filter string, representatives bool, limit int, cursor string) ([]db.Media, string, error) {
	if limit <= 0 {
		return []db.Media{}, "", nil
	}
	position, err := decodeCursor[vectorCursor](cursor)
	if err != nil {
		return nil, "", err
	}

	var (
		items      []db.Media
		nextCursor string
	)
	err = db.WithReadTx(ctx, pool, func(tx pgx.Tx) error {
		queryVec, bias, tagID, requirePositive, ok, err := loadTagReviewModel(ctx, tx, tag, profile, representatives)
		if err != nil || !ok {
			if err == nil && !ok {
				items = []db.Media{}
			}
			return err
		}

		args := []any{queryVec, bias, profile, tagID}
		conditions := []string{
			"e.space_id = 'vision'",
			"e.status = 'ready'",
			"m.status = 'ready'",
			"e.profile = $3",
			"e.value IS NOT NULL",
			"l2_norm(e.value) > 0",
		}
		join := ""
		if representatives {
			join = " JOIN media_tag mt ON mt.media_id = e.media_id AND mt.tag_id = $4"
		} else {
			conditions = append(conditions,
				"NOT EXISTS (SELECT 1 FROM media_tag mt WHERE mt.media_id = m.id AND mt.tag_id = $4)",
				"NOT EXISTS (SELECT 1 FROM media_negative_tag n WHERE n.media_id = m.id AND n.tag_id = $4)",
			)
		}
		if requirePositive {
			conditions = append(conditions, "(e.value <#> $1::halfvec(768)) < 0")
		}
		where, filterArgs := WhereSQL(filter, len(args)+1)
		args = append(args, filterArgs...)
		if where != "" {
			conditions = append(conditions, "("+where+")")
		}
		if position.ID != "" {
			args = append(args, position.Distance, position.ID)
			conditions = append(conditions, fmt.Sprintf("((e.value <#> $1::halfvec(768)) - $2::float8, m.id) > ($%d, $%d)", len(args)-1, len(args)))
		}
		args = append(args, limit+1)
		conditionSQL := strings.Join(conditions, " AND ")
		limitPlaceholder := fmt.Sprintf("$%d", len(args))

		// The bias-adjusted sort expression keeps cursor pages on an exact scan.
		exactSQL := fmt.Sprintf(`SELECT m.id, m.original_name, m.format, m.width, m.height,
       ((e.value <#> $1::halfvec(768)) - $2::float8) AS distance
FROM media_embedding e
JOIN media m ON m.id = e.media_id%s
WHERE %s
ORDER BY distance, m.id LIMIT %s`, join, conditionSQL, limitPlaceholder)
		rows, err := tx.Query(ctx, exactSQL, args...)
		if err != nil {
			return fmt.Errorf("tag review: %w", err)
		}
		items, nextCursor, err = collectMediaPage(rows, limit, scanTagReviewRow)
		if err != nil {
			return fmt.Errorf("tag review: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return items, nextCursor, nil
}

func loadTagReviewModel(ctx context.Context, tx pgx.Tx, tag, profile string, representatives bool) (queryVec pgvector.HalfVector, bias float64, tagID int64, requirePositive bool, ok bool, err error) {
	var (
		posCount     int64
		negCount     int64
		posSum       *pgvector.Vector
		negSum       *pgvector.Vector
		weights      *pgvector.Vector
		modelBias    *float64
		modelVersion *int
	)
	err = tx.QueryRow(ctx, `SELECT s.tag_id, s.positive_count, s.positive_sum, s.negative_count, s.negative_sum,
       c.weights, c.bias, c.model_version
FROM tag t
JOIN tag_statistics s ON s.tag_id = t.id
LEFT JOIN tag_classifier c ON c.tag_id = s.tag_id AND c.space_id = s.space_id AND c.profile = s.profile
WHERE t.name = $1 AND t.name <> 'tagme'
  AND s.space_id = 'vision' AND s.profile = $2 AND s.profile <> ''
  AND s.positive_count > 0`, tag, profile).Scan(
		&tagID, &posCount, &posSum, &negCount, &negSum, &weights, &modelBias, &modelVersion,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return queryVec, 0, 0, false, false, nil
	}
	if err != nil {
		return queryVec, 0, 0, false, false, fmt.Errorf("tag review model: %w", err)
	}

	if !representatives && posCount >= tagmodel.MinimumPositives && weights != nil && modelBias != nil && modelVersion != nil && *modelVersion == tagmodel.Version {
		raw := weights.Slice()
		if unit, norm := db.NormalizeVector(raw); norm > 0 {
			return pgvector.NewHalfVector(unit), *modelBias / norm, tagID, false, true, nil
		}
		return pgvector.NewHalfVector(raw), *modelBias, tagID, false, true, nil
	}
	if posSum == nil {
		return queryVec, 0, 0, false, false, nil
	}
	posUnit, posNorm := db.NormalizeVector(posSum.Slice())
	if posNorm == 0 {
		return queryVec, 0, 0, false, false, nil
	}
	if !representatives && negCount > 0 && negSum != nil {
		if negUnit, negNorm := db.NormalizeVector(negSum.Slice()); negNorm > 0 {
			for i := range posUnit {
				posUnit[i] -= 0.5 * negUnit[i]
			}
		}
	}
	return pgvector.NewHalfVector(posUnit), 0, tagID, !representatives, true, nil
}

func scanTagReviewRow(row pgx.Row, m *db.Media) (vectorCursor, error) {
	var distance float64
	err := row.Scan(&m.ID, &m.OriginalName, &m.Format, &m.Width, &m.Height, &distance)
	return vectorCursor{Distance: distance, ID: m.ID}, err
}
