-- name: AcquireAdvisoryXactLock :exec
SELECT pg_advisory_xact_lock($1::bigint);

-- name: AcquireAdvisoryXactLockShared :exec
SELECT pg_advisory_xact_lock_shared($1::bigint);

-- name: GetCursorKey :one
SELECT cursor_key FROM search.state WHERE id;

-- name: SetCursorKeyIfNull :exec
UPDATE search.state SET cursor_key = $1 WHERE id AND cursor_key IS NULL;

-- name: IsReady :one
SELECT ready FROM search.state WHERE id;

-- name: GetInboxReceipt :one
SELECT event_type, digest
FROM search.inbox
WHERE source = $1 AND id = $2 AND event_type IN ('', $3)
ORDER BY event_type
LIMIT 1;

-- name: InsertInboxReceipt :execrows
INSERT INTO search.inbox(source, event_type, id, digest)
VALUES ($1, $2, $3, $4)
ON CONFLICT (source, event_type, id) DO NOTHING;

-- name: NeedsFirstRevisionCheck :one
SELECT (
    EXISTS (SELECT 1 FROM search.retired_sources rs WHERE rs.source = $1)
    AND NOT EXISTS (SELECT 1 FROM search.documents d WHERE d.source = $1 AND d.id = $2)
)::boolean AS verify;

-- name: UpsertDocument :exec
INSERT INTO search.documents(source, id, revision, at_utc, data)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (source, id) DO UPDATE SET
    revision = EXCLUDED.revision,
    at_utc = EXCLUDED.at_utc,
    data = EXCLUDED.data
WHERE search.documents.revision < EXCLUDED.revision
   OR ($6::boolean AND search.documents.revision = EXCLUDED.revision);

-- name: UpsertActivity :exec
INSERT INTO search.activities(source, id, kind, object_id, day, revision, data)
VALUES ($1, $2, $3, $4, $5::text::date, $6, $7)
ON CONFLICT (source, id) DO UPDATE SET
    revision = EXCLUDED.revision,
    data = EXCLUDED.data
WHERE search.activities.revision < EXCLUDED.revision
   OR ($8::boolean AND search.activities.revision = EXCLUDED.revision);

-- name: ListActivitiesBySource :many
SELECT data
FROM search.activities
WHERE kind = $1
  AND day >= $2::text::date
  AND day < $3::text::date
  AND (source COLLATE "C", id COLLATE "C") > ($4::text COLLATE "C", $5::text COLLATE "C")
  AND (data->>'visible')::boolean
  AND NOT (source = ANY($7::text[]))
ORDER BY source COLLATE "C", id COLLATE "C"
LIMIT $6;

-- name: ListActivitiesByDay :many
SELECT data
FROM search.activities
WHERE kind = $1
  AND day >= $2::text::date
  AND day < $3::text::date
  AND (data->>'visible')::boolean
  AND (day, source COLLATE "C", id COLLATE "C") > ($4::text::date, $5::text COLLATE "C", $6::text COLLATE "C")
  AND NOT (source = ANY($8::text[]))
ORDER BY day, source COLLATE "C", id COLLATE "C"
LIMIT $7;

-- name: ListCandidatesNoQueryRecent :many
SELECT (data || jsonb_build_object('at', at_utc))::jsonb AS data
FROM search.documents
WHERE (data->>'visible')::boolean
  AND at_utc IS NOT NULL
  AND (NOT $1::boolean OR at_utc < $2::timestamptz OR (at_utc = $2::timestamptz AND (source COLLATE "C", id COLLATE "C") > ($3::text COLLATE "C", $4::text COLLATE "C")))
  AND ($5::text = '' OR data->'target'->>'kind' = $5::text)
  AND ($6::text = '' OR data->>'school_id' = $6::text)
  AND ($7::text = '' OR data->>'course_id' = $7::text)
  AND ($8::text = '' OR jsonb_exists(COALESCE(NULLIF(data->'teacher_ids', 'null'::jsonb), '[]'::jsonb), $8::text))
ORDER BY at_utc DESC, source COLLATE "C", id COLLATE "C"
LIMIT $9;

