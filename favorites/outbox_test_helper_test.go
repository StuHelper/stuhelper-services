package favorites_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/StuHelper/stuhelper-platform/outbox"
	f "github.com/StuHelper/stuhelper-services/favorites"
	"github.com/StuHelper/stuhelper-services/favorites/postgres"
)

func listPendingFavoritesOutbox(t *testing.T, repo *postgres.Repository) []f.Envelope {
	t.Helper()
	rows, err := repo.Pool.Query(context.Background(), `
		SELECT payload FROM favorites.outbox_events
		WHERE status = 'pending' AND next_attempt_at <= clock_timestamp()
		ORDER BY seq ASC
	`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []f.Envelope
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var env f.Envelope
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

func relayFavoritesOutbox(t *testing.T, repo *postgres.Repository, limit int) []f.Envelope {
	t.Helper()
	q, err := outbox.New("favorites")
	if err != nil {
		t.Fatal(err)
	}
	var out []f.Envelope
	for len(out) < limit {
		remaining := limit - len(out)
		n, err := q.RelayBatch(context.Background(), repo.Pool, remaining, func(_ context.Context, ev outbox.Event) error {
			var env f.Envelope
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
