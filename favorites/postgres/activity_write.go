package postgres

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/StuHelper/stuhelper-platform/outbox"
	m "github.com/StuHelper/stuhelper-services/favorites"
	"github.com/StuHelper/stuhelper-services/favorites/postgres/internal/db"
)

var favoritesOutbox = mustFavoritesOutbox()

func mustFavoritesOutbox() *outbox.Queue {
	q, err := outbox.New("favorites")
	if err != nil {
		panic(err)
	}
	return q
}

// Bucket row locks serialize independent actors. Callers update keys in ID order
// when an operation affects multiple buckets, avoiding inverse lock acquisition.
func (t *transaction) changeActivity(kind, target string, delta int64, at time.Time) error {
	if err := t.changeActivities([]activityDelta{{kind: kind, target: target, delta: delta}}, at); err != nil {
		return err
	}
	return t.notifyOutbox()
}

type activityDelta struct {
	kind, target string
	delta        int64
}

// Lock all buckets in protocol order, then persist their snapshots and envelopes together.
func (t *transaction) changeActivities(changes []activityDelta, at time.Time) error {
	if len(changes) > 0 {
		t.metricsChanged = true
	}
	day := m.ActivityDate(at)
	ids := make([]string, len(changes))
	kinds := make([]string, len(changes))
	targets := make([]string, len(changes))
	deltas := make([]int64, len(changes))
	for i, change := range changes {
		ids[i] = m.ActivityID(change.kind, change.target, at)
		if _, _, err := m.ParseActivityID(ids[i]); err != nil {
			return err
		}
		kinds[i], targets[i], deltas[i] = change.kind, change.target, change.delta
	}
	rows, e := t.q.UpsertActivityBuckets(t.ctx, db.UpsertActivityBucketsParams{
		Column1: ids,
		Column2: kinds,
		Column3: targets,
		Column4: deltas,
		Column5: day,
	})
	if e != nil {
		return safe(e)
	}
	type pendingEnvelope struct {
		envelope m.Envelope
		revision int64
	}
	items := make([]pendingEnvelope, 0, len(rows))
	envelopes := make([]m.Envelope, 0, len(rows))
	for _, row := range rows {
		first := max(0, row.FirstCount)
		if first > 1000000000 {
			return m.ErrUnavailable
		}
		d := m.Activity{Source: "favorites", ID: row.ID, Target: m.ActivityTarget{Source: "catalog", Kind: row.Kind, ID: row.TargetID}, Day: day, Revision: row.Revision, Visible: first > 0, Metrics: map[string]int64{"favorites": first}}
		data, e := json.Marshal(d)
		if e != nil {
			return m.ErrUnavailable
		}
		eventID := fmt.Sprintf("activity:%x:%d", sha256.Sum256([]byte(row.ID)), row.Revision)
		env := m.Envelope{SpecVersion: "1.0", ID: eventID, Source: "favorites", Type: m.ActivityEventType, Subject: row.ID, Time: at, Data: data}
		envelopes = append(envelopes, env)
		items = append(items, pendingEnvelope{envelope: env, revision: row.Revision})
	}
	raw, e := json.Marshal(envelopes)
	if e != nil {
		return m.ErrUnavailable
	}
	if err := t.q.PersistActivitySnapshots(t.ctx, raw); err != nil {
		return safe(err)
	}
	if len(items) == 0 {
		return nil
	}
	if len(items) == 1 {
		payload, err := json.Marshal(items[0].envelope)
		if err != nil {
			return m.ErrUnavailable
		}
		if _, err := favoritesOutbox.Enqueue(t.ctx, t.tx, outbox.Event{
			Topic:       items[0].envelope.Type,
			AggregateID: items[0].envelope.Subject,
			Revision:    items[0].revision,
			Payload:     payload,
		}); err != nil {
			return safe(err)
		}
		return nil
	}
	slices.SortFunc(items, func(a, b pendingEnvelope) int {
		return strings.Compare(a.envelope.Subject, b.envelope.Subject)
	})
	lockKeys := make([]string, len(items))
	ordered := make([]m.Envelope, len(items))
	for i, item := range items {
		keyJSON, _ := json.Marshal([2]string{"favorites", item.envelope.Subject})
		lockKeys[i] = string(keyJSON)
		ordered[i] = item.envelope
	}
	orderedRaw, err := json.Marshal(ordered)
	if err != nil {
		return m.ErrUnavailable
	}
	return safe(t.q.EnqueueActivityOutboxBatch(t.ctx, db.EnqueueActivityOutboxBatchParams{
		Column1: orderedRaw,
		Column2: lockKeys,
	}))
}
