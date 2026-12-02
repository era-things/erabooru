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
	size bigint NOT NULL CHECK (size >= 0),
	uploaded_at timestamptz NOT NULL DEFAULT now(),
	original_name text NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS media_ready_uploaded_idx
	ON media (uploaded_at DESC, id DESC) WHERE status = 'ready';
CREATE INDEX IF NOT EXISTS media_unready_idx
	ON media (id) WHERE status <> 'ready';

-- Retained after cleanup so repair cannot resurrect intentionally deleted files.
CREATE TABLE IF NOT EXISTS deleted_media (
	id text PRIMARY KEY,
	generation text NOT NULL,
	cleaned_at timestamptz
);
CREATE INDEX IF NOT EXISTS deleted_media_uncleaned_idx
	ON deleted_media (id) WHERE cleaned_at IS NULL;
CREATE INDEX IF NOT EXISTS deleted_media_cleaned_idx
	ON deleted_media (cleaned_at DESC NULLS LAST);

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
CREATE INDEX IF NOT EXISTS media_tag_tag_id_idx ON media_tag(tag_id, media_id);

CREATE TABLE IF NOT EXISTS media_negative_tag (
	media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE,
	tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE,
	PRIMARY KEY (media_id, tag_id)
);
CREATE INDEX IF NOT EXISTS media_negative_tag_examples_idx ON media_negative_tag (tag_id, media_id);

CREATE TABLE IF NOT EXISTS media_date (
	media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE,
	name text NOT NULL,
	value date NOT NULL,
	PRIMARY KEY (media_id, name)
);

CREATE TABLE IF NOT EXISTS embedding_space (
	id text PRIMARY KEY,
	distance text NOT NULL CHECK (distance IN ('cosine', 'inner_product', 'l2'))
);
INSERT INTO embedding_space (id, distance)
VALUES ('vision', 'inner_product') ON CONFLICT (id) DO NOTHING;

CREATE TABLE IF NOT EXISTS embedding_profile (
	space_id text NOT NULL REFERENCES embedding_space(id),
	profile text NOT NULL CHECK (profile <> ''),
	dimensions integer NOT NULL CHECK (dimensions > 0),
	PRIMARY KEY (space_id, profile)
);

CREATE TABLE IF NOT EXISTS media_embedding (
	media_id text NOT NULL REFERENCES media(id) ON DELETE CASCADE,
	space_id text NOT NULL REFERENCES embedding_space(id),
	generation text NOT NULL,
	status text NOT NULL CHECK (status IN ('queued', 'processing', 'retrying', 'ready', 'failed')),
	error text,
	value halfvec,
	profile text NOT NULL DEFAULT '',
	PRIMARY KEY (media_id, space_id)
);
CREATE INDEX IF NOT EXISTS media_embedding_sample
	ON media_embedding(space_id, profile, media_id)
	WHERE status = 'ready' AND value IS NOT NULL;
CREATE INDEX IF NOT EXISTS media_embedding_legacy_ready_idx
	ON media_embedding(space_id)
	WHERE profile = '' AND status = 'ready';

-- Coalesce each key to its latest change. MVCC keeps the row version visible to
-- older snapshots, and no global counter is shared by embedding writers.
CREATE TABLE IF NOT EXISTS embedding_change (
	media_id text NOT NULL,
	space_id text,
	xid xid8 NOT NULL DEFAULT pg_current_xact_id(),
	UNIQUE NULLS NOT DISTINCT (media_id, space_id)
);
CREATE INDEX IF NOT EXISTS embedding_change_xid ON embedding_change(xid);

