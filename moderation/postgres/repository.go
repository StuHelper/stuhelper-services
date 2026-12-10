// Package postgres owns moderation storage and migrations.
package postgres

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"time"

	"github.com/StuHelper/stuhelper-platform/migrate"
	"github.com/StuHelper/stuhelper-platform/outbox"
	m "github.com/StuHelper/stuhelper-services/moderation"
	"github.com/StuHelper/stuhelper-services/moderation/postgres/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Migrate applies ordered goose SQL migrations for moderation with advisory
// locking and SHA-256 tamper protection.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return m.ErrUnavailable
	}
	return migrate.Up(ctx, pool, migrate.Options{
		Schema: "moderation",
		FS:     migrations,
		Dir:    "migrations",
	})
}

type Repository struct{ Pool *pgxpool.Pool }

// OutboxQueue returns the shared transactional outbox queue for moderation.
func (r *Repository) OutboxQueue() (*outbox.Queue, error) {
	return outbox.New("moderation")
}

type transaction struct {
	tx  pgx.Tx
	q   *db.Queries
	ctx context.Context
}

func safe(e error) error {
	if e == nil {
		return nil
	}
	if errors.Is(e, pgx.ErrNoRows) {
		return m.ErrNotFound
	}
	if errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded) {
		return e
	}
	var pg *pgconn.PgError
	if errors.As(e, &pg) && (pg.Code == "23505" || pg.Code == "40001" || pg.Code == "40P01") {
		return m.ErrConflict
	}
	return m.ErrUnavailable
}

func (r *Repository) Transaction(ctx context.Context, run func(m.Transaction) error) error {
	if r == nil || r.Pool == nil {
		return m.ErrUnavailable
	}
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return safe(e)
	}
	defer tx.Rollback(ctx)
	if e = run(&transaction{tx: tx, q: db.New(tx), ctx: ctx}); e != nil {
		return e
	}
	return safe(tx.Commit(ctx))
}

func (t *transaction) Lock(key string) error {
	return safe(t.q.AcquireAdvisoryXactLock(t.ctx, "moderation:"+key))
}

func decodeOne[T any](b []byte, err error) (T, error) {
	var v T
	if err != nil {
		return v, safe(err)
	}
	if json.Unmarshal(b, &v) != nil {
		return v, m.ErrUnavailable
	}
	return v, nil
}

func decodeMany[T any](rows [][]byte, err error) ([]T, error) {
	if err != nil {
		return nil, safe(err)
	}
	out := make([]T, 0, len(rows))
	for _, b := range rows {
		var v T
		if json.Unmarshal(b, &v) != nil {
			return nil, m.ErrUnavailable
		}
		out = append(out, v)
	}
	return out, nil
}

func (t *transaction) Task(id string) (m.Task, error) {
	b, err := t.q.GetTask(t.ctx, id)
	return decodeOne[m.Task](b, err)
}

func (t *transaction) HasAppeals(ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, e := t.q.ListAppealPredecessors(t.ctx, ids)
	if e != nil {
		return nil, safe(e)
	}
	for _, id := range rows {
		out[id] = true
	}
	return out, nil
}

func (t *transaction) Active(owner, object, kind string) (m.Task, error) {
	b, err := t.q.GetActiveTask(t.ctx, db.GetActiveTaskParams{
		Owner:    owner,
		ObjectID: object,
		Kind:     kind,
	})
	return decodeOne[m.Task](b, err)
}

func (t *transaction) SaveTask(v m.Task) error {
	createdAt := v.CreatedAt.UTC().Truncate(time.Microsecond)
	if createdAt.IsZero() {
		createdAt = time.Unix(0, 0).UTC()
	}
	updatedAt := v.UpdatedAt.UTC().Truncate(time.Microsecond)
	if updatedAt.IsZero() {
		updatedAt = createdAt
	}
	v.CreatedAt = createdAt
	v.UpdatedAt = updatedAt
	b, e := json.Marshal(v)
	if e != nil {
		return m.ErrInput
	}
	return safe(t.q.UpsertTask(t.ctx, db.UpsertTaskParams{
		ID:           v.ID,
		Owner:        v.Owner,
		SchoolID:     v.SchoolID,
		ObjectID:     v.Submission.ObjectID,
		Kind:         v.Submission.Kind,
		State:        v.State,
		NextAttempt:  v.NextAttempt,
		LeaseUntil:   v.LeaseUntil,
		CreatedAt:    createdAt,
		UpdatedAt:    updatedAt,
		ContentOwner: v.ContentOwner,
		ContentKind:  v.ContentKind,
		Data:         b,
	}))
}

func (t *transaction) Ready(now time.Time, limit int) ([]m.Task, error) {
	rows, err := t.q.ListReadyTasks(t.ctx, db.ListReadyTasksParams{
		Column1: now,
		Limit:   int32(limit),
	})
	return decodeMany[m.Task](rows, err)
}

func (t *transaction) Policy(school, kind string) (m.Policy, error) {
	b, err := t.q.GetPolicy(t.ctx, db.GetPolicyParams{SchoolID: school, Kind: kind})
	return decodeOne[m.Policy](b, err)
}

func (t *transaction) SavePolicy(v m.Policy) error {
	b, e := json.Marshal(v)
	if e != nil {
		return m.ErrInput
	}
	return safe(t.q.UpsertPolicy(t.ctx, db.UpsertPolicyParams{
		SchoolID: v.SchoolID,
		Kind:     v.Kind,
		Data:     b,
	}))
}

func (t *transaction) Replay(key string) (m.Replay, error) {
	b, err := t.q.GetReplay(t.ctx, key)
	return decodeOne[m.Replay](b, err)
}

func (t *transaction) SaveReplay(key string, v m.Replay) error {
	b, e := json.Marshal(v)
	if e != nil {
		return m.ErrInput
	}
	var until pgtype.Timestamptz
	if !v.Until.IsZero() {
		until = pgtype.Timestamptz{Time: v.Until.UTC(), Valid: true}
	}
	return safe(t.q.UpsertReplay(t.ctx, db.UpsertReplayParams{
		Key:   key,
		Until: until,
		Data:  b,
	}))
}

func (r *Repository) Cleanup(ctx context.Context, now time.Time, limit int) error {
	if limit < 1 || limit > 500 {
		return m.ErrInput
	}
	_, err := r.CleanupRetention(ctx, now, limit)
	return err
}

func (t *transaction) Event(v m.Event) error {
	if e := t.saveAudit(v); e != nil {
		return e
	}
	data := m.ResultData{Revision: v.Revision}
	if v.Data != nil {
		data = *v.Data
	}
	envelope := m.Envelope{
		SpecVersion:     "1.0",
		ID:              v.ID,
		Source:          "moderation",
		Type:            v.Type,
		Subject:         v.Subject,
		Time:            v.At,
		SchoolID:        v.SchoolID,
		DataContentType: "application/json",
		Data:            data,
	}
	raw, e := json.Marshal(envelope)
	if e != nil {
		return m.ErrInput
	}
	q, err := outbox.New("moderation")
	if err != nil {
		return m.ErrUnavailable
	}
	rev := v.Revision
	if rev < 1 {
		rev = 1
	}
	if _, err := q.Enqueue(t.ctx, t.tx, outbox.Event{
		Topic:       v.Type,
		AggregateID: v.Subject,
		Revision:    rev,
		Payload:     raw,
	}); err != nil {
		return safe(err)
	}
	return safe(t.q.NotifyOutbox(t.ctx))
}
