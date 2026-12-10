-- +goose Up
-- +goose StatementBegin
CREATE TABLE IF NOT EXISTS favorites.outbox_events (
    seq bigint GENERATED ALWAYS AS IDENTITY UNIQUE NOT NULL,
    id uuid PRIMARY KEY DEFAULT pg_catalog.uuidv7(),
    topic text NOT NULL,
    aggregate_id text NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    payload jsonb NOT NULL,
    status text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivering', 'delivered', 'dead_letter')),
    attempts integer NOT NULL DEFAULT 0,
    first_failed_at timestamptz,
    next_attempt_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    lease_owner text,
    lease_until timestamptz,
    sent_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE INDEX IF NOT EXISTS outbox_ready
    ON favorites.outbox_events (next_attempt_at, seq)
    WHERE status IN ('pending', 'delivering');
CREATE INDEX IF NOT EXISTS outbox_aggregate_order
    ON favorites.outbox_events (aggregate_id, seq)
    WHERE status IN ('pending', 'delivering', 'dead_letter');
CREATE INDEX IF NOT EXISTS outbox_events_dead_letter_idx
    ON favorites.outbox_events (seq)
    WHERE status = 'dead_letter';
CREATE INDEX IF NOT EXISTS outbox_events_delivered_expiry_idx
    ON favorites.outbox_events (sent_at, seq)
    WHERE status = 'delivered' AND sent_at IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS favorites_outbox_events_envelope_id
    ON favorites.outbox_events ((payload->>'id'))
    WHERE payload ? 'id' AND coalesce(payload->>'id', '') <> '';

CREATE TABLE IF NOT EXISTS favorites.inbox_receipts (
    event_id uuid PRIMARY KEY,
    aggregate_key text NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE IF NOT EXISTS favorites.inbox_revisions (
    aggregate_key text PRIMARY KEY,
    revision bigint NOT NULL CHECK (revision > 0)
);

CREATE OR REPLACE FUNCTION favorites.prune_delivered_outbox(p_before timestamptz, p_limit integer) RETURNS bigint
LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog AS $$
    WITH due AS (
        SELECT seq FROM favorites.outbox_events
        WHERE status = 'delivered' AND sent_at IS NOT NULL AND sent_at <= p_before
        ORDER BY sent_at, seq
        LIMIT least(greatest(p_limit, 0), 1000) FOR UPDATE SKIP LOCKED
    ), removed AS (
        DELETE FROM favorites.outbox_events o USING due WHERE o.seq = due.seq RETURNING 1
    )
    SELECT count(*)::bigint FROM removed
$$;

CREATE OR REPLACE FUNCTION favorites.track_activity_calendar() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
DECLARE
    is_shanghai boolean;
    event_type text := NEW.payload->>'type';
    occurred_at timestamptz;
    event_utc_day date;
    event_beijing_day date;
    bucket record;
    previous_count bigint := 0;
BEGIN
    IF coalesce(current_setting('favorites.skip_activity_calendar_track', true), '') = 'on' OR coalesce(event_type, '') NOT IN ('discovery.activity.v1', 'discovery.activity.v2') THEN
        RETURN NULL;
    END IF;
    SELECT shanghai_day INTO STRICT is_shanghai FROM favorites.activity_retention WHERE singleton;
    -- PostgreSQL stores microseconds. Truncate sub-microsecond digits so an
    -- old writer's final nanosecond before midnight stays on that date.
    occurred_at := regexp_replace(NEW.payload->>'time', '([.][0-9]{6})[0-9]+', '\1')::timestamptz;
    event_utc_day := (occurred_at AT TIME ZONE 'UTC')::date;
    event_beijing_day := (occurred_at AT TIME ZONE 'Asia/Shanghai')::date;
    SELECT kind, target_id, day, first_count, revision INTO STRICT bucket
    FROM favorites.activity_buckets WHERE id = NEW.payload->>'subject';
    IF event_type <> (CASE WHEN is_shanghai THEN 'discovery.activity.v2' ELSE 'discovery.activity.v1' END)
        OR bucket.day IS DISTINCT FROM (CASE WHEN is_shanghai THEN event_beijing_day ELSE event_utc_day END)
        OR bucket.revision IS DISTINCT FROM (NEW.payload->'data'->>'revision')::bigint THEN
        RAISE EXCEPTION 'favorites activity event does not match accounting calendar or revision';
    END IF;
    IF event_beijing_day = event_utc_day THEN
        RETURN NULL;
    END IF;
    IF bucket.revision > 1 THEN
        SELECT signed_count INTO STRICT previous_count
        FROM favorites.activity_history WHERE id = NEW.payload->>'subject' AND revision = bucket.revision - 1;
        IF previous_count IS NULL THEN
            RAISE EXCEPTION 'favorites activity predecessor has no signed count';
        END IF;
    END IF;
    INSERT INTO favorites.activity_calendar_shifts AS shifts(kind, target_id, utc_day, amount)
    VALUES (bucket.kind, bucket.target_id, event_utc_day, bucket.first_count - previous_count)
    ON CONFLICT (kind, target_id, utc_day) DO UPDATE SET amount = shifts.amount + EXCLUDED.amount;
    RETURN NULL;
END $$;
REVOKE ALL ON FUNCTION favorites.track_activity_calendar() FROM PUBLIC;

CREATE OR REPLACE TRIGGER track_activity_calendar AFTER INSERT ON favorites.outbox_events
    FOR EACH ROW EXECUTE FUNCTION favorites.track_activity_calendar();

-- Migrate legacy favorites.outbox table into favorites.outbox_events when upgrading from pre-goose schemas.
DO $$
DECLARE
    has_created_at boolean;
BEGIN
    IF to_regclass('favorites.outbox') IS NOT NULL THEN
        PERFORM set_config('favorites.skip_activity_calendar_track', 'on', true);
        SELECT EXISTS (
            SELECT 1 FROM pg_attribute
            WHERE attrelid = 'favorites.outbox'::regclass AND attname = 'created_at' AND NOT attisdropped
        ) INTO has_created_at;
        IF has_created_at THEN
            INSERT INTO favorites.outbox_events (
                topic, aggregate_id, revision, payload, status, sent_at, created_at
            )
            SELECT
                coalesce(nullif(o.data->>'type', ''), 'discovery.activity.v2'),
                coalesce(nullif(o.data->>'subject', ''), o.id),
                greatest(coalesce((o.data->'data'->>'revision')::bigint, 1), 1),
                CASE WHEN o.data ? 'id' THEN o.data ELSE jsonb_set(o.data, '{id}', to_jsonb(o.id)) END,
                CASE WHEN o.sent_at IS NOT NULL THEN 'delivered' ELSE 'pending' END,
                o.sent_at,
                coalesce(o.created_at, nullif(o.data->>'time', '')::timestamptz, now())
            FROM favorites.outbox o
            ORDER BY o.seq;
        ELSE
            INSERT INTO favorites.outbox_events (
                topic, aggregate_id, revision, payload, status, sent_at, created_at
            )
            SELECT
                coalesce(nullif(o.data->>'type', ''), 'discovery.activity.v2'),
                coalesce(nullif(o.data->>'subject', ''), o.id),
                greatest(coalesce((o.data->'data'->>'revision')::bigint, 1), 1),
                CASE WHEN o.data ? 'id' THEN o.data ELSE jsonb_set(o.data, '{id}', to_jsonb(o.id)) END,
                CASE WHEN o.sent_at IS NOT NULL THEN 'delivered' ELSE 'pending' END,
                o.sent_at,
                coalesce(nullif(o.data->>'time', '')::timestamptz, now())
            FROM favorites.outbox o
            ORDER BY o.seq;
        END IF;
        PERFORM set_config('favorites.skip_activity_calendar_track', 'off', true);
        DROP TABLE favorites.outbox;
    END IF;
END $$;

-- Deduplicate once, after the activity tables and outbox_events exist.
DO $$
DECLARE
    removed_target record;
    migration_time timestamptz := transaction_timestamp();
    is_shanghai boolean := (SELECT shanghai_day FROM favorites.activity_retention WHERE singleton);
    bucket_day date := (migration_time AT TIME ZONE CASE WHEN is_shanghai THEN 'Asia/Shanghai' ELSE 'UTC' END)::date;
    event_type text := CASE WHEN is_shanghai THEN 'discovery.activity.v2' ELSE 'discovery.activity.v1' END;
    bucket_id text;
    net_count bigint;
    bucket_revision bigint;
    bucket_visible boolean;
    snapshot jsonb;
    event_id text;
BEGIN
    IF to_regclass('favorites.favorites_items_canonical') IS NOT NULL THEN RETURN; END IF;
    FOR removed_target IN
        WITH ranked AS (
            SELECT owner_key, id, row_number() OVER (
                PARTITION BY owner_key, kind, canonical_target_id ORDER BY created_at, id COLLATE "C"
            ) AS position FROM favorites.items
        ), removed AS (
            DELETE FROM favorites.items i USING ranked r
            WHERE r.position > 1 AND i.owner_key = r.owner_key AND i.id = r.id
            RETURNING i.kind, i.canonical_target_id
        )
        SELECT kind, canonical_target_id, count(*) AS amount FROM removed
        WHERE kind IN ('course', 'teacher') GROUP BY kind, canonical_target_id
        ORDER BY kind, canonical_target_id
    LOOP
        bucket_id := removed_target.kind || '/' ||
            translate(encode(convert_to(removed_target.canonical_target_id, 'UTF8'), 'base64'), E'+/=\n', '-_') ||
            '/' || to_char(bucket_day, 'YYYY-MM-DD');
        INSERT INTO favorites.activity_buckets(id, kind, target_id, day, first_count, revision, visible)
        VALUES (bucket_id, removed_target.kind, removed_target.canonical_target_id, bucket_day, -removed_target.amount, 1, false)
        ON CONFLICT (id) DO UPDATE SET
            first_count = favorites.activity_buckets.first_count + EXCLUDED.first_count,
            revision = favorites.activity_buckets.revision + 1
        RETURNING greatest(first_count, 0), revision, (first_count > 0)
        INTO net_count, bucket_revision, bucket_visible;

        snapshot := jsonb_build_object(
            'source', 'favorites', 'id', bucket_id, 'day', to_char(bucket_day, 'YYYY-MM-DD'),
            'target', jsonb_build_object('source', 'catalog', 'kind', removed_target.kind, 'id', removed_target.canonical_target_id),
            'revision', bucket_revision, 'visible', bucket_visible, 'metrics', jsonb_build_object('favorites', net_count)
        );
        UPDATE favorites.activity_buckets SET visible = bucket_visible, data = snapshot WHERE id = bucket_id;
        INSERT INTO favorites.activity_history(id, revision, day, data) VALUES (bucket_id, bucket_revision, bucket_day, snapshot);
        event_id := 'activity:' || encode(sha256(convert_to(bucket_id, 'UTF8')), 'hex') || ':' || bucket_revision;
        IF NOT (SELECT calendar_initialized FROM favorites.activity_retention WHERE singleton) THEN
            PERFORM set_config('favorites.skip_activity_calendar_track', 'on', true);
        END IF;
        INSERT INTO favorites.outbox_events(topic, aggregate_id, revision, payload, created_at)
        VALUES (
            event_type,
            bucket_id,
            bucket_revision,
            jsonb_build_object(
                'specversion', '1.0', 'id', event_id, 'source', 'favorites', 'type', event_type,
                'subject', bucket_id, 'time', migration_time, 'data', snapshot
            ),
            migration_time
        );
        PERFORM set_config('favorites.skip_activity_calendar_track', 'off', true);
        PERFORM pg_notify('favorites_outbox', '');
    END LOOP;
END $$;

CREATE UNIQUE INDEX IF NOT EXISTS favorites_items_canonical ON favorites.items(owner_key, kind, canonical_target_id) WHERE canonical_target_id <> '';

REVOKE ALL ON TABLE favorites.outbox_events, favorites.inbox_receipts, favorites.inbox_revisions FROM PUBLIC;
REVOKE ALL ON FUNCTION favorites.prune_delivered_outbox(timestamptz, integer) FROM PUBLIC;
-- +goose StatementEnd
