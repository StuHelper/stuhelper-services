package postgres

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/StuHelper/stuhelper-platform/migrate"
	n "github.com/StuHelper/stuhelper-services/notifications"
	"github.com/StuHelper/stuhelper-services/notifications/postgres/internal/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Migrate applies the embedded goose migrations for the notifications schema.
func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return n.UnavailableError{Reason: n.ReasonDatabaseNil}
	}
	return migrate.Up(ctx, pool, migrate.Options{
		Schema: "notifications",
		FS:     migrationsFS,
		Dir:    "migrations",
	})
}

type Repository struct{ Pool *pgxpool.Pool }

// Migrate applies the embedded goose migrations for the notifications schema using r.Pool.
func (r *Repository) Migrate(ctx context.Context) error {
	if r == nil {
		return n.UnavailableError{Reason: n.ReasonDatabaseNil}
	}
	return Migrate(ctx, r.Pool)
}

// OwnerRevision returns a lightweight per-owner revision token for conditional HTTP 304 checks.
func (r *Repository) OwnerRevision(ctx context.Context, owner string, cutoffs n.RetentionCutoffs) (string, error) {
	if r == nil || r.Pool == nil {
		return "", n.UnavailableError{Reason: n.ReasonDatabaseNil}
	}
	row, err := db.New(r.Pool).GetOwnerRevision(ctx, db.GetOwnerRevisionParams{
		Column1: owner,
		Column2: ts(cutoffs.Read),
		Column3: ts(cutoffs.Unread),
	})
	if err != nil {
		return "", safe(err)
	}
	if row.ClosedCount > 0 {
		return "", n.ErrForbidden
	}
	return fmt.Sprintf("ntf:%d:%d:%d:%d:%d:%d:%d", row.ItemCount, row.UnreadCount, row.AggSum, row.LatestUpdatedAt.Time.UTC().UnixNano(), row.ItemDigest, row.PrefBits, row.ClosedCount), nil
}

func (r *Repository) pool() (*pgxpool.Pool, error) {
	if r == nil || r.Pool == nil {
		return nil, n.UnavailableError{Reason: n.ReasonDatabaseNil}
	}
	return r.Pool, nil
}

func ts(v time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: v.UTC(), Valid: true}
}

func toUUID(s string) (pgtype.UUID, error) {
	parsed, err := uuid.Parse(s)
	if err != nil {
		return pgtype.UUID{}, n.UnavailableError{Reason: n.ReasonDatabaseConstraint}
	}
	return pgtype.UUID{Bytes: parsed, Valid: true}, nil
}

func safe(e error) error {
	if e == nil {
		return nil
	}
	if errors.Is(e, pgx.ErrNoRows) {
		return n.ErrNotFound
	}
	if errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded) {
		return e
	}
	var classified n.UnavailableError
	if errors.As(e, &classified) {
		return classified
	}
	var pgErr *pgconn.PgError
	if errors.As(e, &pgErr) && len(pgErr.Code) >= 2 {
		switch pgErr.Code[:2] {
		case "08":
			return n.UnavailableError{Reason: n.ReasonDatabaseConnection}
		case "22", "23":
			return n.UnavailableError{Reason: n.ReasonDatabaseConstraint}
		case "28", "42":
			return n.UnavailableError{Reason: n.ReasonDatabasePrivilegeSchema}
		case "40":
			return n.UnavailableError{Reason: n.ReasonDatabaseSerialization}
		case "53":
			return n.UnavailableError{Reason: n.ReasonDatabaseResources}
		case "55":
			return n.UnavailableError{Reason: n.ReasonDatabaseState}
		case "57":
			return n.UnavailableError{Reason: n.ReasonDatabaseIntervention}
		case "P0":
			return n.UnavailableError{Reason: n.ReasonDatabaseException}
		}
	}
	return n.UnavailableError{Reason: n.ReasonDatabaseError}
}