-- name: ListCandidatesNoQueryDefault :many
SELECT data
FROM search.documents
WHERE (data->>'visible')::boolean
  AND (source COLLATE "C", id COLLATE "C") > ($1::text COLLATE "C", $2::text COLLATE "C")
  AND ($3::text = '' OR data->'target'->>'kind' = $3::text)
  AND ($4::text = '' OR data->>'school_id' = $4::text)
  AND ($5::text = '' OR data->>'course_id' = $5::text)
  AND ($6::text = '' OR jsonb_exists(COALESCE(NULLIF(data->'teacher_ids', 'null'::jsonb), '[]'::jsonb), $6::text))
ORDER BY source COLLATE "C", id COLLATE "C"
LIMIT $7;

-- name: ListCandidatesQueryRecent :many
WITH base AS (
    SELECT
        source,
        id,
        data,
        at_utc,
        data->'target'->>'kind' AS kind,
        normalize(COALESCE(data->>'code', ''), NFKC) AS norm_code,
        lower(normalize(COALESCE(data->>'title', ''), NFKC) COLLATE "pg_c_utf8") AS l_title,
        lower(normalize(COALESCE(data->>'code', ''), NFKC) COLLATE "pg_c_utf8") AS l_code,
        lower(normalize(COALESCE(data->>'english_name', ''), NFKC) COLLATE "pg_c_utf8") AS l_eng,
        lower($1::text COLLATE "pg_c_utf8") AS l_q
    FROM search.documents
    WHERE (data->>'visible')::boolean
      AND ($3::text = '' OR data->'target'->>'kind' = $3::text)
      AND ($4::text = '' OR data->>'school_id' = $4::text)
      AND ($5::text = '' OR data->>'course_id' = $5::text)
      AND ($6::text = '' OR jsonb_exists(COALESCE(NULLIF(data->'teacher_ids', 'null'::jsonb), '[]'::jsonb), $6::text))
),
matched AS (
    SELECT
        source,
        id,
        data,
        at_utc
    FROM base
    WHERE $1::text = '' OR NOT EXISTS (
        SELECT 1 FROM unnest($2::text[]) AS t
        WHERE NOT (
            CASE
                WHEN kind = 'school' AND t ~ '^[0-9]+$' THEN
                    id = t OR norm_code = t
                    OR (length(t) = 5 AND ((id ~ '^[0-9]{10}$' AND right(id, 5) = t) OR (norm_code ~ '^[0-9]{10}$' AND right(norm_code, 5) = t)))
                    OR position(t in l_title) > 0
                    OR EXISTS (
                        SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(data->'aliases', 'null'::jsonb), '[]'::jsonb)) alias
                        WHERE position(t in lower(normalize(alias, NFKC) COLLATE "pg_c_utf8")) > 0
                    )
                ELSE
                    position(lower(t COLLATE "pg_c_utf8") in l_title) > 0
                    OR (kind = 'course' AND position(lower(t COLLATE "pg_c_utf8") in l_code) > 0)
                    OR (kind = 'school' AND (l_code = lower(t COLLATE "pg_c_utf8") OR id = t))
                    OR (kind IN ('school', 'course', 'teacher') AND EXISTS (
                        SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(data->'aliases', 'null'::jsonb), '[]'::jsonb)) alias
                        WHERE position(lower(t COLLATE "pg_c_utf8") in lower(normalize(alias, NFKC) COLLATE "pg_c_utf8")) > 0
                    ))
                    OR (kind = 'course' AND (
                        position(lower(t COLLATE "pg_c_utf8") in l_eng) > 0
                        OR EXISTS (
                            SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(data->'former_codes', 'null'::jsonb), '[]'::jsonb) || COALESCE(NULLIF(data->'former_names', 'null'::jsonb), '[]'::jsonb)) val
                            WHERE position(lower(t COLLATE "pg_c_utf8") in lower(normalize(val, NFKC) COLLATE "pg_c_utf8")) > 0
                        )
                    ))
            END
        )
    )
)
SELECT (data || jsonb_build_object('at', at_utc))::jsonb AS data
FROM matched
WHERE at_utc IS NOT NULL
  AND (NOT $7::boolean OR at_utc < $8::timestamptz OR (at_utc = $8::timestamptz AND (source COLLATE "C", id COLLATE "C") > ($9::text COLLATE "C", $10::text COLLATE "C")))