CREATE OR REPLACE FUNCTION record_embedding_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF TG_OP = 'DELETE' THEN
		IF OLD.status = 'ready' THEN
			INSERT INTO embedding_change (media_id, space_id) VALUES (OLD.media_id, OLD.space_id)
			ON CONFLICT (media_id, space_id) DO UPDATE SET xid = EXCLUDED.xid;
		END IF;
	ELSIF NEW.status = 'ready' OR (TG_OP = 'UPDATE' AND OLD.status = 'ready') THEN
		INSERT INTO embedding_change (media_id, space_id) VALUES (NEW.media_id, NEW.space_id)
		ON CONFLICT (media_id, space_id) DO UPDATE SET xid = EXCLUDED.xid;
	END IF;
	RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER media_embedding_change
	AFTER INSERT OR DELETE OR UPDATE OF status, value, profile ON media_embedding
	FOR EACH ROW EXECUTE FUNCTION record_embedding_change();

CREATE OR REPLACE FUNCTION record_media_readiness_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF (OLD.status = 'ready') IS DISTINCT FROM (NEW.status = 'ready') THEN
		-- NULL marks all spaces, including an embedding published concurrently.
		INSERT INTO embedding_change (media_id, space_id) VALUES (NEW.id, NULL)
		ON CONFLICT (media_id, space_id) DO UPDATE SET xid = EXCLUDED.xid;
	END IF;
	RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER media_readiness_change
	AFTER UPDATE OF status ON media
	FOR EACH ROW EXECUTE FUNCTION record_media_readiness_change();

CREATE TABLE IF NOT EXISTS hidden_tag_filter (
	id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
	value text NOT NULL UNIQUE CHECK (length(value) <= 1024),
	created_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS app_settings (
	singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
	active_hidden_filter_id bigint NOT NULL REFERENCES hidden_tag_filter(id)
);

CREATE TABLE IF NOT EXISTS tag_statistics (
	tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE,
	space_id text NOT NULL REFERENCES embedding_space(id),
	positive_sum vector,
	positive_count bigint NOT NULL DEFAULT 0 CHECK (positive_count >= 0),
	negative_sum vector,
	negative_count bigint NOT NULL DEFAULT 0 CHECK (negative_count >= 0),
	profile text NOT NULL DEFAULT '',
	PRIMARY KEY (tag_id, space_id, profile)
);

CREATE TABLE IF NOT EXISTS tag_statistics_state (
	singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
	initialized boolean NOT NULL DEFAULT false,
	rebuilt_at timestamptz,
	classifier_rebuild_id bigint,
	classifier_rebuilt_at timestamptz,
	pool_refreshed_at timestamptz NOT NULL DEFAULT now(),
	pool_dirty boolean NOT NULL DEFAULT false
);
INSERT INTO tag_statistics_state (singleton) VALUES (true) ON CONFLICT DO NOTHING;

-- Monotonically incremented after tag statistics or trained classifier weights change.
CREATE TABLE IF NOT EXISTS tag_scorer_state (
	singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
	revision bigint NOT NULL DEFAULT 0
);
INSERT INTO tag_scorer_state (singleton) VALUES (true) ON CONFLICT DO NOTHING;

CREATE TABLE IF NOT EXISTS tag_classifier (
	tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE,
	space_id text NOT NULL REFERENCES embedding_space(id),
	profile text NOT NULL CHECK (profile <> ''),
	revision bigint NOT NULL DEFAULT 1,
	processed bigint NOT NULL DEFAULT 0,
	rebuild_target bigint NOT NULL DEFAULT 0,
	due_at timestamptz NOT NULL DEFAULT now(),
	last_error text,
	weights vector,
	bias double precision,
	model_version int,
	trained_at timestamptz,
	pool_refreshed_at timestamptz,
	positives int NOT NULL DEFAULT 0,
	rejections int NOT NULL DEFAULT 0,
	weak int NOT NULL DEFAULT 0,
	PRIMARY KEY (tag_id, space_id, profile)
);
CREATE INDEX IF NOT EXISTS tag_classifier_due ON tag_classifier(due_at) WHERE processed < revision;

CREATE TABLE IF NOT EXISTS dirty_tag_statistics (
	tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE,
	space_id text NOT NULL REFERENCES embedding_space(id),
	profile text NOT NULL,
	revision bigint NOT NULL DEFAULT 1,
	PRIMARY KEY (tag_id, space_id, profile)
);
