-- +goose Up
-- +goose StatementBegin
CREATE SCHEMA IF NOT EXISTS favorites;

CREATE TABLE IF NOT EXISTS favorites.owners (
    owner_key text PRIMARY KEY,
    closure_id text,
    closure_completed_at timestamptz
);

CREATE TABLE IF NOT EXISTS favorites.folders (
    owner_key text NOT NULL REFERENCES favorites.owners(owner_key),
    id text NOT NULL,
    name text NOT NULL CHECK (char_length(name) <= 20),
    is_default boolean NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    position integer NOT NULL DEFAULT 0,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (owner_key, id)
);

CREATE TABLE IF NOT EXISTS favorites.items (
    owner_key text NOT NULL,
    id text NOT NULL,
    kind text NOT NULL CHECK (kind IN ('course', 'teacher', 'resource')),
    canonical_target_id text NOT NULL,
    title text NOT NULL CHECK (char_length(title) <= 500),
    folder_id text NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    created_at timestamptz NOT NULL,
    PRIMARY KEY (owner_key, id),
    FOREIGN KEY (owner_key, folder_id) REFERENCES favorites.folders(owner_key, id)
);

CREATE TABLE IF NOT EXISTS favorites.requests (
    owner_key text NOT NULL,
    key text NOT NULL,
    digest text NOT NULL,
    result jsonb NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (owner_key, key)
);

CREATE TABLE IF NOT EXISTS favorites.events (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    owner_key text NOT NULL,
    kind text NOT NULL,
    operation text NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);

DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'favorites.owners'::regclass AND attname = 'closure_completed_at' AND NOT attisdropped) THEN
        ALTER TABLE favorites.owners ADD COLUMN closure_completed_at timestamptz;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'favorites.folders'::regclass AND attname = 'position' AND NOT attisdropped) THEN
        ALTER TABLE favorites.folders ADD COLUMN position integer NOT NULL DEFAULT 0;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'favorites.folders'::regclass AND attname = 'created_at' AND NOT attisdropped) THEN
        ALTER TABLE favorites.folders ADD COLUMN created_at timestamptz NOT NULL DEFAULT now();
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'favorites.requests'::regclass AND attname = 'created_at' AND NOT attisdropped) THEN
        ALTER TABLE favorites.requests ADD COLUMN created_at timestamptz NOT NULL DEFAULT now();
    END IF;
    IF EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'favorites.items'::regclass AND attname = 'target_id' AND NOT attisdropped) THEN
        ALTER TABLE favorites.items ADD COLUMN IF NOT EXISTS canonical_target_id text;
        UPDATE favorites.items SET canonical_target_id = target_id WHERE canonical_target_id IS NULL OR canonical_target_id = '';
        UPDATE favorites.requests r SET result = jsonb_set(r.result, '{target_id}', to_jsonb(i.canonical_target_id))
        FROM favorites.items i
        WHERE i.target_id <> i.canonical_target_id AND r.owner_key = i.owner_key
          AND r.result->>'id' = i.id AND r.result->>'kind' = i.kind AND r.result->>'target_id' = i.target_id
          AND r.created_at > transaction_timestamp() - interval '24 hours';
        ALTER TABLE favorites.items DROP COLUMN target_id,
            ALTER COLUMN canonical_target_id SET NOT NULL,
            ALTER COLUMN canonical_target_id DROP DEFAULT;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conname = 'favorites_items_canonical_check' AND conrelid = 'favorites.items'::regclass) THEN
        ALTER TABLE favorites.items ADD CONSTRAINT favorites_items_canonical_check CHECK (canonical_target_id <> '' AND char_length(canonical_target_id) <= 200);
    END IF;
END $$;