ORDER BY at_utc DESC, source COLLATE "C", id COLLATE "C"
LIMIT $11;

-- name: ListCandidatesQueryRanked :many
WITH base AS (
    SELECT
        source,
        id,
        data,
        at_utc,
        data->'target'->>'kind' AS kind,
        normalize(COALESCE(data->>'code', ''), NFKC) AS norm_code,
        lower(normalize(COALESCE(data->>'title', ''), NFKC) COLLATE "pg_c_utf8") AS l_title,
        lower(normalize(COALESCE(data->>'code', ''), NFKC) COLLATE "pg_c_utf8") AS l_code,
        lower(normalize(COALESCE(data->>'english_name', ''), NFKC) COLLATE "pg_c_utf8") AS l_eng,
        lower($1::text COLLATE "pg_c_utf8") AS l_q
    FROM search.documents
    WHERE (data->>'visible')::boolean
      AND ($3::text = '' OR data->'target'->>'kind' = $3::text)
      AND ($4::text = '' OR data->>'school_id' = $4::text)
      AND ($5::text = '' OR data->>'course_id' = $5::text)
      AND ($6::text = '' OR jsonb_exists(COALESCE(NULLIF(data->'teacher_ids', 'null'::jsonb), '[]'::jsonb), $6::text))
),
matched AS (
    SELECT
        source,
        id,
        data,
        at_utc,
        (CASE
            WHEN $1::text = '' THEN 0
            WHEN (kind = 'school' AND $1::text ~ '^[0-9]+$' AND (
                id = $1::text OR norm_code = $1::text
                OR (length($1::text) = 5 AND ((id ~ '^[0-9]{10}$' AND right(id, 5) = $1::text) OR (norm_code ~ '^[0-9]{10}$' AND right(norm_code, 5) = $1::text)))
            ))
            OR l_title = l_q
            OR (kind IN ('school', 'course') AND l_code <> '' AND l_code = l_q)
            OR (kind = 'course' AND (
                (l_eng <> '' AND l_eng = l_q)
                OR EXISTS (
                    SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(data->'former_codes', 'null'::jsonb), '[]'::jsonb)) fc
                    WHERE lower(normalize(fc, NFKC) COLLATE "pg_c_utf8") = l_q
                )
            )) THEN 0
            WHEN position(l_q in l_title) = 1
              OR (kind IN ('school', 'course') AND l_code <> '' AND position(l_q in l_code) = 1)
              OR (kind = 'course' AND l_eng <> '' AND position(l_q in l_eng) = 1) THEN 1
            WHEN NOT EXISTS (
                SELECT 1 FROM unnest($2::text[]) AS t
                WHERE position(lower(t COLLATE "pg_c_utf8") in l_title) = 0
            )
            OR (kind = 'course' AND l_eng <> '' AND NOT EXISTS (
                SELECT 1 FROM unnest($2::text[]) AS t
                WHERE position(lower(t COLLATE "pg_c_utf8") in l_eng) = 0
            )) THEN 2
            ELSE 3
        END)::integer AS bucket,
        (CASE
            WHEN $1::text = '' THEN 0
            WHEN kind = 'school' THEN 1
            WHEN kind = 'course' THEN 2
            WHEN kind = 'teacher' THEN 3
            WHEN kind = 'resource' THEN 4
            WHEN kind = 'review' THEN 5
            ELSE 6
        END)::integer AS kind_rank
    FROM base
    WHERE $1::text = '' OR NOT EXISTS (
        SELECT 1 FROM unnest($2::text[]) AS t
        WHERE NOT (
            CASE
                WHEN kind = 'school' AND t ~ '^[0-9]+$' THEN
                    id = t OR norm_code = t
                    OR (length(t) = 5 AND ((id ~ '^[0-9]{10}$' AND right(id, 5) = t) OR (norm_code ~ '^[0-9]{10}$' AND right(norm_code, 5) = t)))
                    OR position(t in l_title) > 0
                    OR EXISTS (
                        SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(data->'aliases', 'null'::jsonb), '[]'::jsonb)) alias
                        WHERE position(t in lower(normalize(alias, NFKC) COLLATE "pg_c_utf8")) > 0
                    )
                ELSE
                    position(lower(t COLLATE "pg_c_utf8") in l_title) > 0
                    OR (kind = 'course' AND position(lower(t COLLATE "pg_c_utf8") in l_code) > 0)
                    OR (kind = 'school' AND (l_code = lower(t COLLATE "pg_c_utf8") OR id = t))
                    OR (kind IN ('school', 'course', 'teacher') AND EXISTS (
                        SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(data->'aliases', 'null'::jsonb), '[]'::jsonb)) alias
                        WHERE position(lower(t COLLATE "pg_c_utf8") in lower(normalize(alias, NFKC) COLLATE "pg_c_utf8")) > 0
                    ))
                    OR (kind = 'course' AND (
                        position(lower(t COLLATE "pg_c_utf8") in l_eng) > 0
                        OR EXISTS (
                            SELECT 1 FROM jsonb_array_elements_text(COALESCE(NULLIF(data->'former_codes', 'null'::jsonb), '[]'::jsonb) || COALESCE(NULLIF(data->'former_names', 'null'::jsonb), '[]'::jsonb)) val
                            WHERE position(lower(t COLLATE "pg_c_utf8") in lower(normalize(val, NFKC) COLLATE "pg_c_utf8")) > 0
                        )
                    ))
            END
        )
    )
)
SELECT data, bucket, kind_rank
FROM matched
WHERE (NOT $7::boolean OR (bucket, kind_rank, source COLLATE "C", id COLLATE "C") > ($8::integer, $9::integer, $10::text COLLATE "C", $11::text COLLATE "C"))
ORDER BY bucket ASC, kind_rank ASC, source COLLATE "C" ASC, id COLLATE "C" ASC
LIMIT $12;

