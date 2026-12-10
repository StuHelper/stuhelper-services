package favorites

import (
	"context"
	"encoding/json"
	"time"
)

const OutboxChannel = "stuhelper_outbox"

// OutboxLag summarizes unsent outbox backlog for relay health checks and metrics.
type OutboxLag struct {
	PendingCount    int64
	OldestPendingAt time.Time
	OldestAge       time.Duration
}

type OutboxObserver interface {
	OutboxLag(context.Context) (OutboxLag, error)
}

func (s *Service) OutboxLag(ctx context.Context) (OutboxLag, error) {
	if s.Repo == nil {
		return OutboxLag{}, ErrUnavailable
	}
	obs, ok := s.Repo.(OutboxObserver)
	if !ok {
		return OutboxLag{}, ErrUnavailable
	}
	lag, e := obs.OutboxLag(ctx)
	if e != nil || lag.PendingCount == 0 || s.Now == nil {
		return lag, e
	}
	lag.OldestAge = max(0, s.now().Sub(lag.OldestPendingAt))
	return lag, nil
}

type OwnerRevisionReader interface {
	OwnerRevision(context.Context, string) (string, error)
}

func (s *Service) OwnerRevision(ctx context.Context, owner string) (string, bool, error) {
	if s.Repo == nil || owner == "" {
		return "", false, nil
	}
	reader, ok := s.Repo.(OwnerRevisionReader)
	if !ok {
		return "", false, nil
	}
	rev, err := reader.OwnerRevision(ctx, owner)
	if err != nil {
		return "", false, err
	}
	return rev, true, nil
}

// Envelope carries either a discovery document or the minimal business revision.
// Consumers select a payload type using Type; no private persistence model is sent.
type Envelope struct {
	SpecVersion string          `json:"specversion"`
	ID          string          `json:"id"`
	Source      string          `json:"source"`
	Type        string          `json:"type"`
	Subject     string          `json:"subject"`
	Time        time.Time       `json:"time"`
	Data        json.RawMessage `json:"data"`
}
