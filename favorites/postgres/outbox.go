package postgres

import (
	"context"
	"fmt"
	"time"

	m "github.com/StuHelper/stuhelper-services/favorites"
	"github.com/StuHelper/stuhelper-services/favorites/postgres/internal/db"
)

var _ m.OutboxObserver = (*Repository)(nil)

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

// OwnerRevision returns a lightweight per-owner revision token for conditional HTTP 304 checks.
func (r *Repository) OwnerRevision(ctx context.Context, owner string) (string, error) {
	if !r.readyDB() {
		return "", m.ErrUnavailable
	}
	row, err := db.New(r.Pool).GetOwnerRevision(ctx, owner)
	if err != nil {
		return "", safe(err)
	}
	if row.ClosedCount > 0 {
		return "", m.WithReason(m.ErrForbidden, m.ReasonOwnerClosed)
	}
	if row.FolderCount == 0 && row.FolderRev == 0 && row.ItemCount == 0 && row.ItemRev == 0 {
		// Materialize the owner's default folder once on first read so the revision token
		// immediately carries a stable row digest and supports conditional 304 short-circuiting.
		if err := r.Transaction(ctx, owner, func(m.Transaction) error { return nil }); err != nil {
			return "", err
		}
		row, err = db.New(r.Pool).GetOwnerRevision(ctx, owner)
		if err != nil {
			return "", safe(err)
		}
		if row.ClosedCount > 0 {
			return "", m.WithReason(m.ErrForbidden, m.ReasonOwnerClosed)
		}
	}
	return fmt.Sprintf("fav:%d:%d:%d:%d:%d:%d:%d", row.FolderCount, row.FolderRev, row.FolderDigest, row.ItemCount, row.ItemRev, row.ItemDigest, row.ClosedCount), nil
}
