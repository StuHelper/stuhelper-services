package postgres

import (
	"context"
	"errors"
	"strconv"

	iq "github.com/StuHelper/stuhelper-services/informationquery"
	"github.com/jackc/pgx/v5"
)

func (r Repository) ReadSettings(ctx context.Context) (iq.RuntimeSettings, bool, error) {
	if r.Pool == nil {
		return iq.RuntimeSettings{}, false, iq.ErrUnavailable
	}
	var out iq.RuntimeSettings
	err := r.Pool.QueryRow(ctx, `
		SELECT revision::text, bot_enabled, retention_months, prune_paused
		FROM information_query.admin_settings WHERE singleton
	`).Scan(&out.Revision, &out.BotEnabled, &out.RetentionMonths, &out.PrunePaused)
	if errors.Is(err, pgx.ErrNoRows) {
		return out, false, nil
	}
	return out, err == nil, err
}

func (r Repository) ReplaceSettings(ctx context.Context, next iq.RuntimeSettings, expected int64, key string, audit iq.Audit) (iq.RuntimeSettings, error) {
	if r.Pool == nil {
		return iq.RuntimeSettings{}, iq.ErrUnavailable
	}
	tx, err := r.Pool.Begin(ctx)
	if err != nil {
		return iq.RuntimeSettings{}, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	// Serialize replacement, including the first write before the singleton row exists.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('information_query.admin_settings', 0))`); err != nil {
		return iq.RuntimeSettings{}, err
	}
	var saved iq.RuntimeSettings
	var savedExpected int64
	err = tx.QueryRow(ctx, `
		SELECT expected_revision, bot_enabled, retention_months, prune_paused
		FROM information_query.admin_settings_requests WHERE actor=$1 AND idempotency_key=$2
	`, audit.Actor, key).Scan(&savedExpected, &saved.BotEnabled, &saved.RetentionMonths, &saved.PrunePaused)
	switch {
	case err == nil:
		if saved != next || savedExpected != expected {
			return iq.RuntimeSettings{}, iq.ErrConflict
		}
		next.Revision = strconv.FormatInt(expected+1, 10)
		return next, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return iq.RuntimeSettings{}, err
	}
	var current int64
	err = tx.QueryRow(ctx, `SELECT revision FROM information_query.admin_settings WHERE singleton`).Scan(&current)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return iq.RuntimeSettings{}, err
	}
	if current != expected {
		return iq.RuntimeSettings{}, iq.ErrConflict
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO information_query.admin_settings(singleton, revision, bot_enabled, retention_months, prune_paused)
		VALUES (true,$1,$2,$3,$4)
		ON CONFLICT (singleton) DO UPDATE SET revision=EXCLUDED.revision, bot_enabled=EXCLUDED.bot_enabled,
			retention_months=EXCLUDED.retention_months, prune_paused=EXCLUDED.prune_paused
	`, expected+1, next.BotEnabled, next.RetentionMonths, next.PrunePaused)
	if err != nil {
		return iq.RuntimeSettings{}, err
	}
	auditID, err := appendAudit(ctx, tx, audit)
	if err != nil {
		return iq.RuntimeSettings{}, err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO information_query.admin_settings_requests(actor, idempotency_key, audit_id, expected_revision, bot_enabled, retention_months, prune_paused)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
	`, audit.Actor, key, auditID, expected, next.BotEnabled, next.RetentionMonths, next.PrunePaused)
	if err != nil {
		return iq.RuntimeSettings{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return iq.RuntimeSettings{}, err
	}
	next.Revision = strconv.FormatInt(expected+1, 10)
	return next, nil
}
