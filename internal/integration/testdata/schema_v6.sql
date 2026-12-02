-- Schema as initialized by main (3e4e86d). Kept as a migration test fixture.

CREATE EXTENSION IF NOT EXISTS vector;

CREATE TABLE IF NOT EXISTS schema_version (
	singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
	version integer NOT NULL
);
INSERT INTO schema_version (singleton, version) VALUES (true, 6)
ON CONFLICT (singleton) DO UPDATE SET version = EXCLUDED.version;

CREATE TABLE IF NOT EXISTS media (
    id text PRIMARY KEY,
	generation text NOT NULL,
	status text NOT NULL CHECK (status IN ('queued', 'processing', 'ready', 'failed')),
	error text,
    format text,
    width integer CHECK (width > 0),
    height integer CHECK (height > 0),
    duration integer CHECK (duration >= 0),
    size bigint NOT NULL CHECK (size >= 0),
    uploaded_at timestamptz NOT NULL DEFAULT now()
);

-- Existing media has no recoverable filename. Preserve its content and leave the name empty.
ALTER TABLE media ADD COLUMN IF NOT EXISTS original_name text NOT NULL DEFAULT '';

-- Upgrade existing installations without resetting their media.
ALTER TABLE media DROP CONSTRAINT IF EXISTS media_status_check;
ALTER TABLE media ADD CONSTRAINT media_status_check
    CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed'));

-- Retained after cleanup so repair cannot resurrect intentionally deleted files.
CREATE TABLE IF NOT EXISTS deleted_media (
    id text PRIMARY KEY,
    generation text NOT NULL,
    cleaned_at timestamptz
);

CREATE TABLE IF NOT EXISTS tag (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    name text NOT NULL UNIQUE,
    type text NOT NULL DEFAULT 'user_tag' CHECK (type IN ('user_tag', 'meta_tag'))
);

CREATE TABLE IF NOT EXISTS media_tag (
    media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE,
    PRIMARY KEY (media_id, tag_id)
);
CREATE INDEX IF NOT EXISTS media_tag_tag_id_idx ON media_tag(tag_id);

CREATE TABLE IF NOT EXISTS media_date (
    media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    name text NOT NULL,
    value date NOT NULL,
    PRIMARY KEY (media_id, name)
);

CREATE TABLE IF NOT EXISTS embedding_space (
	id text PRIMARY KEY,
	model text NOT NULL,
	dimensions integer NOT NULL CHECK (dimensions > 0),
	distance text NOT NULL CHECK (distance IN ('cosine', 'inner_product', 'l2'))
);
INSERT INTO embedding_space (id, model, dimensions, distance)
VALUES ('vision', 'siglip2-base', 768, 'inner_product') ON CONFLICT (id) DO NOTHING;

CREATE TABLE IF NOT EXISTS media_embedding (
    media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE,
	space_id text NOT NULL REFERENCES embedding_space(id),
	generation text NOT NULL,
	status text NOT NULL CHECK (status IN ('queued', 'processing', 'ready', 'failed')),
	error text,
    value vector,
    profile text NOT NULL DEFAULT '',
    PRIMARY KEY (media_id, space_id)
);
ALTER TABLE media_embedding ADD COLUMN IF NOT EXISTS profile text NOT NULL DEFAULT '';
-- Store cheap vector metadata so filtering doesn't repeatedly fetch the full
-- vector, and ANALYZE can estimate eligible row counts accurately.
DO $$
BEGIN
    IF (SELECT count(*) FROM pg_attribute
        WHERE attrelid='media_embedding'::regclass AND NOT attisdropped
        AND attname IN ('value_norm','value_dimensions')) < 2 THEN
        ALTER TABLE media_embedding
            ADD COLUMN IF NOT EXISTS value_norm double precision GENERATED ALWAYS AS (vector_norm(value)) STORED,
            ADD COLUMN IF NOT EXISTS value_dimensions integer GENERATED ALWAYS AS (vector_dims(value)) STORED;
        ANALYZE media_embedding (value_norm, value_dimensions);
    END IF;
END $$;
ALTER TABLE media_embedding DROP CONSTRAINT IF EXISTS media_embedding_status_check;
ALTER TABLE media_embedding ADD CONSTRAINT media_embedding_status_check
    CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed'));
CREATE INDEX IF NOT EXISTS media_embedding_vision_hnsw_idx
    ON media_embedding USING hnsw ((value::vector(768)) vector_ip_ops)
	WHERE space_id = 'vision' AND status = 'ready';

