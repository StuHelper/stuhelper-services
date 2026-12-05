package postgres

import (
	"context"
	"time"

	n "github.com/StuHelper/stuhelper-services/notifications"
)

// RecordClosureCompletion sets the retention anchor using the durable completion fact from the host.
func (r *Repository) RecordClosureCompletion(ctx context.Context, owner, id string, at time.Time) error {
	db, err := r.db()
	if err != nil {
		return err
	}
	var recorded bool
	if err := db.QueryRowContext(ctx, `SELECT notifications.mark_closure_completed($1,$2,$3)`, owner, id, at).Scan(&recorded); err != nil {
		return safe(err)
	}
	if !recorded {
		return n.ErrConflict
	}
	return nil
}

// PruneClosureMarkers deletes a bounded batch of closures completed at least 12 calendar months ago.
func (r *Repository) PruneClosureMarkers(ctx context.Context, limit int) (int64, error) {
	return r.prune(ctx, `SELECT notifications.prune_closure_markers($1)`, limit)
}

// PruneInboxDetails clears expired delivery details and keeps the deduplication key and fingerprint.
func (r *Repository) PruneInboxDetails(ctx context.Context, limit int) (int64, error) {
	return r.prune(ctx, `SELECT notifications.prune_inbox_details($1)`, limit)
}

func (r *Repository) prune(ctx context.Context, query string, limit int) (int64, error) {
	if limit < 1 || limit > 10000 {
		return 0, n.ErrInput
	}
	db, err := r.db()
	if err != nil {
		return 0, err
	}
	var count int64
	err = db.QueryRowContext(ctx, query, limit).Scan(&count)
	return count, safe(err)
}