func (r *Repository) CheckRuntime(ctx context.Context) error {
	pool, e := r.pool()
	if e != nil {
		return e
	}
	q := db.New(pool)
	hasUsage, e := q.HasSchemaUsage(ctx)
	if e != nil {
		return safe(e)
	}
	if !hasUsage {
		return n.UnavailableError{Reason: n.ReasonRuntimeMissingSchema}
	}
	unsafe, e := q.CheckRuntimeUnsafePrivileges(ctx)
	if e != nil {
		return safe(e)
	}
	if unsafe {
		return n.UnavailableError{Reason: n.ReasonRuntimeUnsafePrivilege}
	}
	for _, table := range []string{"items", "preferences", "inbox", "revisions", "closed_owners", "like_subjects", "settings_revisions"} {
		allowed, e := q.HasTableReadWrite(ctx, "notifications."+table)
		if e != nil {
			return safe(e)
		}
		if !allowed {
			return n.UnavailableError{Reason: n.ReasonRuntimeMissingReadWrite}
		}
	}
	for _, table := range []string{"items", "preferences", "revisions"} {
		allowed, e := q.HasTablePrivilege(ctx, db.HasTablePrivilegeParams{
			Column1: "notifications." + table,
			Column2: "UPDATE",
		})
		if e != nil {
			return safe(e)
		}
		if !allowed {
			return n.UnavailableError{Reason: n.ReasonRuntimeMissingUpdate}
		}
	}
	for _, table := range []string{"items", "preferences"} {
		allowed, e := q.HasTablePrivilege(ctx, db.HasTablePrivilegeParams{
			Column1: "notifications." + table,
			Column2: "DELETE",
		})
		if e != nil {
			return safe(e)
		}
		if !allowed {
			return n.UnavailableError{Reason: n.ReasonRuntimeMissingDelete}
		}
	}
	for _, function := range []string{"prune_inbox_details(integer)", "mark_closure_completed(text,text,timestamptz)", "prune_closure_markers(integer)"} {
		allowed, e := q.HasFunctionExecute(ctx, "notifications."+function)
		if e != nil {
			return safe(e)
		}
		if !allowed {
			return n.UnavailableError{Reason: n.ReasonRuntimeMissingExecute}
		}
	}
	return nil
}

// lockOwner serializes per-recipient mutations (delivery, preference changes,
// read transitions, and account closure) without recreating rows for closed owners.
func lockOwner(ctx context.Context, q *db.Queries, owner string) (bool, n.Preferences, error) {
	if e := q.AcquireAdvisoryLock(ctx, "notifications:owner:"+owner); e != nil {
		return false, n.Preferences{}, e
	}
	closed, e := q.IsOwnerClosed(ctx, owner)
	if e != nil {
		return false, n.Preferences{}, e
	}
	if closed {
		return true, n.Preferences{}, nil
	}
	row, err := q.GetPreferencesForUpdate(ctx, owner)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, n.Preferences{ReplyEnabled: true, LikeEnabled: true}, nil
	}
	return false, n.Preferences{ReplyEnabled: row.ReplyEnabled, LikeEnabled: row.LikeEnabled}, err
}

func interactionAllowed(titleKey string, prefs n.Preferences) bool {
	switch titleKey {
	case "notifications.interaction.reply":
		return prefs.ReplyEnabled
	case "notifications.interaction.like":
		return prefs.LikeEnabled
	default:
		return false
	}
}

func (r *Repository) ensureOpenOwner(ctx context.Context, owner string) error {
	closed, e := db.New(r.Pool).IsOwnerClosed(ctx, owner)
	if e != nil {
		return safe(e)
	}
	if closed {
		return n.ErrForbidden
	}
	return nil
}

var (
	_ n.AccountCloser = (*Repository)(nil)
	_ n.Repository    = (*Repository)(nil)
)

func readDeliveryReceipt(ctx context.Context, q *db.Queries, source, id, hash string) (n.Result, bool, error) {
	var result n.Result
	row, err := q.GetDeliveryReceipt(ctx, db.GetDeliveryReceiptParams{Source: source, EventID: id})
	if errors.Is(err, pgx.ErrNoRows) {
		return result, false, nil
	}
	if err != nil {
		return result, false, safe(err)
	}
	if row.Fingerprint != hash {
		return result, true, n.ErrConflict
	}
	if len(row.Result) == 0 {
		return n.Result{Ignored: true}, true, nil
	}
	if err = json.Unmarshal(row.Result, &result); err != nil {
		return n.Result{}, true, n.UnavailableError{Reason: n.ReasonCorruptStoredJSON}
	}
	return result, true, nil
}

