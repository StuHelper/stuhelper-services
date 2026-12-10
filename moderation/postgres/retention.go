package postgres

import (
	"context"
	"time"

	m "github.com/StuHelper/stuhelper-services/moderation"
	"github.com/StuHelper/stuhelper-services/moderation/postgres/internal/db"
	"github.com/jackc/pgx/v5"
)

var _ m.MaintenanceRepository = (*Repository)(nil)

func (r *Repository) CleanupRetention(ctx context.Context, now time.Time, batchLimit int) (m.CleanupResult, error) {
	var out m.CleanupResult
	if batchLimit == 0 {
		batchLimit = 200
	}
	if batchLimit < 1 || batchLimit > 500 {
		return out, m.ErrInput
	}
	if r == nil || r.Pool == nil {
		return out, m.ErrUnavailable
	}
	now = now.UTC()
	tx, err := r.Pool.Begin(ctx)
	if err != nil {
		return m.CleanupResult{}, safe(err)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	if err = q.SetLocalTimeZoneUTC(ctx); err != nil {
		return out, safe(err)
	}

	n, err := q.PruneExpiredReplays(ctx, db.PruneExpiredReplaysParams{Column1: now, Limit: int32(batchLimit)})
	if err != nil {
		return m.CleanupResult{}, safe(err)
	}
	out.ReplaysDeleted = int(n)

	n, err = q.PruneExpiredSubmissionLimits(ctx, db.PruneExpiredSubmissionLimitsParams{Column1: now, Limit: int32(batchLimit)})
	if err != nil {
		return m.CleanupResult{}, safe(err)
	}
	out.LimitsDeleted = int(n)

	n, err = q.PruneExpiredOutbox(ctx, db.PruneExpiredOutboxParams{Column1: now, Column2: int32(batchLimit)})
	if err != nil {
		return m.CleanupResult{}, safe(err)
	}
	out.OutboxDeleted = int(n)

	auditDel, err := q.CleanupTaskAudit(ctx, db.CleanupTaskAuditParams{Column1: now, Column2: int32(batchLimit)})
	if err != nil {
		return m.CleanupResult{}, safe(err)
	}
	out.AuditDeleted = int(auditDel)

	thDel, err := q.CleanupTeacherHomepageComplaints(ctx, db.CleanupTeacherHomepageComplaintsParams{Column1: now, Column2: int32(batchLimit)})
	if err != nil {
		return m.CleanupResult{}, safe(err)
	}
	out.TeacherHomepageComplaintsDeleted = int(thDel)

	rcDel, err := q.PruneResourceComplaints(ctx, int32(batchLimit))
	if err != nil {
		return out, safe(err)
	}
	out.ResourceComplaintsDeleted = int(rcDel)

	if err = tx.Commit(ctx); err != nil {
		return m.CleanupResult{}, safe(err)
	}
	return out, nil
}

func (r *Repository) HealthSnapshot(ctx context.Context, now time.Time) (m.HealthSnapshot, error) {
	var out m.HealthSnapshot
	if r == nil || r.Pool == nil {
		return out, m.ErrUnavailable
	}
	now = now.UTC()
	tx, err := r.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return out, safe(err)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)

	tm, err := q.GetTaskHealthMetrics(ctx, now)
	if err != nil {
		return out, safe(err)
	}
	out.DecidedReadyCount = int(tm.DecidedReadyCount)
	out.FailedManualCount = int(tm.FailedManualCount)
	if tm.HasOldestDecided {
		at := tm.OldestDecidedAt.UTC()
		out.OldestDecidedAt = &at
	}

	om, err := q.GetOutboxHealthMetrics(ctx)
	if err != nil {
		return out, safe(err)
	}
	out.OutboxPendingCount = int(om.PendingCount)
	if om.HasOldestOutbox {
		at := om.OldestOutboxAt.UTC()
		out.OldestOutboxAt = &at
	}

	fs, err := q.GetFeedbackStats(ctx)
	if err != nil {
		return out, safe(err)
	}
	out.FeedbackActiveCount = int(fs.ActiveCount)
	out.FeedbackActiveBytes = fs.ActiveBytes
	out.FeedbackTombstoneCount = int(fs.TombstoneCount)

	if err = tx.Commit(ctx); err != nil {
		return out, safe(err)
	}
	return out, nil
}
