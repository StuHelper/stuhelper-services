package postgres_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/StuHelper/stuhelper-platform/migrate"
	"github.com/StuHelper/stuhelper-platform/outbox"
	mpg "github.com/StuHelper/stuhelper-services/moderation/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestModerationGooseMigrationsAndOutboxLease(t *testing.T) {
	dsn := os.Getenv("STUHELPER_MODERATION_TEST_DSN")
	if dsn == "" {
		t.Skip("STUHELPER_MODERATION_TEST_DSN not set")
	}
	ctx := context.Background()
	adminCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	adminPool, err := pgxpool.NewWithConfig(ctx, adminCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer adminPool.Close()

	runSubDB := func(t *testing.T, suffix string) *pgxpool.Pool {
		t.Helper()
		dbName := fmt.Sprintf("mod_std_%s_%d", suffix, time.Now().UnixNano())
		if _, err := adminPool.Exec(ctx, "CREATE DATABASE "+dbName); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = adminPool.Exec(context.Background(), "DROP DATABASE IF EXISTS "+dbName+" WITH (FORCE)")
		})
		cfg := adminCfg.Copy()
		cfg.ConnConfig.Database = dbName
		p, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(p.Close)
		return p
	}

	t.Run("fresh_idempotent_and_checksum_drift", func(t *testing.T) {
		p := runSubDB(t, "fresh")
		if err := mpg.Migrate(ctx, p); err != nil {
			t.Fatalf("first migrate: %v", err)
		}
		if err := mpg.Migrate(ctx, p); err != nil {
			t.Fatalf("idempotent migrate: %v", err)
		}
		var count int
		if err := p.QueryRow(ctx, `SELECT count(*) FROM moderation.goose_db_version WHERE version_id > 0 AND is_applied`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 2 {
			t.Fatalf("expected 2 applied migrations, got %d", count)
		}
		// Real SQL file-byte tamper rejection via fstest.MapFS.
		tamperedFS := fstest.MapFS{}
		entries, err := os.ReadDir("migrations")
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			raw, err := os.ReadFile(filepath.Join("migrations", entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if entry.Name() == "00001_initial_schema.sql" {
				raw = append(raw, []byte("\n-- tampered\n")...)
			}
			tamperedFS["migrations/"+entry.Name()] = &fstest.MapFile{Data: raw}
		}
		if err := migrate.Up(ctx, p, migrate.Options{
			Schema: "moderation",
			FS:     tamperedFS,
			Dir:    "migrations",
		}); !errors.Is(err, migrate.ErrChecksumMismatch) {
			t.Fatalf("expected ErrChecksumMismatch after SQL file tamper, got %v", err)
		}
	})

	t.Run("legacy_v0140_upgrade", func(t *testing.T) {
		p := runSubDB(t, "legacy")
		ddl, err := os.ReadFile(filepath.Join("testdata", "legacy_v0140_schema.ddl"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Exec(ctx, string(ddl)); err != nil {
			t.Fatalf("apply legacy DDL: %v", err)
		}
		// Insert rev 2 with lexicographically smaller id ('aaa') and rev 1 with larger id ('zzz'),
		// plus a business task row, and verify rev 1 receives lower seq and is claimed first.
		if _, err := p.Exec(ctx, `
INSERT INTO moderation.tasks(id, owner, school_id, object_id, kind, state, created_at, next_attempt, lease_until, data)
VALUES('legacy-task-1', 'owner-1', 'school-a', 'rev-1', 'report', 'waiting', '2026-11-01T00:00:00Z', '2026-11-01T00:00:00Z', '2026-11-01T00:00:00Z', '{"id":"legacy-task-1"}'::jsonb);
INSERT INTO moderation.outbox(id, data, delivered) VALUES
  ('aaa', '{"id":"aaa","type":"moderation.decided.v1","subject":"task/1","time":"2026-11-01T00:01:00Z","data":{"revision":2}}'::jsonb, false),
  ('zzz', '{"id":"zzz","type":"moderation.decided.v1","subject":"task/1","time":"2026-11-01T00:00:00Z","data":{"revision":1}}'::jsonb, false);
`); err != nil {
			t.Fatal(err)
		}
		if err := mpg.Migrate(ctx, p); err != nil {
			t.Fatalf("upgrade from legacy DDL: %v", err)
		}
		var taskState string
		if err := p.QueryRow(ctx, `SELECT state FROM moderation.tasks WHERE id = 'legacy-task-1'`).Scan(&taskState); err != nil || taskState != "waiting" {
			t.Fatalf("legacy business task did not survive upgrade: %q err=%v", taskState, err)
		}
		var legacyExists bool
		if err := p.QueryRow(ctx, `SELECT to_regclass('moderation.outbox') IS NOT NULL`).Scan(&legacyExists); err != nil || legacyExists {
			t.Fatalf("legacy moderation.outbox table still exists: %v err=%v", legacyExists, err)
		}
		q, err := (&mpg.Repository{Pool: p}).OutboxQueue()
		if err != nil {
			t.Fatal(err)
		}
		var firstRev int64
		n, err := q.RelayBatch(ctx, p, 1, func(_ context.Context, ev outbox.Event) error {
			firstRev = ev.Revision
			return nil
		})
		if err != nil || n != 1 || firstRev != 1 {
			t.Fatalf("expected shared queue to claim revision 1 before revision 2 after upgrade, got n=%d rev=%d err=%v", n, firstRev, err)
		}
	})

	t.Run("outbox_concurrent_lease_dead_letter_and_inbox", func(t *testing.T) {
		p := runSubDB(t, "outbox")
		if err := mpg.Migrate(ctx, p); err != nil {
			t.Fatal(err)
		}
		q, err := (&mpg.Repository{Pool: p}).OutboxQueue()
		if err != nil {
			t.Fatal(err)
		}
		tx, err := p.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		id1, err := q.Enqueue(ctx, tx, outbox.Event{
			Topic:       "moderation.decided.v1",
			AggregateID: "task/1",
			Revision:    1,
			Payload:     json.RawMessage(`{"id":"ev-1"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}

		var delivered atomic.Int32
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _ = q.RelayBatch(ctx, p, 10, func(ctx context.Context, ev outbox.Event) error {
					delivered.Add(1)
					time.Sleep(25 * time.Millisecond)
					return nil
				})
			}()
		}
		wg.Wait()
		if delivered.Load() != 1 {
			t.Fatalf("expected exactly 1 delivery across concurrent relays, got %d", delivered.Load())
		}

		// ConfirmOutbox must NOT clobber an actively leased delivering row.
		txLease, err := p.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		leaseID, err := q.Enqueue(ctx, txLease, outbox.Event{
			Topic:       "moderation.decided.v1",
			AggregateID: "task/leased",
			Revision:    1,
			Payload:     json.RawMessage(`{"id":"ev-leased"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := txLease.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Exec(ctx, `UPDATE moderation.outbox_events SET status='delivering', lease_owner='worker-1', lease_until=clock_timestamp() + interval '30 seconds' WHERE id=$1`, leaseID); err != nil {
			t.Fatal(err)
		}
		if n, err := q.RelayBatch(ctx, p, 10, func(context.Context, outbox.Event) error {
			return errors.New("should not deliver actively leased row")
		}); err != nil || n != 0 {
			t.Fatalf("RelayBatch clobbered active delivering lease: n=%d err=%v", n, err)
		}
		var leaseStatus string
		if err := p.QueryRow(ctx, `SELECT status FROM moderation.outbox_events WHERE id=$1`, leaseID).Scan(&leaseStatus); err != nil || leaseStatus != "delivering" {
			t.Fatalf("expected delivering status preserved, got %q err=%v", leaseStatus, err)
		}
		if _, err := p.Exec(ctx, `UPDATE moderation.outbox_events SET status='delivered', sent_at=now(), lease_owner=NULL, lease_until=NULL WHERE id=$1`, leaseID); err != nil {
			t.Fatal(err)
		}

		itx, err := p.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		dup, err := q.RecordInbox(ctx, itx, id1, "task/1", 2)
		if err != nil || dup {
			t.Fatalf("first RecordInbox: dup=%v err=%v", dup, err)
		}
		dup, err = q.RecordInbox(ctx, itx, id1, "task/1", 2)
		if err != nil || !dup {
			t.Fatalf("duplicate RecordInbox: dup=%v err=%v", dup, err)
		}
		if _, err := q.RecordInbox(ctx, itx, "01950000-0000-7000-8000-000000000099", "task/1", 1); err == nil {
			t.Fatal("stale revision accepted")
		}
		_ = itx.Commit(ctx)

		tx2, err := p.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		dlID, err := q.Enqueue(ctx, tx2, outbox.Event{
			Topic:       "moderation.decided.v1",
			AggregateID: "task/dl",
			Revision:    1,
			Payload:     json.RawMessage(`{"id":"ev-dl"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := tx2.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Exec(ctx, `UPDATE moderation.outbox_events SET first_failed_at = now() - interval '25 hours' WHERE id = $1`, dlID); err != nil {
			t.Fatal(err)
		}
		if _, err := q.RelayBatch(ctx, p, 10, func(ctx context.Context, ev outbox.Event) error {
			return errors.New("downstream unavailable")
		}); err != nil {
			t.Fatal(err)
		}
		cnt, err := q.CountDeadLetters(ctx, p)
		if err != nil || cnt != 1 {
			t.Fatalf("expected 1 dead letter, got %d err=%v", cnt, err)
		}
		if err := q.RequeueDeadLetter(ctx, p, dlID); err != nil {
			t.Fatalf("requeue dead letter: %v", err)
		}
		n, err := q.RelayBatch(ctx, p, 10, func(ctx context.Context, ev outbox.Event) error { return nil })
		if err != nil || n != 1 {
			t.Fatalf("relay after requeue: n=%d err=%v", n, err)
		}
	})
}
