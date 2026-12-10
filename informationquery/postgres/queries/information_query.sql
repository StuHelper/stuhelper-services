-- name: AcquireAdvisoryLock :exec
SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0));

-- name: AppendAudit :one
WITH entry AS (
    INSERT INTO information_query.audit(school, group_id, module, body, created_at, target_scopes)
    VALUES($1, $2, $3, $4, $5, $6)
    RETURNING id
), scopes AS (
    INSERT INTO information_query.audit_scopes(id, school, group_id, module)
    SELECT DISTINCT entry.id, s.school, s."group", s.module
    FROM entry
    CROSS JOIN jsonb_to_recordset($7::jsonb) AS s(school text, "group" text, module text)
    WHERE (s.school, s."group", s.module) <> ($1, $2, $3)
)
SELECT id FROM entry;

-- name: CreateHold :one
INSERT INTO information_query.audit_holds(
    audit_id, request_id, target_account, reason, created_by, review_at, created_at
) VALUES($1, $2, $3, $4, $5, $6, $7)
RETURNING id, audit_id, request_id, target_account, reason, created_by, review_at, created_at, released_at, released_by, release_reason;

-- name: ReleaseHold :one
UPDATE information_query.audit_holds
SET released_at = $2, released_by = $3, release_reason = $4
WHERE id = $1 AND released_at IS NULL
RETURNING id, audit_id, request_id, target_account, reason, created_by, review_at, created_at, released_at, released_by, release_reason;

-- name: GetHoldByID :one
SELECT id, audit_id, request_id, target_account, reason, created_by, review_at, created_at, released_at, released_by, release_reason
FROM information_query.audit_holds
WHERE id = $1;

-- name: ListActiveHolds :many
SELECT id, audit_id, request_id, target_account, reason, created_by, review_at, created_at, released_at, released_by, release_reason
FROM information_query.audit_holds
WHERE released_at IS NULL AND id > $1
ORDER BY id ASC
LIMIT $2;

-- name: PruneExpiredAudit :execrows
WITH expired AS (
    SELECT a.id
    FROM information_query.audit a
    WHERE a.created_at < $1
      AND NOT information_query.audit_is_held(
          a.id,
          COALESCE(a.body->>'request_id', ''),
          CASE WHEN jsonb_typeof(a.body->'targets') = 'array' THEN a.body->'targets' ELSE '[]'::jsonb END
      )
    ORDER BY a.created_at, a.id
    LIMIT $2
)
DELETE FROM information_query.audit a USING expired e WHERE a.id = e.id;

-- name: GetPendingAuditStats :one
WITH bounded AS (
    SELECT created_at
    FROM information_query.audit a
    WHERE created_at < $1
      AND NOT information_query.audit_is_held(
          a.id,
          COALESCE(a.body->>'request_id', ''),
          CASE WHEN jsonb_typeof(a.body->'targets') = 'array' THEN a.body->'targets' ELSE '[]'::jsonb END
      )
    ORDER BY created_at, id
    LIMIT $2
)
SELECT count(*)::bigint AS pending_count, min(created_at)::timestamptz AS oldest_at
FROM bounded;

-- name: ReadAdminSettings :one
SELECT revision::text AS revision, bot_enabled, retention_months, prune_paused
FROM information_query.admin_settings
WHERE singleton;

-- name: GetAdminSettingsRequest :one
SELECT expected_revision, bot_enabled, retention_months, prune_paused
FROM information_query.admin_settings_requests
WHERE actor = $1 AND idempotency_key = $2;

-- name: GetAdminSettingsRevision :one
SELECT revision
FROM information_query.admin_settings
WHERE singleton;

-- name: UpsertAdminSettings :exec
INSERT INTO information_query.admin_settings(singleton, revision, bot_enabled, retention_months, prune_paused)
VALUES (true, $1, $2, $3, $4)
ON CONFLICT (singleton) DO UPDATE SET
    revision = EXCLUDED.revision,
    bot_enabled = EXCLUDED.bot_enabled,
    retention_months = EXCLUDED.retention_months,
    prune_paused = EXCLUDED.prune_paused;

-- name: InsertAdminSettingsRequest :exec
INSERT INTO information_query.admin_settings_requests(actor, idempotency_key, audit_id, expected_revision, bot_enabled, retention_months, prune_paused)
VALUES ($1, $2, $3, $4, $5, $6, $7);
