package postgres

import (
	"context"
	"time"

	f "github.com/StuHelper/stuhelper-services/favorites"
	"github.com/StuHelper/stuhelper-services/favorites/postgres/internal/db"
)

// RecordClosureCompletion receives the durable completion fact from the host.
func (r *Repository) RecordClosureCompletion(ctx context.Context, owner, id string, at time.Time) error {
	if !r.readyDB() {
		return f.ErrUnavailable
	}
	return db.New(r.Pool).MarkClosureCompleted(ctx, db.MarkClosureCompletedParams{
		Column1: owner,
		Column2: id,
		Column3: at,
	})
}

func (r *Repository) PruneClosureMarkers(ctx context.Context, limit int) (int64, error) {
	if !r.readyDB() {
		return 0, f.ErrUnavailable
	}
	return db.New(r.Pool).PruneClosureMarkers(ctx, int32(limit))
}
