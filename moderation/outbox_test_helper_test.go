package moderation_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/StuHelper/stuhelper-platform/outbox"
	m "github.com/StuHelper/stuhelper-services/moderation"
	"github.com/StuHelper/stuhelper-services/moderation/postgres"
)

func listPendingModerationOutbox(t *testing.T, repo any) []m.Envelope {
	t.Helper()
	pgRepo, ok := repo.(*postgres.Repository)
	if !ok {
		t.Fatalf("expected *postgres.Repository, got %T", repo)
	}
	rows, err := pgRepo.Pool.Query(context.Background(), `
		SELECT payload FROM moderation.outbox_events
		WHERE status = 'pending' AND next_attempt_at <= clock_timestamp()
		ORDER BY seq ASC
	`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []m.Envelope
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var env m.Envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			t.Fatal(err)
		}
		out = append(out, env)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func relayModerationOutbox(t *testing.T, repo any, limit int) []m.Envelope {
	t.Helper()
	pgRepo, ok := repo.(*postgres.Repository)
	if !ok {
		t.Fatalf("expected *postgres.Repository, got %T", repo)
	}
	q, err := outbox.New("moderation")
	if err != nil {
		t.Fatal(err)
	}
	var out []m.Envelope
	for len(out) < limit {
		remaining := limit - len(out)
		n, err := q.RelayBatch(context.Background(), pgRepo.Pool, remaining, func(_ context.Context, ev outbox.Event) error {
			var env m.Envelope
			if err := json.Unmarshal(ev.Payload, &env); err != nil {
				return err
			}
			out = append(out, env)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	return out
}
