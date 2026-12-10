package notifications_test

import (
	"context"
	"errors"
	"testing"
	"time"

	n "github.com/StuHelper/stuhelper-services/notifications"
	"github.com/StuHelper/stuhelper-services/notifications/postgres"
)

func TestClosureMarkerExpiresFromDurableCompletion(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	repo := &postgres.Repository{Pool: f.runtimePool}
	var expiredAt, activeAt time.Time
	if err := f.db.QueryRow(`SELECT statement_timestamp() - interval '12 months 1 hour', statement_timestamp() - interval '12 months' + interval '1 hour'`).Scan(&expiredAt, &activeAt); err != nil {
		t.Fatal(err)
	}
	f.now = expiredAt.Add(-time.Hour)
	for _, owner := range []string{"expired", "pending", "active"} {
		if err := f.s.CloseAccount(ctx, owner, "closure-"+owner); err != nil {
			t.Fatal(err)
		}
	}
	for _, attempt := range []struct {
		owner string
		id    string
		at    time.Time
		want  error
	}{
		{"expired", "closure-expired", expiredAt, nil},
		{"expired", "closure-expired", expiredAt, nil},
		{"expired", "closure-expired", activeAt, n.ErrConflict},
		{"pending", "wrong-closure", expiredAt, n.ErrConflict},
		{"active", "closure-active", activeAt, nil},
		{"absent", "closure-absent", activeAt, n.ErrConflict},
	} {
		if err := repo.RecordClosureCompletion(ctx, attempt.owner, attempt.id, attempt.at); !errors.Is(err, attempt.want) {
			t.Fatalf("completion %+v: %v", attempt, err)
		}
	}
	if removed, err := repo.PruneClosureMarkers(ctx, 1); err != nil || removed != 1 {
		t.Fatalf("expired marker prune count=%d, want 1 (%v)", removed, err)
	}
	if removed, err := repo.PruneClosureMarkers(ctx, 1); err != nil || removed != 0 {
		t.Fatalf("pending or active marker pruned: count=%d, want 0 (%v)", removed, err)
	}
	if _, err := f.s.UnreadSummary(ctx, "pending"); !errors.Is(err, n.ErrForbidden) {
		t.Fatalf("pending closure lost its access fence: %v", err)
	}
	if _, err := f.s.UnreadSummary(ctx, "active"); !errors.Is(err, n.ErrForbidden) {
		t.Fatalf("unexpired closure lost its access fence: %v", err)
	}
}

func TestDelayedDeliveryAndAccountClosureShareRecipientLock(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	hold, err := f.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback()
	if _, err := hold.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('notifications:owner:alice',0))`); err != nil {
		t.Fatal(err)
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- f.s.CloseAccount(ctx, "alice", "closure-alice") }()
	waitForAdvisoryWaiters(t, ctx, f.db, 1)

	event := delivery("concurrent-delivery", "business")
	event.Recipients = []string{"alice", "bob"}
	deliveryDone := make(chan struct{}, 1)
	var result n.Result
	var deliveryErr error
	go func() {
		result, deliveryErr = f.s.Consume(ctx, event)
		deliveryDone <- struct{}{}
	}()
	waitForAdvisoryWaiters(t, ctx, f.db, 2)
	if err := hold.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := <-closeDone; err != nil {
		t.Fatal(err)
	}
	<-deliveryDone
	if deliveryErr != nil || len(result.Recipients) != 2 || result.Recipients[0].SuppressionReason != n.SuppressionAccountClosed || result.Recipients[1].ID == "" {
		t.Fatalf("concurrent delivery result: %+v (%v)", result, deliveryErr)
	}
	var owner string
	if err := f.db.QueryRow(`SELECT owner FROM notifications.items WHERE id=$1`, result.Recipients[1].ID).Scan(&owner); err != nil || owner != "bob" || count(t, f, "items") != 1 {
		t.Fatalf("concurrent delivery changed another recipient, owner=%q (%v)", owner, err)
	}
}
