-- name: CheckReady :one
SELECT
    (
        has_schema_privilege(current_user, 'favorites', 'USAGE')
        AND EXISTS (SELECT 1 FROM favorites.activity_retention WHERE singleton AND shanghai_day)
        AND NOT EXISTS (
            SELECT 1
            FROM (VALUES
                ('favorites.owners', ARRAY['SELECT', 'INSERT', 'UPDATE']),
                ('favorites.folders', ARRAY['SELECT', 'INSERT', 'UPDATE', 'DELETE']),
                ('favorites.items', ARRAY['SELECT', 'INSERT', 'UPDATE', 'DELETE']),
                ('favorites.requests', ARRAY['SELECT', 'INSERT', 'DELETE']),
                ('favorites.events', ARRAY['SELECT', 'INSERT']),
                ('favorites.activity_buckets', ARRAY['SELECT', 'INSERT', 'UPDATE']),
                ('favorites.activity_history', ARRAY['SELECT', 'INSERT']),
                ('favorites.activity_retention', ARRAY['SELECT']),
                ('favorites.outbox_events', ARRAY['SELECT', 'INSERT', 'UPDATE'])
            ) AS required(tbl, privs),
            LATERAL unnest(required.privs) AS priv
            WHERE NOT has_table_privilege(current_user, required.tbl, priv)
        )
        AND has_sequence_privilege(current_user, pg_get_serial_sequence('favorites.events', 'id'), 'USAGE')
        AND has_sequence_privilege(current_user, pg_get_serial_sequence('favorites.outbox_events', 'seq'), 'USAGE')
    )::boolean AS ready;

-- name: CheckRuntimeUnsafe :one
SELECT
    (
        rolsuper OR rolcreaterole OR rolcreatedb
        OR has_schema_privilege(current_user, 'favorites', 'CREATE')
        OR has_table_privilege(current_user, 'favorites.events', 'UPDATE,DELETE')
        OR has_table_privilege(current_user, 'favorites.requests', 'UPDATE')
        OR has_table_privilege(current_user, 'favorites.owners', 'DELETE')
        OR has_table_privilege(current_user, 'favorites.activity_history', 'UPDATE,DELETE')
        OR has_table_privilege(current_user, 'favorites.activity_retention', 'INSERT,UPDATE,DELETE')
        OR has_table_privilege(current_user, 'favorites.activity_buckets', 'DELETE')
        OR has_table_privilege(current_user, 'favorites.outbox_events', 'DELETE')
        OR EXISTS (
            SELECT 1
            FROM pg_catalog.pg_class c
            JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
            WHERE n.nspname = 'favorites'
              AND c.relkind IN ('r', 'p')
              AND has_table_privilege(current_user, format('%I.%I', n.nspname, c.relname), 'TRUNCATE')
        )
    )::boolean AS unsafe
FROM pg_catalog.pg_roles
WHERE rolname = current_user;

-- name: AcquireAdvisoryXactLock :exec
SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0));

-- name: AcquireStaticAdvisoryXactLock :exec
SELECT pg_advisory_xact_lock($1::bigint);

-- name: EnsureOwner :exec
INSERT INTO favorites.owners(owner_key) VALUES ($1) ON CONFLICT DO NOTHING;

-- name: IsOwnerClosed :one
SELECT (closure_id IS NOT NULL)::boolean AS closed
FROM favorites.owners
WHERE owner_key = $1;

-- name: GetOwnerClosureID :one
SELECT closure_id
FROM favorites.owners
WHERE owner_key = $1;

-- name: EnsureDefaultFolder :exec
INSERT INTO favorites.folders(owner_key, id, name, is_default, revision)
SELECT $1, gen_random_uuid()::text, '', true, 1
WHERE NOT EXISTS (SELECT 1 FROM favorites.folders WHERE owner_key = $1 AND is_default);

-- name: GetReplay :one
SELECT digest, result, (created_at <= now() - interval '24 hours')::boolean AS expired
FROM favorites.requests
WHERE owner_key = $1 AND key = $2;

-- name: DeleteReplay :exec
DELETE FROM favorites.requests
WHERE owner_key = $1 AND key = $2;

