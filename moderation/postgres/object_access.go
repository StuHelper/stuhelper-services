package postgres

import m "github.com/StuHelper/stuhelper-services/moderation"

func (t *transaction) TaskAccessReferences(ids []string) ([]m.TaskAccessReference, error) {
	rows, err := t.q.ListTaskAccessReferences(t.ctx, ids)
	if err != nil {
		return nil, safe(err)
	}
	out := make([]m.TaskAccessReference, 0, len(rows))
	for _, r := range rows {
		out = append(out, m.TaskAccessReference{
			ID:           r.ID,
			SchoolID:     r.SchoolID,
			Owner:        r.Owner,
			ContentOwner: r.ContentOwner,
		})
	}
	return out, nil
}
