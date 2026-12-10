package postgres

import (
	"context"

	m "github.com/StuHelper/stuhelper-services/moderation"
	"github.com/StuHelper/stuhelper-services/moderation/postgres/internal/db"
)

var _ m.OutboxReader = (*Repository)(nil)

func (r *Repository) PendingOutbox(ctx context.Context, limit int, excludeSubjects []string) ([]m.Envelope, error) {
	if limit < 1 || limit > 100 || len(excludeSubjects) > 1000 {
		return nil, m.ErrInput
	}
	if r == nil || r.Pool == nil {
		return nil, m.ErrUnavailable
	}
	if excludeSubjects == nil {
		excludeSubjects = []string{}
	}
	rows, err := db.New(r.Pool).ListPendingOutbox(ctx, db.ListPendingOutboxParams{
		Limit:   int32(limit),
		Column2: excludeSubjects,
	})
	return decodeMany[m.Envelope](rows, err)
}

func (r *Repository) ConfirmOutbox(ctx context.Context, id string) error {
	if r == nil || r.Pool == nil {
		return m.ErrUnavailable
	}
	n, err := db.New(r.Pool).ConfirmOutbox(ctx, id)
	if err != nil {
		return safe(err)
	}
	if n == 0 {
		return m.ErrNotFound
	}
	return nil
}
