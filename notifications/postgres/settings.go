package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"

	n "github.com/StuHelper/stuhelper-services/notifications"
	"github.com/StuHelper/stuhelper-services/notifications/postgres/internal/db"
	"github.com/jackc/pgx/v5"
)

func (r *Repository) InitializeSettings(ctx context.Context, initial n.Settings) error {
	pool, err := r.pool()
	if err != nil {
		return err
	}
	return safe(db.New(pool).InitializeSettings(ctx, db.InitializeSettingsParams{
		ReadRetentionSeconds:   int32(initial.ReadRetentionSeconds),
		UnreadRetentionSeconds: int32(initial.UnreadRetentionSeconds),
		AggregationSeconds:     int32(initial.AggregationSeconds),
	}))
}

func (r *Repository) Settings(ctx context.Context) (n.Settings, error) {
	pool, err := r.pool()
	if err != nil {
		return n.Settings{}, err
	}
	row, err := db.New(pool).GetCurrentSettings(ctx)
	return n.Settings{
		Revision:               row.Revision,
		ReadRetentionSeconds:   int(row.ReadRetentionSeconds),
		UnreadRetentionSeconds: int(row.UnreadRetentionSeconds),
		AggregationSeconds:     int(row.AggregationSeconds),
	}, safe(err)
}

func (r *Repository) UpdateSettings(ctx context.Context, actor, key string, desired n.Settings) (n.Settings, error) {
	pool, err := r.pool()
	if err != nil {
		return n.Settings{}, err
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		return n.Settings{}, safe(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)

	// Serialize appends and replay checks across all instances in this database.
	if err = q.AcquireSettingsLock(ctx); err != nil {
		return n.Settings{}, safe(err)
	}
	hash := sha256.Sum256([]byte(key))
	digest := hex.EncodeToString(hash[:])
	savedRow, err := q.GetSettingsByRequestDigest(ctx, db.GetSettingsByRequestDigestParams{
		Actor:         actor,
		RequestDigest: digest,
	})
	switch {
	case err == nil:
		saved := n.Settings{
			Revision:               savedRow.Revision,
			ReadRetentionSeconds:   int(savedRow.ReadRetentionSeconds),
			UnreadRetentionSeconds: int(savedRow.UnreadRetentionSeconds),
			AggregationSeconds:     int(savedRow.AggregationSeconds),
		}
		want := desired
		want.Revision++
		if saved != want {
			return n.Settings{}, n.ErrConflict
		}
		return saved, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return n.Settings{}, safe(err)
	}
	beforeRow, err := q.GetCurrentSettings(ctx)
	if errors.Is(err, pgx.ErrNoRows) {
		return n.Settings{}, n.ErrUnavailable
	}
	if err != nil {
		return n.Settings{}, safe(err)
	}
	before := n.Settings{
		Revision:               beforeRow.Revision,
		ReadRetentionSeconds:   int(beforeRow.ReadRetentionSeconds),
		UnreadRetentionSeconds: int(beforeRow.UnreadRetentionSeconds),
		AggregationSeconds:     int(beforeRow.AggregationSeconds),
	}
	if desired.Revision != before.Revision {
		return n.Settings{}, n.ErrSettingsRevision
	}
	old, err := json.Marshal(before)
	if err != nil {
		return n.Settings{}, n.ErrUnavailable
	}
	desired.Revision++
	if err = q.InsertSettingsRevision(ctx, db.InsertSettingsRevisionParams{
		Revision:               desired.Revision,
		ReadRetentionSeconds:   int32(desired.ReadRetentionSeconds),
		UnreadRetentionSeconds: int32(desired.UnreadRetentionSeconds),
		AggregationSeconds:     int32(desired.AggregationSeconds),
		Actor:                  actor,
		RequestDigest:          digest,
		Previous:               old,
	}); err != nil {
		return n.Settings{}, safe(err)
	}
	return desired, safe(tx.Commit(ctx))
}

func (r *Repository) ReadSettingsAudit(ctx context.Context, q n.SettingsAuditFilter) (n.SettingsAuditBatch, error) {
	if q.Limit < 1 || q.Limit > 101 || q.Until.IsZero() || !q.From.Before(q.Until) {
		return n.SettingsAuditBatch{}, n.ErrInput
	}
	pool, err := r.pool()
	if err != nil {
		return n.SettingsAuditBatch{}, err
	}
	queries := db.New(pool)
	head, err := queries.GetMaxSettingsRevision(ctx)
	if err != nil {
		return n.SettingsAuditBatch{}, safe(err)
	}
	snapshot := strconv.FormatInt(head, 10)
	if q.Snapshot != "" {
		bound, err := strconv.ParseInt(q.Snapshot, 10, 64)
		if err != nil || bound < 0 || bound > head || strconv.FormatInt(bound, 10) != q.Snapshot {
			return n.SettingsAuditBatch{}, n.ErrInput
		}
		head, snapshot = bound, q.Snapshot
	}
	before, revision := q.Until, int64(0)
	if q.Before != nil {
		before, revision = q.Before.Time, q.Before.BeforeRevision
	}
	rows, err := queries.ListSettingsAudit(ctx, db.ListSettingsAuditParams{
		Revision:     head,
		OccurredAt:   ts(q.From),
		OccurredAt_2: ts(q.Until),
		Column4:      q.Actor,
		OccurredAt_3: ts(before),
		Revision_2:   revision,
		Limit:        int32(q.Limit),
	})
	if err != nil {
		return n.SettingsAuditBatch{}, safe(err)
	}
	out := n.SettingsAuditBatch{Snapshot: snapshot, Records: make([]n.SettingsAuditRecord, 0, len(rows))}
	for _, row := range rows {
		out.Records = append(out.Records, n.SettingsAuditRecord{
			Revision: row.Revision,
			Actor:    row.Actor,
			Time:     row.OccurredAt.Time,
		})
	}
	return out, nil
}