CREATE UNIQUE INDEX IF NOT EXISTS favorites_folder_names ON favorites.folders(owner_key, name COLLATE "C");
CREATE UNIQUE INDEX IF NOT EXISTS favorites_one_default ON favorites.folders(owner_key) WHERE is_default;
CREATE INDEX IF NOT EXISTS favorites_folders_order ON favorites.folders(owner_key, is_default DESC, position ASC, created_at ASC, id COLLATE "C" ASC);
CREATE INDEX IF NOT EXISTS favorites_items_newest ON favorites.items(owner_key, created_at DESC, id);
CREATE INDEX IF NOT EXISTS favorites_items_name ON favorites.items(owner_key, title COLLATE "C", id);
CREATE INDEX IF NOT EXISTS favorites_items_folder ON favorites.items(owner_key, folder_id);
CREATE INDEX IF NOT EXISTS favorites_requests_expiry ON favorites.requests(created_at, owner_key, key);
CREATE INDEX IF NOT EXISTS favorites_events_expiry ON favorites.events(created_at, id);
CREATE INDEX IF NOT EXISTS favorites_closure_marker_expiry ON favorites.owners(closure_completed_at, owner_key) WHERE closure_completed_at IS NOT NULL;

CREATE TABLE IF NOT EXISTS favorites.activity_buckets (
    id text PRIMARY KEY,
    kind text NOT NULL CHECK (kind IN ('course', 'teacher')),
    target_id text NOT NULL,
    day date NOT NULL,
    first_count bigint NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    visible boolean NOT NULL,
    data jsonb NOT NULL DEFAULT '{}',
    UNIQUE (kind, target_id, day)
);

CREATE TABLE IF NOT EXISTS favorites.activity_history (
    id text NOT NULL,
    revision bigint NOT NULL,
    day date NOT NULL,
    data jsonb NOT NULL,
    recorded_xid xid8 NOT NULL DEFAULT pg_current_xact_id(),
    signed_count bigint,
    PRIMARY KEY (id, revision)
);

CREATE TABLE IF NOT EXISTS favorites.activity_retention (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    revision bigint NOT NULL DEFAULT 0,
    shanghai_day boolean NOT NULL DEFAULT false,
    calendar_initialized boolean NOT NULL DEFAULT false
);

INSERT INTO favorites.activity_retention(singleton) VALUES (true) ON CONFLICT DO NOTHING;

CREATE TABLE IF NOT EXISTS favorites.activity_calendar_shifts (
    kind text NOT NULL,
    target_id text NOT NULL,
    utc_day date NOT NULL,
    amount bigint NOT NULL,
    PRIMARY KEY (kind, target_id, utc_day)
);

ALTER TABLE favorites.activity_calendar_shifts ENABLE ROW LEVEL SECURITY;

DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'favorites.activity_buckets'::regclass AND attname = 'school_id' AND NOT attisdropped) THEN
        ALTER TABLE favorites.activity_buckets DROP COLUMN school_id;
    END IF;
    IF EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'favorites.activity_buckets'::regclass AND attname = 'second_count' AND NOT attisdropped) THEN
        ALTER TABLE favorites.activity_buckets DROP COLUMN second_count;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'favorites.activity_retention'::regclass AND attname = 'shanghai_day' AND NOT attisdropped) THEN
        ALTER TABLE favorites.activity_retention ADD COLUMN shanghai_day boolean NOT NULL DEFAULT false;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'favorites.activity_retention'::regclass AND attname = 'calendar_initialized' AND NOT attisdropped) THEN
        ALTER TABLE favorites.activity_retention ADD COLUMN calendar_initialized boolean NOT NULL DEFAULT false;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_attribute WHERE attrelid = 'favorites.activity_history'::regclass AND attname = 'signed_count' AND NOT attisdropped) THEN
        ALTER TABLE favorites.activity_history ADD COLUMN signed_count bigint;
    END IF;
END $$;

CREATE INDEX IF NOT EXISTS favorites_activity_target ON favorites.activity_buckets(kind, target_id, day);
CREATE INDEX IF NOT EXISTS favorites_activity_window ON favorites.activity_buckets(kind, day, target_id) INCLUDE (first_count) WHERE visible;
CREATE INDEX IF NOT EXISTS favorites_activity_history_page ON favorites.activity_history(id COLLATE "C", revision DESC);
CREATE INDEX IF NOT EXISTS favorites_activity_history_day ON favorites.activity_history(day, id, revision);

