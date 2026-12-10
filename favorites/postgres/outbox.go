package postgres

import (
	"context"
	"encoding/json"
	"time"

	m "github.com/StuHelper/stuhelper-services/favorites"
	"github.com/StuHelper/stuhelper-services/favorites/postgres/internal/db"
)

var (
	_ m.OutboxReader   = (*Repository)(nil)
	_ m.OutboxObserver = (*Repository)(nil)
)

func (r *Repository) OutboxLag(ctx context.Context) (m.OutboxLag, error) {
	if !r.readyDB() {
		return m.OutboxLag{}, m.ErrUnavailable
	}
	row, e := db.New(r.Pool).OutboxLag(ctx)
	if e != nil {
		return m.OutboxLag{}, safe(e)
	}
	if row.PendingCount == 0 {
		return m.OutboxLag{}, nil
	}
	at := row.OldestPendingAt.UTC()
	return m.OutboxLag{
		PendingCount:    row.PendingCount,
		OldestPendingAt: at,
		OldestAge:       max(0, time.Now().UTC().Sub(at)),
	}, nil
}

func (r *Repository) PendingOutbox(ctx context.Context, limit int, excludeSubjects []string) ([]m.Envelope, error) {
	if limit < 1 || limit > 100 || len(excludeSubjects) > 1000 {
		return nil, m.ErrInput
	}
	if !r.readyDB() {
		return nil, m.ErrUnavailable
	}
	rows, e := db.New(r.Pool).ListPendingOutbox(ctx, db.ListPendingOutboxParams{
		Limit:   int32(limit),
		Column2: excludeSubjects,
	})
	if e != nil {
		return nil, safe(e)
	}
	out := make([]m.Envelope, 0, len(rows))
	for _, raw := range rows {
		var v m.Envelope
		if json.Unmarshal(raw, &v) != nil {
			return nil, m.ErrUnavailable
		}
		out = append(out, v)
	}
	return out, nil
}

func (r *Repository) ConfirmOutbox(ctx context.Context, id string) error {
	if id == "" || len(id) > 200 {
		return m.ErrInput
	}
	if !r.readyDB() {
		return m.ErrUnavailable
	}
	n, e := db.New(r.Pool).ConfirmOutbox(ctx, id)
	if e != nil {
		return safe(e)
	}
	if n == 0 {
		return m.ErrNotFound
	}
	return nil
}

func (t *transaction) notifyOutbox() error {
	return safe(t.q.NotifyOutbox(t.ctx, m.OutboxChannel))
}
