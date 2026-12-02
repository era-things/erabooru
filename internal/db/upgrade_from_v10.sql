-- Upgrade an existing branch database at schema_version = 10 to schema_version = 12.
DROP INDEX IF EXISTS media_embedding_vision_hnsw_idx;
ALTER TABLE media_embedding ALTER COLUMN value TYPE halfvec;
ALTER TABLE tag_classifier ALTER COLUMN weights TYPE vector;
DELETE FROM tag_statistics WHERE profile = '';
DELETE FROM dirty_tag_statistics WHERE profile = '';
