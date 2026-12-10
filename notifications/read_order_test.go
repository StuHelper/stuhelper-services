package notifications_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	n "github.com/StuHelper/stuhelper-services/notifications"
	"github.com/StuHelper/stuhelper-services/notifications/httpapi"
	"github.com/StuHelper/stuhelper-services/notifications/postgres"
)

func TestNotificationMutationsReturnCommittedUnreadSummary(t *testing.T) {
	f := setup(t)
	review := deliver(t, f, delivery("mutate-review", "business")).Recipients[0].ID
	reply := deliver(t, f, delivery("mutate-reply", "interaction")).Recipients[0].ID
	deliver(t, f, n.Event{
		ID: "mutate-verification", Source: "verification", Subject: "application/test", Revision: 1,
		EventType: "verification.manual.rejected.v1", Recipients: []string{"alice"}, Type: "business",
		Target:   n.Target{Kind: "verification_application", ID: "test"},
		TitleKey: "notifications.student_verification.rejected", TitleParams: map[string]string{"application_id": "test"},
	})
	other := delivery("unaffected-owner", "business")
	other.Recipients = []string{"bob"}
	deliver(t, f, other)
	handler := httpapi.Handler{Service: f.s, Authenticate: func(*http.Request) (string, error) { return "alice", nil }}

	reviewRead := n.UnreadSummary{
		Count: 2, ByBox: n.UnreadByBox{Review: 1, Verification: 1}, ByType: n.UnreadByType{Business: 2},
	}
	for _, step := range []struct {
		method string
		path   string
		want   n.UnreadSummary
	}{
		{http.MethodPost, "/" + reply + "/read", reviewRead},
		{http.MethodPost, "/" + reply + "/read", reviewRead},
		{http.MethodPost, "/read-all?box=verification&type=business", n.UnreadSummary{
			Count: 1, ByBox: n.UnreadByBox{Review: 1}, ByType: n.UnreadByType{Business: 1},
		}},
		{http.MethodDelete, "/" + review, n.UnreadSummary{}},
		{http.MethodGet, "/unread-count", n.UnreadSummary{}},
	} {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(step.method, "/api/v1/notifications"+step.path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s: status %d, want %d", step.method, step.path, w.Code, http.StatusOK)
		}
		var got n.UnreadSummary
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || got != step.want {
			t.Fatalf("%s %s: summary %+v, want %+v (%v)", step.method, step.path, got, step.want, err)
		}
		stored, err := f.s.UnreadSummary(context.Background(), "alice")
		if err != nil || stored != got {
			t.Fatalf("write result differs from persisted unread summary: %+v (%v)", stored, err)
		}
	}
	if other, err := f.s.UnreadSummary(context.Background(), "bob"); err != nil || other.Count != 1 {
		t.Fatalf("changes affected another recipient: %+v (%v)", other, err)
	}
}

func TestBatchReadUsesClockAfterRecipientLock(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	base := f.now
	f.now = base.Add(-24*time.Hour + time.Second)
	expiring := deliver(t, f, delivery("expiry-during-wait", "business")).Recipients[0].ID

	svc, clock := readTransitionClock(t, f, base)
	hold, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback()
	if _, err = hold.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('notifications:owner:bob', 0))`); err != nil {
		t.Fatal(err)
	}

	deliveryDone := make(chan error, 1)
	go func() {
		d := delivery("arrived-during-wait", "business")
		d.Recipients = []string{"alice", "bob"}
		_, err := svc.Consume(ctx, d)
		deliveryDone <- err
	}()
	// Delivery holds Alice's lock while waiting for Bob. Batch read must wait for delivery.
	waitForAdvisoryWaiters(t, ctx, f.db, 1)
	readDone := make(chan error, 1)
	go func() { _, err := svc.MarkAllReadFiltered(ctx, "alice", n.ReadFilter{}); readDone <- err }()
	waitForAdvisoryWaiters(t, ctx, f.db, 2)

	now := base.Add(2 * time.Second)
	clock.Store(now.UnixNano())
	if err = hold.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err = <-deliveryDone; err != nil {
		t.Fatal(err)
	}
	if err = <-readDone; err != nil {
		t.Fatal(err)
	}

	var created, read time.Time
	if err = f.db.QueryRowContext(ctx, `SELECT created_at,read_at FROM notifications.items WHERE owner='alice' AND id<>$1`, expiring).Scan(&created, &read); err != nil {
		t.Fatal(err)
	}
	if !created.Equal(now) || !read.Equal(now) {
		t.Fatalf("concurrent delivery/read persisted created_at=%v, read_at=%v, want both %v", created, read, now)
	}
	var expiredRead sql.NullTime
	if err = f.db.QueryRowContext(ctx, `SELECT read_at FROM notifications.items WHERE id=$1`, expiring).Scan(&expiredRead); err != nil || expiredRead.Valid {
		t.Fatalf("expired notification changed while marking read: %v, %v", expiredRead, err)
	}
}

func TestSingleReadChecksExpiryAfterRecipientLock(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	id := deliver(t, f, delivery("single-expiry-during-wait", "business")).Recipients[0].ID
	expires := f.now.Add(24 * time.Hour)
	svc, clock := readTransitionClock(t, f, expires.Add(-time.Second))
	hold, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback()
	if _, err = hold.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('notifications:owner:alice', 0))`); err != nil {
		t.Fatal(err)
	}
	readDone := make(chan error, 1)
	go func() { _, err := svc.MarkRead(ctx, "alice", id); readDone <- err }()
	waitForAdvisoryWaiters(t, ctx, f.db, 1)
	clock.Store(expires.UnixNano())
	if err = hold.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err = <-readDone; !errors.Is(err, n.ErrNotFound) {
		t.Fatalf("notification expired at operation time: got %v, want not found", err)
	}
	var read sql.NullTime
	if err = f.db.QueryRowContext(ctx, `SELECT read_at FROM notifications.items WHERE id=$1`, id).Scan(&read); err != nil || read.Valid {
		t.Fatalf("expired notification persisted as read: %v, %v", read, err)
	}
}

