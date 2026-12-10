package moderation_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/StuHelper/stuhelper-platform/outbox"
	m "github.com/StuHelper/stuhelper-services/moderation"
)

func TestOutboxExcludesDeferredSubjectsBeforeLimit(t *testing.T) {
	repo, _ := database(t)
	err := repo.Transaction(context.Background(), func(tx m.Transaction) error {
		// A full first batch from a deferred subject must not hide other subjects.
		for i := 0; i < 105; i++ {
			if err := tx.Event(m.Event{ID: fmt.Sprintf("blocked-%03d", i), Subject: "a-blocked", Revision: int64(i + 1), At: time.Now().UTC(), Type: "moderation.test.v1"}); err != nil {
				return err
			}
		}
		for _, e := range []m.Event{
			{ID: "z", Subject: "b-ready", Revision: 10},
			{ID: "y", Subject: "b-ready", Revision: 2},
			{ID: "x", Subject: "b-ready", Revision: 2},
			{ID: "w", Subject: "c-ready", Revision: 1},
		} {
			e.At = time.Now().UTC()
			e.Type = "moderation.test.v1"
			if err := tx.Event(e); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	q, err := outbox.New("moderation")
	if err != nil {
		t.Fatal(err)
	}
	deliveredReady := map[string]bool{}
	for round := 0; round < 5 && len(deliveredReady) < 4; round++ {
		_, err := q.RelayBatch(context.Background(), repo.Pool, 50, func(_ context.Context, ev outbox.Event) error {
			var env m.Envelope
			if err := json.Unmarshal(ev.Payload, &env); err != nil {
				return err
			}
			if env.Subject == "a-blocked" {
				return errors.New("synthetic blocked subject")
			}
			deliveredReady[env.ID] = true
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, wantID := range []string{"w", "x", "y", "z"} {
		if !deliveredReady[wantID] {
			t.Fatalf("blocked subject starved ready event %q (delivered=%v)", wantID, deliveredReady)
		}
	}
}
