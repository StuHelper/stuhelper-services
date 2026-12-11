package postgres

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/StuHelper/stuhelper-platform/migrate"
	s "github.com/StuHelper/stuhelper-services/search"
	"github.com/StuHelper/stuhelper-services/search/internal/activityday"
	"github.com/StuHelper/stuhelper-services/search/postgres/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

func validDBString(v string) bool {
	return utf8.ValidString(v) && !strings.ContainsRune(v, 0)
}

//go:embed migrations/*.sql
var migrations embed.FS

type Repository struct {
	// CheckFirstRevision reads the current source revision for objects no longer
	// represented locally after terminal retention has started for that source.
	CheckFirstRevision func(context.Context, string, string) (int64, error)
	Pool               *pgxpool.Pool
	mu                 sync.Mutex
	cursorKey          []byte
}

func splitAfter(after string) (string, string, bool) {
	if after == "" {
		return "", "", true
	}
	src, id, ok := strings.Cut(after, "/")
	if !ok || src == "" || id == "" {
		return "", "", false
	}
	return src, id, true
}

// IndexRevision returns a lightweight revision stamp over ready search documents
// and activities for conditional HTTP 304 short-circuiting.
func (r *Repository) IndexRevision(ctx context.Context) (string, bool, error) {
	if r == nil || r.Pool == nil {
		return "", false, s.ErrUnavailable
	}
	row, err := db.New(r.Pool).GetIndexRevision(ctx)
	if err != nil {
		return "", false, safe(err)
	}
	if !row.Ready {
		return "", false, nil
	}
	return fmt.Sprintf("srch:%d:%d:%d:%d:%d:%d", row.DocCount, row.DocRevSum, row.DocDigest, row.ActCount, row.ActRevSum, row.ActDigest), true, nil
}

func (r *Repository) CursorKey(ctx context.Context) ([]byte, error) {
	if r == nil || r.Pool == nil {
		return nil, s.ErrUnavailable
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.cursorKey) == 32 {
		return r.cursorKey, nil
	}
	key, err := db.New(r.Pool).GetCursorKey(ctx)
	if err != nil {
		return nil, safe(err)
	}
	if len(key) != 32 {
		return nil, s.ErrUnavailable
	}
	r.cursorKey = append([]byte(nil), key...)
	return r.cursorKey, nil
}

func safe(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, s.ErrConflict) {
		return err
	}
	return s.ErrUnavailable
}

