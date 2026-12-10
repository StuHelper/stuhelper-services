package postgres

import (
	"errors"
	"math"
	"time"

	m "github.com/StuHelper/stuhelper-services/moderation"
	"github.com/StuHelper/stuhelper-services/moderation/postgres/internal/db"
	"github.com/jackc/pgx/v5"
)

func (t *transaction) LimitSubmission(owner string, now time.Time) error {
	_, err := t.q.IncrementSubmissionLimit(t.ctx, db.IncrementSubmissionLimitParams{
		OwnerKey: owner,
		Column2:  now,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		retryAfter := 60
		if startedAt, qErr := t.q.GetSubmissionLimitStartedAt(t.ctx, owner); qErr == nil {
			rem := int(math.Ceil(startedAt.Add(time.Minute).Sub(now).Seconds()))
			if rem < 1 {
				rem = 1
			} else if rem > 60 {
				rem = 60
			}
			retryAfter = rem
		}
		return m.ReasonError{Base: m.ErrRateLimited, Reason: "submission_rate_limited", RetryAfter: retryAfter}
	}
	return safe(err)
}
