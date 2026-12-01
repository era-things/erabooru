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
END $$;
