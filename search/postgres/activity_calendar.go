package postgres

import (
	"context"

	s "github.com/StuHelper/stuhelper-services/search"
	"github.com/StuHelper/stuhelper-services/search/postgres/internal/db"
	"github.com/jackc/pgx/v5/pgxpool"
)

// RollbackActivityCalendar prepares search for a release that uses UTC activity dates.
// After the providers restore their UTC projections, the old release must rebuild its
// index before serving requests.
func RollbackActivityCalendar(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return s.ErrUnavailable
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	if err = q.AcquireAdvisoryXactLock(ctx, 726391840129); err != nil {
		return err
	}
	migrated, err := q.HasActivityCalendarColumn(ctx)
	if err != nil {
		return err
	}
	if !migrated {
		return nil
	}
	if err = switchActivityCalendar(ctx, q, "UTC"); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func switchActivityCalendar(ctx context.Context, q *db.Queries, calendar string) error {
	current, err := q.GetActivityCalendar(ctx)
	if err != nil {
		return err
	}
	if current == calendar {
		return nil
	}
	if err := lock(ctx, q); err != nil {
		return err
	}
	if err := q.DeleteActivityCalendarArchive(ctx, current); err != nil {
		return err
	}
	if err := q.ArchiveActivitiesForCalendar(ctx, current); err != nil {
		return err
	}
	// Source snapshots are authoritative after the switch. Previous rankings use the old calendar.
	if err := q.ClearActivities(ctx); err != nil {
		return err
	}
	if err := q.ClearRankings(ctx); err != nil {
		return err
	}
	return q.ResetStateForCalendar(ctx, calendar)
}