-- name: HasStaleDocumentsInBatch :one
WITH inc AS (
    SELECT s.val AS source, i.val AS id, r.val AS revision
    FROM unnest($1::text[]) WITH ORDINALITY AS s(val, ord)
    JOIN unnest($2::text[]) WITH ORDINALITY AS i(val, ord) USING (ord)
    JOIN unnest($3::bigint[]) WITH ORDINALITY AS r(val, ord) USING (ord)
)
SELECT EXISTS (
    SELECT 1 FROM search.documents cur
    JOIN inc ON cur.source = inc.source AND cur.id = inc.id
    WHERE cur.revision > inc.revision
)::boolean AS stale;

-- name: UpsertDocumentBatch :exec
WITH inc AS (
    SELECT s.val AS src, i.val AS id, r.val AS rev, p.val AS payload
    FROM unnest($1::text[]) WITH ORDINALITY AS s(val, ord)
    JOIN unnest($2::text[]) WITH ORDINALITY AS i(val, ord) USING (ord)
    JOIN unnest($3::bigint[]) WITH ORDINALITY AS r(val, ord) USING (ord)
    JOIN unnest($4::text[]) WITH ORDINALITY AS p(val, ord) USING (ord)
)
INSERT INTO search.documents(source, id, revision, data, at_utc)
SELECT src, id, rev, payload::jsonb, (payload::jsonb->>'at')::timestamptz
FROM inc
ON CONFLICT (source, id) DO UPDATE SET
    revision = EXCLUDED.revision,
    data = EXCLUDED.data,
    at_utc = EXCLUDED.at_utc
WHERE search.documents.revision <= EXCLUDED.revision;

-- name: HasStaleActivitiesInBatch :one
WITH inc AS (
    SELECT s.val AS source, i.val AS id, r.val AS revision
    FROM unnest($1::text[]) WITH ORDINALITY AS s(val, ord)
    JOIN unnest($2::text[]) WITH ORDINALITY AS i(val, ord) USING (ord)
    JOIN unnest($3::bigint[]) WITH ORDINALITY AS r(val, ord) USING (ord)
)
SELECT EXISTS (
    SELECT 1 FROM search.activities cur
    JOIN inc ON cur.source = inc.source AND cur.id = inc.id
    WHERE cur.revision > inc.revision
)::boolean AS stale;

