package postgres

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/StuHelper/stuhelper-platform/migrate"
	"github.com/StuHelper/stuhelper-platform/outbox"
	f "github.com/StuHelper/stuhelper-services/favorites"
	"github.com/StuHelper/stuhelper-services/favorites/postgres/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Error preserves a sanitized repository operation name and PostgreSQL SQLSTATE
// for server-side diagnostics while unwrapping to favorites.ErrUnavailable.
type Error struct {
	Op       string
	SQLState string
}

func (e *Error) Error() string {
	if e == nil {
		return f.ErrUnavailable.Error()
	}
	if e.SQLState != "" {
		return "favorites postgres " + e.Op + ": unavailable (sqlstate " + e.SQLState + ")"
	}
	if e.Op != "" {
		return "favorites postgres " + e.Op + ": unavailable"
	}
	return f.ErrUnavailable.Error()
}
func (e *Error) Unwrap() error { return f.ErrUnavailable }

type Repository struct {
	Pool     *pgxpool.Pool
	revision atomic.Uint64
}

func (r *Repository) readyDB() bool { return r != nil && r.Pool != nil }

// OutboxQueue returns the shared transactional outbox queue for favorites.
func (r *Repository) OutboxQueue() (*outbox.Queue, error) {
	return outbox.New("favorites")
}

// DirectoryRevision changes before a committed local mutation returns.
func (r *Repository) DirectoryRevision() uint64 { return r.revision.Load() }

type transaction struct {
	metricsChanged bool
	ctx            context.Context
	tx             pgx.Tx
	q              *db.Queries
	owner          string
}

func validText(s string, max int) bool {
	return s != "" && utf8.ValidString(s) && utf8.RuneCountInString(s) <= max && !strings.ContainsFunc(s, unicode.IsControl)
}

func safeOp(op string, e error) error {
	if e == nil {
		return nil
	}
	if errors.Is(e, pgx.ErrNoRows) {
		return f.ErrNotFound
	}
	if errors.Is(e, context.Canceled) || errors.Is(e, context.DeadlineExceeded) {
		return e
	}
	var diag *Error
	if errors.As(e, &diag) {
		return e
	}
	var p *pgconn.PgError
	if errors.As(e, &p) {
		if p.Code == "23505" || p.Code == "23503" {
			return f.ErrConflict
		}
		return &Error{Op: op, SQLState: p.Code}
	}
	return &Error{Op: op}
}

func safe(e error) error { return safeOp("db", e) }