-- name: SaveReplay :exec
INSERT INTO favorites.requests(owner_key, key, digest, result)
VALUES ($1, $2, $3, $4::jsonb);

-- name: InsertEvent :exec
INSERT INTO favorites.events(owner_key, kind, operation)
VALUES ($1, $2, $3);

-- name: GetFolder :one
WITH counts AS (
    SELECT
        count(*) AS total,
        count(*) FILTER (WHERE kind = 'course') AS course_count,
        count(*) FILTER (WHERE kind = 'teacher') AS teacher_count,
        count(*) FILTER (WHERE kind = 'resource') AS resource_count
    FROM favorites.items
    WHERE owner_key = $1 AND folder_id = $2
)
SELECT
    f.id, f.name, f.is_default, f.revision, f.position, f.created_at,
    c.total, c.course_count, c.teacher_count, c.resource_count
FROM favorites.folders f
CROSS JOIN counts c
WHERE f.owner_key = $1 AND f.id = $2;

-- name: CountFolders :one
SELECT count(*) FROM favorites.folders WHERE owner_key = $1;

-- name: GetDefaultFolder :one
WITH target AS (
    SELECT f.id, f.name, f.is_default, f.revision, f.position, f.created_at
    FROM favorites.folders f
    WHERE f.owner_key = $1 AND f.is_default
), counts AS (
    SELECT
        count(*) AS total,
        count(*) FILTER (WHERE i.kind = 'course') AS course_count,
        count(*) FILTER (WHERE i.kind = 'teacher') AS teacher_count,
        count(*) FILTER (WHERE i.kind = 'resource') AS resource_count
    FROM favorites.items i
    WHERE i.owner_key = $1 AND i.folder_id = (SELECT t0.id FROM target t0)
)
SELECT
    t.id, t.name, t.is_default, t.revision, t.position, t.created_at,
    c.total, c.course_count, c.teacher_count, c.resource_count
FROM target t
CROSS JOIN counts c;

-- name: ListFolders :many
WITH counts AS (
    SELECT
        folder_id,
        count(*) AS total,
        count(*) FILTER (WHERE kind = 'course') AS course_count,
        count(*) FILTER (WHERE kind = 'teacher') AS teacher_count,
        count(*) FILTER (WHERE kind = 'resource') AS resource_count
    FROM favorites.items
    WHERE owner_key = $1
    GROUP BY folder_id
)
SELECT
    f.id, f.name, f.is_default, f.revision, f.position, f.created_at,
    COALESCE(c.total, 0)::bigint AS total,
    COALESCE(c.course_count, 0)::bigint AS course_count,
    COALESCE(c.teacher_count, 0)::bigint AS teacher_count,
    COALESCE(c.resource_count, 0)::bigint AS resource_count
FROM favorites.folders f
LEFT JOIN counts c ON c.folder_id = f.id
WHERE f.owner_key = $1
  AND ($2::text = '' OR (NOT f.is_default, f.position, f.created_at, f.id COLLATE "C") > (NOT $3::boolean, $4::integer, $5::timestamptz, $2::text COLLATE "C"))
ORDER BY f.is_default DESC, f.position ASC, f.created_at ASC, f.id COLLATE "C" ASC
LIMIT $6;

-- name: SaveFolder :exec
INSERT INTO favorites.folders(owner_key, id, name, is_default, revision, position, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7)
ON CONFLICT (owner_key, id) DO UPDATE SET name = EXCLUDED.name, revision = EXCLUDED.revision;

-- name: ReassignFolderItems :exec
UPDATE favorites.items
SET folder_id = $3, revision = revision + 1
WHERE owner_key = $1 AND folder_id = $2;

-- name: DeleteFolder :exec
DELETE FROM favorites.folders
WHERE owner_key = $1 AND id = $2 AND NOT is_default;

-- name: GetItem :one
SELECT id, kind, canonical_target_id, title, folder_id, revision, created_at
FROM favorites.items
WHERE owner_key = $1 AND id = $2;

-- name: CountItems :one
SELECT count(*) FROM favorites.items WHERE owner_key = $1;

-- name: GetItemByTarget :one
SELECT id, kind, canonical_target_id, title, folder_id, revision, created_at
FROM favorites.items
WHERE owner_key = $1 AND kind = $2 AND canonical_target_id = $3;