func (r *Repository) ReplayDelivery(ctx context.Context, source, id, hash string) (n.Result, bool, error) {
	pool, err := r.pool()
	if err != nil {
		return n.Result{}, false, err
	}
	return readDeliveryReceipt(ctx, db.New(pool), source, id, hash)
}

func (r *Repository) Consume(ctx context.Context, d n.Event, hash string, nowFn func() time.Time, window time.Duration) (n.Result, error) {
	pool, e := r.pool()
	if e != nil {
		return n.Result{}, e
	}
	tx, e := pool.BeginTx(ctx, pgx.TxOptions{})
	if e != nil {
		return n.Result{}, safe(e)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	// Serialize the globally unique event identity even if a replay changes subject
	// or recipient. Hash collisions only serialize unrelated events, never dedupe them.
	identity, _ := json.Marshal([]string{d.Source, d.ID})
	if e = q.AcquireAdvisoryLock(ctx, string(identity)); e != nil {
		return n.Result{}, safe(e)
	}
	result, found, e := readDeliveryReceipt(ctx, q, d.Source, d.ID, hash)
	if e != nil || found {
		return result, e
	}
	expectedInteractionKey := ""
	if d.Type == "interaction" {
		expectedInteractionKey = d.TitleKey
	}
	if e = q.EnsureRevisionRow(ctx, db.EnsureRevisionRowParams{
		Source:              d.Source,
		Subject:             d.Subject,
		InteractionTitleKey: expectedInteractionKey,
	}); e != nil {
		return n.Result{}, safe(e)
	}
	revRow, e := q.GetRevisionForUpdate(ctx, db.GetRevisionForUpdateParams{Source: d.Source, Subject: d.Subject})
	if e != nil {
		return n.Result{}, safe(e)
	}
	if expectedInteractionKey != "" {
		if revRow.InteractionTitleKey == "" {
			if e = q.SetRevisionInteractionTitleKey(ctx, db.SetRevisionInteractionTitleKeyParams{
				Source:              d.Source,
				Subject:             d.Subject,
				InteractionTitleKey: expectedInteractionKey,
			}); e != nil {
				return n.Result{}, safe(e)
			}
		} else if revRow.InteractionTitleKey != expectedInteractionKey {
			return n.Result{}, n.ErrInput
		}
	}
	result.Ignored = d.Revision <= revRow.Revision
	var now time.Time
	if result.Ignored {
		now = nowFn().UTC()
		for _, recipient := range d.Recipients {
			result.Recipients = append(result.Recipients, n.RecipientResult{
				Recipient:         recipient,
				SuppressionReason: n.SuppressionStaleRevision,
			})
		}
	} else {
		// Lock all recipients in sorted order first, then sample the clock so
		// concurrent deliveries never evaluate aggregation with an older pre-lock timestamp.
		closedByRecipient := make([]bool, len(d.Recipients))
		prefsByRecipient := make([]n.Preferences, len(d.Recipients))
		for i, recipient := range d.Recipients {
			closed, prefs, err := lockOwner(ctx, q, recipient)
			if err != nil {
				return n.Result{}, safe(err)
			}
			closedByRecipient[i], prefsByRecipient[i] = closed, prefs
		}
		now = nowFn().UTC()
		for i, recipient := range d.Recipients {
			entry := n.RecipientResult{Recipient: recipient}
			if closedByRecipient[i] {
				entry.SuppressionReason = n.SuppressionAccountClosed
			} else if d.Type == "interaction" && !interactionAllowed(d.TitleKey, prefsByRecipient[i]) {
				entry.SuppressionReason = n.SuppressionInteractionDisabled
			} else if d.TitleKey == "notifications.interaction.like" {
				rows, err := q.InsertLikeSubject(ctx, db.InsertLikeSubjectParams{
					Owner:   recipient,
					Source:  d.Source,
					Subject: d.Subject,
				})
				if err != nil {
					return n.Result{}, safe(err)
				}
				if rows == 0 {
					entry.SuppressionReason = n.SuppressionDuplicateInteraction
				}
			}
			entry, e = writeNotification(ctx, q, d, entry, now, window)
			if e != nil {
				return n.Result{}, e
			}
			result.Recipients = append(result.Recipients, entry)
		}
	}
	if !result.Ignored {
		if e = q.UpdateRevisionNumber(ctx, db.UpdateRevisionNumberParams{
			Source:   d.Source,
			Subject:  d.Subject,
			Revision: d.Revision,
		}); e != nil {
			return n.Result{}, safe(e)
		}
	}
	saved, e := json.Marshal(result)
	if e != nil {
		return n.Result{}, n.ErrUnavailable
	}
	if e = q.InsertInboxReceipt(ctx, db.InsertInboxReceiptParams{
		Source:      d.Source,
		EventID:     d.ID,
		Subject:     d.Subject,
		Revision:    d.Revision,
		Fingerprint: hash,
		Result:      saved,
		ConsumedAt:  ts(now),
	}); e != nil {
		return n.Result{}, safe(e)
	}
	if e = tx.Commit(ctx); e != nil {
		return n.Result{}, safe(e)
	}
	return result, nil
}

func writeNotification(ctx context.Context, q *db.Queries, d n.Event, result n.RecipientResult, now time.Time, window time.Duration) (n.RecipientResult, error) {
	presentation := d.PresentationFor(result.Recipient)
	params, e := json.Marshal(presentation.TitleParams)
	if e != nil {
		return n.RecipientResult{}, n.ErrInput
	}
	if result.SuppressionReason == "" {
		if d.Type == "interaction" {
			foundID, err := q.FindAggregatableInteractionItem(ctx, db.FindAggregatableInteractionItemParams{
				Owner:        result.Recipient,
				SourceModule: d.Source,
				TargetKind:   presentation.Target.Kind,
				TargetID:     presentation.Target.ID,
				TitleKey:     presentation.TitleKey,
				TitleParams:  params,
				CreatedAt:    ts(now.Add(-window)),
			})
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return n.RecipientResult{}, safe(err)
			}
			if err == nil {
				result.ID = foundID
			}
		}
		if result.ID != "" {
			uid, err := toUUID(result.ID)
			if err != nil {
				return n.RecipientResult{}, err
			}
			e = q.IncrementItemCount(ctx, db.IncrementItemCountParams{
				Column1:   uid,
				UpdatedAt: ts(now),
			})
		} else {
			newID := uuid.New()
			result.ID = newID.String()
			e = q.InsertNotificationItem(ctx, db.InsertNotificationItemParams{
				Column1:      pgtype.UUID{Bytes: newID, Valid: true},
				Owner:        result.Recipient,
				Box:          n.BoxForTitleKey(presentation.TitleKey),
				Type:         d.Type,
				SourceModule: d.Source,
				TargetKind:   presentation.Target.Kind,
				TargetID:     presentation.Target.ID,
				TitleKey:     presentation.TitleKey,
				TitleParams:  params,
				CreatedAt:    ts(now),
			})
		}
		if e != nil {
			return n.RecipientResult{}, safe(e)
		}
	}
	return result, nil
}