CREATE OR REPLACE FUNCTION favorites.invalidate_activity() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
BEGIN
    UPDATE favorites.activity_retention SET revision = revision + 1 WHERE singleton;
    RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION favorites.invalidate_activity() FROM PUBLIC;

CREATE OR REPLACE FUNCTION favorites.invalidate_changed_activity() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
BEGIN
    IF EXISTS (SELECT FROM changed) THEN
        UPDATE favorites.activity_retention SET revision = revision + 1 WHERE singleton;
    END IF;
    RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION favorites.invalidate_changed_activity() FROM PUBLIC;

DROP TRIGGER IF EXISTS invalidate_activity ON favorites.activity_history;
CREATE OR REPLACE TRIGGER invalidate_activity_update AFTER UPDATE ON favorites.activity_history
    REFERENCING OLD TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION favorites.invalidate_changed_activity();
CREATE OR REPLACE TRIGGER invalidate_activity_delete AFTER DELETE ON favorites.activity_history
    REFERENCING OLD TABLE AS changed FOR EACH STATEMENT EXECUTE FUNCTION favorites.invalidate_changed_activity();
CREATE OR REPLACE TRIGGER truncate_activity AFTER TRUNCATE ON favorites.activity_history
    FOR EACH STATEMENT EXECUTE FUNCTION favorites.invalidate_activity();

CREATE OR REPLACE FUNCTION favorites.capture_activity_signed_count() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog AS $$
BEGIN
    IF NEW.signed_count IS NULL THEN
        SELECT first_count INTO STRICT NEW.signed_count
        FROM favorites.activity_buckets WHERE id = NEW.id AND revision = NEW.revision;
    END IF;
    RETURN NEW;
END $$;
REVOKE ALL ON FUNCTION favorites.capture_activity_signed_count() FROM PUBLIC;
CREATE OR REPLACE TRIGGER capture_activity_signed_count BEFORE INSERT ON favorites.activity_history
    FOR EACH ROW EXECUTE FUNCTION favorites.capture_activity_signed_count();

CREATE OR REPLACE FUNCTION favorites.mark_closure_completed(p_owner text, p_id text, p_at timestamptz)
RETURNS void LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
BEGIN
    IF p_at IS NULL OR NOT isfinite(p_at) OR p_at > statement_timestamp() + interval '5 minutes' THEN
        RAISE EXCEPTION 'invalid closure completion' USING ERRCODE = '22023';
    END IF;
    UPDATE favorites.owners SET closure_completed_at = p_at WHERE owner_key = p_owner AND closure_id = p_id AND closure_completed_at IS NULL;
    IF EXISTS (SELECT 1 FROM favorites.owners WHERE owner_key = p_owner AND (closure_id IS DISTINCT FROM p_id OR closure_completed_at IS DISTINCT FROM p_at)) THEN
        RAISE EXCEPTION 'inconsistent closure completion' USING ERRCODE = '22023';
    END IF;
END;
$$;

CREATE OR REPLACE FUNCTION favorites.prune_closure_markers(p_limit integer) RETURNS bigint
LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog SET TimeZone = 'Asia/Shanghai' AS $$
    WITH due AS (
        SELECT owner_key FROM favorites.owners
        WHERE closure_completed_at + interval '12 months' <= statement_timestamp()
        ORDER BY closure_completed_at, owner_key
        LIMIT least(greatest(p_limit, 0), 1000) FOR UPDATE SKIP LOCKED
    ), removed AS (
        DELETE FROM favorites.owners t USING due WHERE t.owner_key = due.owner_key RETURNING 1
    )
    SELECT count(*) FROM removed
$$;

REVOKE ALL ON SCHEMA favorites FROM PUBLIC;
REVOKE ALL ON ALL TABLES IN SCHEMA favorites FROM PUBLIC;
REVOKE ALL ON FUNCTION favorites.mark_closure_completed(text, text, timestamptz), favorites.prune_closure_markers(integer) FROM PUBLIC;
-- +goose StatementEnd
