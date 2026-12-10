package postgres

import (
	"context"

	s "github.com/StuHelper/stuhelper-services/search"
	"github.com/StuHelper/stuhelper-services/search/postgres/internal/db"
)

// ConfirmHiddenRevision proves that this subscriber applied the source's terminal
// revision. A missing projection does not establish delivery.
func (r *Repository) ConfirmHiddenRevision(ctx context.Context, source, id string, rev int64) (bool, error) {
	if r == nil || r.Pool == nil {
		return false, s.ErrUnavailable
	}
	ok, err := db.New(r.Pool).ConfirmHiddenRevision(ctx, db.ConfirmHiddenRevisionParams{
		Source:   source,
		ID:       id,
		Revision: rev,
	})
	return ok, safe(err)
}

// RetireConfirmedRevision accepts the source's durable, already-sealed decision.
// Once enabled for a source, first inserts must match its current revision.
func (r *Repository) RetireConfirmedRevision(ctx context.Context, source, id string, rev int64) (bool, error) {
	if r == nil || r.Pool == nil || r.CheckFirstRevision == nil {
		return false, s.ErrUnavailable
	}
	done, err := db.New(r.Pool).RetireConfirmedRevision(ctx, db.RetireConfirmedRevisionParams{
		Column1: source,
		Column2: id,
		Column3: rev,
	})
	return done, safe(err)
}
