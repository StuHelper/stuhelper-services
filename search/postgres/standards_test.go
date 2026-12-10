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
	spg "github.com/StuHelper/stuhelper-services/search/postgres"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestSearchGooseMigrationsFreshIdempotentLegacyAndChecksum(t *testing.T) {
	dsn := os.Getenv("STUHELPER_SEARCH_TEST_DSN")
	if dsn == "" {
		t.Skip("STUHELPER_SEARCH_TEST_DSN not set")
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
		dbName := fmt.Sprintf("search_std_%s_%d", suffix, time.Now().UnixNano())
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
		if err := spg.Migrate(ctx, p); err != nil {
			t.Fatalf("first migrate: %v", err)
		}
		if err := spg.Migrate(ctx, p); err != nil {
			t.Fatalf("idempotent migrate: %v", err)
		}
		var count int
		if err := p.QueryRow(ctx, `SELECT count(*) FROM search.goose_db_version WHERE version_id > 0 AND is_applied`).Scan(&count); err != nil {
			t.Fatal(err)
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
			Schema: "search",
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
INSERT INTO search.documents(source, id, revision, data)
VALUES('catalog', 'course-1', 1, '{"target":{"kind":"course","id":"course-1"},"title":"Calculus"}'::jsonb);
INSERT INTO search.inbox(source, event_type, id, digest)
VALUES('catalog', 'catalog.course.v1', 'non-uuid-doc-1', 'digest-1');
`); err != nil {
			t.Fatalf("seed legacy search rows: %v", err)
		}
		if err := spg.Migrate(ctx, p); err != nil {
			t.Fatalf("upgrade from legacy DDL: %v", err)
		}
		if err := spg.Migrate(ctx, p); err != nil {
			t.Fatalf("repeat migrate after upgrade: %v", err)
		}
		var title, digest string
		if err := p.QueryRow(ctx, `SELECT data->>'title' FROM search.documents WHERE source='catalog' AND id='course-1'`).Scan(&title); err != nil || title != "Calculus" {
			t.Fatalf("legacy search document did not survive upgrade: %q err=%v", title, err)
		}
		if err := p.QueryRow(ctx, `SELECT digest FROM search.inbox WHERE source='catalog' AND event_type='catalog.course.v1' AND id='non-uuid-doc-1'`).Scan(&digest); err != nil || digest != "digest-1" {
			t.Fatalf("legacy search inbox row did not survive upgrade: %q err=%v", digest, err)
		}
	})
}
