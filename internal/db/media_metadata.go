package db

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// MediaMetadata contains source metadata only. Statistics, classifiers and
// embeddings are derived from these records and the separately stored media.
type MediaMetadata struct {
	ID           string
	OriginalName *string
	UploadedAt   *time.Time
	Tags         []string
	NegativeTags []string
	Dates        []DateValue
}

// StreamMediaMetadata reads and scans one row at a time from a single SQL snapshot.
func StreamMediaMetadata(ctx context.Context, pool *pgxpool.Pool, yield func(MediaMetadata) error) error {
	rows, err := pool.Query(ctx, `WITH pos AS (
 SELECT mt.media_id, array_agg(t.name ORDER BY t.name) AS tags
 FROM media_tag mt JOIN tag t ON t.id = mt.tag_id
 GROUP BY mt.media_id
), neg AS (
 SELECT mn.media_id, array_agg(t.name ORDER BY t.name) AS tags
 FROM media_negative_tag mn JOIN tag t ON t.id = mn.tag_id
 GROUP BY mn.media_id
), dates AS (
 SELECT media_id, array_agg(name ORDER BY name) AS names, array_agg(value ORDER BY name) AS values
 FROM media_date
 GROUP BY media_id
)
SELECT m.id, m.original_name, m.uploaded_at,
 COALESCE(p.tags, '{}'), COALESCE(n.tags, '{}'),
 COALESCE(d.names, '{}'), COALESCE(d.values, '{}')
FROM media m
LEFT JOIN pos p ON p.media_id = m.id
LEFT JOIN neg n ON n.media_id = m.id
LEFT JOIN dates d ON d.media_id = m.id
ORDER BY m.id`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var item MediaMetadata
		var names []string
		var values []time.Time
		if err := rows.Scan(&item.ID, &item.OriginalName, &item.UploadedAt, &item.Tags, &item.NegativeTags, &names, &values); err != nil {
			return err
		}
		item.Dates = make([]DateValue, len(names))
		for i, name := range names {
			item.Dates[i] = DateValue{Name: name, Value: values[i]}
		}
		if err := yield(item); err != nil {
			return err
		}
	}
	return rows.Err()
}

type metadataPatch struct {
	MediaMetadata
	records int
}

// Keep the sequential effects of duplicate records while writing one patch per
// media ID. Omitted optional fields preserve earlier values.
func mergeMetadata(items []MediaMetadata) map[string]*metadataPatch {
	patches := make(map[string]*metadataPatch, len(items))
	for _, item := range items {
		patch := patches[item.ID]
		if patch == nil {
			patch = &metadataPatch{}
			patches[item.ID] = patch
		}
		patch.records++
		patch.Tags, patch.NegativeTags, patch.Dates = item.Tags, item.NegativeTags, item.Dates
		if item.OriginalName != nil {
			patch.OriginalName = item.OriginalName
		}
		if item.UploadedAt != nil {
			patch.UploadedAt = item.UploadedAt
			continue
		}
		for _, date := range item.Dates {
			if date.Name == "upload" {
				patch.UploadedAt = &date.Value
			}
		}
	}
	return patches
}

// RestoreMediaMetadata replaces a single item and reports if it no longer exists.
func RestoreMediaMetadata(ctx context.Context, pool *pgxpool.Pool, item MediaMetadata) error {
	count, err := RestoreMediaMetadataBatch(ctx, pool, []MediaMetadata{item})
	if err == nil && count == 0 {
		return pgx.ErrNoRows
	}
	return err
}

// RestoreMediaMetadataBatch atomically applies one validated chunk and returns
// the number of records that matched existing media.
func RestoreMediaMetadataBatch(ctx context.Context, pool *pgxpool.Pool, items []MediaMetadata) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}
	patches := mergeMetadata(items)
	ids := slices.Sorted(maps.Keys(patches))
	var restored int
	err := WithTx(ctx, pool, func(tx pgx.Tx) error {
		if err := LockMediaBatchTx(ctx, tx, ids); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT id FROM media WHERE id=ANY($1)`, ids)
		if err != nil {
			return err
		}
		matched, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || len(matched) == 0 {
			return err
		}
		for _, id := range matched {
			restored += patches[id].records
		}
		return trackMediaTagChangesTx(ctx, tx, matched, func() error {
			return applyMetadataPatches(ctx, tx, matched, patches)
		})
	})
	return restored, err
}

type mediaTagLinks struct {
	mediaIDs []string
	tagIDs   []int64
}

func (links *mediaTagLinks) add(id string, names []string, tagIDs map[string]int64) {
	for _, name := range names {
		links.mediaIDs = append(links.mediaIDs, id)
		links.tagIDs = append(links.tagIDs, tagIDs[name])
	}
}

func applyMetadataPatches(ctx context.Context, tx pgx.Tx, ids []string, patches map[string]*metadataPatch) error {
	var allTags []string
	for _, id := range ids {
		patch := patches[id]
		allTags = append(allTags, patch.Tags...)
		allTags = append(allTags, patch.NegativeTags...)
	}
	tagIDs, err := resolveTagIDsTx(ctx, tx, allTags)
	if err != nil {
		return err
	}
	var positive, negative mediaTagLinks
	var dateIDs, dateNames []string
	var dateValues []pgtype.Date
	names := make([]*string, 0, len(ids))
	timestamps := make([]*time.Time, 0, len(ids))
	for _, id := range ids {
		patch := patches[id]
		positive.add(id, patch.Tags, tagIDs)
		negative.add(id, patch.NegativeTags, tagIDs)
		names = append(names, patch.OriginalName)
		timestamps = append(timestamps, patch.UploadedAt)
		for _, date := range patch.Dates {
			dateIDs = append(dateIDs, id)
			dateNames = append(dateNames, date.Name)
			dateValues = append(dateValues, calendarDate(date.Value))
		}
	}
	if err := replaceMediaTagLinksTx(ctx, tx, "media_tag", ids, positive); err != nil {
		return err
	}
	if err := replaceMediaTagLinksTx(ctx, tx, "media_negative_tag", ids, negative); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM media_date WHERE media_id=ANY($1)`, ids); err != nil {
		return err
	}
	if len(dateIDs) > 0 {
		if _, err := tx.Exec(ctx, `INSERT INTO media_date (media_id, name, value)
SELECT * FROM unnest($1::text[], $2::text[], $3::date[])`, dateIDs, dateNames, dateValues); err != nil {
			return err
		}
	}
	_, err = tx.Exec(ctx, `UPDATE media m
SET original_name=COALESCE(x.original_name, m.original_name),
    uploaded_at=COALESCE(x.uploaded_at, m.uploaded_at)
FROM unnest($1::text[], $2::text[], $3::timestamptz[]) AS x(id, original_name, uploaded_at)
WHERE m.id=x.id AND (x.original_name IS NOT NULL OR x.uploaded_at IS NOT NULL)`, ids, names, timestamps)
	return err
}
