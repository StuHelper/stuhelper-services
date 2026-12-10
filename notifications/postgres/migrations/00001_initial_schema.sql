-- +goose Up
CREATE SCHEMA IF NOT EXISTS notifications;

CREATE TABLE IF NOT EXISTS notifications.closed_owners (
    owner text PRIMARY KEY,
    closure_id text NOT NULL,
    closed_at timestamptz NOT NULL DEFAULT now(),
    closure_completed_at timestamptz
);

-- +goose StatementBegin
DO $$
BEGIN
    ALTER TABLE notifications.closed_owners ADD COLUMN IF NOT EXISTS closure_completed_at timestamptz;
END $$;
-- +goose StatementEnd

CREATE INDEX IF NOT EXISTS closed_owners_expiry ON notifications.closed_owners
    ((((closure_completed_at AT TIME ZONE 'UTC') + interval '12 months') AT TIME ZONE 'UTC'), owner)
    WHERE closure_completed_at IS NOT NULL;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION notifications.mark_closure_completed(p_owner text, p_id text, p_at timestamptz)
RETURNS boolean LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog AS $$
    WITH marked AS (
        UPDATE notifications.closed_owners SET closure_completed_at = p_at
        WHERE owner = p_owner AND closure_id = p_id AND p_at >= closed_at
          AND (closure_completed_at IS NULL OR closure_completed_at = p_at)
        RETURNING 1
    ) SELECT EXISTS(SELECT 1 FROM marked);
$$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION notifications.prune_closure_markers(p_limit integer)
RETURNS bigint LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog AS $$
    WITH due AS (
        SELECT owner FROM notifications.closed_owners
        WHERE closure_completed_at IS NOT NULL
          AND ((closure_completed_at AT TIME ZONE 'UTC') + interval '12 months') AT TIME ZONE 'UTC' <= statement_timestamp()
        ORDER BY (((closure_completed_at AT TIME ZONE 'UTC') + interval '12 months') AT TIME ZONE 'UTC'), owner
        LIMIT least(greatest(p_limit, 0), 1000) FOR UPDATE SKIP LOCKED
    ), deleted AS (
        DELETE FROM notifications.closed_owners USING due WHERE closed_owners.owner = due.owner RETURNING 1
    ) SELECT count(*) FROM deleted;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION notifications.mark_closure_completed(text, text, timestamptz), notifications.prune_closure_markers(integer) FROM PUBLIC;

CREATE TABLE IF NOT EXISTS notifications.preferences (
    owner text PRIMARY KEY,
    reply_enabled boolean NOT NULL DEFAULT true,
    like_enabled boolean NOT NULL DEFAULT true
);

-- +goose StatementBegin
DO $$
BEGIN
    ALTER TABLE notifications.preferences ADD COLUMN IF NOT EXISTS reply_enabled boolean;
    ALTER TABLE notifications.preferences ADD COLUMN IF NOT EXISTS like_enabled boolean;
    IF EXISTS (
        SELECT 1 FROM pg_attribute
        WHERE attrelid = 'notifications.preferences'::regclass AND attname = 'interaction_enabled' AND NOT attisdropped
    ) THEN
        UPDATE notifications.preferences
        SET reply_enabled = interaction_enabled AND COALESCE(reply_enabled, true),
            like_enabled = interaction_enabled AND COALESCE(like_enabled, true)
        WHERE NOT interaction_enabled OR reply_enabled IS NULL OR like_enabled IS NULL;
        ALTER TABLE notifications.preferences DROP COLUMN interaction_enabled;
    END IF;
    ALTER TABLE notifications.preferences ALTER COLUMN reply_enabled SET DEFAULT true, ALTER COLUMN reply_enabled SET NOT NULL;
    ALTER TABLE notifications.preferences ALTER COLUMN like_enabled SET DEFAULT true, ALTER COLUMN like_enabled SET NOT NULL;
END $$;
-- +goose StatementEnd

CREATE TABLE IF NOT EXISTS notifications.items (
    id uuid PRIMARY KEY,
    owner text NOT NULL,
    box text NOT NULL DEFAULT 'system' CHECK (box IN ('interaction', 'review', 'verification', 'system')),
    type text NOT NULL CHECK (type IN ('interaction', 'business', 'security', 'account')),
    source_module text NOT NULL,
    target_kind text NOT NULL,
    target_id text NOT NULL,
    title_key text NOT NULL,
    title_params jsonb NOT NULL,
    created_at timestamptz NOT NULL,
    updated_at timestamptz NOT NULL,
    read_at timestamptz,
    count bigint NOT NULL DEFAULT 1 CHECK (count > 0)
);