// BuildListQuery constructs the parameterized filtered list query using squirrel.
func BuildListQuery(owner string, q n.ListQuery, c n.Cursor, limit int, cutoffs n.RetentionCutoffs) (string, []any, error) {
	if limit < 1 || limit > 101 || (c.ID == "") != c.UpdatedAt.IsZero() {
		return "", nil, n.ErrInput
	}
	b := sq.StatementBuilder.PlaceholderFormat(sq.Dollar).
		Select("id::text", "type", "source_module", "target_kind", "target_id", "title_key", "title_params", "created_at", "updated_at", "read_at", "count").
		From("notifications.items").
		Where(sq.Eq{"owner": owner})
	if q.Box != "" {
		b = b.Where(sq.Eq{"box": q.Box})
	}
	if q.Type != "" {
		b = b.Where(sq.Eq{"type": q.Type})
	}
	if q.UnreadOnly {
		b = b.Where("read_at IS NULL")
	}
	if c.ID != "" {
		b = b.Where("(updated_at, id) < (?, ?::uuid)", c.UpdatedAt, c.ID)
	}
	if q.UnreadOnly {
		b = b.Where(sq.Gt{"created_at": cutoffs.Unread})
	} else {
		b = b.Where("(read_at > ? OR (read_at IS NULL AND created_at > ?))", cutoffs.Read, cutoffs.Unread)
	}
	return b.OrderBy("updated_at DESC", "id DESC").Limit(uint64(limit)).ToSql()
}

