-- name: AcquireAdvisoryLock :exec
SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0));

-- name: AcquireSettingsLock :exec
SELECT pg_advisory_xact_lock(hashtext('notifications.settings_revisions'));

-- name: HasSchemaUsage :one
SELECT has_schema_privilege(current_user, 'notifications', 'USAGE')::boolean;

-- name: CheckRuntimeUnsafePrivileges :one
SELECT (
    rolsuper OR rolcreaterole OR rolcreatedb
    OR has_schema_privilege(current_user, 'notifications', 'CREATE')
    OR has_table_privilege(current_user, 'notifications.inbox', 'UPDATE,DELETE,TRUNCATE')
    OR has_table_privilege(current_user, 'notifications.revisions', 'DELETE,TRUNCATE')
    OR has_table_privilege(current_user, 'notifications.like_subjects', 'UPDATE,DELETE,TRUNCATE')
    OR has_table_privilege(current_user, 'notifications.closed_owners', 'UPDATE,DELETE,TRUNCATE')
    OR has_table_privilege(current_user, 'notifications.settings_revisions', 'UPDATE,DELETE,TRUNCATE')
    OR EXISTS (SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = 'notifications' AND pg_has_role(current_user, nspowner, 'USAGE'))
    OR EXISTS (SELECT 1 FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace ns ON ns.oid = c.relnamespace WHERE ns.nspname = 'notifications' AND pg_has_role(current_user, c.relowner, 'USAGE'))
)::boolean
FROM pg_catalog.pg_roles
WHERE rolname = current_user;

-- name: HasTableReadWrite :one
SELECT (has_table_privilege(current_user, $1::text, 'SELECT') AND has_table_privilege(current_user, $1::text, 'INSERT'))::boolean;

-- name: HasTablePrivilege :one
SELECT has_table_privilege(current_user, $1::text, $2::text)::boolean;

-- name: HasFunctionExecute :one
SELECT has_function_privilege(current_user, $1::text, 'EXECUTE')::boolean;

-- name: IsOwnerClosed :one
SELECT EXISTS(SELECT 1 FROM notifications.closed_owners WHERE owner = $1);

-- name: GetPreferencesForUpdate :one
SELECT reply_enabled, like_enabled
FROM notifications.preferences
WHERE owner = $1
FOR UPDATE;

-- name: GetOwnerPreferencesWithClosed :one
SELECT
    EXISTS(SELECT 1 FROM notifications.closed_owners c WHERE c.owner = $1)::boolean AS closed,
    COALESCE(p.reply_enabled, true)::boolean AS reply_enabled,
    COALESCE(p.like_enabled, true)::boolean AS like_enabled
FROM (VALUES(1)) AS v(n)
LEFT JOIN notifications.preferences p ON p.owner = $1;

-- name: UpsertPreferences :exec
INSERT INTO notifications.preferences(owner, reply_enabled, like_enabled)
VALUES($1, $2, $3)
ON CONFLICT(owner) DO UPDATE SET
    reply_enabled = EXCLUDED.reply_enabled,
    like_enabled = EXCLUDED.like_enabled;

-- name: GetDeliveryReceipt :one
SELECT fingerprint, result
FROM notifications.inbox
WHERE source = $1 AND event_id = $2;

-- name: EnsureRevisionRow :exec
INSERT INTO notifications.revisions(source, subject, revision, interaction_title_key)
VALUES($1, $2, 0, $3)
ON CONFLICT DO NOTHING;

-- name: GetRevisionForUpdate :one
SELECT revision, interaction_title_key
FROM notifications.revisions
WHERE source = $1 AND subject = $2
FOR UPDATE;

-- name: SetRevisionInteractionTitleKey :exec
UPDATE notifications.revisions
SET interaction_title_key = $3
WHERE source = $1 AND subject = $2;

-- name: UpdateRevisionNumber :exec
UPDATE notifications.revisions
SET revision = $3
WHERE source = $1 AND subject = $2;

-- name: InsertLikeSubject :execrows
INSERT INTO notifications.like_subjects(owner, source, subject)
VALUES($1, $2, $3)
ON CONFLICT DO NOTHING;

