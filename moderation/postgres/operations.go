package postgres

import (
	"encoding/json"
	"time"

	sq "github.com/Masterminds/squirrel"
	m "github.com/StuHelper/stuhelper-services/moderation"
	"github.com/StuHelper/stuhelper-services/moderation/postgres/internal/db"
)

// Match the expression index in migrations/00001_initial_schema.sql so the queue can seek by category.
const taskCategorySQL = `COALESCE(NULLIF(data#>>'{decision,category}',''),NULLIF(data#>>'{submission,category}',''))`

func applyTaskFilters(qb sq.SelectBuilder, f m.TaskFilter, column, cmp string, hasCursor bool, cursorTime time.Time) sq.SelectBuilder {
	if !f.IncludeTeacherHomepage && f.ContentKind != m.TeacherHomepageContentKind {
		qb = qb.Where("content_kind <> 'teacher_homepage'")
	}
	if f.School != "" {
		qb = qb.Where(sq.Eq{"school_id": f.School})
	}
	if f.State != "" {
		qb = qb.Where(sq.Eq{"state": f.State})
	}
	if f.Kind != "" {
		qb = qb.Where(sq.Eq{"kind": f.Kind})
	}
	if f.Category != "" {
		qb = qb.Where(taskCategorySQL+" = ?", f.Category)
	}
	if f.ContentKind != "" {
		qb = qb.Where(sq.Eq{"content_kind": f.ContentKind})
	}
	if f.ObjectID != "" {
		qb = qb.Where(sq.Eq{"object_id": f.ObjectID})
	}
	if f.From != nil {
		qb = qb.Where(sq.GtOrEq{"created_at": *f.From})
	}
	if f.Until != nil {
		qb = qb.Where(sq.Lt{"created_at": *f.Until})
	}
	if hasCursor {
		qb = qb.Where("("+column+`, id COLLATE "C") `+cmp+" (?, ?)", cursorTime, f.CursorID)
	}
	return qb
}

func buildTaskQuery(f m.TaskFilter, hasCursor bool, cursorTime time.Time) (string, []any, error) {
	psql := sq.StatementBuilder.PlaceholderFormat(sq.Dollar)
	column, direction, cmp := "created_at", "ASC", ">"
	if f.Order == "updated_desc" || (f.Order == "" && f.Owner != "") {
		column, direction, cmp = "updated_at", "DESC", "<"
	} else if f.Order == "newest" {
		direction, cmp = "DESC", "<"
	}
	order1 := column + " " + direction
	order2 := `id COLLATE "C" ` + direction
	limit := uint64(f.Limit)

	if f.Owner != "" {
		ownerBranch := applyTaskFilters(
			sq.Select("id", column).From("moderation.tasks").Where(sq.Eq{"owner": f.Owner}),
			f, column, cmp, hasCursor, cursorTime,
		).OrderBy(order1, order2).Limit(limit)

		contentOwnerBranch := applyTaskFilters(
			sq.Select("id", column).From("moderation.tasks").Where(sq.Eq{"content_owner": f.Owner}),
			f, column, cmp, hasCursor, cursorTime,
		).OrderBy(order1, order2).Limit(limit)

		cte := sq.ConcatExpr("WITH ids AS ((", ownerBranch, ") UNION (", contentOwnerBranch, "))")
		outer := psql.Select("t.data || jsonb_build_object('created_at', t.created_at, 'updated_at', t.updated_at)").
			PrefixExpr(cte).
			From("ids").
			Join("moderation.tasks t ON t.id = ids.id").
			OrderBy("ids."+column+" "+direction, `ids.id COLLATE "C" `+direction).
			Limit(limit)
		return outer.ToSql()
	}

	qb := applyTaskFilters(
		psql.Select("data || jsonb_build_object('created_at', created_at, 'updated_at', updated_at)").From("moderation.tasks"),
		f, column, cmp, hasCursor, cursorTime,
	).OrderBy(order1, order2).Limit(limit)
	return qb.ToSql()
}