UPDATE notifications.items SET target_kind = 'resource_request' WHERE target_kind = 'resource_removal_request';

-- +goose StatementBegin
DO $$
BEGIN
    ALTER TABLE notifications.items ADD COLUMN IF NOT EXISTS box text;
    UPDATE notifications.items SET box = CASE
        WHEN title_key LIKE 'notifications.interaction.%' THEN 'interaction'
        WHEN title_key LIKE 'notifications.content.%' OR title_key LIKE 'notifications.resource_removal.%' OR title_key LIKE 'notifications.report.%' OR title_key LIKE 'notifications.appeal.%' THEN 'review'
        WHEN split_part(substring(title_key FROM 15), '.', 1) LIKE '%\_verification' ESCAPE '\' OR split_part(substring(title_key FROM 15), '.', 1) LIKE 'verification\_%' ESCAPE '\' THEN 'verification'
        ELSE 'system'
    END WHERE box IS NULL;
    ALTER TABLE notifications.items ALTER COLUMN box SET DEFAULT 'system', ALTER COLUMN box SET NOT NULL;
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint c
        JOIN pg_class t ON c.conrelid = t.oid
        JOIN pg_namespace n ON t.relnamespace = n.oid
        WHERE n.nspname = 'notifications' AND t.relname = 'items' AND c.conname = 'items_box_check'
    ) AND NOT EXISTS (
        SELECT 1 FROM pg_constraint c
        JOIN pg_class t ON c.conrelid = t.oid
        JOIN pg_namespace n ON t.relnamespace = n.oid
        WHERE n.nspname = 'notifications' AND t.relname = 'items' AND pg_get_constraintdef(c.oid) LIKE '%box%'
    ) THEN
        ALTER TABLE notifications.items ADD CONSTRAINT items_box_check CHECK (box IN ('interaction', 'review', 'verification', 'system'));
    END IF;
    ALTER TABLE notifications.items ADD COLUMN IF NOT EXISTS updated_at timestamptz;
    UPDATE notifications.items SET updated_at = created_at WHERE updated_at IS NULL;
END $$;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION notifications.set_initial_updated_at() RETURNS trigger
LANGUAGE plpgsql SET search_path=pg_catalog AS $$
BEGIN
    NEW.updated_at := NEW.created_at;
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE OR REPLACE TRIGGER set_initial_updated_at BEFORE INSERT ON notifications.items
FOR EACH ROW WHEN (NEW.updated_at IS NULL) EXECUTE FUNCTION notifications.set_initial_updated_at();

-- +goose StatementBegin
DO $$
BEGIN
    ALTER TABLE notifications.items ALTER COLUMN updated_at SET NOT NULL;
    IF NOT EXISTS (
        SELECT 1 FROM pg_constraint c
        JOIN pg_class t ON c.conrelid = t.oid
        JOIN pg_namespace n ON t.relnamespace = n.oid
        WHERE n.nspname = 'notifications' AND t.relname = 'items' AND pg_get_constraintdef(c.oid) LIKE '%updated_at%'
    ) THEN
        ALTER TABLE notifications.items ADD CONSTRAINT items_updated_at_check CHECK (updated_at >= created_at);
    END IF;
    IF NOT EXISTS (SELECT 1 FROM pg_constraint
        WHERE conrelid = 'notifications.items'::regclass AND conname = 'items_read_time_check') THEN
        UPDATE notifications.items SET read_at = created_at WHERE read_at < created_at;
        ALTER TABLE notifications.items ADD CONSTRAINT items_read_time_check CHECK (read_at >= created_at);
    END IF;
END $$;
-- +goose StatementEnd