-- name: ListItemsByNewest :many
SELECT id, kind, canonical_target_id, title, folder_id, revision, created_at
FROM favorites.items
WHERE owner_key = $1
  AND ($2::text = '' OR folder_id = $2::text)
  AND ($3::text = '' OR kind = $3::text)
  AND ($4::text = '' OR strpos(lower(title), lower($4::text)) > 0)
  AND ($5::text = '' OR created_at < $6::timestamptz OR (created_at = $6::timestamptz AND id > $5::text))
  AND (NOT $8::boolean OR canonical_target_id = ANY($9::text[]))
ORDER BY created_at DESC, id
LIMIT $7;

-- name: ListItemsByName :many
SELECT id, kind, canonical_target_id, title, folder_id, revision, created_at
FROM favorites.items
WHERE owner_key = $1
  AND ($2::text = '' OR folder_id = $2::text)
  AND ($3::text = '' OR kind = $3::text)
  AND ($4::text = '' OR strpos(lower(title), lower($4::text)) > 0)
  AND ($5::text = '' OR title COLLATE "C" > $6::text COLLATE "C" OR (title = $6::text AND id > $5::text))
  AND (NOT $8::boolean OR canonical_target_id = ANY($9::text[]))
ORDER BY title COLLATE "C", id
LIMIT $7;

-- name: ItemExists :one
SELECT EXISTS (SELECT 1 FROM favorites.items WHERE owner_key = $1 AND id = $2)::boolean AS exists;

-- name: UpsertItem :exec
INSERT INTO favorites.items(owner_key, id, kind, canonical_target_id, title, folder_id, revision, created_at)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (owner_key, id) DO UPDATE SET title = EXCLUDED.title, folder_id = EXCLUDED.folder_id, revision = EXCLUDED.revision;

-- name: DeleteItem :one
DELETE FROM favorites.items
WHERE owner_key = $1 AND id = $2
RETURNING kind, canonical_target_id;

-- name: CheckBatchRevisions :one
WITH expected AS (
    SELECT e_id.val AS id, e_rev.val AS revision
    FROM unnest($2::text[]) WITH ORDINALITY AS e_id(val, ord)
    JOIN unnest($3::bigint[]) WITH ORDINALITY AS e_rev(val, ord) USING (ord)
)
SELECT
    count(*)::bigint AS found,
    (count(*) FILTER (WHERE item.revision = expected.revision))::bigint AS current
FROM expected
JOIN favorites.items AS item ON item.owner_key = $1 AND item.id = expected.id;

-- name: MoveItems :many
UPDATE favorites.items
SET folder_id = $3, revision = CASE WHEN folder_id = $3 THEN revision ELSE revision + 1 END
WHERE owner_key = $1 AND id = ANY($2::text[])
RETURNING id, kind, canonical_target_id, title, folder_id, revision, created_at;

-- name: DeleteItems :many
DELETE FROM favorites.items
WHERE owner_key = $1 AND id = ANY($2::text[])
RETURNING kind, canonical_target_id;

-- name: ListCourseReferences :many
SELECT canonical_target_id
FROM favorites.items
WHERE owner_key = $1 AND kind = 'course' AND canonical_target_id = ANY($2::text[])
ORDER BY canonical_target_id;

-- name: NeedsTargetResolution :one
SELECT
    EXISTS (SELECT 1 FROM favorites.owners o WHERE o.owner_key = $1 AND o.closure_id IS NOT NULL)::boolean AS closed,
    (
        EXISTS (SELECT 1 FROM favorites.requests r WHERE r.owner_key = $1 AND r.key = $2 AND r.created_at > now() - interval '24 hours')
        OR EXISTS (SELECT 1 FROM favorites.items i WHERE i.owner_key = $1 AND i.kind = $3 AND i.canonical_target_id = $4)
    )::boolean AS known,
    ($5::text = '' OR EXISTS (SELECT 1 FROM favorites.folders fl WHERE fl.owner_key = $1 AND fl.id = $5::text))::boolean AS folder_ok;