func TestReadClockSkewAndMigrationPreserveEarliestPossibleReadTime(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	created := f.now
	first := deliver(t, f, delivery("read-clock-skew", "business")).Recipients[0].ID
	second := deliver(t, f, delivery("valid-legacy-read", "business")).Recipients[0].ID
	f.now = created.Add(-time.Second)
	if _, err := f.s.MarkRead(ctx, "alice", first); err != nil {
		t.Fatal(err)
	}
	assertRead := func(id string, want time.Time) {
		t.Helper()
		var got time.Time
		if err := f.db.QueryRowContext(ctx, `SELECT read_at FROM notifications.items WHERE id=$1`, id).Scan(&got); err != nil || !got.Equal(want) {
			t.Fatalf("read_at=%v, want %v (%v)", got, want, err)
		}
	}
	assertRead(first, created)

	// Simulate the old schema with an inverted timestamp and an unaffected row.
	if _, err := f.db.ExecContext(ctx, `ALTER TABLE notifications.items DROP CONSTRAINT items_read_time_check`); err != nil {
		t.Fatal(err)
	}
	validRead := created.Add(time.Minute)
	if _, err := f.db.ExecContext(ctx, `UPDATE notifications.items SET read_at=$1 WHERE id=$2`, f.now, first); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(ctx, `UPDATE notifications.items SET read_at=$1 WHERE id=$2`, validRead, second); err != nil {
		t.Fatal(err)
	}
	if err := f.reapplyMigration(ctx); err != nil {
		t.Fatal(err)
	}
	assertRead(first, created)
	assertRead(second, validRead)
	if _, err := f.db.ExecContext(ctx, `UPDATE notifications.items SET read_at=$1 WHERE id=$2`, f.now, first); err == nil {
		t.Fatal("migration did not enforce the read timestamp invariant")
	}
}

func readTransitionClock(t *testing.T, f *fixture, now time.Time) (*n.Service, *atomic.Int64) {
	t.Helper()
	clock := &atomic.Int64{}
	clock.Store(now.UnixNano())
	svc, err := n.New(&postgres.Repository{Pool: f.runtimePool}, f.src, n.Config{
		ReadRetention: 24 * time.Hour, UnreadRetention: 24 * time.Hour,
		AggregationWindow: time.Hour, CleanupBatch: 2, ResolveTimeout: time.Second,
	}, func() time.Time { return time.Unix(0, clock.Load()) })
	if err != nil {
		t.Fatal(err)
	}
	return svc, clock
}

func waitForAdvisoryWaiters(t *testing.T, ctx context.Context, db *sql.DB, want int) {
	t.Helper()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		var got int
		err := db.QueryRowContext(ctx, `SELECT count(*) FROM pg_locks
			WHERE locktype='advisory' AND NOT granted
			AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`).Scan(&got)
		if err != nil {
			t.Fatalf("waiting for %d advisory waiters: %v", want, err)
		}
		if got == want {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("advisory waiters: got %d, want %d", got, want)
		case <-ticker.C:
		}
	}
}