CREATE INDEX IF NOT EXISTS items_owner_updated_cursor ON notifications.items(owner, updated_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS items_owner_cursor ON notifications.items(owner, created_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS items_owner_box_updated_cursor ON notifications.items(owner, box, updated_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS items_owner_type_updated_cursor ON notifications.items(owner, type, updated_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS items_owner_unread_updated_cursor ON notifications.items(owner, updated_at DESC, id DESC) WHERE read_at IS NULL;
CREATE INDEX IF NOT EXISTS items_owner_box_unread_updated_cursor ON notifications.items(owner, box, updated_at DESC, id DESC) WHERE read_at IS NULL;
CREATE INDEX IF NOT EXISTS items_owner_type_unread_updated_cursor ON notifications.items(owner, type, updated_at DESC, id DESC) WHERE read_at IS NULL;
CREATE INDEX IF NOT EXISTS items_unread ON notifications.items(owner) WHERE read_at IS NULL;
CREATE INDEX IF NOT EXISTS items_unread_grouped ON notifications.items(owner, box, type) WHERE read_at IS NULL;
CREATE INDEX IF NOT EXISTS items_expiry ON notifications.items(created_at, id);
CREATE INDEX IF NOT EXISTS items_read_expiry ON notifications.items(read_at, id) WHERE read_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS items_unread_expiry ON notifications.items(created_at, id) WHERE read_at IS NULL;
CREATE INDEX IF NOT EXISTS items_aggregation ON notifications.items(owner, source_module, target_kind, target_id, title_key, created_at DESC) WHERE type = 'interaction' AND read_at IS NULL;

-- +goose StatementBegin
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM information_schema.columns WHERE table_schema = 'notifications' AND table_name = 'inbox' AND column_name = 'item_id') THEN
        IF EXISTS (SELECT 1 FROM notifications.inbox) THEN
            RAISE EXCEPTION 'notifications inbox migration requires recipient reconstruction from source events';
        END IF;
        ALTER TABLE notifications.inbox DROP COLUMN item_id, DROP COLUMN suppressed, DROP COLUMN ignored;
        ALTER TABLE notifications.inbox ADD COLUMN result jsonb NOT NULL
            CHECK (jsonb_typeof(result->'recipients') = 'array' AND jsonb_array_length(result->'recipients') BETWEEN 1 AND 20);
    END IF;
END $$;
-- +goose StatementEnd

CREATE TABLE IF NOT EXISTS notifications.inbox (
    source text NOT NULL,
    event_id text NOT NULL,
    subject text NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    fingerprint text NOT NULL,
    result jsonb,
    consumed_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY(source, event_id)
);

-- +goose StatementBegin
DO $$
BEGIN
    ALTER TABLE notifications.inbox ADD COLUMN IF NOT EXISTS consumed_at timestamptz NOT NULL DEFAULT now();
    ALTER TABLE notifications.inbox ALTER COLUMN result DROP NOT NULL;
    ALTER TABLE notifications.inbox DROP CONSTRAINT IF EXISTS inbox_result_check;
    ALTER TABLE notifications.inbox ADD CONSTRAINT inbox_result_check
        CHECK (result IS NULL OR (jsonb_typeof(result) = 'object' AND (result ? 'recipients') AND jsonb_typeof(result->'recipients') = 'array' AND jsonb_array_length(result->'recipients') BETWEEN 1 AND 20));
END $$;
-- +goose StatementEnd
CREATE INDEX IF NOT EXISTS inbox_expiry ON notifications.inbox(consumed_at, source, event_id) WHERE result IS NOT NULL;

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION notifications.prune_inbox_details(p_limit integer)
RETURNS bigint LANGUAGE sql SECURITY DEFINER SET search_path=pg_catalog AS $$
    WITH due AS (
        SELECT source, event_id FROM notifications.inbox
        WHERE result IS NOT NULL AND consumed_at < statement_timestamp() - interval '2160 hours'
        ORDER BY consumed_at, source, event_id LIMIT least(greatest(p_limit, 0), 1000) FOR UPDATE SKIP LOCKED
    ), pruned AS (
        UPDATE notifications.inbox i SET result = NULL FROM due
        WHERE i.source = due.source AND i.event_id = due.event_id RETURNING 1
    ) SELECT count(*) FROM pruned;
$$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION notifications.prune_inbox_details(integer) FROM PUBLIC;

CREATE TABLE IF NOT EXISTS notifications.revisions (
    source text NOT NULL,
    subject text NOT NULL,
    revision bigint NOT NULL CHECK (revision >= 0),
    interaction_title_key text NOT NULL DEFAULT '',
    PRIMARY KEY(source, subject)
);

-- +goose StatementBegin
DO $$
BEGIN
    ALTER TABLE notifications.revisions ADD COLUMN IF NOT EXISTS interaction_title_key text NOT NULL DEFAULT '';
    IF to_regclass('notifications.like_subjects') IS NULL THEN
        IF EXISTS(SELECT 1 FROM notifications.inbox WHERE result IS NULL) THEN
            RAISE EXCEPTION 'legacy delivery details expired; reconstruct interaction deduplication from source records before upgrading';
        END IF;
        CREATE TEMP TABLE legacy_interaction_delivery ON COMMIT DROP AS
            SELECT i.source, i.subject, r->>'recipient' AS owner, item.title_key
            FROM notifications.inbox i
            CROSS JOIN LATERAL jsonb_array_elements(i.result->'recipients') r
            LEFT JOIN notifications.items item ON item.id = nullif(r->>'id', '')::uuid
                AND item.owner = r->>'recipient' AND item.source_module = i.source
            WHERE coalesce(r->>'id', '') <> '' AND NOT EXISTS
                (SELECT 1 FROM notifications.closed_owners c WHERE c.owner = r->>'recipient');
        IF EXISTS(SELECT 1 FROM legacy_interaction_delivery WHERE title_key IS NULL)
           OR EXISTS(SELECT 1 FROM legacy_interaction_delivery
             WHERE title_key IN ('notifications.interaction.like', 'notifications.interaction.reply')
             GROUP BY source, subject HAVING count(DISTINCT title_key) > 1) THEN
            RAISE EXCEPTION 'legacy delivery has missing or conflicting interaction evidence; source reconstruction required';
        END IF;
        CREATE TABLE notifications.like_subjects (
            owner text NOT NULL, source text NOT NULL, subject text NOT NULL, PRIMARY KEY(owner, source, subject)
        );
        INSERT INTO notifications.like_subjects(owner, source, subject)
            SELECT DISTINCT owner, source, subject FROM legacy_interaction_delivery WHERE title_key = 'notifications.interaction.like';
        UPDATE notifications.revisions rev SET interaction_title_key = known.title_key
            FROM (SELECT DISTINCT source, subject, title_key FROM legacy_interaction_delivery
                  WHERE title_key IN ('notifications.interaction.like', 'notifications.interaction.reply')) known
            WHERE rev.source = known.source AND rev.subject = known.subject;
    END IF;
END $$;
-- +goose StatementEnd

CREATE TABLE IF NOT EXISTS notifications.like_subjects (
    owner text NOT NULL,
    source text NOT NULL,
    subject text NOT NULL,
    PRIMARY KEY(owner, source, subject)
);

-- +goose StatementBegin
CREATE OR REPLACE FUNCTION notifications.clear_closed_like_subjects() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path=pg_catalog AS $$
BEGIN
    DELETE FROM notifications.like_subjects WHERE owner = NEW.owner;
    RETURN NEW;
END $$;
-- +goose StatementEnd
REVOKE ALL ON FUNCTION notifications.clear_closed_like_subjects() FROM PUBLIC;
CREATE OR REPLACE TRIGGER clear_closed_like_subjects AFTER INSERT ON notifications.closed_owners
FOR EACH ROW EXECUTE FUNCTION notifications.clear_closed_like_subjects();

CREATE TABLE IF NOT EXISTS notifications.settings_revisions (
    revision bigint PRIMARY KEY CHECK (revision > 0),
    read_retention_seconds integer NOT NULL CHECK (read_retention_seconds BETWEEN 1 AND 15552000),
    unread_retention_seconds integer NOT NULL CHECK (unread_retention_seconds BETWEEN 1 AND 31536000),
    aggregation_seconds integer NOT NULL CHECK (aggregation_seconds BETWEEN 1 AND unread_retention_seconds),
    actor text NOT NULL,
    request_digest text NOT NULL,
    previous jsonb,
    occurred_at timestamptz NOT NULL DEFAULT statement_timestamp(),
    UNIQUE (actor, request_digest),
    CHECK ((revision = 1 AND actor = '' AND request_digest = '' AND previous IS NULL)
        OR (revision > 1 AND actor <> '' AND char_length(request_digest) = 64 AND previous IS NOT NULL))
);

REVOKE ALL ON SCHEMA notifications FROM PUBLIC;
REVOKE ALL ON ALL TABLES IN SCHEMA notifications FROM PUBLIC;