-- name: UpsertActivityBatch :exec
WITH inc AS (
    SELECT
        s.val AS src, i.val AS id, k.val AS kind, o.val AS obj,
        d.val AS day, r.val AS rev, p.val AS payload
    FROM unnest($1::text[]) WITH ORDINALITY AS s(val, ord)
    JOIN unnest($2::text[]) WITH ORDINALITY AS i(val, ord) USING (ord)
    JOIN unnest($3::text[]) WITH ORDINALITY AS k(val, ord) USING (ord)
    JOIN unnest($4::text[]) WITH ORDINALITY AS o(val, ord) USING (ord)
    JOIN unnest($5::text[]) WITH ORDINALITY AS d(val, ord) USING (ord)
    JOIN unnest($6::bigint[]) WITH ORDINALITY AS r(val, ord) USING (ord)
    JOIN unnest($7::text[]) WITH ORDINALITY AS p(val, ord) USING (ord)
)
INSERT INTO search.activities(source, id, kind, object_id, day, revision, data)
SELECT src, id, kind, obj, day::date, rev, payload::jsonb
FROM inc
ON CONFLICT (source, id) DO UPDATE SET
    revision = EXCLUDED.revision,
    data = EXCLUDED.data
WHERE search.activities.revision <= EXCLUDED.revision;

-- name: IsActivityBackfillRequired :one
SELECT (NOT ready)::boolean AS pending FROM search.state WHERE id;

-- name: IsVerifiedActivityWindow :one
SELECT COALESCE(
    ready AND activity_calendar = $1 AND rebuilt_at IS NOT NULL
    AND activity_from <= $2::text::date AND activity_to >= $3::text::date,
    false
)::boolean AS verified
FROM search.state
WHERE id;

-- name: HideAllVisibleDocuments :exec
UPDATE search.documents
SET data = jsonb_set(data, '{visible}', 'false')
WHERE (data->>'visible')::boolean;

-- name: HideVisibleActivitiesInWindow :exec
UPDATE search.activities
SET data = jsonb_set(data, '{visible}', 'false')
WHERE day >= $1::text::date AND day < $2::text::date AND (data->>'visible')::boolean;

-- name: HideAllVisibleActivities :exec
UPDATE search.activities
SET data = jsonb_set(data, '{visible}', 'false')
WHERE (data->>'visible')::boolean;

-- name: MarkRebuilt :exec
UPDATE search.state
SET ready = true,
    rebuilt_at = CASE WHEN $1::boolean THEN $2::timestamptz ELSE now() END,
    activity_from = NULLIF($3::text, '')::date,
    activity_to = NULLIF($4::text, '')::date
WHERE id;

-- name: GetStateStatus :one
SELECT
    ready,
    rebuilt_at,
    COALESCE(activity_from::text, '')::text AS activity_from_text,
    COALESCE(activity_to::text, '')::text AS activity_to_text
FROM search.state
WHERE id;

-- name: CountDocumentsBySource :many
SELECT
    source,
    count(*)::bigint AS total,
    (count(*) FILTER (WHERE (data->>'visible')::boolean))::bigint AS visible
FROM search.documents
GROUP BY source;

-- name: CountActivitiesBySource :many
SELECT
    source,
    count(*)::bigint AS total,
    (count(*) FILTER (WHERE (data->>'visible')::boolean))::bigint AS visible
FROM search.activities
GROUP BY source;

-- name: CountInbox :one
SELECT count(*)::bigint FROM search.inbox;

-- name: HasActivityCalendarColumn :one
SELECT EXISTS (
    SELECT 1 FROM pg_catalog.pg_attribute
    WHERE attrelid = to_regclass('search.state') AND attname = 'activity_calendar' AND NOT attisdropped
)::boolean AS migrated;

-- name: GetActivityCalendar :one
SELECT activity_calendar FROM search.state WHERE id;

-- name: DeleteActivityCalendarArchive :exec
DELETE FROM search.activity_calendar_archive WHERE calendar = $1;

-- name: ArchiveActivitiesForCalendar :exec
INSERT INTO search.activity_calendar_archive(calendar, source, id, kind, object_id, day, revision, data)
SELECT $1::text, source, id, kind, object_id, day, revision, data
FROM search.activities;

-- name: ClearActivities :exec
DELETE FROM search.activities;

-- name: ClearRankings :exec
DELETE FROM search.rankings;