func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return s.ErrUnavailable
	}
	if err := migrate.Up(ctx, pool, migrate.Options{
		Schema: "search",
		FS:     migrations,
		Dir:    "migrations",
	}); err != nil {
		return err
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	if err = q.AcquireAdvisoryXactLock(ctx, 726391840129); err != nil {
		return err
	}
	if err = switchActivityCalendar(ctx, q, activityday.Zone); err != nil {
		return err
	}
	key := make([]byte, 32)
	if _, err = rand.Read(key); err != nil {
		return err
	}
	if err = q.SetCursorKeyIfNull(ctx, key); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Rebuild takes the exclusive advisory lock; daily event consumption uses the shared advisory lock.
func lock(ctx context.Context, q *db.Queries) error {
	return q.AcquireAdvisoryXactLock(ctx, 726391840130)
}

func lockShared(ctx context.Context, q *db.Queries) error {
	return q.AcquireAdvisoryXactLockShared(ctx, 726391840130)
}

func (r *Repository) withInboxTx(ctx context.Context, src, eventType, id, digest string, original any, apply func(*db.Queries) error) error {
	if r == nil || r.Pool == nil {
		return s.ErrUnavailable
	}
	tx, err := r.Pool.Begin(ctx)
	if err != nil {
		return safe(err)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	if err = lockShared(ctx, q); err != nil {
		return safe(err)
	}
	if seen, err := replayed(ctx, q, src, eventType, id, digest, original); seen || err != nil {
		return err
	}
	n, err := q.InsertInboxReceipt(ctx, db.InsertInboxReceiptParams{
		Source:    src,
		EventType: eventType,
		ID:        id,
		Digest:    digest,
	})
	if err != nil {
		return safe(err)
	}
	if n == 0 {
		seen, err := replayed(ctx, q, src, eventType, id, digest, original)
		if err != nil || seen {
			return err
		}
		return s.ErrUnavailable
	}
	if err = apply(q); err != nil {
		return safe(err)
	}
	return safe(tx.Commit(ctx))
}

func put(ctx context.Context, q *db.Queries, d s.Document, equal bool) error {
	b, e := json.Marshal(d)
	if e != nil {
		return e
	}
	return q.UpsertDocument(ctx, db.UpsertDocumentParams{
		Source:   d.Target.Source,
		ID:       d.Target.ID,
		Revision: d.Revision,
		AtUtc:    pgtype.Timestamptz{Time: d.At.UTC(), Valid: true},
		Data:     b,
		Column6:  equal,
	})
}

// Before event types were stored, one receipt covered every event with the same
// source and ID. Its digest was computed over the original, unnormalized event.
func replayed(ctx context.Context, q *db.Queries, source, eventType, id, digest string, original any) (bool, error) {
	row, err := q.GetInboxReceipt(ctx, db.GetInboxReceiptParams{
		Source:    source,
		ID:        id,
		EventType: eventType,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, safe(err)
	}
	if row.EventType == "" {
		raw, err := json.Marshal(original)
		if err != nil {
			return false, safe(err)
		}
		sum := sha256.Sum256(raw)
		digest = hex.EncodeToString(sum[:])
	}
	if row.Digest != digest {
		return false, s.ErrConflict
	}
	return true, nil
}

func (r *Repository) Apply(ctx context.Context, event s.Event, digest string) error {
	return r.withInboxTx(ctx, event.Source, event.Type, event.ID, digest, event, func(q *db.Queries) error {
		verify, err := q.NeedsFirstRevisionCheck(ctx, db.NeedsFirstRevisionCheckParams{
			Source: event.Source,
			ID:     event.Data.Target.ID,
		})
		if err != nil {
			return err
		}
		if verify {
			if r.CheckFirstRevision == nil {
				return s.ErrUnavailable
			}
			revision, err := r.CheckFirstRevision(ctx, event.Source, event.Data.Target.ID)
			if err != nil {
				return err
			}
			if revision != event.Data.Revision {
				return nil
			}
		}
		return put(ctx, q, event.Data, false)
	})
}

func (r *Repository) Candidates(ctx context.Context, f s.Filter) ([]s.Candidate, error) {
	if r == nil || r.Pool == nil {
		return nil, s.ErrUnavailable
	}
	q := db.New(r.Pool)
	ready, e := q.IsReady(ctx)
	if e != nil {
		return nil, safe(e)
	}
	if !ready {
		return nil, s.ErrIndexBuilding
	}
	if (f.Sort != "" && f.Sort != "relevance" && f.Sort != "recent") || f.Limit < 1 || f.Limit > 100 || !validDBString(f.Query) || !validDBString(f.After) || !validDBString(f.Kind) || !validDBString(f.SchoolID) || !validDBString(f.CourseID) || !validDBString(f.TeacherID) {
		return nil, s.ErrInput
	}
	normQ, terms := s.NormalizeQuery(f.Query)
	if terms == nil {
		terms = []string{}
	}
	var afterBucket, afterKindRank int
	var afterSource, afterID string
	var afterAt time.Time
	var hasCursor bool
	recent := f.Sort == "recent"
	if recent {
		afterAt, afterSource, afterID, hasCursor, e = s.ParseRecentAfter(f.After)
	} else {
		afterBucket, afterKindRank, afterSource, afterID, hasCursor, e = s.ParseSearchAfter(f.After, normQ != "")
	}
	if e != nil {
		return nil, e
	}

	out := []s.Candidate{}
	switch {
	case normQ == "" && recent:
		rows, err := q.ListCandidatesNoQueryRecent(ctx, db.ListCandidatesNoQueryRecentParams{
			Column1: hasCursor,
			Column2: afterAt,
			Column3: afterSource,
			Column4: afterID,
			Column5: f.Kind,
			Column6: f.SchoolID,
			Column7: f.CourseID,
			Column8: f.TeacherID,
			Limit:   int32(f.Limit),
		})
		if err != nil {
			return nil, safe(err)
		}
		for _, b := range rows {
			var d s.Document
			if err := json.Unmarshal(b, &d); err != nil {
				return nil, s.ErrUnavailable
			}
			out = append(out, s.Candidate{Document: d, After: fmt.Sprintf("recent:%d:%s/%s", d.At.UnixMicro(), d.Target.Source, d.Target.ID)})
		}
	case normQ == "":
		rows, err := q.ListCandidatesNoQueryDefault(ctx, db.ListCandidatesNoQueryDefaultParams{
			Column1: afterSource,
			Column2: afterID,
			Column3: f.Kind,
			Column4: f.SchoolID,
			Column5: f.CourseID,
			Column6: f.TeacherID,
			Limit:   int32(f.Limit),
		})
		if err != nil {
			return nil, safe(err)
		}
		for _, b := range rows {
			var d s.Document
			if err := json.Unmarshal(b, &d); err != nil {
				return nil, s.ErrUnavailable
			}
			out = append(out, s.Candidate{Document: d, After: fmt.Sprintf("0:0:%s/%s", d.Target.Source, d.Target.ID)})
		}
	case recent:
		rows, err := q.ListCandidatesQueryRecent(ctx, db.ListCandidatesQueryRecentParams{
			Column1:  normQ,
			Column2:  terms,
			Column3:  f.Kind,
			Column4:  f.SchoolID,
			Column5:  f.CourseID,
			Column6:  f.TeacherID,
			Column7:  hasCursor,
			Column8:  afterAt,
			Column9:  afterSource,
			Column10: afterID,
			Limit:    int32(f.Limit),
		})
		if err != nil {
			return nil, safe(err)
		}
		for _, b := range rows {
			var d s.Document
			if err := json.Unmarshal(b, &d); err != nil {
				return nil, s.ErrUnavailable
			}
			out = append(out, s.Candidate{Document: d, After: fmt.Sprintf("recent:%d:%s/%s", d.At.UnixMicro(), d.Target.Source, d.Target.ID)})
		}
	default:
		rows, err := q.ListCandidatesQueryRanked(ctx, db.ListCandidatesQueryRankedParams{
			Column1:  normQ,
			Column2:  terms,
			Column3:  f.Kind,
			Column4:  f.SchoolID,
			Column5:  f.CourseID,
			Column6:  f.TeacherID,
			Column7:  hasCursor,
			Column8:  int32(afterBucket),
			Column9:  int32(afterKindRank),
			Column10: afterSource,
			Column11: afterID,
			Limit:    int32(f.Limit),
		})
		if err != nil {
			return nil, safe(err)
		}
		for _, row := range rows {
			var d s.Document
			if err := json.Unmarshal(row.Data, &d); err != nil {
				return nil, s.ErrUnavailable
			}
			out = append(out, s.Candidate{Document: d, After: fmt.Sprintf("%d:%d:%s/%s", row.Bucket, row.KindRank, d.Target.Source, d.Target.ID)})
		}
	}
	return out, nil
}

func putDocumentBatch(ctx context.Context, q *db.Queries, docs []s.Document) error {
	if len(docs) == 0 {
		return nil
	}
	sources := make([]string, len(docs))
	ids := make([]string, len(docs))
	revisions := make([]int64, len(docs))
	payloads := make([]string, len(docs))
	seen := make(map[string]bool, len(docs))
	for i, d := range docs {
		k := d.Target.Source + "/" + d.Target.ID
		if seen[k] {
			return s.ErrUnavailable
		}
		seen[k] = true
		b, err := json.Marshal(d)
		if err != nil {
			return err
		}
		sources[i] = d.Target.Source
		ids[i] = d.Target.ID
		revisions[i] = d.Revision
		payloads[i] = string(b)
	}
	stale, err := q.HasStaleDocumentsInBatch(ctx, db.HasStaleDocumentsInBatchParams{
		Column1: sources,
		Column2: ids,
		Column3: revisions,
	})
	if err != nil {
		return err
	}
	if stale {
		return s.ErrConflict
	}
	return q.UpsertDocumentBatch(ctx, db.UpsertDocumentBatchParams{
		Column1: sources,
		Column2: ids,
		Column3: revisions,
		Column4: payloads,
	})
}

func putActivityBatch(ctx context.Context, q *db.Queries, docs []s.ActivitySnapshot) error {
	if len(docs) == 0 {
		return nil
	}
	sources := make([]string, len(docs))
	ids := make([]string, len(docs))
	kinds := make([]string, len(docs))
	objectIDs := make([]string, len(docs))
	days := make([]string, len(docs))
	revisions := make([]int64, len(docs))
	payloads := make([]string, len(docs))
	seen := make(map[string]bool, len(docs))
	for i, d := range docs {
		k := d.Source + "/" + d.ID
		if seen[k] {
			return s.ErrUnavailable
		}
		seen[k] = true
		b, err := json.Marshal(d)
		if err != nil {
			return err
		}
		sources[i] = d.Source
		ids[i] = d.ID
		kinds[i] = d.Target.Kind
		objectIDs[i] = d.Target.ID
		days[i] = d.Day
		revisions[i] = d.Revision
		payloads[i] = string(b)
	}
	stale, err := q.HasStaleActivitiesInBatch(ctx, db.HasStaleActivitiesInBatchParams{
		Column1: sources,
		Column2: ids,
		Column3: revisions,
	})
	if err != nil {
		return err
	}
	if stale {
		return s.ErrConflict
	}
	return q.UpsertActivityBatch(ctx, db.UpsertActivityBatchParams{
		Column1: sources,
		Column2: ids,
		Column3: kinds,
		Column4: objectIDs,
		Column5: days,
		Column6: revisions,
		Column7: payloads,
	})
}

func (r *Repository) Rebuild(ctx context.Context, load func(func([]s.Document) error, func([]s.ActivitySnapshot) error) error) error {
	return r.RebuildWindow(ctx, time.Time{}, time.Time{}, load)
}

func (r *Repository) RebuildWindow(ctx context.Context, from, to time.Time, load func(func([]s.Document) error, func([]s.ActivitySnapshot) error) error) error {
	return r.RebuildWindowAt(ctx, time.Time{}, from, to, load)
}

// ActivityBackfillRequired reports whether the first rebuild must warm all supported dates.
func (r *Repository) ActivityBackfillRequired(ctx context.Context) (bool, error) {
	if r == nil || r.Pool == nil {
		return false, s.ErrUnavailable
	}
	pending, err := db.New(r.Pool).IsActivityBackfillRequired(ctx)
	return pending, safe(err)
}

func (r *Repository) VerifiedActivityWindow(ctx context.Context, from, to time.Time) (bool, error) {
	if r == nil || r.Pool == nil {
		return false, s.ErrUnavailable
	}
	verified, err := db.New(r.Pool).IsVerifiedActivityWindow(ctx, db.IsVerifiedActivityWindowParams{
		ActivityCalendar: activityday.Zone,
		Column2:          activityday.Date(from),
		Column3:          activityday.Date(to),
	})
	return verified, safe(err)
}

func (r *Repository) RebuildWindowAt(ctx context.Context, rebuiltAt, from, to time.Time, load func(func([]s.Document) error, func([]s.ActivitySnapshot) error) error) error {
	if r == nil || r.Pool == nil {
		return s.ErrUnavailable
	}
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return safe(e)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	if e = lock(ctx, q); e != nil {
		return safe(e)
	}
	// Preserve revision tombstones for objects absent from the snapshot without rewriting already-hidden rows or wiping activities outside [from, to).
	if e = q.HideAllVisibleDocuments(ctx); e != nil {
		return safe(e)
	}
	var firstDay, afterLastDay string
	if !from.IsZero() && !to.IsZero() {
		firstDay, afterLastDay = activityday.Date(from), activityday.Date(to)
		e = q.HideVisibleActivitiesInWindow(ctx, db.HideVisibleActivitiesInWindowParams{
			Column1: firstDay,
			Column2: afterLastDay,
		})
	} else {
		e = q.HideAllVisibleActivities(ctx)
	}
	if e != nil {
		return safe(e)
	}
	e = load(func(docs []s.Document) error {
		return putDocumentBatch(ctx, q, docs)
	}, func(docs []s.ActivitySnapshot) error {
		return putActivityBatch(ctx, q, docs)
	})
	if e != nil {
		return safe(e)
	}
	if e = q.MarkRebuilt(ctx, db.MarkRebuiltParams{
		Column1: !rebuiltAt.IsZero(),
		Column2: rebuiltAt.UTC(),
		Column3: firstDay,
		Column4: afterLastDay,
	}); e != nil {
		return safe(e)
	}
	return safe(tx.Commit(ctx))
}

func (r *Repository) Status(ctx context.Context) (s.Status, error) {
	if r == nil || r.Pool == nil {
		return s.Status{}, s.ErrUnavailable
	}
	q := db.New(r.Pool)
	out := s.Status{
		Documents:  map[string]s.SourceCounts{},
		Activities: map[string]s.SourceCounts{},
	}
	st, e := q.GetStateStatus(ctx)
	if e != nil {
		return s.Status{}, safe(e)
	}
	out.Ready = st.Ready
	if st.RebuiltAt.Valid {
		t := st.RebuiltAt.Time.UTC()
		out.RebuiltAt = &t
	}
	out.ActivityWindowFrom = st.ActivityFromText
	out.ActivityWindowTo = st.ActivityToText

	docRows, e := q.CountDocumentsBySource(ctx)
	if e != nil {
		return s.Status{}, safe(e)
	}
	for _, row := range docRows {
		out.Documents[row.Source] = s.SourceCounts{Total: row.Total, Visible: row.Visible}
	}
	actRows, e := q.CountActivitiesBySource(ctx)
	if e != nil {
		return s.Status{}, safe(e)
	}
	for _, row := range actRows {
		out.Activities[row.Source] = s.SourceCounts{Total: row.Total, Visible: row.Visible}
	}
	if out.InboxCount, e = q.CountInbox(ctx); e != nil {
		return s.Status{}, safe(e)
	}
	return out, nil
}

func (r *Repository) CheckRuntime(ctx context.Context) error {
	if r == nil || r.Pool == nil {
		return s.ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	q := db.New(r.Pool)
	unsafe, e := q.CheckRuntimeRoleUnsafe(ctx, activityday.Zone)
	if e != nil || unsafe {
		return s.ErrUnavailable
	}
	for _, req := range []struct {
		table string
		privs []string
	}{
		{"search.documents", []string{"SELECT", "INSERT", "UPDATE"}},
		{"search.activities", []string{"SELECT", "INSERT", "UPDATE"}},
		{"search.state", []string{"SELECT", "UPDATE"}},
		{"search.rankings", []string{"SELECT", "INSERT", "UPDATE"}},
		{"search.inbox", []string{"SELECT", "INSERT"}},
	} {
		for _, priv := range req.privs {
			ok, err := q.HasTablePrivilege(ctx, db.HasTablePrivilegeParams{
				Column1: req.table,
				Column2: priv,
			})
			if err != nil || !ok {
				return s.ErrUnavailable
			}
		}
	}
	forbidden, e := q.CheckRuntimeForbidden(ctx)
	if e != nil || forbidden {
		return s.ErrUnavailable
	}
	return nil
}