-- name: InsertInboxReceipt :exec
INSERT INTO notifications.inbox(source, event_id, subject, revision, fingerprint, result, consumed_at)
VALUES($1, $2, $3, $4, $5, $6, $7);

-- name: FindAggregatableInteractionItem :one
SELECT id::text AS id
FROM notifications.items
WHERE owner = $1
  AND type = 'interaction'
  AND source_module = $2
  AND target_kind = $3
  AND target_id = $4
  AND title_key = $5
  AND title_params = $6
  AND created_at > $7
  AND read_at IS NULL
ORDER BY created_at DESC, id DESC
LIMIT 1
FOR UPDATE;

-- name: IncrementItemCount :exec
UPDATE notifications.items
SET count = count + 1, updated_at = GREATEST(updated_at, $2)
WHERE id = $1::uuid;

-- name: InsertNotificationItem :exec
INSERT INTO notifications.items(id, owner, box, type, source_module, target_kind, target_id, title_key, title_params, created_at, updated_at)
VALUES($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10, $10);

-- name: ListUnreadSummaryGroups :many
SELECT box, type, count(*)::bigint AS cnt
FROM notifications.items
WHERE owner = $1 AND read_at IS NULL AND created_at > $2
GROUP BY box, type;

-- name: MarkNotificationRead :one
WITH updated AS (
    UPDATE notifications.items i0
    SET read_at = greatest($3::timestamptz, i0.created_at)
    WHERE i0.owner = $1 AND i0.id = $2::uuid AND i0.read_at IS NULL AND i0.created_at > $4
    RETURNING i0.id
)
SELECT (
    EXISTS(SELECT 1 FROM updated)
    OR EXISTS(SELECT 1 FROM notifications.items i WHERE i.owner = $1 AND i.id = $2::uuid AND i.read_at > $5)
)::boolean;

-- name: DeleteNotificationItem :one
DELETE FROM notifications.items
WHERE owner = $1 AND id = $2::uuid
RETURNING id::text;

-- name: GetClosedOwnerID :one
SELECT closure_id FROM notifications.closed_owners WHERE owner = $1;

-- name: InsertClosedOwner :exec
INSERT INTO notifications.closed_owners(owner, closure_id, closed_at)
VALUES($1, $2, $3);

-- name: DeleteOwnerItems :exec
DELETE FROM notifications.items WHERE owner = $1;

-- name: DeleteOwnerPreferences :exec
DELETE FROM notifications.preferences WHERE owner = $1;

-- name: CleanupExpiredItems :execrows
WITH expired_read AS (
    SELECT i1.id, i1.read_at - $1::timestamptz AS overdue_order
    FROM notifications.items i1
    WHERE i1.read_at <= $1::timestamptz
    ORDER BY i1.read_at, i1.id
    LIMIT $3
    FOR UPDATE SKIP LOCKED
), expired_unread AS (
    SELECT i2.id, i2.created_at - $2::timestamptz AS overdue_order
    FROM notifications.items i2
    WHERE i2.read_at IS NULL AND i2.created_at <= $2::timestamptz
    ORDER BY i2.created_at, i2.id
    LIMIT $3
    FOR UPDATE SKIP LOCKED
), expired AS (
    SELECT id FROM (SELECT * FROM expired_read UNION ALL SELECT * FROM expired_unread) candidates
    ORDER BY overdue_order, id
    LIMIT $3
)
DELETE FROM notifications.items USING expired WHERE items.id = expired.id;

-- name: GetExpiredItemsStats :one
SELECT count(*)::bigint AS expired_count, min(created_at)::timestamptz AS oldest_at
FROM notifications.items
WHERE read_at <= $1 OR (read_at IS NULL AND created_at <= $2);

-- name: EstimateTableReltuples :one
SELECT c.reltuples::float8
FROM pg_catalog.pg_class c
JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
WHERE n.nspname = 'notifications' AND c.relname = $1::text;

-- name: CountInboxBounded :one
SELECT count(*)::bigint FROM (SELECT 1 FROM notifications.inbox LIMIT 100000) s;

