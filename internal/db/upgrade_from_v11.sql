-- Upgrade an intermediate branch database at schema_version = 11 to schema_version = 12.
DROP TRIGGER IF EXISTS tag_statistics_scorer_changed ON tag_statistics;
DROP TRIGGER IF EXISTS tag_classifier_scorer_changed ON tag_classifier;
DROP FUNCTION IF EXISTS bump_tag_scorer_revision();
DELETE FROM tag_statistics WHERE profile = '';
DELETE FROM dirty_tag_statistics WHERE profile = '';
