package postgres

import (
	"context"

	f "github.com/StuHelper/stuhelper-services/favorites"
	"github.com/StuHelper/stuhelper-services/favorites/postgres/internal/db"
)

func (r *Repository) ActivityTotals(ctx context.Context, kind string) ([]f.ActivityTotal, error) {
	if kind != "course" && kind != "teacher" {
		return nil, f.ErrInput
	}
	if !r.readyDB() {
		return nil, f.ErrUnavailable
	}
	rows, err := db.New(r.Pool).ListActivityTotals(ctx, kind)
	if err != nil {
		return nil, safe(err)
	}
	out := make([]f.ActivityTotal, 0, len(rows))
	for _, row := range rows {
		if row.Total < 0 || len(out) >= 100000 {
			return nil, f.ErrUnavailable
		}
		out = append(out, f.ActivityTotal{TargetID: row.TargetID, Count: row.Total})
	}
	return out, nil
}