-- name: ResetStateForCalendar :exec
UPDATE search.state
SET ready = false, rebuilt_at = NULL, activity_from = NULL, activity_to = NULL, activity_calendar = $1
WHERE id;

-- name: ConfirmHiddenRevision :one
SELECT EXISTS (
    SELECT 1 FROM search.documents d
    WHERE d.source = $1 AND d.id = $2
      AND (d.revision > $3 OR (d.revision = $3 AND d.data->>'visible' = 'false'))
      AND NOT EXISTS (
          SELECT 1 FROM search.document_holds h
          WHERE h.source = d.source AND h.id = d.id AND h.until_at > statement_timestamp()
      )
)::boolean AS ok;

-- name: RetireConfirmedRevision :one
SELECT search.retire_confirmed_revision($1::text, $2::text, $3::bigint)::boolean AS done;

-- name: SaveRankingSlot :one
WITH reused AS (
    UPDATE search.rankings
    SET expires_at = greatest(expires_at, $3::timestamptz)
    WHERE slot = (
        SELECT r1.slot FROM search.rankings r1
        WHERE md5(r1.targets::text) = md5($2::jsonb::text) AND r1.targets = $2::jsonb AND r1.expires_at > $4::timestamptz
        ORDER BY r1.slot
        LIMIT 1
    )
    RETURNING token
), allocated AS (
    INSERT INTO search.rankings(slot, token, targets, expires_at)
    SELECT n::smallint, $1::text, $2::jsonb, $3::timestamptz
    FROM generate_series(1, 1024) n
    LEFT JOIN search.rankings r ON r.slot = n
    WHERE (r.slot IS NULL OR r.expires_at <= $4::timestamptz)
      AND NOT EXISTS (SELECT 1 FROM reused)
    ORDER BY n
    LIMIT 1
    ON CONFLICT (slot) DO UPDATE SET
        token = EXCLUDED.token,
        targets = EXCLUDED.targets,
        expires_at = EXCLUDED.expires_at
    WHERE search.rankings.expires_at <= $4::timestamptz
    RETURNING token
)
SELECT token FROM reused
UNION ALL
SELECT token FROM allocated;

-- name: ResumeRanking :one
UPDATE search.rankings
SET expires_at = greatest(expires_at, $1::timestamptz)
WHERE token = $2 AND expires_at > $3::timestamptz
RETURNING targets;

-- name: CheckRuntimeRoleUnsafe :one
WITH owners AS (
    SELECT nspowner AS owner FROM pg_catalog.pg_namespace WHERE nspname = 'search'
    UNION
    SELECT c.relowner FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'search'
)
SELECT (
    rolsuper OR rolcreatedb OR rolcreaterole OR rolbypassrls OR rolreplication
    OR has_schema_privilege(current_user, 'search', 'CREATE')
    OR NOT EXISTS (SELECT 1 FROM search.state WHERE id AND activity_calendar = $1::text)
    OR EXISTS (
        SELECT 1 FROM owners
        WHERE pg_has_role(current_user, owner,
            CASE WHEN current_setting('server_version_num')::int >= 160000 THEN 'USAGE,SET' ELSE 'MEMBER' END)
    )
)::boolean AS unsafe
FROM pg_catalog.pg_roles
WHERE rolname = current_user;

-- name: HasTablePrivilege :one
SELECT has_table_privilege(current_user, $1::text, $2::text)::boolean AS ok;

