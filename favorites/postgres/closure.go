package postgres

import (
	"context"
	"strings"
	"time"

	f "github.com/StuHelper/stuhelper-services/favorites"
	"github.com/StuHelper/stuhelper-services/favorites/postgres/internal/db"
	"github.com/jackc/pgx/v5/pgtype"
)

func (r *Repository) CloseOwner(ctx context.Context, owner, id string) error {
	return r.CloseOwnerAt(ctx, owner, id, time.Now().UTC())
}

func (r *Repository) CloseOwnerAt(ctx context.Context, owner, id string, at time.Time) error {
	if !validText(owner, 2048) || !validText(id, 200) || strings.TrimSpace(id) != id {
		return f.ErrInput
	}
	if !r.readyDB() {
		return f.ErrUnavailable
	}
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return safeOp("closure.begin", e)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	if e = q.AcquireAdvisoryXactLock(ctx, "favorites:"+owner); e != nil {
		return safeOp("closure.lock", e)
	}
	if e = q.EnsureOwner(ctx, owner); e != nil {
		return safeOp("closure.ensure_owner", e)
	}
	saved, e := q.GetOwnerClosureID(ctx, owner)
	if e != nil {
		return safeOp("closure.status", e)
	}
	if saved.Valid {
		if saved.String != id {
			return f.ErrConflict
		}
		return nil
	}
	if e := (&transaction{ctx: ctx, tx: tx, q: q, owner: owner}).removeOwnerActivity(at.UTC()); e != nil {
		return e
	}
	if e = q.DeleteOwnerItems(ctx, owner); e != nil {
		return safeOp("closure.delete", e)
	}
	if e = q.DeleteOwnerFolders(ctx, owner); e != nil {
		return safeOp("closure.delete", e)
	}
	if e = q.DeleteOwnerRequests(ctx, owner); e != nil {
		return safeOp("closure.delete", e)
	}
	if e = q.MarkOwnerClosed(ctx, db.MarkOwnerClosedParams{
		OwnerKey:  owner,
		ClosureID: pgtype.Text{String: id, Valid: true},
	}); e != nil {
		return safeOp("closure.mark", e)
	}
	if e = q.InsertEvent(ctx, db.InsertEventParams{
		OwnerKey:  owner,
		Kind:      "owner.close",
		Operation: id,
	}); e != nil {
		return safeOp("closure.event", e)
	}
	return safeOp("closure.commit", tx.Commit(ctx))
}

// Keep the grouped result in PostgreSQL and fetch a bounded batch at a time.
func (t *transaction) removeOwnerActivity(at time.Time) error {
	const batchSize = 256
	afterKey := ""
	changed := false
	for {
		rows, err := t.q.ListOwnerActivityBatch(t.ctx, db.ListOwnerActivityBatchParams{
			OwnerKey: t.owner,
			Column2:  afterKey,
			Limit:    batchSize,
		})
		if err != nil {
			return safeOp("closure.activity_query", err)
		}
		if len(rows) > 0 {
			batch := make([]activityDelta, 0, len(rows))
			for _, r := range rows {
				batch = append(batch, activityDelta{kind: r.Kind, target: r.Target, delta: r.Delta})
			}
			if err := t.changeActivities(batch, at); err != nil {
				return err
			}
			changed = true
			afterKey = rows[len(rows)-1].SortKey
		}
		if len(rows) < batchSize {
			break
		}
	}
	if changed {
		return t.notifyOutbox()
	}
	return nil
}
