package postgres

import (
	"context"
	"time"

	n "github.com/StuHelper/stuhelper-services/notifications"
	"github.com/StuHelper/stuhelper-services/notifications/postgres/internal/db"
)

// RecordClosureCompletion sets the retention anchor using the durable completion fact from the host.
func (r *Repository) RecordClosureCompletion(ctx context.Context, owner, id string, at time.Time) error {
	pool, err := r.pool()
	if err != nil {
		return err
	}
	recorded, err := db.New(pool).MarkClosureCompleted(ctx, db.MarkClosureCompletedParams{
		Column1: owner,
		Column2: id,
		Column3: ts(at),
	})
	if err != nil {
		return safe(err)
	}
	if !recorded {
		return n.ErrConflict
	}
	return nil
}

// PruneClosureMarkers deletes a bounded batch of closures completed at least 12 calendar months ago.
func (r *Repository) PruneClosureMarkers(ctx context.Context, limit int) (int64, error) {
	if limit < 1 || limit > 10000 {
		return 0, n.ErrInput
	}
	pool, err := r.pool()
	if err != nil {
		return 0, err
	}
	count, err := db.New(pool).PruneClosureMarkers(ctx, int32(limit))
	return count, safe(err)
}

// PruneInboxDetails clears expired delivery details and keeps the deduplication key and fingerprint.
func (r *Repository) PruneInboxDetails(ctx context.Context, limit int) (int64, error) {
	if limit < 1 || limit > 10000 {
		return 0, n.ErrInput
	}
	pool, err := r.pool()
	if err != nil {
		return 0, err
	}
	count, err := db.New(pool).PruneInboxDetails(ctx, int32(limit))
	return count, safe(err)
}
