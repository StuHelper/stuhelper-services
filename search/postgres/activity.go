package postgres

import (
	"context"
	"encoding/json"
	"time"

	s "github.com/StuHelper/stuhelper-services/search"
	"github.com/StuHelper/stuhelper-services/search/internal/activityday"
	"github.com/StuHelper/stuhelper-services/search/postgres/internal/db"
)

func putActivity(ctx context.Context, q *db.Queries, d s.ActivitySnapshot, equal bool) error {
	b, e := json.Marshal(d)
	if e != nil {
		return e
	}
	return q.UpsertActivity(ctx, db.UpsertActivityParams{
		Source:   d.Source,
		ID:       d.ID,
		Kind:     d.Target.Kind,
		ObjectID: d.Target.ID,
		Column5:  d.Day,
		Revision: d.Revision,
		Data:     b,
		Column8:  equal,
	})
}

func (r *Repository) ApplyActivity(ctx context.Context, event s.ActivityEvent, digest string) error {
	return r.withInboxTx(ctx, event.Source, event.Type, event.ID, digest, event, func(q *db.Queries) error {
		if event.Type == s.LegacyActivityEventType {
			// A legacy UTC snapshot may share a key with a different Beijing day bucket.
			return nil
		}
		return putActivity(ctx, q, event.Data, false)
	})
}

func (r *Repository) Activities(ctx context.Context, f s.ActivityFilter) ([]s.ActivitySnapshot, error) {
	if r == nil || r.Pool == nil {
		return nil, s.ErrUnavailable
	}
	afterSource, afterID, ok := splitAfter(f.After)
	if !ok || f.Limit < 1 || f.Limit > 500 || !validDBString(f.Kind) || !validDBString(f.After) {
		return nil, s.ErrInput
	}
	q := db.New(r.Pool)
	ready, e := q.IsReady(ctx)
	if e != nil {
		return nil, safe(e)
	}
	if !ready {
		return nil, s.ErrIndexBuilding
	}
	excluded := f.ExcludeSources
	if excluded == nil {
		excluded = []string{}
	}
	firstDay, afterLastDay := activityday.Date(f.From), activityday.Date(f.To)
	var rows [][]byte
	if f.AfterDay == "" {
		rows, e = q.ListActivitiesBySource(ctx, db.ListActivitiesBySourceParams{
			Kind:    f.Kind,
			Column2: firstDay,
			Column3: afterLastDay,
			Column4: afterSource,
			Column5: afterID,
			Limit:   int32(f.Limit),
			Column7: excluded,
		})
	} else {
		day, err := time.Parse(time.DateOnly, f.AfterDay)
		if err != nil || day.Format(time.DateOnly) != f.AfterDay || f.AfterDay < firstDay || f.AfterDay >= afterLastDay {
			return nil, s.ErrInput
		}
		rows, e = q.ListActivitiesByDay(ctx, db.ListActivitiesByDayParams{
			Kind:    f.Kind,
			Column2: firstDay,
			Column3: afterLastDay,
			Column4: f.AfterDay,
			Column5: afterSource,
			Column6: afterID,
			Limit:   int32(f.Limit),
			Column8: excluded,
		})
	}
	if e != nil {
		return nil, safe(e)
	}
	out := make([]s.ActivitySnapshot, 0, len(rows))
	for _, b := range rows {
		var d s.ActivitySnapshot
		if e = json.Unmarshal(b, &d); e != nil {
			return nil, s.ErrUnavailable
		}
		out = append(out, d)
	}
	return out, nil
}
