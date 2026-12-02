package search

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"era/booru/internal/db"
	"era/booru/internal/tagmodel"
	"github.com/jackc/pgx/v5"
	pgvector "github.com/pgvector/pgvector-go"
)

type tagReviewCursor struct {
	vectorCursor
	Profile string `json:"profile,omitempty"`
}

// TagReviewProfile selects the profile with the most positive examples for a
// tag and keeps later pages on the same profile.
func TagReviewProfile(ctx context.Context, tx pgx.Tx, tag, cursor string, profiles []string) (string, error) {
	position, err := decodeCursor[tagReviewCursor](cursor)
	if err != nil {
		return "", err
	}
	if position.Profile != "" {
		if len(profiles) > 0 && !slices.Contains(profiles, position.Profile) {
			return "", fmt.Errorf("%w: embedding profile changed", ErrInvalidCursor)
		}
		return position.Profile, nil
	}
	if len(profiles) == 0 {
		return "", nil
	}
	if len(profiles) == 1 {
		return profiles[0], nil
	}
	var selected string
	err = tx.QueryRow(ctx, `SELECT s.profile FROM tag_statistics s JOIN tag t ON t.id = s.tag_id
WHERE t.name = $1 AND s.space_id = 'vision' AND s.positive_count > 0 AND s.profile = ANY($2)
ORDER BY s.positive_count DESC, (s.profile = $3) DESC LIMIT 1`, tag, profiles, profiles[0]).Scan(&selected)
	if errors.Is(err, pgx.ErrNoRows) {
		return profiles[0], nil
	}
	return selected, err
}

// TagReviewMedia returns a page of representatives or suggestions.
func TagReviewMedia(ctx context.Context, pool any, tag, profile, filter string, representatives bool, limit int, cursor string) ([]db.Media, string, error) {
	if limit <= 0 {
		return []db.Media{}, "", nil
	}
	position, err := decodeCursor[tagReviewCursor](cursor)
	if err != nil {
		return nil, "", err
	}
	var items []db.Media
	var next string
	err = db.WithReadTx(ctx, pool, func(tx pgx.Tx) error {
		model, ok, err := db.LoadTagModelInput(ctx, tx, tag, profile)
		if err != nil || !ok {
			items = []db.Media{}
			return err
		}
		items, next, err = tagReviewSQL(ctx, tx, model, profile, filter, representatives, limit, position)
		return err
	})
	return items, next, err
}

// TagReviewPage loads the model once and evaluates both sections in the
// caller's repeatable-read transaction. A nil store uses PostgreSQL scoring.
func (s *VectorStore) TagReviewPage(ctx context.Context, tx pgx.Tx, tag, profile, filter string, repLimit, sugLimit int, cursor string) (reps []db.Media, items []db.Media, next string, err error) {
	position, err := decodeCursor[tagReviewCursor](cursor)
	if err != nil {
		return nil, nil, "", err
	}
	model, ok, err := db.LoadTagModelInput(ctx, tx, tag, profile)
	if err != nil || !ok {
		return []db.Media{}, []db.Media{}, "", err
	}

	if s == nil {
		reps = []db.Media{}
		if cursor == "" && repLimit > 0 {
			reps, _, err = tagReviewSQL(ctx, tx, model, profile, filter, true, repLimit, tagReviewCursor{})
			if err != nil {
				return nil, nil, "", err
			}
		}
		items, next, err = tagReviewSQL(ctx, tx, model, profile, filter, false, sugLimit, position)
		return reps, items, next, err
	}

	allowed, hasFilter, err := queryAllowedIDs(ctx, tx, filter)
	if err != nil || (hasFilter && len(allowed) == 0) {
		return []db.Media{}, []db.Media{}, "", err
	}

	positive, err := queryTagMediaIDs(ctx, tx, "SELECT media_id FROM media_tag WHERE tag_id=$1", model.TagID)
	if err != nil {
		return nil, nil, "", err
	}
	excluded, err := queryTagMediaIDs(ctx, tx, "SELECT media_id FROM media_negative_tag WHERE tag_id=$1", model.TagID)
	if err != nil {
		return nil, nil, "", err
	}
	repAllowed := make(map[string]struct{}, len(positive))
	for id := range positive {
		excluded[id] = struct{}{}
		if _, keep := allowed[id]; !hasFilter || keep {
			repAllowed[id] = struct{}{}
		}
	}

	var repCandidates, sugCandidates []scoredCandidate
	var hasMore bool
	err = s.readSnapshot(ctx, tx, func(snapshot *VectorStore) {
		if cursor == "" && repLimit > 0 && len(repAllowed) > 0 {
			if rep, ok := tagmodel.BuildQueryVector(model, true); ok {
				vec, bias := rep.Float32UnitScaled()
				repCandidates, _ = snapshot.topCandidates(scoreOpts{
					space: db.DefaultEmbeddingSpace, profiles: []string{profile},
					query: pgvector.NewHalfVector(vec).Slice(), bias: bias,
					allowed: repAllowed, limit: repLimit,
				})
			}
		}
		if sug, ok := tagmodel.BuildQueryVector(model, false); ok {
			vec, bias := sug.Float32UnitScaled()
			sugCandidates, hasMore = snapshot.topCandidates(scoreOpts{
				space: db.DefaultEmbeddingSpace, profiles: []string{profile},
				query: pgvector.NewHalfVector(vec).Slice(), bias: bias, requirePosDot: !sug.IsClassifier,
				allowed: allowed, excluded: excluded, hasCursor: position.ID != "",
				cursorDistance: position.Distance, cursorID: position.ID, limit: sugLimit,
			})
		}
	})
	if err != nil {
		return nil, nil, "", err
	}
	hydrated, err := hydrateMediaByIDs(ctx, tx, append(repCandidates, sugCandidates...))
	if err != nil {
		return nil, nil, "", err
	}
	// The candidates are mutually exclusive and come from the hydration snapshot.
	reps, items = hydrated[:len(repCandidates)], hydrated[len(repCandidates):]
	if hasMore {
		last := sugCandidates[len(sugCandidates)-1]
		next = encodeCursor(tagReviewCursor{
			vectorCursor: vectorCursor{Distance: last.distance, ID: last.id},
			Profile:      profile,
		})
	}
	return reps, items, next, nil
}

