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
	value halfvec,
	profile text NOT NULL DEFAULT '',
	PRIMARY KEY (media_id, space_id)
);
CREATE INDEX IF NOT EXISTS media_embedding_sample
	ON media_embedding(space_id, profile, media_id)
	WHERE status = 'ready' AND value IS NOT NULL;

CREATE TABLE IF NOT EXISTS embedding_profile (
	space_id text NOT NULL REFERENCES embedding_space(id),
	profile text NOT NULL CHECK (profile <> ''),
	dimensions integer NOT NULL CHECK (dimensions > 0),
	PRIMARY KEY (space_id, profile)
);

CREATE OR REPLACE FUNCTION enforce_embedding_profile_dimensions() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE expected integer;
BEGIN
	IF NEW.profile = '' OR NEW.value IS NULL THEN
		RETURN NEW;
	END IF;
	INSERT INTO embedding_profile (space_id, profile, dimensions)
	VALUES (NEW.space_id, NEW.profile, vector_dims(NEW.value))
	ON CONFLICT (space_id, profile) DO NOTHING;
	SELECT dimensions INTO expected FROM embedding_profile
	WHERE space_id = NEW.space_id AND profile = NEW.profile;
	IF expected <> vector_dims(NEW.value) THEN
		RAISE EXCEPTION 'embedding profile % requires % dimensions, got %', NEW.profile, expected, vector_dims(NEW.value)
			USING ERRCODE = 'check_violation';
	END IF;
	RETURN NEW;
END $$;
CREATE OR REPLACE TRIGGER media_embedding_profile_dimensions
	BEFORE INSERT OR UPDATE OF status, value, profile ON media_embedding
	FOR EACH ROW EXECUTE FUNCTION enforce_embedding_profile_dimensions();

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
	pool_refreshed_at timestamptz NOT NULL DEFAULT now()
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

-- Coalesce ready-vector changes even for media whose only tag is tagme.
CREATE TABLE IF NOT EXISTS classifier_pool_dirty (
	singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton)
);

CREATE TABLE IF NOT EXISTS dirty_tag_statistics (
	tag_id bigint NOT NULL REFERENCES tag(id) ON DELETE CASCADE,
	space_id text NOT NULL REFERENCES embedding_space(id),
	profile text NOT NULL,
	revision bigint NOT NULL DEFAULT 1,
	PRIMARY KEY (tag_id, space_id, profile)
);

CREATE OR REPLACE FUNCTION mark_classifier_pool_dirty() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
	IF TG_OP <> 'INSERT' AND OLD.space_id = 'vision' AND OLD.status = 'ready' AND OLD.profile <> '' THEN
		INSERT INTO classifier_pool_dirty DEFAULT VALUES ON CONFLICT DO NOTHING;
	ELSIF TG_OP <> 'DELETE' AND NEW.space_id = 'vision' AND NEW.status = 'ready' AND NEW.profile <> '' THEN
		INSERT INTO classifier_pool_dirty DEFAULT VALUES ON CONFLICT DO NOTHING;
	END IF;
	RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER classifier_pool_changed
	AFTER INSERT OR DELETE OR UPDATE OF status, value, profile ON media_embedding
	FOR EACH ROW EXECUTE FUNCTION mark_classifier_pool_dirty();
