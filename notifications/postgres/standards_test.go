package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
	"time"

	"github.com/StuHelper/stuhelper-platform/migrate"
	npg "github.com/StuHelper/stuhelper-services/notifications/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestNotificationsGooseMigrationsFreshIdempotentLegacyAndChecksum(t *testing.T) {
	dsn := os.Getenv("STUHELPER_NOTIFICATIONS_TEST_DSN")
	if dsn == "" {
		t.Skip("STUHELPER_NOTIFICATIONS_TEST_DSN not set")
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
		dbName := fmt.Sprintf("notif_std_%s_%d", suffix, time.Now().UnixNano())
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
		if err := npg.Migrate(ctx, p); err != nil {
			t.Fatalf("first migrate: %v", err)
		}
		if err := npg.Migrate(ctx, p); err != nil {
			t.Fatalf("idempotent migrate: %v", err)
		}
		var count int
		if err := p.QueryRow(ctx, `SELECT count(*) FROM notifications.goose_db_version WHERE version_id > 0 AND is_applied`).Scan(&count); err != nil {
			t.Fatalf("goose_db_version query: %v", err)
		}
		if count != 1 {
			t.Fatalf("expected 1 applied migration, got %d", count)
		}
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
			Schema: "notifications",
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
INSERT INTO notifications.items(id, owner, box, type, source_module, target_kind, target_id, title_key, title_params, created_at)
VALUES('01950000-0000-7000-8000-000000000001', 'owner-1', 'system', 'business', 'reviews', 'review', 'rev-1', 'notifications.content.approved', '{}'::jsonb, '2026-11-01T00:00:00Z');
INSERT INTO notifications.inbox(source, event_id, subject, revision, fingerprint, result)
VALUES('reviews', 'non-uuid-ev-1', 'review/rev-1', 1, 'fp-1', '{"recipients":[{"recipient":"owner-1","id":"01950000-0000-7000-8000-000000000001"}]}'::jsonb);
`); err != nil {
			t.Fatalf("seed legacy notifications rows: %v", err)
		}
		if err := npg.Migrate(ctx, p); err != nil {
			t.Fatalf("upgrade from legacy DDL: %v", err)
		}
		if err := npg.Migrate(ctx, p); err != nil {
			t.Fatalf("second migrate after upgrade: %v", err)
		}
		var targetID, fp string
		if err := p.QueryRow(ctx, `SELECT target_id FROM notifications.items WHERE id = '01950000-0000-7000-8000-000000000001'`).Scan(&targetID); err != nil || targetID != "rev-1" {
			t.Fatalf("legacy notification item did not survive upgrade: %q err=%v", targetID, err)
		}
		if err := p.QueryRow(ctx, `SELECT fingerprint FROM notifications.inbox WHERE source='reviews' AND event_id='non-uuid-ev-1'`).Scan(&fp); err != nil || fp != "fp-1" {
			t.Fatalf("legacy non-UUID inbox receipt did not survive upgrade: %q err=%v", fp, err)
		}
	})
}
