-- Version 6 stored full-precision vectors and used deferred review invalidation.
DO $$
DECLARE source_table text;
BEGIN
	FOREACH source_table IN ARRAY ARRAY['media', 'media_embedding', 'media_tag',
		'media_negative_tag', 'tag', 'tag_statistics', 'tag_classifier'] LOOP
		EXECUTE format('DROP TRIGGER IF EXISTS tag_review_changed ON %I.%I', current_schema(), source_table);
	END LOOP;
	EXECUTE format('DROP FUNCTION IF EXISTS %I.invalidate_tag_review()', current_schema());
	EXECUTE format('DROP TABLE IF EXISTS %I.tag_review_state', current_schema());

	-- Rebuild the tag indexes in schema.sql. Remove dependencies on the old
	-- vector column before converting it.
	FOREACH source_table IN ARRAY ARRAY['media_tag_tag_id_idx', 'media_negative_tag_tag_id_idx',
		'media_embedding_vision_hnsw_idx', 'media_embedding_sample'] LOOP
		EXECUTE format('DROP INDEX IF EXISTS %I.%I', current_schema(), source_table);
	END LOOP;
END $$;

DROP TRIGGER IF EXISTS classifier_pool_changed ON media_embedding;
ALTER TABLE media_embedding
	DROP COLUMN IF EXISTS value_norm,
	DROP COLUMN IF EXISTS value_dimensions;

-- Keep every usable value and its original profile. Ready rows with unusable
-- vectors become eligible for Repair without re-ingesting their media.
UPDATE media_embedding e
SET value = NULL,
	status = CASE WHEN e.status = 'ready' THEN 'failed' ELSE e.status END,
	error = COALESCE(e.error, 'Legacy embedding has invalid width or norm. Use Repair media processing in Settings to regenerate it.')
FROM embedding_space s
WHERE e.space_id = s.id AND e.value IS NOT NULL
  AND (vector_dims(e.value) <> s.dimensions OR vector_norm(e.value) = 0);

ALTER TABLE media_embedding ALTER COLUMN value TYPE halfvec USING l2_normalize(value)::halfvec;
ALTER TABLE tag_classifier ALTER COLUMN weights TYPE vector;

-- Statistics must be recomputed from the normalized, quantized vectors.
-- Leave fitted weights in service while the new worker refits the models.
UPDATE tag_statistics_state SET initialized = false;
UPDATE tag_classifier
SET revision = revision + 1, due_at = now(), last_error = NULL;