-- name: ReadFolderState :one
SELECT
    EXISTS (SELECT 1 FROM favorites.owners o WHERE o.owner_key = $1 AND o.closure_id IS NOT NULL)::boolean AS closed,
    EXISTS (SELECT 1 FROM favorites.folders fl WHERE fl.owner_key = $1 AND fl.is_default)::boolean AS initialized;

-- name: ReadOwnerAndFolderState :one
SELECT
    COALESCE((SELECT o.closure_id IS NOT NULL FROM favorites.owners o WHERE o.owner_key = $1), false)::boolean AS closed,
    ($2::text = '' OR EXISTS (SELECT 1 FROM favorites.folders fl WHERE fl.owner_key = $1 AND fl.id = $2::text))::boolean AS folder_ok;

-- name: UpsertActivityBuckets :many
WITH rows_in AS (
    SELECT
        v_id.val AS id,
        v_kind.val AS kind,
        v_target.val AS target,
        v_delta.val AS delta
    FROM unnest($1::text[]) WITH ORDINALITY AS v_id(val, ord)
    JOIN unnest($2::text[]) WITH ORDINALITY AS v_kind(val, ord) USING (ord)
    JOIN unnest($3::text[]) WITH ORDINALITY AS v_target(val, ord) USING (ord)
    JOIN unnest($4::bigint[]) WITH ORDINALITY AS v_delta(val, ord) USING (ord)
)
INSERT INTO favorites.activity_buckets AS b (id, kind, target_id, day, first_count, revision, visible)
SELECT id, kind, target, $5::text::date, delta, 1, false
FROM rows_in
ORDER BY id COLLATE "C"
ON CONFLICT (id) DO UPDATE SET
    first_count = b.first_count + EXCLUDED.first_count,
    revision = b.revision + 1
RETURNING id, kind, target_id, first_count, revision;

-- name: PersistActivitySnapshots :exec
WITH snapshots AS (
    SELECT v->'data' AS data
    FROM jsonb_array_elements($1::jsonb) v
), updated AS (
    UPDATE favorites.activity_buckets b
    SET visible = (s.data->>'visible')::boolean, data = s.data
    FROM snapshots s
    WHERE b.id = s.data->>'id'
)
INSERT INTO favorites.activity_history(id, revision, day, data)
SELECT data->>'id', (data->>'revision')::bigint, (data->>'day')::date, data
FROM snapshots;

-- name: EnqueueActivityOutboxBatch :exec
WITH locks AS (
    SELECT pg_advisory_xact_lock(h)
    FROM (
        SELECT DISTINCT hashtextextended(k, 612091) AS h
        FROM unnest($2::text[]) AS k
        ORDER BY h
    ) ordered
), inserted AS (
    INSERT INTO favorites.outbox_events(topic, aggregate_id, revision, payload)
    SELECT
        v->>'type',
        v->>'subject',
        (v->'data'->>'revision')::bigint,
        v
    FROM jsonb_array_elements($1::jsonb) AS v
    CROSS JOIN (SELECT count(*) FROM locks) _
    ORDER BY (v->>'subject') COLLATE "C"
    RETURNING 1
)
SELECT pg_notify('stuhelper_outbox', 'favorites')
WHERE EXISTS (SELECT 1 FROM inserted);

-- name: SetSkipActivityCalendarTrack :exec
SELECT set_config('favorites.skip_activity_calendar_track', $1::text, true);

-- name: NotifyOutbox :exec
SELECT pg_notify($1::text, '');

-- name: OutboxLag :one
SELECT
    count(*)::bigint AS pending_count,
    COALESCE(min(COALESCE(NULLIF(payload->>'time', '')::timestamptz, created_at)), '0001-01-01 00:00:00Z'::timestamptz)::timestamptz AS oldest_pending_at
FROM favorites.outbox_events
WHERE status IN ('pending', 'delivering', 'dead_letter');

-- name: ListPendingOutbox :many
SELECT o.payload
FROM favorites.outbox_events o
WHERE o.status = 'pending'
  AND o.next_attempt_at <= clock_timestamp()
  AND NOT (o.aggregate_id = ANY(COALESCE($2::text[], ARRAY[]::text[])))
  AND NOT EXISTS (
      SELECT 1
      FROM favorites.outbox_events earlier
      WHERE earlier.aggregate_id = o.aggregate_id
        AND earlier.seq < o.seq
        AND (
            earlier.status IN ('delivering', 'dead_letter')
            OR (earlier.status = 'pending' AND earlier.next_attempt_at > clock_timestamp())
        )
  )
