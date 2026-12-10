package postgres

import (
	"context"
	"time"

	iq "github.com/StuHelper/stuhelper-services/informationquery"
	"github.com/StuHelper/stuhelper-services/informationquery/postgres/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Maintenance uses a separate pool with SELECT/DELETE only. Never mount it in HTTP.
// RetentionMonths defaults to 12 calendar months. Hosts configure approved retention.
type Maintenance struct {
	Pool            *pgxpool.Pool
	RetentionMonths int
	Now             func() time.Time
}

// The pruning statement needs a new snapshot after any earlier hold commits.
func beginRetention(ctx context.Context, pool *pgxpool.Pool) (pgx.Tx, error) {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	if err = db.New(tx).AcquireAdvisoryLock(ctx, "information_query.audit_retention"); err != nil {
		_ = tx.Rollback(ctx)
		return nil, err
	}
	return tx, nil
}

const maxPendingStatsSample = 10001

func (m Maintenance) validateCutoff(before time.Time) error {
	months := m.RetentionMonths
	if months == 0 {
		months = 12
	}
	if months < 1 || months > 1200 || before.IsZero() {
		return iq.ErrInvalid
	}
	now := time.Now().UTC()
	if m.Now != nil {
		now = m.Now().UTC()
	}
	if before.After(now.AddDate(0, -months, 0)) {
		return iq.ErrInvalid
	}
	return nil
}

func (m Maintenance) PruneAudit(ctx context.Context, before time.Time, limit int) (int, error) {
	if m.Pool == nil {
		return 0, iq.ErrUnavailable
	}
	if limit < 1 || limit > 1000 {
		return 0, iq.ErrInvalid
	}
	if err := m.validateCutoff(before); err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tx, err := beginRetention(ctx, m.Pool)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	deleted, err := db.New(tx).PruneExpiredAudit(ctx, db.PruneExpiredAuditParams{
		CreatedAt: pgtype.Timestamptz{Time: before.UTC(), Valid: true},
		Limit:     int32(limit),
	})
	if err != nil {
		return 0, err
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, err
	}
	return int(deleted), nil
}

// PendingStats inspects the oldest unpruned audit timestamp and a bounded expired backlog
// count (capped at 10001) using only the maintenance role's read-only SELECT privilege.
func (m Maintenance) PendingStats(ctx context.Context, before time.Time) (oldest time.Time, hasExpired bool, boundedCount int, err error) {
	if m.Pool == nil {
		return time.Time{}, false, 0, iq.ErrUnavailable
	}
	if err = m.validateCutoff(before); err != nil {
		return time.Time{}, false, 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	row, err := db.New(m.Pool).GetPendingAuditStats(ctx, db.GetPendingAuditStatsParams{
		CreatedAt: pgtype.Timestamptz{Time: before.UTC(), Valid: true},
		Limit:     maxPendingStatsSample,
	})
	if err != nil {
		return time.Time{}, false, 0, err
	}
	if row.PendingCount == 0 || !row.OldestAt.Valid {
		return time.Time{}, false, 0, nil
	}
	return row.OldestAt.Time.UTC(), true, int(row.PendingCount), nil
}
