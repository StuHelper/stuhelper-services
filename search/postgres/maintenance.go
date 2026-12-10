package postgres

import (
	"context"
	"time"

	s "github.com/StuHelper/stuhelper-services/search"
	"github.com/StuHelper/stuhelper-services/search/internal/activityday"
	"github.com/StuHelper/stuhelper-services/search/postgres/internal/db"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultCleanupLimit   = 1000
	maxCleanupLimit       = 1000
	defaultCleanupTimeout = 3 * time.Second
	maxCleanupTimeout     = 3 * time.Second
	minInboxRetention     = 24 * time.Hour
)

// Maintenance executes bounded retention cleanup using a dedicated least-privilege database role.
type Maintenance struct {
	Pool *pgxpool.Pool
	Now  func() time.Time
}

func (m *Maintenance) nowUTC() time.Time {
	if m != nil && m.Now != nil {
		return m.Now().UTC()
	}
	return time.Now().UTC()
}

// CheckPermissions verifies that the maintenance connection holds only SELECT/DELETE on inbox and activities.
func (m *Maintenance) CheckPermissions(ctx context.Context) error {
	if m == nil || m.Pool == nil {
		return s.ErrUnavailable
	}
	q := db.New(m.Pool)
	unsafe, e := q.CheckMaintenanceRoleUnsafe(ctx)
	if e != nil || unsafe {
		return s.ErrUnavailable
	}
	for _, table := range []string{"search.inbox", "search.activities"} {
		row, err := q.CheckMaintenanceTablePrivs(ctx, table)
		if err != nil || !row.Allowed || row.Forbidden {
			return s.ErrUnavailable
		}
	}
	for _, table := range []string{"search.documents", "search.state"} {
		anyPriv, err := q.CheckMaintenanceAnyTablePriv(ctx, table)
		if err != nil || anyPriv {
			return s.ErrUnavailable
		}
	}
	crossSchema, e := q.CheckMaintenanceCrossSchema(ctx)
	if e != nil || crossSchema {
		return s.ErrUnavailable
	}
	return nil
}

// Cleanup deletes expired inbox receipts and historical activity rows strictly before the cutoffs in bounded batches.
func (m *Maintenance) Cleanup(ctx context.Context, opts s.CleanupOptions) (s.CleanupResult, error) {
	if m == nil || m.Pool == nil {
		return s.CleanupResult{}, s.ErrUnavailable
	}
	if opts.InboxBefore.IsZero() && opts.ActivityBeforeDay == "" {
		return s.CleanupResult{}, s.ErrInput
	}
	limit := opts.Limit
	if limit == 0 {
		limit = defaultCleanupLimit
	}
	if limit < 1 || limit > maxCleanupLimit {
		return s.CleanupResult{}, s.ErrInput
	}
	timeout := opts.Timeout
	if timeout == 0 {
		timeout = defaultCleanupTimeout
	}
	if timeout <= 0 || timeout > maxCleanupTimeout {
		return s.CleanupResult{}, s.ErrInput
	}
	now := m.nowUTC()
	if !opts.InboxBefore.IsZero() && opts.InboxBefore.UTC().After(now.Add(-minInboxRetention)) {
		return s.CleanupResult{}, s.ErrInput
	}
	if opts.ActivityBeforeDay != "" {
		day, err := time.Parse(time.DateOnly, opts.ActivityBeforeDay)
		if err != nil || day.Format(time.DateOnly) != opts.ActivityBeforeDay {
			return s.CleanupResult{}, s.ErrInput
		}
		earliestWindowStart, _ := activityday.Window(now, activityday.MaxWindowDays)
		if opts.ActivityBeforeDay > activityday.Date(earliestWindowStart) {
			return s.CleanupResult{}, s.ErrInput
		}
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	tx, e := m.Pool.Begin(ctx)
	if e != nil {
		return s.CleanupResult{}, safe(e)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	if e = q.AcquireAdvisoryXactLockShared(ctx, 726391840130); e != nil {
		return s.CleanupResult{}, safe(e)
	}
	var res s.CleanupResult
	if !opts.InboxBefore.IsZero() {
		n, err := q.CleanupExpiredInbox(ctx, db.CleanupExpiredInboxParams{
			Column1: opts.InboxBefore.UTC(),
			Limit:   int32(limit),
		})
		if err != nil {
			return s.CleanupResult{}, safe(err)
		}
		res.DeletedInbox = n
	}
	if opts.ActivityBeforeDay != "" {
		n, err := q.CleanupExpiredActivities(ctx, db.CleanupExpiredActivitiesParams{
			Column1: opts.ActivityBeforeDay,
			Limit:   int32(limit),
		})
		if err != nil {
			return s.CleanupResult{}, safe(err)
		}
		res.DeletedActivities = n
	}
	if e = tx.Commit(ctx); e != nil {
		return s.CleanupResult{}, safe(e)
	}
	return res, nil
}
