package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	s "github.com/StuHelper/stuhelper-services/search"
	"github.com/StuHelper/stuhelper-services/search/postgres/internal/db"
	"github.com/jackc/pgx/v5"
)

func (r *Repository) SaveRanking(ctx context.Context, targets []s.Target, now time.Time, ttl time.Duration) (string, error) {
	if r == nil || r.Pool == nil {
		return "", s.ErrUnavailable
	}
	data, err := json.Marshal(targets)
	if err != nil {
		return "", s.ErrUnavailable
	}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return "", s.ErrUnavailable
	}
	token := hex.EncodeToString(nonce[:])
	tx, err := r.Pool.Begin(ctx)
	if err != nil {
		return "", safe(err)
	}
	defer tx.Rollback(ctx)
	q := db.New(tx)
	// Serialize slot allocation, independently of projection updates. An active slot is never evicted.
	if err = q.AcquireAdvisoryXactLock(ctx, 726391840132); err != nil {
		return "", safe(err)
	}
	// Match the exact ordered targets; the hash index only narrows the lookup.
	token, err = q.SaveRankingSlot(ctx, db.SaveRankingSlotParams{
		Column1: token,
		Column2: data,
		Column3: now.Add(ttl),
		Column4: now,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", s.ErrRankingCapacity
	}
	if err != nil {
		return "", safe(err)
	}
	return token, safe(tx.Commit(ctx))
}

func (r *Repository) ResumeRanking(ctx context.Context, token string, now time.Time, ttl time.Duration) ([]s.Target, error) {
	if r == nil || r.Pool == nil {
		return nil, s.ErrUnavailable
	}
	data, err := db.New(r.Pool).ResumeRanking(ctx, db.ResumeRankingParams{
		Column1: now.Add(ttl),
		Token:   token,
		Column3: now,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, s.ErrSnapshotExpired
	}
	if err != nil {
		return nil, safe(err)
	}
	var targets []s.Target
	if err = json.Unmarshal(data, &targets); err != nil {
		return nil, s.ErrUnavailable
	}
	return targets, nil
}