func tagReviewSQL(ctx context.Context, tx pgx.Tx, model tagmodel.TagInput, profile, filter string, representatives bool, limit int, position tagReviewCursor) ([]db.Media, string, error) {
	q, ok := tagmodel.BuildQueryVector(model, representatives)
	if !ok || limit <= 0 {
		return []db.Media{}, "", nil
	}
	vec, bias := q.Float32UnitScaled()
	args := []any{pgvector.NewHalfVector(vec), bias, profile, model.TagID, len(vec)}
	const dot = "(CASE WHEN vector_dims(e.value) = $5 THEN e.value <#> $1::halfvec END)"
	const distance = "(" + dot + " - $2::float8)"
	conditions := []string{
		"e.space_id = 'vision'", "e.status = 'ready'", "m.status = 'ready'",
		"e.profile = $3", "vector_dims(e.value) = $5", "l2_norm(e.value) > 0",
	}
	if representatives {
		conditions = append(conditions, "EXISTS (SELECT FROM media_tag mt WHERE mt.media_id=m.id AND mt.tag_id=$4)")
	} else {
		conditions = append(conditions,
			"NOT EXISTS (SELECT FROM media_tag mt WHERE mt.media_id=m.id AND mt.tag_id=$4)",
			"NOT EXISTS (SELECT FROM media_negative_tag n WHERE n.media_id=m.id AND n.tag_id=$4)",
		)
		if !q.IsClassifier {
			conditions = append(conditions, dot+" < 0")
		}
	}
	where, filterArgs := WhereSQL(filter, len(args)+1)
	args = append(args, filterArgs...)
	if where != "" {
		conditions = append(conditions, "("+where+")")
	}
	if position.ID != "" {
		args = append(args, position.Distance, position.ID)
		conditions = append(conditions, fmt.Sprintf("(%s, m.id) > ($%d, $%d)", distance, len(args)-1, len(args)))
	}
	args = append(args, limit+1)
	rows, err := tx.Query(ctx, fmt.Sprintf(`SELECT m.id, m.generation, m.original_name, m.format, m.width, m.height, m.duration, m.size, m.uploaded_at, %s AS distance
FROM media_embedding e JOIN media m ON m.id=e.media_id
WHERE %s ORDER BY distance, m.id LIMIT $%d`, distance, strings.Join(conditions, " AND "), len(args)), args...)
	if err != nil {
		return nil, "", err
	}
	return collectMediaPage(rows, limit, func(row pgx.Row, m *db.Media) (tagReviewCursor, error) {
		cursor, err := scanSimilarRow(row, m)
		return tagReviewCursor{vectorCursor: cursor, Profile: profile}, err
	})
}

func queryTagMediaIDs(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, sql string, tagID int64) (map[string]struct{}, error) {
	rows, err := q.Query(ctx, sql, tagID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	set := make(map[string]struct{})
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		set[id] = struct{}{}
	}
	return set, rows.Err()
}
