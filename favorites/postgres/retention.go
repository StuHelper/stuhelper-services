package postgres

import (
	"context"

	f "github.com/StuHelper/stuhelper-services/favorites"
	"github.com/StuHelper/stuhelper-services/favorites/postgres/internal/db"
)

// PruneExpired removes at most limit rows per class and returns their committed total.
// Run with a dedicated cleaner. Pending deliveries have no expiration timestamp.
func (r *Repository) PruneExpired(ctx context.Context, limit int) (int64, error) {
	if limit < 1 || limit > 1000 {
		return 0, f.ErrInput
	}
	if !r.readyDB() {
		return 0, f.ErrUnavailable
	}
	tx, err := r.Pool.Begin(ctx)
	if err != nil {
		return 0, safe(err)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	var total int64
	n, err := q.PruneExpiredRequests(ctx, int32(limit))
	if err != nil {
		return 0, safe(err)
	}
	total += n
	n, err = q.PruneExpiredOutbox(ctx, int32(limit))
	if err != nil {
		return 0, safe(err)
	}
	total += n
	n, err = q.PruneExpiredEvents(ctx, int32(limit))
	if err != nil {
		return 0, safe(err)
	}
	total += n
	if err := tx.Commit(ctx); err != nil {
		return 0, safe(err)
	}
	return total, nil
}
