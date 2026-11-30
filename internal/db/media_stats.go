package db

import (
	"context"
	"maps"
	"slices"
	"time"

	"era/booru/internal/config"

	"github.com/jackc/pgx/v5/pgxpool"
)

type MediaStats struct {
	Total        int64
	Images       int64
	Videos       int64
	SizeBytes    int64
	LastActivity *time.Time
}

func GetMediaStats(ctx context.Context, pool *pgxpool.Pool) (MediaStats, error) {
	// Recognize original extensions while metadata is pending or processing failed.
	imageFormats := append(slices.Collect(maps.Keys(config.SupportedImageFormats)), "avif")
	videoFormats := slices.Collect(maps.Keys(config.SupportedVideoFormats))
	var stats MediaStats
	err := pool.QueryRow(ctx, `
		WITH classified AS (
			SELECT size, uploaded_at,
				CASE
					WHEN duration IS NOT NULL OR lower(format) = ANY($2) THEN 'video'
					WHEN lower(format) = ANY($1) THEN 'image'
					WHEN lower(substring(original_name FROM '[.]([^.]+)$')) = ANY($2) THEN 'video'
					WHEN lower(substring(original_name FROM '[.]([^.]+)$')) = ANY($1) THEN 'image'
				END AS kind
			FROM media
		)
		SELECT count(*),
			count(*) FILTER (WHERE kind = 'image'),
			count(*) FILTER (WHERE kind = 'video'),
			coalesce(sum(size), 0)::bigint,
			greatest(max(uploaded_at), (SELECT max(cleaned_at) FROM deleted_media))
		FROM classified
	`, imageFormats, videoFormats).Scan(&stats.Total, &stats.Images, &stats.Videos, &stats.SizeBytes, &stats.LastActivity)
	return stats, err
}
