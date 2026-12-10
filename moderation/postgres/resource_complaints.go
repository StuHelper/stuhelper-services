package postgres

import (
	"context"

	m "github.com/StuHelper/stuhelper-services/moderation"
	"github.com/StuHelper/stuhelper-services/moderation/postgres/internal/db"
)

// PendingResourceComplaintPurges exposes only IDs of complaints whose evidence
// was deleted at the verified deadline. The destination acknowledges after commit.
func (r *Repository) PendingResourceComplaintPurges(ctx context.Context, limit int) ([]string, error) {
	if r == nil || r.Pool == nil {
		return nil, m.ErrUnavailable
	}
	ids, err := db.New(r.Pool).ListPendingResourceComplaintPurges(ctx, int32(limit))
	return ids, safe(err)
}

func (r *Repository) AcknowledgeResourceComplaintPurge(ctx context.Context, id string) error {
	if r == nil || r.Pool == nil {
		return m.ErrUnavailable
	}
	return safe(db.New(r.Pool).DeleteResourceComplaintPurge(ctx, id))
}
