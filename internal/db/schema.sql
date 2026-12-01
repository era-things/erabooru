CREATE TABLE IF NOT EXISTS schema_version (
	singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
	version integer NOT NULL
);

CREATE TABLE IF NOT EXISTS media (
    id text PRIMARY KEY,
	generation text NOT NULL,
	status text NOT NULL CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed')),
	error text,
    format text,
    width integer CHECK (width > 0),
    height integer CHECK (height > 0),
    duration integer CHECK (duration >= 0),
    vips_preview boolean NOT NULL DEFAULT false,
    size bigint NOT NULL CHECK (size >= 0),
    uploaded_at timestamptz NOT NULL DEFAULT now(),
    original_name text NOT NULL DEFAULT ''
);

-- Existing media has no recoverable filename. Preserve its content and leave the name empty.
ALTER TABLE media ADD COLUMN IF NOT EXISTS original_name text NOT NULL DEFAULT '';
ALTER TABLE media ADD COLUMN IF NOT EXISTS vips_preview boolean NOT NULL DEFAULT false;

-- Upgrade existing installations without resetting their media.
ALTER TABLE media DROP CONSTRAINT IF EXISTS media_status_check;
ALTER TABLE media ADD CONSTRAINT media_status_check
    CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed'));
CREATE INDEX IF NOT EXISTS media_ready_uploaded_idx
    ON media (uploaded_at DESC, id DESC) WHERE status = 'ready';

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
CREATE INDEX IF NOT EXISTS tag_name_pattern_idx ON tag (name text_pattern_ops);

CREATE TABLE IF NOT EXISTS media_tag (
    media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE,
    tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE,
    PRIMARY KEY (media_id, tag_id)
);
DO $$
BEGIN
    EXECUTE format('DROP INDEX IF EXISTS %I.media_tag_tag_id_idx', current_schema());
END $$;
CREATE INDEX IF NOT EXISTS media_tag_tag_id_idx ON media_tag(tag_id, media_id);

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
	status text NOT NULL CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed')),
	error text,
    value halfvec(768),
    profile text NOT NULL DEFAULT '',
    PRIMARY KEY (media_id, space_id)
);
ALTER TABLE media_embedding ADD COLUMN IF NOT EXISTS profile text NOT NULL DEFAULT '';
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
        -- Flush any deferred tag_review_changed events queued by the UPDATE above
        -- before altering the table structure.
        SET CONSTRAINTS ALL IMMEDIATE;
        ALTER TABLE media_embedding
            ALTER COLUMN value TYPE halfvec(768) USING (
                CASE
                    WHEN value IS NOT NULL AND vector_norm(value) > 0
                        THEN l2_normalize(value::vector(768))::halfvec(768)
                    ELSE value::vector(768)::halfvec(768)
                END
            );
        IF to_regclass(format('%I.tag_statistics_state', current_schema())) IS NOT NULL THEN
            UPDATE tag_statistics_state SET initialized = false;
        END IF;
        IF to_regclass(format('%I.tag_classifier', current_schema())) IS NOT NULL THEN
            UPDATE tag_classifier SET revision = revision + 1, due_at = now(), last_error = NULL;
        END IF;
    END IF;
END $$;
ALTER TABLE media_embedding DROP CONSTRAINT IF EXISTS media_embedding_status_check;
ALTER TABLE media_embedding ADD CONSTRAINT media_embedding_status_check
    CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed'));
CREATE INDEX IF NOT EXISTS media_embedding_vision_hnsw_idx
    ON media_embedding USING hnsw (value halfvec_ip_ops)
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