func (r *Repository) ListFiltered(ctx context.Context, owner string, q n.ListQuery, c n.Cursor, limit int, cutoffs n.RetentionCutoffs) ([]n.Notification, error) {
	pool, e := r.pool()
	if e != nil {
		return nil, e
	}
	if e = r.ensureOpenOwner(ctx, owner); e != nil {
		return nil, e
	}
	query, args, e := BuildListQuery(owner, q, c, limit, cutoffs)
	if e != nil {
		return nil, e
	}
	rows, e := pool.Query(ctx, query, args...)
	if e != nil {
		return nil, safe(e)
	}
	defer rows.Close()
	out := []n.Notification{}
	for rows.Next() {
		var v n.Notification
		var params []byte
		if e = rows.Scan(&v.ID, &v.Type, &v.SourceModule, &v.Target.Kind, &v.Target.ID, &v.TitleKey, &params, &v.CreatedAt, &v.UpdatedAt, &v.ReadAt, &v.Count); e != nil {
			return nil, safe(e)
		}
		if e = json.Unmarshal(params, &v.TitleParams); e != nil {
			return nil, n.UnavailableError{Reason: n.ReasonCorruptStoredJSON}
		}
		out = append(out, v)
	}
	return out, safe(rows.Err())
}

func (r *Repository) UnreadSummary(ctx context.Context, owner string, unreadCutoff time.Time) (n.UnreadSummary, error) {
	pool, e := r.pool()
	if e != nil {
		return n.UnreadSummary{}, e
	}
	if e = r.ensureOpenOwner(ctx, owner); e != nil {
		return n.UnreadSummary{}, e
	}
	return unreadSummary(ctx, db.New(pool), owner, unreadCutoff)
}

func unreadSummary(ctx context.Context, q *db.Queries, owner string, cutoff time.Time) (n.UnreadSummary, error) {
	rows, e := q.ListUnreadSummaryGroups(ctx, db.ListUnreadSummaryGroupsParams{
		Owner:     owner,
		CreatedAt: ts(cutoff),
	})
	if e != nil {
		return n.UnreadSummary{}, safe(e)
	}
	var out n.UnreadSummary
	for _, row := range rows {
		out.Count += row.Cnt
		switch row.Box {
		case n.BoxInteraction:
			out.ByBox.Interaction += row.Cnt
		case n.BoxReview:
			out.ByBox.Review += row.Cnt
		case n.BoxVerification:
			out.ByBox.Verification += row.Cnt
		default:
			out.ByBox.System += row.Cnt
		}
		switch row.Type {
		case "interaction":
			out.ByType.Interaction += row.Cnt
		case "business":
			out.ByType.Business += row.Cnt
		case "security":
			out.ByType.Security += row.Cnt
		case "account":
			out.ByType.Account += row.Cnt
		}
	}
	return out, nil
}

