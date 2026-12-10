package moderation_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"os"
	"testing"

	"github.com/StuHelper/stuhelper-services/moderation/postgres"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

func reapplyModerationMigrations(t *testing.T, migration *sql.DB) {
	t.Helper()
	dsn := os.Getenv("STUHELPER_MODERATION_TEST_DSN")
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if err := migration.QueryRow(`SELECT current_database()`).Scan(&cfg.ConnConfig.Database); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(context.Background(), `DROP TABLE IF EXISTS moderation.goose_db_version, moderation.schema_migration_checksums`); err != nil {
		t.Fatal(err)
	}
	if err := postgres.Migrate(context.Background(), pool); err != nil {
		t.Fatal(err)
	}
}

func database(t *testing.T) (*postgres.Repository, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("STUHELPER_MODERATION_TEST_DSN")
	if dsn == "" {
		t.Fatal("isolated PostgreSQL test DSN is required")
	}
	cfg, e := pgx.ParseConfig(dsn)
	if e != nil {
		t.Fatal("invalid test DSN")
	}
	admin := stdlib.OpenDB(*cfg)
	b := make([]byte, 6)
	if _, e = rand.Read(b); e != nil {
		t.Fatal(e)
	}
	name := "academic_moderation_" + hex.EncodeToString(b)
	role := name + "_runtime"
	if _, e = admin.ExecContext(context.Background(), `CREATE DATABASE `+name); e != nil {
		t.Fatal(e)
	}
	if _, e = admin.Exec(`CREATE ROLE ` + role + ` LOGIN`); e != nil {
		t.Fatal(e)
	}
	dbcfg := cfg.Copy()
	dbcfg.Database = name
	migration := stdlib.OpenDB(*dbcfg)
	migrationPoolCfg, e := pgxpool.ParseConfig("")
	if e != nil {
		t.Fatal(e)
	}
	migrationPoolCfg.ConnConfig = dbcfg.Copy()
	migrationPool, e := pgxpool.NewWithConfig(context.Background(), migrationPoolCfg)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		migrationPool.Close()
		migration.Close()
		if _, e := admin.Exec(`DROP DATABASE ` + name + ` WITH (FORCE)`); e != nil {
			t.Error(e)
		}
		if _, e := admin.Exec(`DROP ROLE ` + role); e != nil {
			t.Error(e)
		}
		admin.Close()
	})
	if e = postgres.Migrate(context.Background(), migrationPool); e != nil {
		t.Fatal(e)
	}
	if _, e = migration.Exec(`REVOKE ALL ON SCHEMA public FROM PUBLIC; GRANT CONNECT ON DATABASE ` + name + ` TO ` + role + `; GRANT USAGE ON SCHEMA moderation TO ` + role + `; GRANT SELECT,INSERT,UPDATE,DELETE ON ALL TABLES IN SCHEMA moderation TO ` + role + `; GRANT USAGE,SELECT ON ALL SEQUENCES IN SCHEMA moderation TO ` + role + `; CREATE SCHEMA unrelated; CREATE TABLE unrelated.private_data(id integer); REVOKE ALL ON SCHEMA unrelated FROM PUBLIC;`); e != nil {
		t.Fatal(e)
	}
	if _, e = migration.Exec(`GRANT EXECUTE ON FUNCTION moderation.cleanup_feedback_audit() TO ` + role + `; GRANT EXECUTE ON FUNCTION moderation.cleanup_task_audit(timestamptz, integer) TO ` + role + `; REVOKE UPDATE, DELETE ON moderation.audit FROM ` + role); e != nil {
		t.Fatal(e)
	}
	if _, e = migration.Exec(`GRANT EXECUTE ON FUNCTION moderation.cleanup_teacher_homepage_complaints(timestamptz, integer), moderation.prune_resource_complaints(integer), moderation.prune_delivered_outbox(timestamptz, integer) TO ` + role +
		`; REVOKE DELETE ON moderation.tasks, moderation.outbox_events FROM ` + role +
		`; REVOKE ALL ON moderation.teacher_homepage_complaint_holds,moderation.resource_complaint_holds FROM ` + role); e != nil {
		t.Fatal(e)
	}
	runtime := dbcfg.Copy()
	runtime.User = role
	runtime.Password = ""
	runtimePoolCfg, e := pgxpool.ParseConfig("")
	if e != nil {
		t.Fatal(e)
	}
	runtimePoolCfg.ConnConfig = runtime
	runtimePoolCfg.MaxConns = 12
	runtimePool, e := pgxpool.NewWithConfig(context.Background(), runtimePoolCfg)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(runtimePool.Close)
	if _, e = runtimePool.Exec(context.Background(), `SELECT * FROM unrelated.private_data`); e == nil {
		t.Fatal("runtime identity escaped its schema")
	}
	if _, e = runtimePool.Exec(context.Background(), `CREATE TABLE moderation.forbidden_ddl(id integer)`); e == nil {
		t.Fatal("runtime identity can execute migrations")
	}
	return &postgres.Repository{Pool: runtimePool}, migration
}
