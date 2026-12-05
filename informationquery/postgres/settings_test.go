package postgres_test

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/admin"
	iq "github.com/StuHelper/stuhelper-services/informationquery"
	"github.com/StuHelper/stuhelper-services/informationquery/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSettingsRevisionIdempotencyAndAuditTransaction(t *testing.T) {
	dsn := os.Getenv("STUHELPER_INFORMATION_QUERY_TEST_DSN")
	if dsn == "" {
		t.Skip("isolated PostgreSQL DSN required")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	migration := postgres.Repository{Pool: pool}
	if err := migration.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `CREATE SCHEMA IF NOT EXISTS foreign_module; CREATE TABLE IF NOT EXISTS foreign_module.secret(value text)`); err != nil {
		t.Fatal(err)
	}
	role := createScopedRole(t, pool, "iq_settings", `
		GRANT USAGE ON SCHEMA information_query TO $ROLE;
		GRANT SELECT,INSERT ON information_query.audit,information_query.audit_scopes TO $ROLE;
		GRANT USAGE ON SEQUENCE information_query.audit_id_seq TO $ROLE;
		GRANT SELECT,INSERT,UPDATE ON information_query.admin_settings TO $ROLE;
		GRANT SELECT,INSERT ON information_query.admin_settings_requests TO $ROLE;
	`)
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["role"] = role
	runtime, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(runtime.Close)
	store := postgres.Repository{Pool: runtime}
	operator := (account.Principal{Issuer: "test", Subject: uniqueSuffix()}).Key()
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, `DELETE FROM information_query.audit WHERE body->>'actor'=$1`, operator); err != nil {
			t.Errorf("cleanup audit fixture: %v", err)
		}
		if _, err := pool.Exec(ctx, `DELETE FROM information_query.admin_settings WHERE singleton`); err != nil {
			t.Errorf("cleanup settings fixture: %v", err)
		}
	})
	if defaults, found, err := store.ReadSettings(ctx); found || err != nil || defaults.Revision != "" {
		t.Fatalf("unexpected persisted settings before first write: found=%v, err=%v", found, err)
	}
	event := iq.Audit{Actor: operator, RequestID: "settings-request", Action: "settings.update", Revision: "1", Scope: admin.Global, Channel: "admin", Targets: []string{"information-query.settings"}, Result: "success", CreatedAt: time.Now().UTC()}
	pending := iq.RuntimeSettings{RetentionMonths: 24, PrunePaused: true}
	first, err := store.ReplaceSettings(ctx, pending, 0, "first-key", event)
	if err != nil || first.Revision != "1" || !first.PrunePaused {
		t.Fatalf("first settings update failed: %v", err)
	}
	replayed, err := store.ReplaceSettings(ctx, pending, 0, "first-key", event)
	if err != nil || replayed != first {
		t.Fatalf("same key did not replay the first update: %v", err)
	}
	pending.PrunePaused = false
	if _, err := store.ReplaceSettings(ctx, pending, 0, "first-key", event); !errors.Is(err, iq.ErrConflict) {
		t.Fatalf("changed request reused idempotency key: %v", err)
	}
	var wins atomic.Int64
	event.Revision = "2"
	var wg sync.WaitGroup
	for _, key := range []string{"concurrent-one", "concurrent-two"} {
		wg.Go(func() {
			_, err := store.ReplaceSettings(ctx, pending, 1, key, event)
			switch {
			case err == nil:
				wins.Add(1)
			case !errors.Is(err, iq.ErrConflict):
				t.Errorf("unexpected concurrent settings error: %v", err)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("concurrent writes committed %d times", wins.Load())
	}

	if _, err := pool.Exec(ctx, `REVOKE INSERT ON information_query.audit FROM `+role); err != nil {
		t.Fatal(err)
	}
	event.Revision = "3"
	pending.RetentionMonths = 111
	if _, err := store.ReplaceSettings(ctx, pending, 2, "audit-refused", event); err == nil {
		t.Fatal("settings committed after the audit write failed")
	}
	if got, found, err := store.ReadSettings(ctx); err != nil || !found || got.Revision != "2" || got.RetentionMonths != 24 {
		t.Fatalf("failed transaction changed persisted state: %v", err)
	}
	var changes, requestCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM information_query.audit WHERE body->>'action'='settings.update' AND body->>'actor'=$1`, operator).Scan(&changes); err != nil || changes != 2 {
		t.Fatalf("expected one audit per committed mutation: changes=%d err=%v", changes, err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM information_query.admin_settings_requests WHERE actor=$1`, operator).Scan(&requestCount); err != nil || requestCount != 2 {
		t.Fatalf("failed or replayed request persisted: requests=%d err=%v", requestCount, err)
	}
	for _, statement := range []string{
		`SELECT * FROM foreign_module.secret`,
		`DELETE FROM information_query.admin_settings`,
		`DELETE FROM information_query.admin_settings_requests`,
		`UPDATE information_query.admin_settings_requests SET bot_enabled=true`,
	} {
		if _, err := runtime.Exec(ctx, statement); err == nil {
			t.Fatal("settings runtime performed a prohibited operation")
		}
	}
}
