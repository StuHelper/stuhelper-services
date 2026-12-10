-- +goose Up
-- +goose StatementBegin
CREATE TABLE IF NOT EXISTS moderation.outbox_events (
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
    ON moderation.outbox_events (next_attempt_at, seq)
    WHERE status IN ('pending', 'delivering');
CREATE INDEX IF NOT EXISTS outbox_aggregate_order
    ON moderation.outbox_events (aggregate_id, seq)
    WHERE status IN ('pending', 'delivering', 'dead_letter');
CREATE INDEX IF NOT EXISTS outbox_events_dead_letter_idx
    ON moderation.outbox_events (seq)
    WHERE status = 'dead_letter';
CREATE INDEX IF NOT EXISTS moderation_outbox_pending
    ON moderation.outbox_events (aggregate_id, revision, (payload->>'id'))
    WHERE status = 'pending';
CREATE INDEX IF NOT EXISTS moderation_outbox_sent
    ON moderation.outbox_events (sent_at, seq)
    WHERE status = 'delivered' AND sent_at IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS moderation_outbox_events_envelope_id
    ON moderation.outbox_events ((payload->>'id'))
    WHERE payload ? 'id' AND coalesce(payload->>'id', '') <> '';

CREATE TABLE IF NOT EXISTS moderation.inbox_receipts (
    event_id uuid PRIMARY KEY,
    aggregate_key text NOT NULL,
    revision bigint NOT NULL CHECK (revision > 0),
    recorded_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE IF NOT EXISTS moderation.inbox_revisions (
    aggregate_key text PRIMARY KEY,
    revision bigint NOT NULL CHECK (revision > 0)
);

CREATE OR REPLACE FUNCTION moderation.prune_delivered_outbox(p_before timestamptz, p_limit integer) RETURNS bigint
LANGUAGE sql SECURITY DEFINER SET search_path = pg_catalog AS $$
    WITH due AS (
        SELECT seq FROM moderation.outbox_events
        WHERE status = 'delivered' AND sent_at IS NOT NULL AND sent_at <= p_before
        ORDER BY sent_at, seq
        LIMIT least(greatest(p_limit, 0), 1000) FOR UPDATE SKIP LOCKED
    ), removed AS (
        DELETE FROM moderation.outbox_events o USING due WHERE o.seq = due.seq RETURNING 1
    )
    SELECT count(*)::bigint FROM removed
$$;

-- Migrate legacy moderation.outbox rows into moderation.outbox_events when upgrading from pre-goose schemas.
DO $$
DECLARE
    has_sent_at boolean;
BEGIN
    IF to_regclass('moderation.outbox') IS NOT NULL THEN
        SELECT EXISTS (
            SELECT 1 FROM pg_attribute
            WHERE attrelid = 'moderation.outbox'::regclass AND attname = 'sent_at' AND NOT attisdropped
        ) INTO has_sent_at;
        IF has_sent_at THEN
            INSERT INTO moderation.outbox_events (
                topic, aggregate_id, revision, payload, status, sent_at, created_at
            )
            SELECT
                coalesce(nullif(o.data->>'type', ''), 'moderation.event.v1'),
                coalesce(nullif(o.data->>'subject', ''), o.id),
                greatest(coalesce((o.data->'data'->>'revision')::bigint, 1), 1),
                CASE WHEN o.data ? 'id' THEN o.data ELSE jsonb_set(o.data, '{id}', to_jsonb(o.id)) END,
                CASE WHEN o.delivered OR o.sent_at IS NOT NULL THEN 'delivered' ELSE 'pending' END,
                CASE WHEN o.delivered OR o.sent_at IS NOT NULL THEN coalesce(o.sent_at, now()) ELSE NULL END,
                coalesce(nullif(o.data->>'time', '')::timestamptz, now())
            FROM moderation.outbox o
            ORDER BY coalesce(nullif(o.data->>'subject', ''), o.id), greatest(coalesce((o.data->'data'->>'revision')::bigint, 1), 1), coalesce(nullif(o.data->>'time', '')::timestamptz, now()), o.id;
        ELSE
            INSERT INTO moderation.outbox_events (
                topic, aggregate_id, revision, payload, status, sent_at, created_at
            )
            SELECT
                coalesce(nullif(o.data->>'type', ''), 'moderation.event.v1'),
                coalesce(nullif(o.data->>'subject', ''), o.id),
                greatest(coalesce((o.data->'data'->>'revision')::bigint, 1), 1),
                CASE WHEN o.data ? 'id' THEN o.data ELSE jsonb_set(o.data, '{id}', to_jsonb(o.id)) END,
                CASE WHEN o.delivered THEN 'delivered' ELSE 'pending' END,
                CASE WHEN o.delivered THEN now() ELSE NULL END,
                coalesce(nullif(o.data->>'time', '')::timestamptz, now())
            FROM moderation.outbox o
            ORDER BY coalesce(nullif(o.data->>'subject', ''), o.id), greatest(coalesce((o.data->'data'->>'revision')::bigint, 1), 1), coalesce(nullif(o.data->>'time', '')::timestamptz, now()), o.id;
        END IF;
        DROP TABLE moderation.outbox;
    END IF;
END $$;

REVOKE ALL ON TABLE moderation.outbox_events, moderation.inbox_receipts, moderation.inbox_revisions FROM PUBLIC;
REVOKE ALL ON FUNCTION moderation.prune_delivered_outbox(timestamptz, integer) FROM PUBLIC;
-- +goose StatementEnd