// updateInbox serializes a recipient's write and unread summary with delivery and closure.
func (r *Repository) updateInbox(ctx context.Context, owner string, clock n.RetentionClock, mutate func(pgx.Tx, *db.Queries, time.Time, n.RetentionCutoffs) error) (n.UnreadSummary, error) {
	pool, e := r.pool()
	if e != nil {
		return n.UnreadSummary{}, e
	}
	tx, e := pool.BeginTx(ctx, pgx.TxOptions{})
	if e != nil {
		return n.UnreadSummary{}, safe(e)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	closed, _, e := lockOwner(ctx, q, owner)
	if e != nil {
		return n.UnreadSummary{}, safe(e)
	}
	if closed {
		return n.UnreadSummary{}, n.ErrForbidden
	}
	now, cutoffs := clock()
	if e = mutate(tx, q, now, cutoffs); e != nil {
		return n.UnreadSummary{}, e
	}
	summary, e := unreadSummary(ctx, q, owner, cutoffs.Unread)
	if e != nil {
		return n.UnreadSummary{}, e
	}
	if e = tx.Commit(ctx); e != nil {
		return n.UnreadSummary{}, safe(e)
	}
	return summary, nil
}

func (r *Repository) MarkRead(ctx context.Context, owner, id string, clock n.RetentionClock) (n.UnreadSummary, error) {
	return r.updateInbox(ctx, owner, clock, func(_ pgx.Tx, q *db.Queries, now time.Time, cutoffs n.RetentionCutoffs) error {
		uid, err := toUUID(id)
		if err != nil {
			return err
		}
		exists, e := q.MarkNotificationRead(ctx, db.MarkNotificationReadParams{
			Owner:     owner,
			Column2:   uid,
			Column3:   ts(now),
			CreatedAt: ts(cutoffs.Unread),
			ReadAt:    ts(cutoffs.Read),
		})
		if e != nil {
			return safe(e)
		}
		if !exists {
			return n.ErrNotFound
		}
		return nil
	})
}

func (r *Repository) MarkAllReadFiltered(ctx context.Context, owner string, filter n.ReadFilter, clock n.RetentionClock) (n.UnreadSummary, error) {
	return r.updateInbox(ctx, owner, clock, func(tx pgx.Tx, _ *db.Queries, now time.Time, cutoffs n.RetentionCutoffs) error {
		b := sq.StatementBuilder.PlaceholderFormat(sq.Dollar).
			Update("notifications.items").
			Set("read_at", sq.Expr("greatest(?::timestamptz, created_at)", now.UTC())).
			Where(sq.Eq{"owner": owner}).
			Where("read_at IS NULL").
			Where(sq.Gt{"created_at": cutoffs.Unread.UTC()})
		if filter.Box != "" {
			b = b.Where(sq.Eq{"box": filter.Box})
		}
		if filter.Type != "" {
			b = b.Where(sq.Eq{"type": filter.Type})
		}
		query, args, err := b.ToSql()
		if err != nil {
			return safe(err)
		}
		_, e := tx.Exec(ctx, query, args...)
		return safe(e)
	})
}

func (r *Repository) Delete(ctx context.Context, owner, id string, clock n.RetentionClock) (n.UnreadSummary, error) {
	return r.updateInbox(ctx, owner, clock, func(_ pgx.Tx, q *db.Queries, _ time.Time, _ n.RetentionCutoffs) error {
		uid, err := toUUID(id)
		if err != nil {
			return err
		}
		_, e := q.DeleteNotificationItem(ctx, db.DeleteNotificationItemParams{
			Owner:   owner,
			Column2: uid,
		})
		return safe(e)
	})
}

func (r *Repository) Preferences(ctx context.Context, owner string) (n.Preferences, error) {
	pool, err := r.pool()
	if err != nil {
		return n.Preferences{}, err
	}
	row, err := db.New(pool).GetOwnerPreferencesWithClosed(ctx, owner)
	if err != nil {
		return n.Preferences{}, safe(err)
	}
	if row.Closed {
		return n.Preferences{}, n.ErrForbidden
	}
	return n.Preferences{ReplyEnabled: row.ReplyEnabled, LikeEnabled: row.LikeEnabled}, nil
}

func (r *Repository) UpdatePreferences(ctx context.Context, owner string, patch n.PreferencesUpdate) (n.Preferences, error) {
	if patch.ReplyEnabled == nil && patch.LikeEnabled == nil {
		return n.Preferences{}, n.ErrInput
	}
	pool, e := r.pool()
	if e != nil {
		return n.Preferences{}, e
	}
	tx, e := pool.BeginTx(ctx, pgx.TxOptions{})
	if e != nil {
		return n.Preferences{}, safe(e)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	closed, prefs, e := lockOwner(ctx, q, owner)
	if closed {
		return n.Preferences{}, n.ErrForbidden
	}
	if e != nil {
		return n.Preferences{}, safe(e)
	}
	if patch.ReplyEnabled != nil {
		prefs.ReplyEnabled = *patch.ReplyEnabled
	}
	if patch.LikeEnabled != nil {
		prefs.LikeEnabled = *patch.LikeEnabled
	}
	if e = q.UpsertPreferences(ctx, db.UpsertPreferencesParams{
		Owner:        owner,
		ReplyEnabled: prefs.ReplyEnabled,
		LikeEnabled:  prefs.LikeEnabled,
	}); e != nil {
		return n.Preferences{}, safe(e)
	}
	return prefs, safe(tx.Commit(ctx))
}

func (r *Repository) CloseAccount(ctx context.Context, owner, closureID string, now time.Time) error {
	pool, e := r.pool()
	if e != nil {
		return e
	}
	tx, e := pool.BeginTx(ctx, pgx.TxOptions{})
	if e != nil {
		return safe(e)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := db.New(tx)
	if e = q.AcquireAdvisoryLock(ctx, "notifications:owner:"+owner); e != nil {
		return safe(e)
	}
	saved, e := q.GetClosedOwnerID(ctx, owner)
	if e == nil {
		if saved != closureID {
			return n.ErrConflict
		}
		return nil
	}
	if !errors.Is(e, pgx.ErrNoRows) {
		return safe(e)
	}
	if e = q.InsertClosedOwner(ctx, db.InsertClosedOwnerParams{
		Owner:     owner,
		ClosureID: closureID,
		ClosedAt:  ts(now),
	}); e != nil {
		return safe(e)
	}
	if e = q.DeleteOwnerItems(ctx, owner); e != nil {
		return safe(e)
	}
	if e = q.DeleteOwnerPreferences(ctx, owner); e != nil {
		return safe(e)
	}
	return safe(tx.Commit(ctx))
}

func (r *Repository) Cleanup(ctx context.Context, cutoffs n.RetentionCutoffs, limit int) (int64, error) {
	if limit < 1 || limit > 10000 {
		return 0, n.ErrInput
	}
	pool, e := r.pool()
	if e != nil {
		return 0, e
	}
	count, e := db.New(pool).CleanupExpiredItems(ctx, db.CleanupExpiredItemsParams{
		Column1: ts(cutoffs.Read),
		Column2: ts(cutoffs.Unread),
		Limit:   int32(limit),
	})
	return count, safe(e)
}

func (r *Repository) MaintenanceStats(ctx context.Context, cutoffs n.RetentionCutoffs) (n.MaintenanceStats, error) {
	var stats n.MaintenanceStats
	pool, e := r.pool()
	if e != nil {
		return n.MaintenanceStats{}, e
	}
	q := db.New(pool)
	row, e := q.GetExpiredItemsStats(ctx, db.GetExpiredItemsStatsParams{
		ReadAt:    ts(cutoffs.Read),
		CreatedAt: ts(cutoffs.Unread),
	})
	if e != nil {
		return n.MaintenanceStats{}, safe(e)
	}
	stats.ExpiredItems = row.ExpiredCount
	if row.OldestAt.Valid {
		t := row.OldestAt.Time.UTC()
		stats.OldestExpiredAt = &t
	}
	inboxEst, e := r.estimateTableRows(ctx, q, "inbox")
	if e != nil {
		return n.MaintenanceStats{}, e
	}
	revEst, e := r.estimateTableRows(ctx, q, "revisions")
	if e != nil {
		return n.MaintenanceStats{}, e
	}
	stats.EstimatedInboxRows = inboxEst
	stats.EstimatedRevisionRows = revEst
	return stats, nil
}

func (r *Repository) estimateTableRows(ctx context.Context, q *db.Queries, table string) (int64, error) {
	estimate, e := q.EstimateTableReltuples(ctx, table)
	if e != nil {
		return 0, safe(e)
	}
	if estimate >= 0 {
		return int64(estimate), nil
	}
	var bounded int64
	switch table {
	case "inbox":
		bounded, e = q.CountInboxBounded(ctx)
	case "revisions":
		bounded, e = q.CountRevisionsBounded(ctx)
	default:
		return 0, n.ErrInput
	}
	return bounded, safe(e)
}
