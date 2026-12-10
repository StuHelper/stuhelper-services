package postgres

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	iq "github.com/StuHelper/stuhelper-services/informationquery"
	"github.com/StuHelper/stuhelper-services/informationquery/postgres/internal/db"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
)

// HoldStore manages legal holds using a dedicated governance database role
// granted SELECT, INSERT, UPDATE on information_query.audit_holds.
type HoldStore struct {
	Pool *pgxpool.Pool
	Now  func() time.Time
}

func validHoldToken(v string, maxBytes int) bool {
	return v != "" && len(v) <= maxBytes && utf8.ValidString(v) && !strings.ContainsFunc(v, unicode.IsControl)
}

func validHoldReason(v string) bool {
	return v != "" && utf8.ValidString(v) && utf8.RuneCountInString(v) <= 512 && len(v) <= 2048 && !strings.ContainsFunc(v, unicode.IsControl)
}

func (h HoldStore) now() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}

func holdFromRow(row db.InformationQueryAuditHold) iq.AuditHold {
	out := iq.AuditHold{
		ID:            strconv.FormatInt(row.ID, 10),
		RequestID:     row.RequestID,
		TargetAccount: row.TargetAccount,
		Reason:        row.Reason,
		CreatedBy:     row.CreatedBy,
		ReviewAt:      row.ReviewAt.Time.UTC(),
		CreatedAt:     row.CreatedAt.Time.UTC(),
		ReleasedBy:    row.ReleasedBy,
		ReleaseReason: row.ReleaseReason,
	}
	if row.AuditID.Valid {
		out.AuditID = strconv.FormatInt(row.AuditID.Int64, 10)
	}
	if row.ReleasedAt.Valid {
		utc := row.ReleasedAt.Time.UTC()
		out.ReleasedAt = &utc
	}
	return out
}

func (h HoldStore) CreateHold(ctx context.Context, in iq.AuditHoldInput) (iq.AuditHold, error) {
	if h.Pool == nil {
		return iq.AuditHold{}, iq.ErrUnavailable
	}
	if in.AuditID == "" && in.RequestID == "" && in.TargetAccount == "" {
		return iq.AuditHold{}, iq.ErrInvalid
	}
	var auditID pgtype.Int8
	if in.AuditID != "" {
		parsed, err := strconv.ParseInt(in.AuditID, 10, 64)
		if err != nil || parsed <= 0 {
			return iq.AuditHold{}, iq.ErrInvalid
		}
		auditID = pgtype.Int8{Int64: parsed, Valid: true}
	}
	if (in.RequestID != "" && !validHoldToken(in.RequestID, 128)) || (in.TargetAccount != "" && !validHoldToken(in.TargetAccount, 2048)) {
		return iq.AuditHold{}, iq.ErrInvalid
	}
	now := h.now()
	if !validHoldToken(in.CreatedBy, 2048) || !validHoldReason(in.Reason) || in.ReviewAt.IsZero() || !in.ReviewAt.After(now) {
		return iq.AuditHold{}, iq.ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	tx, err := beginRetention(ctx, h.Pool)
	if err != nil {
		return iq.AuditHold{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	row, err := db.New(tx).CreateHold(ctx, db.CreateHoldParams{
		AuditID:       auditID,
		RequestID:     in.RequestID,
		TargetAccount: in.TargetAccount,
		Reason:        in.Reason,
		CreatedBy:     in.CreatedBy,
		ReviewAt:      pgtype.Timestamptz{Time: in.ReviewAt.UTC(), Valid: true},
		CreatedAt:     pgtype.Timestamptz{Time: now, Valid: true},
	})
	if err != nil {
		return iq.AuditHold{}, err
	}
	if err = tx.Commit(ctx); err != nil {
		return iq.AuditHold{}, err
	}
	return holdFromRow(row), nil
}

func (h HoldStore) ReleaseHold(ctx context.Context, in iq.AuditHoldRelease) (iq.AuditHold, error) {
	if h.Pool == nil {
		return iq.AuditHold{}, iq.ErrUnavailable
	}
	holdID, err := strconv.ParseInt(in.ID, 10, 64)
	if err != nil || holdID <= 0 || !validHoldToken(in.Actor, 2048) || !validHoldReason(in.Reason) {
		return iq.AuditHold{}, iq.ErrInvalid
	}
	now := h.now()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	queries := db.New(h.Pool)
	row, err := queries.ReleaseHold(ctx, db.ReleaseHoldParams{
		ID:            holdID,
		ReleasedAt:    pgtype.Timestamptz{Time: now, Valid: true},
		ReleasedBy:    in.Actor,
		ReleaseReason: in.Reason,
	})
	if err == nil {
		return holdFromRow(row), nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return iq.AuditHold{}, err
	}
	// Idempotent replay: return existing released record if already released, or ErrInvalid if absent.
	existing, err := queries.GetHoldByID(ctx, holdID)
	if errors.Is(err, pgx.ErrNoRows) {
		return iq.AuditHold{}, iq.ErrInvalid
	}
	if err != nil {
		return iq.AuditHold{}, err
	}
	return holdFromRow(existing), nil
}

func (h HoldStore) ListActiveHolds(ctx context.Context, after string, limit int) ([]iq.AuditHold, string, error) {
	if h.Pool == nil {
		return nil, "", iq.ErrUnavailable
	}
	if limit < 1 || limit > 100 {
		return nil, "", iq.ErrInvalid
	}
	afterID := int64(0)
	if after != "" {
		parsed, err := strconv.ParseInt(after, 10, 64)
		if err != nil || parsed < 0 {
			return nil, "", iq.ErrInvalid
		}
		afterID = parsed
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	rows, err := db.New(h.Pool).ListActiveHolds(ctx, db.ListActiveHoldsParams{
		ID:    afterID,
		Limit: int32(limit),
	})
	if err != nil {
		return nil, "", err
	}
	items := make([]iq.AuditHold, 0, len(rows))
	for _, row := range rows {
		items = append(items, holdFromRow(row))
	}
	next := ""
	if len(items) == limit {
		next = items[len(items)-1].ID
	}
	return items, next, nil
}
