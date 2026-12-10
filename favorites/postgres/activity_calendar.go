package postgres

import (
	"context"
	_ "embed"
	"time"

	f "github.com/StuHelper/stuhelper-services/favorites"
	"github.com/StuHelper/stuhelper-services/favorites/postgres/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed activity_calendar_init.sql
var initializeCalendar string

//go:embed activity_calendar_switch.sql
var applyCalendar string

// RollbackActivityCalendar restores UTC activity accounting while retaining all
// activity recorded after the switch to Beijing dates. Stop writers and the
// relay before calling this method and resume them with the UTC-aware release.
func RollbackActivityCalendar(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return f.ErrUnavailable
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	if err := q.AcquireStaticAdvisoryXactLock(ctx, 726391840119); err != nil {
		return err
	}
	migrated, err := q.HasShanghaiDayColumn(ctx)
	if err != nil {
		return err
	}
	if migrated {
		if err := switchActivityCalendar(ctx, tx, q, false); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func switchActivityCalendar(ctx context.Context, tx pgx.Tx, q *db.Queries, shanghai bool) error {
	// Lock in write order so no revision can appear between reading the shift
	// ledger and publishing its conversion. DDL and rollback use the same
	// advisory lock.
	if err := q.LockActivityCalendarTables(ctx); err != nil {
		return err
	}
	state, err := q.GetActivityCalendarState(ctx)
	if err != nil || state.ShanghaiDay == shanghai {
		return err
	}
	if !state.CalendarInitialized {
		asOf, err := q.GetTransactionTimestamp(ctx)
		if err != nil {
			return err
		}
		if err := seedActivityCalendar(ctx, tx, q, asOf); err != nil {
			return err
		}
	}
	const utcEvent = "discovery.activity.v1"
	event, replaced, direction := utcEvent, f.ActivityEventType, int64(-1)
	if shanghai {
		event, replaced, direction = f.ActivityEventType, utcEvent, 1
	}
	if err := q.SetSkipActivityCalendarTrack(ctx, "on"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, applyCalendar, direction, event); err != nil {
		return err
	}
	if err := q.SetSkipActivityCalendarTrack(ctx, "off"); err != nil {
		return err
	}
	oversize, err := q.HasOversizeActivityBucket(ctx)
	if err != nil {
		return err
	}
	if oversize {
		return f.ErrUnavailable
	}
	if err := q.MarkSupersededActivityOutbox(ctx, replaced); err != nil {
		return err
	}
	if err := q.UpdateActivityCalendarState(ctx, shanghai); err != nil {
		return err
	}
	return q.NotifyOutbox(ctx, f.OutboxChannel)
}

func seedActivityCalendar(ctx context.Context, tx pgx.Tx, q *db.Queries, asOf time.Time) error {
	if _, err := tx.Exec(ctx, initializeCalendar, asOf); err != nil {
		return err
	}
	return q.BackfillActivitySignedCount(ctx)
}