ORDER BY o.seq
LIMIT $1;

-- name: ConfirmOutbox :execrows
UPDATE favorites.outbox_events
SET status = 'delivered',
    sent_at = COALESCE(sent_at, clock_timestamp()),
    lease_owner = NULL,
    lease_until = NULL
WHERE (payload->>'id' = $1::text OR id::text = $1::text)
  AND (status IN ('pending', 'delivered') OR (status = 'delivering' AND (lease_until IS NULL OR lease_until <= clock_timestamp())));

-- name: GetActivityBucketData :one
SELECT data FROM favorites.activity_buckets WHERE id = $1;

-- name: GetActivityRetentionRevision :one
SELECT revision FROM favorites.activity_retention WHERE singleton;

-- name: GetCurrentSnapshotText :one
SELECT pg_current_snapshot()::text AS snapshot;

-- name: ListActivitySnapshot :many
SELECT data
FROM (
    SELECT DISTINCT ON (id COLLATE "C") id, data
    FROM favorites.activity_history
    WHERE day >= $1::text::date
      AND day < $2::text::date
      AND id COLLATE "C" > $3::text COLLATE "C"
      AND pg_visible_in_snapshot(recorded_xid, ($4::text)::pg_snapshot)
    ORDER BY id COLLATE "C", revision DESC
) latest
ORDER BY id COLLATE "C"
LIMIT $5;

-- name: PruneActivityHistory :execrows
DELETE FROM favorites.activity_history
WHERE (id, revision) IN (
    SELECT h.id, h.revision
    FROM favorites.activity_history h
    JOIN favorites.activity_buckets b USING (id)
    WHERE h.day < $1::text::date AND h.revision < b.revision
    ORDER BY h.day, h.id, h.revision
    LIMIT $2
);

-- name: ListActivityTotals :many
SELECT target_id, sum(GREATEST(first_count, 0))::bigint AS total
FROM favorites.activity_buckets
WHERE kind = $1 AND visible
GROUP BY target_id
ORDER BY target_id
LIMIT 100001;

-- name: ListOwnerActivityBatch :many
SELECT kind, target, delta, sort_key
FROM (
    SELECT
        kind,
        canonical_target_id AS target,
        (-count(*))::bigint AS delta,
        (kind || '/' || translate(encode(convert_to(canonical_target_id, 'UTF8'), 'base64'), '+/=' || chr(10), '-_') || '/')::text AS sort_key
    FROM favorites.items
    WHERE owner_key = $1
      AND kind IN ('course', 'teacher')
    GROUP BY kind, canonical_target_id
) grouped
WHERE $2::text = '' OR sort_key COLLATE "C" > $2::text COLLATE "C"
ORDER BY sort_key COLLATE "C"
LIMIT $3;

-- name: DeleteOwnerItems :exec
DELETE FROM favorites.items WHERE owner_key = $1;

-- name: DeleteOwnerFolders :exec
DELETE FROM favorites.folders WHERE owner_key = $1;

-- name: DeleteOwnerRequests :exec
DELETE FROM favorites.requests WHERE owner_key = $1;

-- name: MarkOwnerClosed :exec
UPDATE favorites.owners SET closure_id = $2 WHERE owner_key = $1;

-- name: MarkClosureCompleted :exec
SELECT favorites.mark_closure_completed($1::text, $2::text, $3::timestamptz);

-- name: PruneClosureMarkers :one
SELECT favorites.prune_closure_markers($1::integer)::bigint AS removed;

-- name: ListExportFolders :many
SELECT
    fld.id, fld.name, fld.is_default, fld.revision, fld.position, fld.created_at,
    counts.total, counts.courses, counts.teachers, counts.resources
