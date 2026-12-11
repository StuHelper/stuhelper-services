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
	iqpg "github.com/StuHelper/stuhelper-services/informationquery/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestInformationQueryGooseMigrationsFreshIdempotentLegacyAndChecksum(t *testing.T) {
	dsn := os.Getenv("STUHELPER_INFORMATION_QUERY_TEST_DSN")
	if dsn == "" {
		t.Skip("STUHELPER_INFORMATION_QUERY_TEST_DSN not set")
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
		dbName := fmt.Sprintf("iq_std_%s_%d", suffix, time.Now().UnixNano())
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
		if err := (iqpg.Repository{Pool: p}).Migrate(ctx); err != nil {
			t.Fatalf("first migrate: %v", err)
		}
		if err := (iqpg.Repository{Pool: p}).Migrate(ctx); err != nil {
			t.Fatalf("idempotent migrate: %v", err)
		}
		var count int
		if err := p.QueryRow(ctx, `SELECT count(*) FROM information_query.goose_db_version WHERE version_id > 0 AND is_applied`).Scan(&count); err != nil {
			t.Fatalf("goose_db_version query: %v", err)
		}
		if count != 7 {
			t.Fatalf("expected 7 applied migrations, got %d", count)
		}
		var publicExec bool
		if err := p.QueryRow(ctx, `SELECT has_function_privilege('public', 'information_query.audit_is_held(bigint,text,jsonb)', 'EXECUTE')`).Scan(&publicExec); err != nil {
			t.Fatalf("public execute privilege query: %v", err)
		}
		if publicExec {
			t.Fatal("PUBLIC must not retain EXECUTE privilege on information_query.audit_is_held")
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
			if entry.Name() == "00001_audit.sql" {
				raw = append(raw, []byte("\n-- tampered\n")...)
			}
			tamperedFS["migrations/"+entry.Name()] = &fstest.MapFile{Data: raw}
		}
		if err := migrate.Up(ctx, p, migrate.Options{
			Schema: "information_query",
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
INSERT INTO information_query.audit(school, group_id, module, body)
VALUES('school-a', '*', 'reviews', '{"request_id":"legacy-req-1","result":"success"}'::jsonb);
`); err != nil {
			t.Fatalf("seed legacy audit row: %v", err)
		}
		if err := (iqpg.Repository{Pool: p}).Migrate(ctx); err != nil {
			t.Fatalf("upgrade from legacy DDL: %v", err)
		}
		if err := (iqpg.Repository{Pool: p}).Migrate(ctx); err != nil {
			t.Fatalf("second migrate after upgrade: %v", err)
		}
		var reqID string
		if err := p.QueryRow(ctx, `SELECT body->>'request_id' FROM information_query.audit WHERE school='school-a' AND module='reviews'`).Scan(&reqID); err != nil || reqID != "legacy-req-1" {
			t.Fatalf("legacy audit row did not survive upgrade: reqID=%q err=%v", reqID, err)
		}
	})
}
