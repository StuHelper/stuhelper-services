package postgres

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	sq "github.com/Masterminds/squirrel"
	f "github.com/StuHelper/stuhelper-services/moderation/feedback"
	"github.com/StuHelper/stuhelper-services/moderation/postgres/internal/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

type FeedbackRepository struct{ Pool *pgxpool.Pool }

type feedbackTx struct {
	ctx context.Context
	tx  pgx.Tx
	q   *db.Queries
}

type storedFeedback struct {
	Message   f.Message         `json:"message"`
	Dedupe    string            `json:"dedupe"`
	MessageID string            `json:"message_id"`
	Ready     bool              `json:"ready"`
	Bytes     int64             `json:"bytes"`
	Objects   map[string]string `json:"objects"`
}

func feedbackError(e error) error {
	if e == nil {
		return nil
	}
	if errors.Is(e, pgx.ErrNoRows) {
		return f.ErrNotFound
	}
	if errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded) {
		return e
	}
	return f.ErrUnavailable
}

func (r *FeedbackRepository) Transaction(ctx context.Context, run func(f.Tx) error) error {
	if r == nil || r.Pool == nil {
		return f.ErrUnavailable
	}
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return feedbackError(e)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	// Calendar retention must match the UTC timestamps used by the service,
	// independently of the deployment database/session timezone.
	if e = q.SetLocalTimeZoneUTC(ctx); e != nil {
		return feedbackError(e)
	}
	if e = run(&feedbackTx{ctx: ctx, tx: tx, q: q}); e != nil {
		return e
	}
	return feedbackError(tx.Commit(ctx))
}

func (t *feedbackTx) Lock() error {
	return feedbackError(t.q.AcquireAdvisoryXactLock(t.ctx, "moderation:feedback:intake"))
}

func (t *feedbackTx) LockCase(id string) error {
	return feedbackError(t.q.AcquireAdvisoryXactLock(t.ctx, "moderation:feedback:case:"+id))
}

func decodeFeedback(b []byte) (f.Message, error) {
	var v storedFeedback
	if json.Unmarshal(b, &v) != nil {
		return f.Message{}, f.ErrUnavailable
	}
	v.Message.Dedupe = v.Dedupe
	v.Message.MessageID = v.MessageID
	v.Message.Ready = v.Ready
	v.Message.Bytes = v.Bytes
	for i, a := range v.Message.Attachments {
		v.Message.Attachments[i].ObjectID = v.Objects[a.ID]
	}
	return v.Message, nil
}

func (t *feedbackTx) Get(id string) (f.Message, error) {
	b, e := t.q.GetFeedback(t.ctx, id)
	if e != nil {
		return f.Message{}, feedbackError(e)
	}
	return decodeFeedback(b)
}

func (t *feedbackTx) Find(key string) (f.Message, error) {
	b, e := t.q.FindFeedbackByDedupe(t.ctx, key)
	if e == nil {
		return decodeFeedback(b)
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return f.Message{}, feedbackError(e)
	}
	id, e := t.q.FindFeedbackTombstoneByDedupe(t.ctx, key)
	return f.Message{ID: id, Ready: true}, feedbackError(e)
}

func (t *feedbackTx) Save(v f.Message) error {
	v.ReceivedAt = v.ReceivedAt.UTC().Truncate(time.Microsecond)
	var closedAt pgtype.Timestamptz
	if v.ClosedAt != nil {
		closed := v.ClosedAt.UTC().Truncate(time.Microsecond)
		v.ClosedAt = &closed
		closedAt = pgtype.Timestamptz{Time: closed, Valid: true}
	}
	objects := map[string]string{}
	for _, a := range v.Attachments {
		objects[a.ID] = a.ObjectID
	}
	b, e := json.Marshal(storedFeedback{v, v.Dedupe, v.MessageID, v.Ready, v.Bytes, objects})
	if e != nil {
		return f.ErrInvalid
	}
	return feedbackError(t.q.UpsertFeedback(t.ctx, db.UpsertFeedbackParams{
		ID:         v.ID,
		Dedupe:     v.Dedupe,
		Sender:     v.Sender,
		State:      v.State,
		Assignee:   v.Assignee,
		Suspicious: v.Suspicious,
		Ready:      v.Ready,
		ReceivedAt: v.ReceivedAt,
		ClosedAt:   closedAt,
		Bytes:      v.Bytes,
		Data:       b,
	}))
}

func buildFeedbackListQuery(filter f.Filter, hasCursor bool, cursorTime time.Time, cursorID string, limit int, now time.Time) (string, []any, error) {
	psql := sq.StatementBuilder.PlaceholderFormat(sq.Dollar)
	qb := psql.Select("data").
		From("moderation.feedback").
		Where("ready").
		Where("(closed_at IS NULL OR closed_at + interval '12 months' > ?)", now)
	if filter.Assignee != nil {
		qb = qb.Where(sq.Eq{"assignee": *filter.Assignee})
	}
	if filter.Suspicious != nil {
		qb = qb.Where(sq.Eq{"suspicious": *filter.Suspicious})
	}
	if filter.State != "" {
		qb = qb.Where(sq.Eq{"state": filter.State})
	}
	if hasCursor {
		qb = qb.Where(`(received_at <= ? AND (received_at, id COLLATE "C") < (?, ?))`, cursorTime, cursorTime, cursorID)
	}
	qb = qb.OrderBy(`received_at DESC`, `id COLLATE "C" DESC`).Limit(uint64(limit))
	return qb.ToSql()
}

