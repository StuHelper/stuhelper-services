package postgres

import (
	"context"
	"errors"
	"strconv"

	iq "github.com/StuHelper/stuhelper-services/informationquery"
	"github.com/StuHelper/stuhelper-services/informationquery/postgres/internal/db"
	"github.com/jackc/pgx/v5"
)

func (r Repository) ReadSettings(ctx context.Context) (iq.RuntimeSettings, bool, error) {
	if r.Pool == nil {
		return iq.RuntimeSettings{}, false, iq.ErrUnavailable
	}
	row, err := db.New(r.Pool).ReadAdminSettings(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return iq.RuntimeSettings{}, false, nil
	}
	if err != nil {
		return iq.RuntimeSettings{}, false, err
	}
	return iq.RuntimeSettings{
		Revision:        row.Revision,
		BotEnabled:      row.BotEnabled,
		RetentionMonths: int(row.RetentionMonths),
		PrunePaused:     row.PrunePaused,
	}, true, nil
}

func (r Repository) ReplaceSettings(ctx context.Context, next iq.RuntimeSettings, expected int64, key string, audit iq.Audit) (iq.RuntimeSettings, error) {
	if r.Pool == nil {
		return iq.RuntimeSettings{}, iq.ErrUnavailable
	}
	tx, err := r.Pool.Begin(ctx)
	if err != nil {
		return iq.RuntimeSettings{}, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	queries := db.New(tx)
	// Serialize replacement, including the first write before the singleton row exists.
	if err := queries.AcquireAdvisoryLock(ctx, "information_query.admin_settings"); err != nil {
		return iq.RuntimeSettings{}, err
	}
	savedRow, err := queries.GetAdminSettingsRequest(ctx, db.GetAdminSettingsRequestParams{
		Actor:          audit.Actor,
		IdempotencyKey: key,
	})
	switch {
	case err == nil:
		saved := iq.RuntimeSettings{
			BotEnabled:      savedRow.BotEnabled,
			RetentionMonths: int(savedRow.RetentionMonths),
			PrunePaused:     savedRow.PrunePaused,
		}
		if saved != next || savedRow.ExpectedRevision != expected {
			return iq.RuntimeSettings{}, iq.ErrConflict
		}
		next.Revision = strconv.FormatInt(expected+1, 10)
		return next, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return iq.RuntimeSettings{}, err
	}
	current, err := queries.GetAdminSettingsRevision(ctx)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return iq.RuntimeSettings{}, err
	}
	if current != expected {
		return iq.RuntimeSettings{}, iq.ErrConflict
	}
	if err := queries.UpsertAdminSettings(ctx, db.UpsertAdminSettingsParams{
		Revision:        expected + 1,
		BotEnabled:      next.BotEnabled,
		RetentionMonths: int32(next.RetentionMonths),
		PrunePaused:     next.PrunePaused,
	}); err != nil {
		return iq.RuntimeSettings{}, err
	}
	auditID, err := appendAudit(ctx, queries, audit)
	if err != nil {
		return iq.RuntimeSettings{}, err
	}
	if err := queries.InsertAdminSettingsRequest(ctx, db.InsertAdminSettingsRequestParams{
		Actor:            audit.Actor,
		IdempotencyKey:   key,
		AuditID:          auditID,
		ExpectedRevision: expected,
		BotEnabled:       next.BotEnabled,
		RetentionMonths:  int32(next.RetentionMonths),
		PrunePaused:      next.PrunePaused,
	}); err != nil {
		return iq.RuntimeSettings{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return iq.RuntimeSettings{}, err
	}
	next.Revision = strconv.FormatInt(expected+1, 10)
	return next, nil
}