-- name: CountRevisionsBounded :one
SELECT count(*)::bigint FROM (SELECT 1 FROM notifications.revisions LIMIT 100000) s;

-- name: MarkClosureCompleted :one
SELECT notifications.mark_closure_completed($1::text, $2::text, $3::timestamptz)::boolean;

-- name: PruneClosureMarkers :one
SELECT notifications.prune_closure_markers($1::integer)::bigint;

-- name: PruneInboxDetails :one
SELECT notifications.prune_inbox_details($1::integer)::bigint;

-- Settings
-- name: InitializeSettings :exec
INSERT INTO notifications.settings_revisions
    (revision, read_retention_seconds, unread_retention_seconds, aggregation_seconds, actor, request_digest)
VALUES (1, $1, $2, $3, '', '')
ON CONFLICT (revision) DO NOTHING;

-- name: GetCurrentSettings :one
SELECT revision, read_retention_seconds, unread_retention_seconds, aggregation_seconds
FROM notifications.settings_revisions
ORDER BY revision DESC
LIMIT 1;

-- name: GetSettingsByRequestDigest :one
SELECT revision, read_retention_seconds, unread_retention_seconds, aggregation_seconds
FROM notifications.settings_revisions
WHERE actor = $1 AND request_digest = $2;

-- name: InsertSettingsRevision :exec
INSERT INTO notifications.settings_revisions
    (revision, read_retention_seconds, unread_retention_seconds, aggregation_seconds, actor, request_digest, previous)
VALUES ($1, $2, $3, $4, $5, $6, $7);

-- name: GetMaxSettingsRevision :one
SELECT COALESCE(MAX(revision), 0)::bigint FROM notifications.settings_revisions;

-- name: ListSettingsAudit :many
SELECT revision, actor, occurred_at
FROM notifications.settings_revisions
WHERE revision BETWEEN 2 AND $1
  AND occurred_at >= $2 AND occurred_at < $3
  AND ($4::text = '' OR actor = $4::text)
  AND (occurred_at < $5 OR (occurred_at = $5 AND revision < $6))
ORDER BY occurred_at DESC, revision DESC
LIMIT $7;

-- name: GetOwnerRevision :one
SELECT
  (SELECT count(*) FROM notifications.items AS i WHERE i.owner = $1::text AND ((i.read_at IS NULL AND i.created_at > $3::timestamptz) OR (i.read_at IS NOT NULL AND i.read_at > $2::timestamptz)))::bigint AS item_count,
  (SELECT count(*) FROM notifications.items AS i WHERE i.owner = $1::text AND i.read_at IS NULL AND i.created_at > $3::timestamptz)::bigint AS unread_count,
  COALESCE((SELECT sum(i.count) FROM notifications.items AS i WHERE i.owner = $1::text AND ((i.read_at IS NULL AND i.created_at > $3::timestamptz) OR (i.read_at IS NOT NULL AND i.read_at > $2::timestamptz))), 0)::bigint AS agg_sum,
  COALESCE((SELECT max(i.updated_at) FROM notifications.items AS i WHERE i.owner = $1::text AND ((i.read_at IS NULL AND i.created_at > $3::timestamptz) OR (i.read_at IS NOT NULL AND i.read_at > $2::timestamptz))), 'epoch'::timestamptz)::timestamptz AS latest_updated_at,
  COALESCE((SELECT bit_xor(hashtextextended(i.id::text || ':' || i.count::text || ':' || COALESCE(i.read_at::text, '') || ':' || i.updated_at::text, 0)) FROM notifications.items AS i WHERE i.owner = $1::text AND ((i.read_at IS NULL AND i.created_at > $3::timestamptz) OR (i.read_at IS NOT NULL AND i.read_at > $2::timestamptz))), 0)::bigint AS item_digest,
  COALESCE((SELECT CASE WHEN p.reply_enabled THEN 2 ELSE 0 END + CASE WHEN p.like_enabled THEN 1 ELSE 0 END FROM notifications.preferences AS p WHERE p.owner = $1::text), -1)::bigint AS pref_bits,
  (SELECT count(*) FROM notifications.closed_owners AS c WHERE c.owner = $1::text)::bigint AS closed_count;