func (t *transaction) FilteredTasks(f m.TaskFilter) ([]m.Task, error) {
	var cursorTime time.Time
	if f.CursorAt != nil {
		cursorTime = *f.CursorAt
	}
	q, args, err := buildTaskQuery(f, f.CursorAt != nil, cursorTime)
	if err != nil {
		return nil, m.ErrInput
	}
	rows, e := t.tx.Query(t.ctx, q, args...)
	if e != nil {
		return nil, safe(e)
	}
	defer rows.Close()
	out := []m.Task{}
	for rows.Next() {
		var b []byte
		var v m.Task
		if rows.Scan(&b) != nil || json.Unmarshal(b, &v) != nil {
			return nil, m.ErrUnavailable
		}
		out = append(out, v)
	}
	return out, safe(rows.Err())
}

func (t *transaction) QueueSummary(school string) (m.QueueSummary, error) {
	return t.queueSummary(school, false)
}

func (t *transaction) QueueSummaryIncludingTeacherHomepage(school string) (m.QueueSummary, error) {
	return t.queueSummary(school, true)
}

func (t *transaction) queueSummary(school string, includeTeacherHomepage bool) (m.QueueSummary, error) {
	out := m.QueueSummary{SchoolID: school}
	row, err := t.q.GetQueueSummary(t.ctx, db.GetQueueSummaryParams{
		SchoolID: school,
		Column2:  includeTeacherHomepage,
	})
	if err != nil {
		return out, safe(err)
	}
	out.Waiting = int(row.Waiting)
	out.Decided = int(row.Decided)
	out.Failed = int(row.Failed)
	out.ByContentKind.Course = int(row.WaitingCourse)
	out.ByContentKind.Mentor = int(row.WaitingMentor)
	out.ByContentKind.Reply = int(row.WaitingReply)
	out.ByContentKind.Resource = int(row.WaitingResource)
	out.ByContentKind.CommunityPost = int(row.WaitingCommunityPost)
	out.ByContentKind.CommunityComment = int(row.WaitingCommunityComment)
	out.ByContentKind.BoyaMaterial = int(row.WaitingBoyaMaterial)
	out.ByContentKind.TeacherHomepage = int(row.WaitingTeacherHomepage)
	out.ByRequestKind.Review = int(row.WaitingReview)
	out.ByRequestKind.Report = int(row.WaitingReport)
	out.ByRequestKind.EditRequest = int(row.WaitingEditRequest)
	out.ByRequestKind.DeleteRequest = int(row.WaitingDeleteRequest)
	out.ByRequestKind.Appeal = int(row.WaitingAppeal)
	if err := json.Unmarshal(row.CategoryCounts, &out.ByCategory); err != nil {
		return out, m.ErrUnavailable
	}
	return out, nil
}

func (t *transaction) RelatedWaitingCounts(school string, objectIDs []string) (map[string]int, error) {
	out := map[string]int{}
	if len(objectIDs) == 0 {
		return out, nil
	}
	rows, err := t.q.ListRelatedWaitingCounts(t.ctx, db.ListRelatedWaitingCountsParams{
		SchoolID: school,
		Column2:  objectIDs,
	})
	if err != nil {
		return nil, safe(err)
	}
	for _, r := range rows {
		out[r.ObjectID] = int(r.Total)
	}
	return out, nil
}

func (t *transaction) WaitingReportsByObject(school, objectID string, maxObjectRevision int64, excludeID string) ([]m.Task, error) {
	rows, err := t.q.ListWaitingReportsByObject(t.ctx, db.ListWaitingReportsByObjectParams{
		SchoolID: school,
		ObjectID: objectID,
		ID:       excludeID,
		Column4:  maxObjectRevision,
	})
	return decodeMany[m.Task](rows, err)
}

func (t *transaction) HasDecidedTaskOnObject(school, objectID, excludeID string) (bool, error) {
	exists, err := t.q.HasDecidedTaskOnObject(t.ctx, db.HasDecidedTaskOnObjectParams{
		SchoolID: school,
		ObjectID: objectID,
		ID:       excludeID,
	})
	return exists, safe(err)
}