func (t *feedbackTx) List(v f.Filter) ([]f.Message, error) {
	now := v.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var cursorTime time.Time
	if v.CursorAt != nil {
		cursorTime = *v.CursorAt
	}
	q, args, err := buildFeedbackListQuery(v, v.CursorAt != nil, cursorTime, v.CursorID, v.Limit+1, now)
	if err != nil {
		return nil, f.ErrInvalid
	}
	rows, e := t.tx.Query(t.ctx, q, args...)
	if e != nil {
		return nil, feedbackError(e)
	}
	defer rows.Close()
	out := []f.Message{}
	for rows.Next() {
		var b []byte
		if rows.Scan(&b) != nil {
			return nil, f.ErrUnavailable
		}
		item, e := decodeFeedback(b)
		if e != nil {
			return nil, e
		}
		out = append(out, item)
	}
	return out, feedbackError(rows.Err())
}

func (t *feedbackTx) Usage(sender string, since time.Time) (int, int64, int, error) {
	counts, e := t.q.GetFeedbackUsageCounts(t.ctx)
	if e != nil {
		return 0, 0, 0, feedbackError(e)
	}
	rate, e := t.q.CountFeedbackBySenderSince(t.ctx, db.CountFeedbackBySenderSinceParams{
		Sender:  sender,
		Column2: since,
	})
	return int(counts.EffectiveCount), counts.ActiveBytes, int(rate), feedbackError(e)
}

func (t *feedbackTx) Audit(actor, action, id string, now time.Time) error {
	data, _ := json.Marshal(map[string]any{"actor": actor, "action": "feedback." + action, "target": id, "time": now})
	return feedbackError(t.q.InsertFeedbackAudit(t.ctx, db.InsertFeedbackAuditParams{
		ID:     uuid.NewString(),
		Time:   now,
		Data:   data,
		Actor:  actor,
		Target: id,
		Action: "feedback." + action,
	}))
}

func (t *feedbackTx) Replay(key, hash string) ([]byte, error) {
	row, e := t.q.GetFeedbackReceipt(t.ctx, key)
	if e != nil {
		return nil, feedbackError(e)
	}
	if row.Hash != hash {
		return nil, f.ErrConflict
	}
	return row.Data, nil
}

func (t *feedbackTx) Receipt(key, hash, target string, b []byte, now time.Time) error {
	return feedbackError(t.q.InsertFeedbackReceipt(t.ctx, db.InsertFeedbackReceiptParams{
		Key:       key,
		Hash:      hash,
		Target:    target,
		Data:      b,
		CreatedAt: now,
	}))
}

func (t *feedbackTx) Expired(now time.Time, limit int) ([]f.Message, error) {
	rows, e := t.q.ListExpiredFeedback(t.ctx, db.ListExpiredFeedbackParams{
		Column1: now,
		Limit:   int32(limit),
	})
	if e != nil {
		return nil, feedbackError(e)
	}
	out := make([]f.Message, 0, len(rows))
	for _, b := range rows {
		item, e := decodeFeedback(b)
		if e != nil {
			return nil, e
		}
		out = append(out, item)
	}
	return out, nil
}

func (t *feedbackTx) Delete(id string) error {
	if e := t.q.InsertFeedbackTombstoneFromActive(t.ctx, id); e != nil {
		return feedbackError(e)
	}
	return feedbackError(t.q.DeleteFeedback(t.ctx, id))
}

func (t *feedbackTx) Prune(now time.Time, limit int) error {
	// Reply receipts retain idempotence for the whole case lifetime without keeping
	// a second copy of personal content beyond the retention deadline.
	if e := t.q.PruneExpiredFeedbackReceipts(t.ctx, db.PruneExpiredFeedbackReceiptsParams{
		Column1: now,
		Limit:   int32(limit),
	}); e != nil {
		return feedbackError(e)
	}
	return feedbackError(t.q.CleanupFeedbackAudit(t.ctx))
}

// Cursor belongs to the mailbox consumer, not to request authorization.
func (r *FeedbackRepository) Cursor(ctx context.Context, mailbox string, validity uint32) (uint32, error) {
	if r == nil || r.Pool == nil {
		return 0, f.ErrUnavailable
	}
	row, e := db.New(r.Pool).GetFeedbackCursor(ctx, mailbox)
	if errors.Is(e, pgx.ErrNoRows) || (e == nil && uint32(row.Validity) != validity) {
		return 0, nil
	}
	return uint32(row.Uid), feedbackError(e)
}

func (r *FeedbackRepository) Advance(ctx context.Context, mailbox string, validity, uid uint32) error {
	if r == nil || r.Pool == nil {
		return f.ErrUnavailable
	}
	return feedbackError(db.New(r.Pool).AdvanceFeedbackCursor(ctx, db.AdvanceFeedbackCursorParams{
		Mailbox:  mailbox,
		Validity: int64(validity),
		Uid:      int64(uid),
	}))
}