CREATE TABLE IF NOT EXISTS hidden_tag_filter (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    value text NOT NULL UNIQUE CHECK (length(value) <= 1024),
    created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS app_settings (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    active_hidden_filter_id bigint NOT NULL REFERENCES hidden_tag_filter(id)
);

CREATE TABLE IF NOT EXISTS media_negative_tag (
 media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE,
 tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE,
 PRIMARY KEY (media_id, tag_id)
);
CREATE INDEX IF NOT EXISTS media_negative_tag_tag_id_idx ON media_negative_tag(tag_id);
CREATE TABLE IF NOT EXISTS tag_statistics (
 tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE,
 space_id text NOT NULL REFERENCES embedding_space(id),
 positive_sum vector,
 positive_count bigint NOT NULL DEFAULT 0 CHECK (positive_count >= 0),
 negative_sum vector,
 negative_count bigint NOT NULL DEFAULT 0 CHECK (negative_count >= 0),
 PRIMARY KEY (tag_id, space_id)
);
CREATE TABLE IF NOT EXISTS tag_statistics_state (
 singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
 initialized boolean NOT NULL DEFAULT false,
 rebuilt_at timestamptz
);
INSERT INTO tag_statistics_state (singleton) VALUES (true) ON CONFLICT DO NOTHING;

-- Each historical centroid belongs to the unstamped legacy cohort until its
-- embedding provenance is supplied. New writes always carry their own profile.
DO $$
BEGIN
 IF NOT EXISTS (SELECT FROM pg_attribute WHERE attrelid='tag_statistics'::regclass
                AND attname='profile' AND NOT attisdropped) THEN
  ALTER TABLE tag_statistics ADD COLUMN profile text NOT NULL DEFAULT '';
  ALTER TABLE tag_statistics DROP CONSTRAINT tag_statistics_pkey;
  ALTER TABLE tag_statistics ADD PRIMARY KEY(tag_id,space_id,profile);
 END IF;
END $$;

CREATE TABLE IF NOT EXISTS tag_classifier (
 tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE,
 space_id text NOT NULL REFERENCES embedding_space(id),
 profile text NOT NULL CHECK(profile <> ''),
 revision bigint NOT NULL DEFAULT 1,
 processed bigint NOT NULL DEFAULT 0,
 rebuild_target bigint NOT NULL DEFAULT 0,
 due_at timestamptz NOT NULL DEFAULT now(),
 last_error text,
 weights vector(768),
 bias double precision,
 model_version int,
 trained_at timestamptz,
 pool_refreshed_at timestamptz,
 positives int NOT NULL DEFAULT 0,
 rejections int NOT NULL DEFAULT 0,
 weak int NOT NULL DEFAULT 0,
 PRIMARY KEY(tag_id,space_id,profile)
);
CREATE INDEX IF NOT EXISTS tag_classifier_due ON tag_classifier(due_at) WHERE processed < revision;
CREATE INDEX IF NOT EXISTS media_embedding_sample ON media_embedding(space_id,profile,media_id)
 WHERE status='ready' AND value IS NOT NULL;
ALTER TABLE tag_statistics_state ADD COLUMN IF NOT EXISTS classifier_rebuild_id bigint;
ALTER TABLE tag_statistics_state ADD COLUMN IF NOT EXISTS classifier_rebuilt_at timestamptz;
ALTER TABLE tag_statistics_state ADD COLUMN IF NOT EXISTS pool_refreshed_at timestamptz NOT NULL DEFAULT now();

-- Coalesce ready-vector changes even for media whose only tag is tagme.
CREATE TABLE IF NOT EXISTS classifier_pool_dirty (
 singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton)
);
CREATE OR REPLACE FUNCTION mark_classifier_pool_dirty() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP <> 'INSERT' AND OLD.space_id='vision' AND OLD.status='ready' AND OLD.profile<>'' THEN
  INSERT INTO classifier_pool_dirty DEFAULT VALUES ON CONFLICT DO NOTHING;
 ELSIF TG_OP <> 'DELETE' AND NEW.space_id='vision' AND NEW.status='ready' AND NEW.profile<>'' THEN
  INSERT INTO classifier_pool_dirty DEFAULT VALUES ON CONFLICT DO NOTHING;
 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER classifier_pool_changed AFTER INSERT OR DELETE OR UPDATE OF status,value,profile
 ON media_embedding FOR EACH ROW EXECUTE FUNCTION mark_classifier_pool_dirty();

-- Cache revisions are committed atomically with the data they describe. Bump
-- at transaction end, after source/model writes have acquired their locks.
CREATE TABLE IF NOT EXISTS tag_review_state (
 singleton boolean PRIMARY KEY DEFAULT true CHECK(singleton),
 revision bigint NOT NULL DEFAULT 1
);
INSERT INTO tag_review_state(singleton) VALUES(true) ON CONFLICT DO NOTHING;

CREATE OR REPLACE FUNCTION invalidate_tag_review() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF current_setting('erabooru.tag_review_invalidated', true) IS DISTINCT FROM 'on' THEN
  UPDATE tag_review_state SET revision=revision+1 WHERE singleton;
  PERFORM set_config('erabooru.tag_review_invalidated', 'on', true);
 END IF;
 RETURN NULL;
END $$;

DO $$
DECLARE source_table text;
BEGIN
 FOREACH source_table IN ARRAY ARRAY['media','media_embedding','media_tag','media_negative_tag','tag','tag_statistics','tag_classifier'] LOOP
  IF NOT EXISTS(SELECT FROM pg_trigger WHERE tgrelid=source_table::regclass AND tgname='tag_review_changed') THEN
   EXECUTE format('CREATE CONSTRAINT TRIGGER tag_review_changed AFTER INSERT OR UPDATE OR DELETE ON %I
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION invalidate_tag_review()', source_table);
  END IF;
 END LOOP;
END $$;