FROM (
    SELECT fl.id, fl.name, fl.is_default, fl.revision, fl.position, fl.created_at
    FROM favorites.folders fl
    WHERE fl.owner_key = $1
      AND ($2::text = '' OR fl.id = $2::text)
      AND NOT $6::boolean
      AND ($3::text = '' OR fl.is_default < $4::boolean OR (fl.is_default = $4::boolean AND fl.id COLLATE "C" > $3::text COLLATE "C"))
    ORDER BY fl.is_default DESC, fl.id COLLATE "C"
    LIMIT $5
) fld
CROSS JOIN LATERAL (
    SELECT
        count(*) AS total,
        count(*) FILTER (WHERE it.kind = 'course') AS courses,
        count(*) FILTER (WHERE it.kind = 'teacher') AS teachers,
        count(*) FILTER (WHERE it.kind = 'resource') AS resources
    FROM favorites.items it
    WHERE it.owner_key = $1 AND it.folder_id = fld.id
) counts
ORDER BY fld.is_default DESC, fld.id COLLATE "C";

-- name: FolderExists :one
SELECT EXISTS (SELECT 1 FROM favorites.folders WHERE owner_key = $1 AND id = $2)::boolean AS exists;

-- name: ListExportItems :many
SELECT i.id, i.kind, i.canonical_target_id, i.title, i.folder_id, fld.name AS folder_name, i.created_at
FROM favorites.items i
JOIN favorites.folders fld ON fld.owner_key = i.owner_key AND fld.id = i.folder_id
WHERE i.owner_key = $1
  AND NOT $7::boolean
  AND ($2::text = '' OR i.folder_id = $2::text)
  AND ($3::text = '' OR i.kind = $3::text)
  AND ($4::text = '' OR i.created_at < $5::timestamptz OR (i.created_at = $5::timestamptz AND i.id > $4::text))
ORDER BY i.created_at DESC, i.id ASC
LIMIT $6;

-- name: PruneExpiredRequests :execrows
DELETE FROM favorites.requests r
USING (
    SELECT owner_key, key, created_at
    FROM favorites.requests
    WHERE created_at <= now() - interval '24 hours'
    ORDER BY created_at, owner_key, key
    LIMIT $1
) expired
WHERE (r.owner_key, r.key, r.created_at) = (expired.owner_key, expired.key, expired.created_at);

-- name: PruneExpiredOutbox :one
SELECT favorites.prune_delivered_outbox((now() AT TIME ZONE 'UTC' - interval '90 days') AT TIME ZONE 'UTC', $1::integer)::bigint;

-- name: PruneExpiredEvents :execrows
DELETE FROM favorites.events e
USING (
    SELECT id
    FROM favorites.events
    WHERE created_at <= (now() AT TIME ZONE 'UTC' - interval '12 months') AT TIME ZONE 'UTC'
    ORDER BY created_at, id
    LIMIT $1
) expired
WHERE e.id = expired.id;

-- name: HasShanghaiDayColumn :one
SELECT EXISTS (
    SELECT FROM pg_catalog.pg_attribute
    WHERE attrelid = to_regclass('favorites.activity_retention')
      AND attname = 'shanghai_day'
      AND NOT attisdropped
)::boolean AS migrated;

-- name: LockActivityCalendarTables :exec
LOCK TABLE favorites.activity_buckets, favorites.activity_history, favorites.outbox_events
IN SHARE ROW EXCLUSIVE MODE;

-- name: GetActivityCalendarState :one
SELECT shanghai_day, calendar_initialized
FROM favorites.activity_retention
WHERE singleton;

-- name: GetTransactionTimestamp :one
SELECT transaction_timestamp()::timestamptz AS ts;

-- name: HasOversizeActivityBucket :one
SELECT EXISTS (SELECT FROM favorites.activity_buckets WHERE first_count > 1000000000)::boolean AS oversize;

-- name: MarkSupersededActivityOutbox :exec
UPDATE favorites.outbox_events
SET status = 'delivered', sent_at = transaction_timestamp()
WHERE status = 'pending' AND payload->>'type' = $1::text;

-- name: UpdateActivityCalendarState :exec
UPDATE favorites.activity_retention
SET shanghai_day = $1, calendar_initialized = true, revision = revision + 1
WHERE singleton;

-- name: BackfillActivitySignedCount :exec
UPDATE favorites.activity_history h
SET signed_count = b.first_count
FROM favorites.activity_buckets b
WHERE h.id = b.id AND h.revision = b.revision AND h.signed_count IS NULL;
