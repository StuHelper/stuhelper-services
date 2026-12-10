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
	fpg "github.com/StuHelper/stuhelper-services/favorites/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestFavoritesGooseMigrationsAndOutboxLease(t *testing.T) {
	dsn := os.Getenv("STUHELPER_FAVORITES_TEST_DSN")
	if dsn == "" {
		t.Skip("STUHELPER_FAVORITES_TEST_DSN not set")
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
		dbName := fmt.Sprintf("fav_std_%s_%d", suffix, time.Now().UnixNano())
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
		if err := fpg.Migrate(ctx, p); err != nil {
			t.Fatalf("first migrate: %v", err)
		}
		if err := fpg.Migrate(ctx, p); err != nil {
			t.Fatalf("idempotent migrate: %v", err)
		}
		var count int
		if err := p.QueryRow(ctx, `SELECT count(*) FROM favorites.goose_db_version WHERE version_id > 0 AND is_applied`).Scan(&count); err != nil {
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
			Schema: "favorites",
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
		if _, err := p.Exec(ctx, `
INSERT INTO favorites.owners(owner_key) VALUES('legacy-owner');
INSERT INTO favorites.folders(owner_key, id, name, is_default, revision, position, created_at)
VALUES('legacy-owner', 'legacy-folder', 'Default', true, 1, 0, '2026-11-01T00:00:00Z');
INSERT INTO favorites.outbox(id, data, created_at) VALUES('legacy-ev', '{"id":"legacy-ev","type":"favorites.custom.v1","subject":"s1","time":"2026-11-01T00:00:00Z","data":{"revision":1}}'::jsonb, '2026-11-01T00:00:00Z');
`); err != nil {
			t.Fatal(err)
		}
		if err := fpg.Migrate(ctx, p); err != nil {
			t.Fatalf("upgrade from legacy DDL: %v", err)
		}
		var folderName string
		if err := p.QueryRow(ctx, `SELECT name FROM favorites.folders WHERE owner_key = 'legacy-owner' AND id = 'legacy-folder'`).Scan(&folderName); err != nil || folderName != "Default" {
			t.Fatalf("legacy business folder did not survive upgrade: %q err=%v", folderName, err)
		}
		var migrated int
		if err := p.QueryRow(ctx, `SELECT count(*) FROM favorites.outbox_events WHERE payload->>'id' = 'legacy-ev' AND status = 'pending'`).Scan(&migrated); err != nil || migrated != 1 {
			t.Fatalf("expected legacy outbox row migrated, got %d err=%v", migrated, err)
		}
		var legacyExists bool
		if err := p.QueryRow(ctx, `SELECT to_regclass('favorites.outbox') IS NOT NULL`).Scan(&legacyExists); err != nil || legacyExists {
			t.Fatalf("legacy favorites.outbox table still exists: %v err=%v", legacyExists, err)
		}
	})

	t.Run("outbox_concurrent_lease_dead_letter_and_inbox", func(t *testing.T) {
		p := runSubDB(t, "outbox")
		if err := fpg.Migrate(ctx, p); err != nil {
			t.Fatal(err)
		}
		q, err := (&fpg.Repository{Pool: p}).OutboxQueue()
		if err != nil {
			t.Fatal(err)
		}

		tx, err := p.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		id1, err := q.Enqueue(ctx, tx, outbox.Event{
			Topic:       "favorites.test.v1",
			AggregateID: "agg-1",
			Revision:    1,
			Payload:     json.RawMessage(`{"kind":"test"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}

		// Two concurrent relays must deliver the event exactly once.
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
			Topic:       "favorites.test.v1",
			AggregateID: "agg-lease",
			Revision:    1,
			Payload:     json.RawMessage(`{"id":"ev-leased"}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := txLease.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Exec(ctx, `UPDATE favorites.outbox_events SET status='delivering', lease_owner='worker-1', lease_until=clock_timestamp() + interval '30 seconds' WHERE id=$1`, leaseID); err != nil {
			t.Fatal(err)
		}
		if n, err := q.RelayBatch(ctx, p, 10, func(context.Context, outbox.Event) error {
			return errors.New("should not deliver actively leased row")
		}); err != nil || n != 0 {
			t.Fatalf("RelayBatch clobbered active delivering lease: n=%d err=%v", n, err)
		}
		var leaseStatus string
		if err := p.QueryRow(ctx, `SELECT status FROM favorites.outbox_events WHERE id=$1`, leaseID).Scan(&leaseStatus); err != nil || leaseStatus != "delivering" {
			t.Fatalf("expected delivering status preserved, got %q err=%v", leaseStatus, err)
		}
		if _, err := p.Exec(ctx, `UPDATE favorites.outbox_events SET status='delivered', sent_at=now(), lease_owner=NULL, lease_until=NULL WHERE id=$1`, leaseID); err != nil {
			t.Fatal(err)
		}

		// Inbox deduplication and monotonic revision guard.
		itx, err := p.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		dup, err := q.RecordInbox(ctx, itx, id1, "agg-1", 2)
		if err != nil || dup {
			t.Fatalf("first RecordInbox: dup=%v err=%v", dup, err)
		}
		dup, err = q.RecordInbox(ctx, itx, id1, "agg-1", 2)
		if err != nil || !dup {
			t.Fatalf("duplicate RecordInbox: dup=%v err=%v", dup, err)
		}
		if _, err := q.RecordInbox(ctx, itx, "01950000-0000-7000-8000-000000000099", "agg-1", 1); err == nil {
			t.Fatal("stale revision accepted")
		}
		_ = itx.Commit(ctx)

		// Dead-letter and requeue.
		tx2, err := p.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		dlID, err := q.Enqueue(ctx, tx2, outbox.Event{
			Topic:       "favorites.test.v1",
			AggregateID: "agg-dl",
			Revision:    1,
			Payload:     json.RawMessage(`{"fail":true}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := tx2.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := p.Exec(ctx, `UPDATE favorites.outbox_events SET first_failed_at = now() - interval '25 hours' WHERE id = $1`, dlID); err != nil {
			t.Fatal(err)
		}
		if _, err := q.RelayBatch(ctx, p, 10, func(ctx context.Context, ev outbox.Event) error {
			return errors.New("downstream down")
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
