-- name: AcquireAdvisoryXactLock :exec
SELECT pg_advisory_xact_lock(hashtextextended($1::text, 0));

-- name: SetLocalTimeZoneUTC :exec
SET LOCAL TIME ZONE 'UTC';

-- name: GetTask :one
SELECT data FROM moderation.tasks WHERE id = $1;

-- name: ListAppealPredecessors :many
SELECT DISTINCT (data->'submission'->>'previous_task_id')::text AS prev_id
FROM moderation.tasks
WHERE kind = 'appeal'
  AND (data->'submission'->>'previous_task_id') = ANY($1::text[]);

-- name: GetActiveTask :one
SELECT data
FROM moderation.tasks
WHERE owner = $1 AND object_id = $2 AND kind = $3 AND state IN ('waiting', 'decided');

-- name: UpsertTask :exec
INSERT INTO moderation.tasks(
    id, owner, school_id, object_id, kind, state,
    next_attempt, lease_until, created_at, updated_at,
    content_owner, content_kind, data
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
ON CONFLICT (id) DO UPDATE SET
    owner = EXCLUDED.owner,
    school_id = EXCLUDED.school_id,
    object_id = EXCLUDED.object_id,
    kind = EXCLUDED.kind,
    state = EXCLUDED.state,
    next_attempt = EXCLUDED.next_attempt,
    lease_until = EXCLUDED.lease_until,
    created_at = EXCLUDED.created_at,
    updated_at = EXCLUDED.updated_at,
    content_owner = EXCLUDED.content_owner,
    content_kind = EXCLUDED.content_kind,
    data = EXCLUDED.data;

-- name: ListReadyTasks :many
SELECT data
FROM moderation.tasks
WHERE state = 'decided' AND next_attempt <= $1::timestamptz AND lease_until <= $1::timestamptz
ORDER BY next_attempt, id
LIMIT $2;

-- name: GetPolicy :one
SELECT data FROM moderation.policies WHERE school_id = $1 AND kind = $2;

-- name: UpsertPolicy :exec
INSERT INTO moderation.policies(school_id, kind, data)
VALUES ($1, $2, $3)
ON CONFLICT (school_id, kind) DO UPDATE SET data = EXCLUDED.data;

-- name: GetReplay :one
SELECT data FROM moderation.replays WHERE key = $1;

-- name: UpsertReplay :exec
INSERT INTO moderation.replays(key, until, data)
VALUES ($1, $2, $3)
ON CONFLICT (key) DO UPDATE SET until = EXCLUDED.until, data = EXCLUDED.data;

-- name: NotifyOutbox :exec
SELECT pg_notify('moderation_outbox', '');

-- name: ListPendingOutbox :many
SELECT o.payload
FROM moderation.outbox_events o
WHERE o.status = 'pending'
  AND o.next_attempt_at <= clock_timestamp()
  AND NOT (o.aggregate_id = ANY($2::text[]))
  AND NOT EXISTS (
      SELECT 1
      FROM moderation.outbox_events earlier
      WHERE earlier.aggregate_id = o.aggregate_id
        AND earlier.seq < o.seq
        AND (
            earlier.status IN ('delivering', 'dead_letter')
            OR (earlier.status = 'pending' AND earlier.next_attempt_at > clock_timestamp())
        )
  )
ORDER BY o.aggregate_id, o.revision, (o.payload->>'id')
LIMIT $1;

-- name: ConfirmOutbox :execrows
UPDATE moderation.outbox_events
SET status = 'delivered',
    sent_at = COALESCE(sent_at, clock_timestamp()),
    lease_owner = NULL,
    lease_until = NULL
WHERE (payload->>'id' = $1::text OR id::text = $1::text)
  AND (status IN ('pending', 'delivered') OR (status = 'delivering' AND (lease_until IS NULL OR lease_until <= clock_timestamp())));

-- name: CheckRuntimeUnsafe :one
SELECT (
    rolsuper OR rolcreaterole OR rolcreatedb OR rolbypassrls
    OR has_schema_privilege(current_user, 'moderation', 'CREATE')
    OR has_database_privilege(current_user, current_database(), 'CREATE')
    OR pg_has_role(current_user, 'pg_read_all_data', 'MEMBER')
    OR pg_has_role(current_user, 'pg_write_all_data', 'MEMBER')
    OR has_table_privilege(current_user, 'moderation.audit', 'UPDATE')
    OR has_table_privilege(current_user, 'moderation.audit', 'DELETE')
    OR has_table_privilege(current_user, 'moderation.audit', 'TRUNCATE')
    OR EXISTS (
        SELECT 1 FROM pg_catalog.pg_namespace
        WHERE nspname NOT IN ('moderation', 'notifications', 'favorites', 'information_query', 'search', 'public', 'information_schema')
          AND nspname NOT LIKE 'pg_%'
          AND has_schema_privilege(current_user, oid, 'USAGE')
    )
)::boolean AS unsafe
FROM pg_catalog.pg_roles
WHERE rolname = current_user;

-- name: IncrementSubmissionLimit :one
INSERT INTO moderation.submission_limits(owner_key, started_at, used)
VALUES ($1, $2::timestamptz, 1)
ON CONFLICT (owner_key) DO UPDATE SET
    started_at = CASE WHEN moderation.submission_limits.started_at <= $2::timestamptz - interval '1 minute' THEN $2::timestamptz ELSE moderation.submission_limits.started_at END,
    used = CASE WHEN moderation.submission_limits.started_at <= $2::timestamptz - interval '1 minute' THEN 1 ELSE moderation.submission_limits.used + 1 END
WHERE moderation.submission_limits.started_at <= $2::timestamptz - interval '1 minute'
   OR moderation.submission_limits.used < 10
RETURNING used;

-- name: GetSubmissionLimitStartedAt :one
SELECT started_at FROM moderation.submission_limits WHERE owner_key = $1;

-- name: ListTaskAccessReferences :many
SELECT id, school_id, owner, content_owner
FROM moderation.tasks
WHERE id = ANY($1::text[])
ORDER BY id;

-- name: ListPendingResourceComplaintPurges :many
SELECT task_id
FROM moderation.resource_complaint_purges
ORDER BY task_id
LIMIT least(greatest($1::integer, 0), 100);

-- name: DeleteResourceComplaintPurge :exec
DELETE FROM moderation.resource_complaint_purges WHERE task_id = $1;

-- name: PruneExpiredReplays :execrows
DELETE FROM moderation.replays
WHERE key IN (
    SELECT r.key FROM moderation.replays r
    WHERE r.until IS NOT NULL AND r.until <= $1::timestamptz
    ORDER BY r.until, r.key
    LIMIT $2
    FOR UPDATE SKIP LOCKED
);

-- name: PruneExpiredSubmissionLimits :execrows
DELETE FROM moderation.submission_limits
WHERE owner_key IN (
    SELECT l.owner_key FROM moderation.submission_limits l
    WHERE l.started_at <= $1::timestamptz - interval '24 hours'
    ORDER BY l.started_at, l.owner_key
    LIMIT $2
    FOR UPDATE SKIP LOCKED
);

-- name: PruneExpiredOutbox :one
SELECT moderation.prune_delivered_outbox($1::timestamptz - interval '90 days', $2::integer)::bigint AS deleted;

-- name: CleanupTaskAudit :one
SELECT moderation.cleanup_task_audit(LEAST($1::timestamptz, current_timestamp) - interval '12 months', $2::integer)::integer AS deleted;

-- name: CleanupTeacherHomepageComplaints :one
SELECT moderation.cleanup_teacher_homepage_complaints(LEAST($1::timestamptz, current_timestamp) - interval '12 months', $2::integer)::integer AS deleted;

-- name: PruneResourceComplaints :one
SELECT moderation.prune_resource_complaints($1::integer)::integer AS deleted;

-- name: GetTaskHealthMetrics :one
SELECT
    (count(*) FILTER (WHERE state = 'decided' AND next_attempt <= $1::timestamptz AND lease_until <= $1::timestamptz))::bigint AS decided_ready_count,
    (min(COALESCE((data->>'decided_at')::timestamptz, (data->>'created_at')::timestamptz)) FILTER (WHERE state = 'decided') IS NOT NULL)::boolean AS has_oldest_decided,
    COALESCE(min(COALESCE((data->>'decided_at')::timestamptz, (data->>'created_at')::timestamptz)) FILTER (WHERE state = 'decided'), '0001-01-01 00:00:00Z'::timestamptz)::timestamptz AS oldest_decided_at,
    (count(*) FILTER (WHERE state = 'failed'))::bigint AS failed_manual_count
FROM moderation.tasks;

-- name: GetOutboxHealthMetrics :one
SELECT
    count(*)::bigint AS pending_count,
    (min(COALESCE((payload->>'time')::timestamptz, created_at)) IS NOT NULL)::boolean AS has_oldest_outbox,
    COALESCE(min(COALESCE((payload->>'time')::timestamptz, created_at)), '0001-01-01 00:00:00Z'::timestamptz)::timestamptz AS oldest_outbox_at
FROM moderation.outbox_events
WHERE status = 'pending';

-- name: GetFeedbackStats :one
SELECT active_count, active_bytes, tombstone_count
FROM moderation.feedback_stats
WHERE singleton;

-- name: GetAuditRetentionEpochAndNow :one
SELECT revision, transaction_timestamp()::timestamptz AS now_ts
FROM moderation.audit_retention
WHERE singleton;

-- name: GetCurrentSnapshotText :one
SELECT pg_current_snapshot()::text AS snapshot;

-- name: ReadAuditRecords :many
SELECT a.id, a.actor, a.target, a.action, a.school, a.group_id, a.module, a.reason, a.result, a.time
FROM moderation.audit a
WHERE pg_visible_in_snapshot(a.recorded_xid, ($1::text)::pg_snapshot)
  AND EXISTS (
      SELECT 1 FROM jsonb_to_recordset($2::jsonb) AS s(school text, "group" text, module text)
      WHERE (s.school = '*' OR a.school = s.school)
        AND (s."group" = '*' OR a.group_id = s."group")
        AND (s.module = '*' OR a.module = s.module)
  )
  AND ($3::text = '' OR a.actor = $3::text)
  AND ($4::text = '' OR a.target = $4::text)
  AND ($5::text = '' OR a.action = $5::text)
  AND (NOT $6::boolean OR a.time >= $7::timestamptz)
  AND a.time < $8::timestamptz
  AND (NOT $9::boolean OR (a.time <= $10::timestamptz AND (a.time, 'moderation' COLLATE "C", a.id COLLATE "C") < ($10::timestamptz, $11::text COLLATE "C", $12::text COLLATE "C")))
ORDER BY a.time DESC, a.id COLLATE "C" DESC
LIMIT $13;

-- name: InsertAudit :exec
INSERT INTO moderation.audit(id, time, actor, target, action, school, reason, result, data)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9);

