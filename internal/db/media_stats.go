package db

import (
	"context"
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
	// Aggregate known formats first and fall back to extension regex only for pending rows.
	imageFormats := config.ImageFormatSlice()
	videoFormats := config.VideoFormatSlice()
	var stats MediaStats
	err := pool.QueryRow(ctx, `
		WITH fmt_stats AS (
			SELECT
				CASE
					WHEN duration IS NOT NULL OR lower(format) = ANY($2) THEN 'video'
					WHEN lower(format) = ANY($1) THEN 'image'
					ELSE ''
				END AS kind,
				count(*) AS cnt,
				coalesce(sum(size), 0)::bigint AS bytes,
				max(uploaded_at) AS last_up
			FROM media
			WHERE format IS NOT NULL OR duration IS NOT NULL
			GROUP BY 1
		), pending_stats AS (
			SELECT
				CASE
					WHEN lower(substring(original_name FROM '[.]([^.]+)$')) = ANY($2) THEN 'video'
					WHEN lower(substring(original_name FROM '[.]([^.]+)$')) = ANY($1) THEN 'image'
					ELSE ''
				END AS kind,
				count(*) AS cnt,
				coalesce(sum(size), 0)::bigint AS bytes,
				max(uploaded_at) AS last_up
			FROM media
			WHERE format IS NULL AND duration IS NULL
			GROUP BY 1
		), combined AS (
			SELECT * FROM fmt_stats
			UNION ALL
			SELECT * FROM pending_stats
		)
		SELECT coalesce(sum(cnt), 0)::bigint,
			coalesce(sum(cnt) FILTER (WHERE kind = 'image'), 0)::bigint,
			coalesce(sum(cnt) FILTER (WHERE kind = 'video'), 0)::bigint,
			coalesce(sum(bytes), 0)::bigint,
			greatest(max(last_up), (SELECT max(cleaned_at) FROM deleted_media))
		FROM combined
	`, imageFormats, videoFormats).Scan(&stats.Total, &stats.Images, &stats.Videos, &stats.SizeBytes, &stats.LastActivity)
	return stats, err
}
