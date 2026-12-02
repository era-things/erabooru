-- Upgrade an existing branch database at schema_version = 10 to schema_version = 12.
DROP INDEX IF EXISTS media_embedding_vision_hnsw_idx;
-- The trigger references value. schema.sql recreates it in the same transaction.
DROP TRIGGER IF EXISTS classifier_pool_changed ON media_embedding;
ALTER TABLE media_embedding ALTER COLUMN value TYPE halfvec;
ALTER TABLE tag_classifier ALTER COLUMN weights TYPE vector;
DELETE FROM tag_statistics WHERE profile = '';
DELETE FROM dirty_tag_statistics WHERE profile = '';