func Migrate(ctx context.Context, pool *pgxpool.Pool) error {
	if pool == nil {
		return f.ErrUnavailable
	}
	if err := migrate.Up(ctx, pool, migrate.Options{
		Schema: "favorites",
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
	if err = q.AcquireStaticAdvisoryXactLock(ctx, 726391840119); err != nil {
		return err
	}
	if err = switchActivityCalendar(ctx, tx, q, true); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (r *Repository) Ready(ctx context.Context) error {
	if !r.readyDB() {
		return f.ErrUnavailable
	}
	ready, err := db.New(r.Pool).CheckReady(ctx)
	if err != nil || !ready {
		return f.ErrUnavailable
	}
	return nil
}

func (r *Repository) CheckRuntime(ctx context.Context) error {
	if e := r.Ready(ctx); e != nil {
		return e
	}
	unsafe, err := db.New(r.Pool).CheckRuntimeUnsafe(ctx)
	if err != nil || unsafe {
		return f.ErrUnavailable
	}
	return nil
}

func (r *Repository) Transaction(ctx context.Context, owner string, run func(f.Transaction) error) error {
	if !r.readyDB() {
		return f.ErrUnavailable
	}
	tx, e := r.Pool.Begin(ctx)
	if e != nil {
		return safeOp("tx.begin", e)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	if e = q.AcquireAdvisoryXactLock(ctx, "favorites:"+owner); e != nil {
		return safeOp("tx.lock", e)
	}
	if e = q.EnsureOwner(ctx, owner); e != nil {
		return safeOp("owners.ensure", e)
	}
	closed, e := q.IsOwnerClosed(ctx, owner)
	if e != nil {
		return safeOp("owners.status", e)
	}
	if closed {
		return f.WithReason(f.ErrForbidden, f.ReasonOwnerClosed)
	}
	if e = q.EnsureDefaultFolder(ctx, owner); e != nil {
		return safeOp("folders.ensure_default", e)
	}
	work := &transaction{ctx: ctx, tx: tx, q: q, owner: owner}
	if e = run(work); e != nil {
		return e
	}
	err := safeOp("tx.commit", tx.Commit(ctx))
	if work.metricsChanged && err == nil {
		r.revision.Add(1)
	}
	return err
}

func (t *transaction) Replay(key string) (string, json.RawMessage, error) {
	row, e := t.q.GetReplay(t.ctx, db.GetReplayParams{OwnerKey: t.owner, Key: key})
	if e == nil && row.Expired {
		// Writers for this owner already hold the advisory lock. The cleaner may have removed the receipt.
		if err := t.q.DeleteReplay(t.ctx, db.DeleteReplayParams{OwnerKey: t.owner, Key: key}); err != nil {
			return "", nil, safeOp("requests.expire", err)
		}
		return "", nil, f.ErrNotFound
	}
	if e != nil {
		return "", nil, safeOp("requests.replay", e)
	}
	return row.Digest, row.Result, nil
}

func (t *transaction) SaveReplay(key, h string, b json.RawMessage) error {
	e := t.q.SaveReplay(t.ctx, db.SaveReplayParams{
		OwnerKey: t.owner,
		Key:      key,
		Digest:   h,
		Column4:  b,
	})
	return safeOp("requests.save", e)
}

func (t *transaction) Event(kind, key string) error {
	e := t.q.InsertEvent(t.ctx, db.InsertEventParams{
		OwnerKey:  t.owner,
		Kind:      kind,
		Operation: key,
	})
	return safeOp("events.insert", e)
}

func folderFromCounts(id, name string, isDefault bool, revision int64, position int32, createdAt time.Time, total, courses, teachers, resources int64) f.Folder {
	return f.Folder{
		ID:        id,
		Name:      name,
		Default:   isDefault,
		Revision:  revision,
		Position:  int(position),
		CreatedAt: createdAt,
		ItemCount: total,
		KindCounts: f.KindCounts{
			Course:   courses,
			Teacher:  teachers,
			Resource: resources,
		},
	}
}

func (t *transaction) Folder(id string) (f.Folder, error) {
	row, e := t.q.GetFolder(t.ctx, db.GetFolderParams{OwnerKey: t.owner, ID: id})
	if e != nil {
		return f.Folder{}, safe(e)
	}
	return folderFromCounts(row.ID, row.Name, row.IsDefault, row.Revision, row.Position, row.CreatedAt, row.Total, row.CourseCount, row.TeacherCount, row.ResourceCount), nil
}

func (t *transaction) FolderCount() (int, error) {
	n, e := t.q.CountFolders(t.ctx, t.owner)
	return int(n), safe(e)
}

func (t *transaction) DefaultFolder() (f.Folder, error) {
	row, e := t.q.GetDefaultFolder(t.ctx, t.owner)
	if e != nil {
		return f.Folder{}, safe(e)
	}
	return folderFromCounts(row.ID, row.Name, row.IsDefault, row.Revision, row.Position, row.CreatedAt, row.Total, row.CourseCount, row.TeacherCount, row.ResourceCount), nil
}

func (t *transaction) Folders(pos f.FolderPosition, limit int) ([]f.Folder, error) {
	rows, e := t.q.ListFolders(t.ctx, db.ListFoldersParams{
		OwnerKey: t.owner,
		Column2:  pos.ID,
		Column3:  pos.Default,
		Column4:  int32(pos.Position),
		Column5:  pos.CreatedAt,
		Limit:    int32(limit),
	})
	if e != nil {
		return nil, safe(e)
	}
	out := make([]f.Folder, 0, len(rows))
	for _, row := range rows {
		out = append(out, folderFromCounts(row.ID, row.Name, row.IsDefault, row.Revision, row.Position, row.CreatedAt, row.Total, row.CourseCount, row.TeacherCount, row.ResourceCount))
	}
	return out, nil
}

func (t *transaction) SaveFolder(v f.Folder) error {
	createdAt := v.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	e := t.q.SaveFolder(t.ctx, db.SaveFolderParams{
		OwnerKey:  t.owner,
		ID:        v.ID,
		Name:      v.Name,
		IsDefault: v.Default,
		Revision:  v.Revision,
		Position:  int32(v.Position),
		CreatedAt: createdAt,
	})
	var p *pgconn.PgError
	if errors.As(e, &p) && p.Code == "23505" && p.ConstraintName == "favorites_folder_names" {
		return f.WithReason(f.ErrConflict, f.ReasonFolderNameConflict)
	}
	return safeOp("folders.save", e)
}

func (t *transaction) DeleteFolder(id, defaultID string) error {
	if e := t.q.ReassignFolderItems(t.ctx, db.ReassignFolderItemsParams{
		OwnerKey:   t.owner,
		FolderID:   id,
		FolderID_2: defaultID,
	}); e != nil {
		return safe(e)
	}
	return safe(t.q.DeleteFolder(t.ctx, db.DeleteFolderParams{OwnerKey: t.owner, ID: id}))
}

func (t *transaction) Item(id string) (f.Item, error) {
	row, e := t.q.GetItem(t.ctx, db.GetItemParams{OwnerKey: t.owner, ID: id})
	if e != nil {
		return f.Item{}, safe(e)
	}
	return f.Item{ID: row.ID, Kind: row.Kind, TargetID: row.CanonicalTargetID, Title: row.Title, FolderID: row.FolderID, Revision: row.Revision, CreatedAt: row.CreatedAt}, nil
}

func (t *transaction) ItemCount() (int, error) {
	n, e := t.q.CountItems(t.ctx, t.owner)
	return int(n), safe(e)
}

func (t *transaction) Target(kind, target string) (f.Item, error) {
	row, e := t.q.GetItemByTarget(t.ctx, db.GetItemByTargetParams{
		OwnerKey:          t.owner,
		Kind:              kind,
		CanonicalTargetID: target,
	})
	if e != nil {
		return f.Item{}, safe(e)
	}
	return f.Item{ID: row.ID, Kind: row.Kind, TargetID: row.CanonicalTargetID, Title: row.Title, FolderID: row.FolderID, Revision: row.Revision, CreatedAt: row.CreatedAt}, nil
}

func listItemsWithQueries(ctx context.Context, q *db.Queries, owner string, filter f.Filter, pos f.Position) ([]f.Item, error) {
	hasTargets := filter.TargetIDs != nil
	targets := filter.TargetIDs
	if targets == nil {
		targets = []string{}
	}
	if filter.Sort == "name" {
		rows, e := q.ListItemsByName(ctx, db.ListItemsByNameParams{
			OwnerKey: owner,
			Column2:  filter.FolderID,
			Column3:  filter.Kind,
			Column4:  filter.Query,
			Column5:  pos.ID,
			Column6:  pos.Title,
			Limit:    int32(filter.Limit),
			Column8:  hasTargets,
			Column9:  targets,
		})
		if e != nil {
			return nil, safe(e)
		}
		out := make([]f.Item, 0, len(rows))
		for _, r := range rows {
			out = append(out, f.Item{ID: r.ID, Kind: r.Kind, TargetID: r.CanonicalTargetID, Title: r.Title, FolderID: r.FolderID, Revision: r.Revision, CreatedAt: r.CreatedAt})
		}
		return out, nil
	}
	rows, e := q.ListItemsByNewest(ctx, db.ListItemsByNewestParams{
		OwnerKey: owner,
		Column2:  filter.FolderID,
		Column3:  filter.Kind,
		Column4:  filter.Query,
		Column5:  pos.ID,
		Column6:  pos.CreatedAt,
		Limit:    int32(filter.Limit),
		Column8:  hasTargets,
		Column9:  targets,
	})
	if e != nil {
		return nil, safe(e)
	}
	out := make([]f.Item, 0, len(rows))
	for _, r := range rows {
		out = append(out, f.Item{ID: r.ID, Kind: r.Kind, TargetID: r.CanonicalTargetID, Title: r.Title, FolderID: r.FolderID, Revision: r.Revision, CreatedAt: r.CreatedAt})
	}
	return out, nil
}

func (t *transaction) Items(filter f.Filter, pos f.Position) ([]f.Item, error) {
	return listItemsWithQueries(t.ctx, t.q, t.owner, filter, pos)
}

func (t *transaction) SaveItem(v f.Item) error {
	exists, e := t.q.ItemExists(t.ctx, db.ItemExistsParams{OwnerKey: t.owner, ID: v.ID})
	if e != nil {
		return safe(e)
	}
	if e = t.q.UpsertItem(t.ctx, db.UpsertItemParams{
		OwnerKey:          t.owner,
		ID:                v.ID,
		Kind:              v.Kind,
		CanonicalTargetID: v.TargetID,
		Title:             v.Title,
		FolderID:          v.FolderID,
		Revision:          v.Revision,
		CreatedAt:         v.CreatedAt,
	}); e != nil {
		return safe(e)
	}
	if !exists && (v.Kind == "course" || v.Kind == "teacher") {
		return t.changeActivity(v.Kind, v.TargetID, 1, v.CreatedAt)
	}
	return nil
}

func (t *transaction) DeleteItem(id string, at time.Time) error {
	row, e := t.q.DeleteItem(t.ctx, db.DeleteItemParams{OwnerKey: t.owner, ID: id})
	if e != nil {
		return safe(e)
	}
	if row.Kind == "course" || row.Kind == "teacher" {
		return t.changeActivity(row.Kind, row.CanonicalTargetID, -1, at)
	}
	return nil
}

// The owner lock held by Transaction keeps these revisions stable through the write.
func (t *transaction) checkBatchRevisions(expected []f.ItemRevision) ([]string, error) {
	ids := make([]string, len(expected))
	revisions := make([]int64, len(expected))
	for i, item := range expected {
		ids[i], revisions[i] = item.ID, item.Revision
	}
	row, err := t.q.CheckBatchRevisions(t.ctx, db.CheckBatchRevisionsParams{
		OwnerKey: t.owner,
		Column2:  ids,
		Column3:  revisions,
	})
	if err != nil {
		return nil, safe(err)
	}
	if int(row.Found) != len(expected) {
		return nil, f.ErrNotFound
	}
	if row.Current != row.Found {
		return nil, f.WithReason(f.ErrConflict, f.ReasonRevisionConflict)
	}
	return ids, nil
}

func (t *transaction) MoveItems(expected []f.ItemRevision, folderID string) ([]f.Item, error) {
	ids, err := t.checkBatchRevisions(expected)
	if err != nil {
		return nil, err
	}
	rows, e := t.q.MoveItems(t.ctx, db.MoveItemsParams{
		OwnerKey: t.owner,
		Column2:  ids,
		FolderID: folderID,
	})
	if e != nil {
		return nil, safe(e)
	}
	byID := make(map[string]f.Item, len(ids))
	for _, r := range rows {
		byID[r.ID] = f.Item{ID: r.ID, Kind: r.Kind, TargetID: r.CanonicalTargetID, Title: r.Title, FolderID: r.FolderID, Revision: r.Revision, CreatedAt: r.CreatedAt}
	}
	if len(byID) != len(ids) {
		return nil, f.ErrNotFound
	}
	out := make([]f.Item, 0, len(ids))
	for _, id := range ids {
		out = append(out, byID[id])
	}
	return out, nil
}

func (t *transaction) DeleteItems(expected []f.ItemRevision, at time.Time) ([]string, error) {
	ids, err := t.checkBatchRevisions(expected)
	if err != nil {
		return nil, err
	}
	rows, e := t.q.DeleteItems(t.ctx, db.DeleteItemsParams{OwnerKey: t.owner, Column2: ids})
	if e != nil {
		return nil, safe(e)
	}
	type bucketKey struct{ kind, target string }
	counts := map[bucketKey]int64{}
	for _, r := range rows {
		if r.Kind == "course" || r.Kind == "teacher" {
			counts[bucketKey{r.Kind, r.CanonicalTargetID}]++
		}
	}
	if len(rows) != len(ids) {
		return nil, f.ErrNotFound
	}
	type bucketDelta struct {
		activityID   string
		kind, target string
		delta        int64
	}
	deltas := make([]bucketDelta, 0, len(counts))
	for k, n := range counts {
		deltas = append(deltas, bucketDelta{activityID: f.ActivityID(k.kind, k.target, at), kind: k.kind, target: k.target, delta: -n})
	}
	slices.SortFunc(deltas, func(a, b bucketDelta) int { return strings.Compare(a.activityID, b.activityID) })
	for _, d := range deltas {
		if err := t.changeActivity(d.kind, d.target, d.delta, at); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

func (r *Repository) CourseReferences(ctx context.Context, owner string, ids []string) ([]string, error) {
	if !r.readyDB() {
		return nil, f.ErrUnavailable
	}
	out, e := db.New(r.Pool).ListCourseReferences(ctx, db.ListCourseReferencesParams{
		OwnerKey: owner,
		Column2:  ids,
	})
	return out, safe(e)
}

func (r *Repository) NeedsTargetResolution(ctx context.Context, owner, key string, in f.Add) (bool, error) {
	if !r.readyDB() {
		return false, f.ErrUnavailable
	}
	row, err := db.New(r.Pool).NeedsTargetResolution(ctx, db.NeedsTargetResolutionParams{
		OwnerKey:          owner,
		Key:               key,
		Kind:              in.Kind,
		CanonicalTargetID: in.TargetID,
		Column5:           in.FolderID,
	})
	if err != nil {
		return false, safe(err)
	}
	if row.Closed {
		return false, f.WithReason(f.ErrForbidden, f.ReasonOwnerClosed)
	}
	if row.Known {
		return false, nil
	}
	if !row.FolderOk {
		return false, f.ErrNotFound
	}
	return true, nil
}

// ReadFolderPage checks closure and reads the ordered page from one read-only snapshot.
func (r *Repository) ReadFolderPage(ctx context.Context, owner string, pos f.FolderPosition, limit int) ([]f.Folder, bool, error) {
	if !r.readyDB() {
		return nil, false, f.ErrUnavailable
	}
	tx, err := r.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, false, safeOp("folders.begin_read", err)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	state, err := q.ReadFolderState(ctx, owner)
	if err != nil {
		return nil, false, safeOp("folders.state", err)
	}
	if state.Closed {
		return nil, false, f.WithReason(f.ErrForbidden, f.ReasonOwnerClosed)
	}
	if !state.Initialized {
		return nil, false, nil
	}
	result, err := (&transaction{ctx: ctx, tx: tx, q: q, owner: owner}).Folders(pos, limit)
	if err != nil {
		return nil, false, err
	}
	return result, true, safeOp("folders.commit_read", tx.Commit(ctx))
}

func (r *Repository) ReadItems(ctx context.Context, owner string, filter f.Filter, pos f.Position) ([]f.Item, error) {
	if !r.readyDB() {
		return nil, f.ErrUnavailable
	}
	tx, err := r.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, safe(err)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	state, err := q.ReadOwnerAndFolderState(ctx, db.ReadOwnerAndFolderStateParams{
		OwnerKey: owner,
		Column2:  filter.FolderID,
	})
	if err != nil {
		return nil, safe(err)
	}
	if state.Closed {
		return nil, f.WithReason(f.ErrForbidden, f.ReasonOwnerClosed)
	}
	if !state.FolderOk {
		return nil, f.ErrNotFound
	}
	out, err := listItemsWithQueries(ctx, q, owner, filter, pos)
	if err != nil {
		return nil, err
	}
	if err = tx.Commit(ctx); err != nil {
		return nil, safe(err)
	}
	return out, nil
}
