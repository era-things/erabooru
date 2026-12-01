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
	rows, err := pool.Query(ctx, `SELECT m.id, m.original_name, m.uploaded_at,
 ARRAY(SELECT t.name FROM media_tag x JOIN tag t ON t.id=x.tag_id WHERE x.media_id=m.id ORDER BY t.name),
 ARRAY(SELECT t.name FROM media_negative_tag x JOIN tag t ON t.id=x.tag_id WHERE x.media_id=m.id ORDER BY t.name),
 ARRAY(SELECT name FROM media_date WHERE media_id=m.id ORDER BY name),
 ARRAY(SELECT value FROM media_date WHERE media_id=m.id ORDER BY name)
FROM media m ORDER BY m.id`)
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
	clearRejected map[string]struct{}
	records       int
}

// Keep the sequential effects of duplicate records while writing one patch per
// media ID. Omitted fields and intermediate positive tags can affect the result.
func mergeMetadata(items []MediaMetadata) map[string]*metadataPatch {
	patches := make(map[string]*metadataPatch, len(items))
	for _, item := range items {
		patch := patches[item.ID]
		if patch == nil {
			patch = &metadataPatch{clearRejected: make(map[string]struct{})}
			patches[item.ID] = patch
		}
		patch.records++
		patch.Tags, patch.Dates = item.Tags, item.Dates
		if item.OriginalName != nil {
			patch.OriginalName = item.OriginalName
		}
		if item.NegativeTags != nil {
			patch.NegativeTags = item.NegativeTags
			clear(patch.clearRejected)
		} else {
			for _, name := range item.Tags {
				patch.clearRejected[name] = struct{}{}
			}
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
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := LockMediaBatchTx(ctx, tx, ids); err != nil {
		return 0, err
	}
	rows, err := tx.Query(ctx, `SELECT id FROM media WHERE id=ANY($1)`, ids)
	if err != nil {
		return 0, err
	}
	ids, err = pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	var restored int
	for _, id := range ids {
		restored += patches[id].records
	}
	if err := trackMediaTagChangesTx(ctx, tx, ids, func() error {
		return applyMetadataPatches(ctx, tx, ids, patches)
	}); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return restored, nil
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
		allTags = slices.AppendSeq(allTags, maps.Keys(patch.clearRejected))
	}
	tagIDs, err := resolveTagIDsTx(ctx, tx, allTags)
	if err != nil {
		return err
	}
	var positive, negative, clearRejected mediaTagLinks
	var replaceRejected, dateIDs, dateNames []string
	var dateValues []pgtype.Date
	names := make([]*string, 0, len(ids))
	timestamps := make([]*time.Time, 0, len(ids))
	for _, id := range ids {
		patch := patches[id]
		positive.add(id, patch.Tags, tagIDs)
		if patch.NegativeTags != nil {
			replaceRejected = append(replaceRejected, id)
			negative.add(id, patch.NegativeTags, tagIDs)
		}
		clearRejected.add(id, slices.Collect(maps.Keys(patch.clearRejected)), tagIDs)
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
	if err := replaceMediaTagLinksTx(ctx, tx, "media_negative_tag", replaceRejected, negative); err != nil {
		return err
	}
	if len(clearRejected.mediaIDs) > 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM media_negative_tag n
USING unnest($1::text[], $2::bigint[]) AS x(media_id, tag_id)
WHERE n.media_id=x.media_id AND n.tag_id=x.tag_id`, clearRejected.mediaIDs, clearRejected.tagIDs); err != nil {
			return err
		}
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
