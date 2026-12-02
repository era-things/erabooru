-- Upgrade a production database running on main (schema_version = 6).
DO $$
DECLARE tbl text;
BEGIN
	FOREACH tbl IN ARRAY ARRAY['media', 'media_embedding', 'media_tag', 'media_negative_tag', 'tag', 'tag_statistics', 'tag_classifier'] LOOP
		IF to_regclass(format('%I.%I', current_schema(), tbl)) IS NOT NULL THEN
			EXECUTE format('DROP TRIGGER IF EXISTS tag_review_changed ON %I.%I', current_schema(), tbl);
		END IF;
	END LOOP;
	EXECUTE format('DROP FUNCTION IF EXISTS %I.invalidate_tag_review()', current_schema());
	EXECUTE format('DROP TABLE IF EXISTS %I.tag_review_state', current_schema());
	EXECUTE format('DROP INDEX IF EXISTS %I.media_tag_tag_id_idx', current_schema());
	EXECUTE format('DROP INDEX IF EXISTS %I.media_negative_tag_tag_id_idx', current_schema());
END $$;

ALTER TABLE media ADD COLUMN IF NOT EXISTS vips_preview boolean NOT NULL DEFAULT false;

DO $$
BEGIN
	IF EXISTS (
		SELECT 1 FROM pg_attribute a
		JOIN pg_type t ON t.oid = a.atttypid
		WHERE a.attrelid = 'media_embedding'::regclass
		  AND a.attname = 'value'
		  AND NOT a.attisdropped
		  AND t.typname <> 'halfvec'
	) THEN
		EXECUTE format('DROP INDEX IF EXISTS %I.media_embedding_vision_hnsw_idx', current_schema());
		EXECUTE format('DROP INDEX IF EXISTS %I.media_embedding_sample', current_schema());
		DROP TRIGGER IF EXISTS classifier_pool_changed ON media_embedding;
		ALTER TABLE media_embedding
			DROP COLUMN IF EXISTS value_norm,
			DROP COLUMN IF EXISTS value_dimensions;
		UPDATE media_embedding
			SET value = NULL, status = 'failed',
				error = 'Legacy embedding has invalid dimensions. Use Repair media processing in Settings to regenerate it.'
			WHERE value IS NOT NULL AND vector_dims(value) <> 768;
		ALTER TABLE media_embedding
			ALTER COLUMN value TYPE halfvec USING (
				CASE
					WHEN value IS NOT NULL AND vector_norm(value) > 0
						THEN l2_normalize(value)::halfvec
					ELSE value::halfvec
				END
			);
		ALTER TABLE tag_classifier
			ALTER COLUMN weights TYPE vector;
		UPDATE tag_statistics_state SET initialized = false;
		UPDATE tag_classifier SET revision = revision + 1, due_at = now(), last_error = NULL;
	END IF;
END $$;