-- name: CheckRuntimeForbidden :one
SELECT (
    has_table_privilege(current_user, 'search.inbox', 'UPDATE,DELETE,TRUNCATE')
    OR has_table_privilege(current_user, 'search.documents', 'TRUNCATE')
    OR has_table_privilege(current_user, 'search.activities', 'TRUNCATE')
    OR has_table_privilege(current_user, 'search.state', 'TRUNCATE')
    OR has_table_privilege(current_user, 'search.rankings', 'TRUNCATE')
    OR has_table_privilege(current_user, 'search.activity_calendar_archive', 'TRUNCATE')
    OR EXISTS (
        SELECT 1 FROM pg_catalog.pg_namespace
        WHERE nspname NOT LIKE 'pg_%' AND nspname <> 'information_schema'
          AND (
              has_schema_privilege(current_user, oid, 'CREATE')
              OR (nspname NOT IN ('moderation', 'notifications', 'favorites', 'information_query', 'search', 'public') AND has_schema_privilege(current_user, oid, 'USAGE'))
          )
    )
    OR EXISTS (
        SELECT 1 FROM pg_catalog.pg_class c
        JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
        WHERE n.nspname NOT LIKE 'pg_%' AND n.nspname NOT IN ('moderation', 'notifications', 'favorites', 'information_query', 'search', 'information_schema')
          AND (
              (c.relkind IN ('r', 'p', 'v', 'm', 'f') AND has_table_privilege(current_user, c.oid, 'SELECT,INSERT,UPDATE,DELETE,TRUNCATE,REFERENCES,TRIGGER'))
              OR (c.relkind = 'S' AND has_sequence_privilege(current_user, c.oid, 'USAGE,SELECT,UPDATE'))
          )
    )
)::boolean AS forbidden;

-- name: CheckMaintenanceRoleUnsafe :one
SELECT (
    rolsuper OR rolcreatedb OR rolcreaterole
    OR NOT has_schema_privilege(current_user, 'search', 'USAGE')
    OR has_schema_privilege(current_user, 'search', 'CREATE')
)::boolean AS unsafe
FROM pg_catalog.pg_roles
WHERE rolname = current_user;

-- name: CheckMaintenanceTablePrivs :one
SELECT
    (has_table_privilege(current_user, $1::text, 'SELECT') AND has_table_privilege(current_user, $1::text, 'DELETE'))::boolean AS allowed,
    has_table_privilege(current_user, $1::text, 'INSERT,UPDATE,TRUNCATE')::boolean AS forbidden;

-- name: CheckMaintenanceAnyTablePriv :one
SELECT has_table_privilege(current_user, $1::text, 'SELECT,INSERT,UPDATE,DELETE,TRUNCATE')::boolean AS any_priv;

-- name: CheckMaintenanceCrossSchema :one
SELECT EXISTS (
    SELECT 1 FROM pg_catalog.pg_class c
    JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
    WHERE c.relkind IN ('r', 'p', 'v', 'm')
      AND n.nspname NOT IN ('search', 'pg_catalog', 'information_schema')
      AND n.nspname NOT LIKE 'pg_%'
      AND has_schema_privilege(current_user, n.oid, 'USAGE')
      AND has_table_privilege(current_user, c.oid, 'SELECT,INSERT,UPDATE,DELETE,TRUNCATE')
)::boolean AS cross_schema;

-- name: CleanupExpiredInbox :execrows
DELETE FROM search.inbox
WHERE (source, event_type, id) IN (
    SELECT i.source, i.event_type, i.id
    FROM search.inbox i
    WHERE i.received_at < $1::timestamptz
    ORDER BY i.received_at ASC, i.source COLLATE "C" ASC, i.event_type COLLATE "C" ASC, i.id COLLATE "C" ASC
    LIMIT $2
);

-- name: CleanupExpiredActivities :execrows
DELETE FROM search.activities
WHERE (source, id) IN (
    SELECT a.source, a.id
    FROM search.activities a
    WHERE a.day < $1::text::date
    ORDER BY a.day ASC, a.source COLLATE "C" ASC, a.id COLLATE "C" ASC
    LIMIT $2
);

-- name: GetIndexRevision :one
SELECT
  COALESCE((SELECT ready FROM search.state WHERE id = true), false)::boolean AS ready,
  (SELECT count(*) FROM search.documents)::bigint AS doc_count,
  COALESCE((SELECT sum(revision) FROM search.documents), 0)::bigint AS doc_rev_sum,
  COALESCE((SELECT bit_xor(hashtextextended(source || ':' || kind || ':' || id || ':' || revision::text, 0)) FROM search.documents), 0)::bigint AS doc_digest,
  (SELECT count(*) FROM search.activities)::bigint AS act_count,
  COALESCE((SELECT sum(revision) FROM search.activities), 0)::bigint AS act_rev_sum,
  COALESCE((SELECT bit_xor(hashtextextended(source || ':' || id || ':' || day::text || ':' || revision::text, 0)) FROM search.activities), 0)::bigint AS act_digest;