-- name: GetFeedback :one
SELECT data FROM moderation.feedback WHERE id = $1;

-- name: FindFeedbackByDedupe :one
SELECT data FROM moderation.feedback WHERE dedupe = $1;

-- name: FindFeedbackTombstoneByDedupe :one
SELECT id FROM moderation.feedback_tombstones WHERE dedupe = $1;

-- name: UpsertFeedback :exec
INSERT INTO moderation.feedback(
    id, dedupe, sender, state, assignee, suspicious,
    ready, received_at, closed_at, bytes, data
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
ON CONFLICT (id) DO UPDATE SET
    state = EXCLUDED.state,
    assignee = EXCLUDED.assignee,
    suspicious = EXCLUDED.suspicious,
    ready = EXCLUDED.ready,
    closed_at = EXCLUDED.closed_at,
    data = EXCLUDED.data;

-- name: GetFeedbackUsageCounts :one
SELECT
    (CASE WHEN tombstone_count >= 1000000 THEN 100000 ELSE active_count END)::bigint AS effective_count,
    active_bytes
FROM moderation.feedback_stats
WHERE singleton;

-- name: CountFeedbackBySenderSince :one
SELECT count(*)::bigint
FROM moderation.feedback
WHERE sender = $1 AND received_at >= $2::timestamptz;

-- name: InsertFeedbackAudit :exec
INSERT INTO moderation.audit(id, time, data, actor, target, action, school, result)
VALUES ($1, $2, $3, $4, $5, $6, '*', 'success');

-- name: GetFeedbackReceipt :one
SELECT hash, data FROM moderation.feedback_receipts WHERE key = $1;

-- name: InsertFeedbackReceipt :exec
INSERT INTO moderation.feedback_receipts(key, hash, target, data, created_at)
VALUES ($1, $2, $3, $4, $5);

-- name: ListExpiredFeedback :many
SELECT data
FROM moderation.feedback
WHERE closed_at + interval '12 months' <= $1::timestamptz
ORDER BY closed_at, id
LIMIT $2;

-- name: InsertFeedbackTombstoneFromActive :exec
INSERT INTO moderation.feedback_tombstones(id, dedupe)
SELECT f.id, f.dedupe FROM moderation.feedback f WHERE f.id = $1
ON CONFLICT DO NOTHING;

-- name: DeleteFeedback :exec
DELETE FROM moderation.feedback WHERE id = $1;

-- name: PruneExpiredFeedbackReceipts :exec
DELETE FROM moderation.feedback_receipts
WHERE key IN (
    SELECT fr.key FROM moderation.feedback_receipts fr
    WHERE fr.created_at < $1::timestamptz - interval '12 months'
    ORDER BY fr.created_at
    LIMIT $2
);

-- name: CleanupFeedbackAudit :exec
SELECT moderation.cleanup_feedback_audit();

-- name: GetFeedbackCursor :one
SELECT validity, uid FROM moderation.feedback_cursors WHERE mailbox = $1;

-- name: AdvanceFeedbackCursor :exec
INSERT INTO moderation.feedback_cursors(mailbox, validity, uid)
VALUES ($1, $2, $3)
ON CONFLICT (mailbox) DO UPDATE SET
    validity = EXCLUDED.validity,
    uid = CASE WHEN moderation.feedback_cursors.validity = EXCLUDED.validity THEN greatest(moderation.feedback_cursors.uid, EXCLUDED.uid) ELSE EXCLUDED.uid END;

-- name: GetQueueSummary :one
SELECT
    (count(*) FILTER (WHERE state = 'waiting'))::bigint AS waiting,
    (count(*) FILTER (WHERE state = 'decided'))::bigint AS decided,
    (count(*) FILTER (WHERE state = 'failed'))::bigint AS failed,
    (count(*) FILTER (WHERE state = 'waiting' AND content_kind = 'course'))::bigint AS waiting_course,
    (count(*) FILTER (WHERE state = 'waiting' AND content_kind = 'mentor'))::bigint AS waiting_mentor,
    (count(*) FILTER (WHERE state = 'waiting' AND content_kind = 'reply'))::bigint AS waiting_reply,
    (count(*) FILTER (WHERE state = 'waiting' AND content_kind = 'resource'))::bigint AS waiting_resource,
    (count(*) FILTER (WHERE state = 'waiting' AND content_kind = 'teacher_homepage'))::bigint AS waiting_teacher_homepage,
    (count(*) FILTER (WHERE state = 'waiting' AND kind = 'review'))::bigint AS waiting_review,
    (count(*) FILTER (WHERE state = 'waiting' AND kind = 'report'))::bigint AS waiting_report,
    (count(*) FILTER (WHERE state = 'waiting' AND kind = 'edit_request'))::bigint AS waiting_edit_request,
    (count(*) FILTER (WHERE state = 'waiting' AND kind = 'delete_request'))::bigint AS waiting_delete_request,
    (count(*) FILTER (WHERE state = 'waiting' AND kind = 'appeal'))::bigint AS waiting_appeal,
    (
        SELECT COALESCE(jsonb_object_agg(category, total), '{}'::jsonb)
        FROM (
            SELECT COALESCE(NULLIF(t2.data#>>'{decision,category}', ''), NULLIF(t2.data#>>'{submission,category}', '')) AS category,
                   count(*) AS total
            FROM moderation.tasks t2
            WHERE t2.school_id = $1 AND ($2::boolean OR t2.content_kind <> 'teacher_homepage')
              AND t2.state = 'waiting'
              AND COALESCE(NULLIF(t2.data#>>'{decision,category}', ''), NULLIF(t2.data#>>'{submission,category}', '')) IS NOT NULL
            GROUP BY category
        ) AS category_counts
    )::jsonb AS category_counts
FROM moderation.tasks t1
WHERE t1.school_id = $1 AND ($2::boolean OR t1.content_kind <> 'teacher_homepage');

-- name: ListRelatedWaitingCounts :many
SELECT object_id, count(*)::bigint AS total
FROM moderation.tasks
WHERE school_id = $1 AND state = 'waiting' AND object_id = ANY($2::text[])
GROUP BY object_id;

-- name: ListWaitingReportsByObject :many
SELECT data
FROM moderation.tasks
WHERE school_id = $1
  AND object_id = $2
  AND kind = 'report'
  AND state = 'waiting'
  AND id <> $3
  AND CASE WHEN content_kind = 'teacher_homepage' THEN (data->>'object_revision')::bigint = $4::bigint
           ELSE COALESCE((data->>'object_revision')::bigint, 0) <= $4::bigint END
ORDER BY id ASC;

-- name: HasDecidedTaskOnObject :one
SELECT EXISTS (
    SELECT 1 FROM moderation.tasks
    WHERE school_id = $1 AND object_id = $2 AND state = 'decided' AND id <> $3
)::boolean AS exists;
