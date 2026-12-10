package postgres

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/StuHelper/stuhelper-platform/outbox"
	m "github.com/StuHelper/stuhelper-services/favorites"
	"github.com/StuHelper/stuhelper-services/favorites/postgres/internal/db"
	"github.com/StuHelper/stuhelper-services/favorites/postgres/testdb"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"os"
	"strings"
	"testing"
	"time"
)

func openPool(t *testing.T, cfg *pgx.ConnConfig) *pgxpool.Pool {
	t.Helper()
	poolCfg, err := pgxpool.ParseConfig("")
	if err != nil {
		t.Fatal(err)
	}
	poolCfg.ConnConfig = cfg.Copy()
	pool, err := pgxpool.NewWithConfig(context.Background(), poolCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func activityDatabase(t *testing.T) (*Repository, *Repository, *pgxpool.Pool, *sql.DB) {
	t.Helper()
	dsn := os.Getenv("STUHELPER_FAVORITES_TEST_DSN")
	if dsn == "" {
		t.Fatal("isolated PostgreSQL required")
	}
	cfg, e := pgx.ParseConfig(dsn)
	if e != nil {
		t.Fatal(e)
	}
	admin := stdlib.OpenDB(*cfg)
	name := fmt.Sprintf("activity_%d", time.Now().UnixNano())
	role := name + "_runtime"
	cleanerRole := name + "_cleaner"
	if _, e = admin.Exec(`CREATE DATABASE ` + name); e != nil {
		t.Fatal(e)
	}
	cfg.Database = name
	dbConn := stdlib.OpenDB(*cfg)
	ownerPoolCfg, e := pgxpool.ParseConfig("")
	if e != nil {
		t.Fatal(e)
	}
	ownerPoolCfg.ConnConfig = cfg.Copy()
	ownerPool, e := pgxpool.NewWithConfig(context.Background(), ownerPoolCfg)
	if e != nil {
		t.Fatal(e)
	}
	if e = Migrate(context.Background(), ownerPool); e != nil {
		t.Fatal(e)
	}
	if _, e = admin.Exec(`CREATE ROLE ` + role + ` LOGIN; CREATE ROLE ` + cleanerRole + ` LOGIN`); e != nil {
		t.Fatal(e)
	}
	if _, e = dbConn.Exec(`REVOKE ALL ON SCHEMA public FROM PUBLIC;` + testdb.RuntimeGrants(role) + `;GRANT USAGE ON SCHEMA favorites TO ` + cleanerRole + `;GRANT SELECT ON favorites.activity_buckets TO ` + cleanerRole + `;GRANT SELECT,DELETE ON favorites.activity_history TO ` + cleanerRole); e != nil {
		t.Fatal(e)
	}
	runtimeCfg := cfg.Copy()
	runtimeCfg.User = role
	runtimePoolCfg, e := pgxpool.ParseConfig("")
	if e != nil {
		t.Fatal(e)
	}
	runtimePoolCfg.ConnConfig = runtimeCfg
	runtimePool, e := pgxpool.NewWithConfig(context.Background(), runtimePoolCfg)
	if e != nil {
		t.Fatal(e)
	}
	cleanerCfg := cfg.Copy()
	cleanerCfg.User = cleanerRole
	cleanerPoolCfg, e := pgxpool.ParseConfig("")
	if e != nil {
		t.Fatal(e)
	}
	cleanerPoolCfg.ConnConfig = cleanerCfg
	cleanerPool, e := pgxpool.NewWithConfig(context.Background(), cleanerPoolCfg)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		cleanerPool.Close()
		runtimePool.Close()
		ownerPool.Close()
		dbConn.Close()
		if _, e := admin.Exec(`DROP DATABASE ` + name + ` WITH(FORCE)`); e != nil {
			t.Error(e)
		}
		if _, e := admin.Exec(`DROP ROLE ` + role); e != nil {
			t.Error(e)
		}
		if _, e := admin.Exec(`DROP ROLE ` + cleanerRole); e != nil {
			t.Error(e)
		}
		admin.Close()
	})
	repo := &Repository{Pool: runtimePool}
	if e = repo.CheckRuntime(context.Background()); e != nil {
		t.Fatal(e)
	}
	return repo, &Repository{Pool: cleanerPool}, ownerPool, dbConn
}
func TestActivitySnapshotSchemaRollbackAndBoundedCleanup(t *testing.T) {
	repo, cleaner, _, dbConn := activityDatabase(t)
	ctx := context.Background()
	day := m.ActivityDayStart(time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC))
	change := func(tx pgx.Tx, id string, delta int64) error {
		return (&transaction{tx: tx, q: db.New(tx), ctx: ctx}).changeActivity("course", id, delta, day)
	}
	apply := func(id string, delta int64) error {
		tx, e := repo.Pool.Begin(ctx)
		if e != nil {
			return e
		}
		defer tx.Rollback(ctx)
		if e = change(tx, id, delta); e != nil {
			return e
		}
		return tx.Commit(ctx)
	}
	listener, e := repo.Pool.Acquire(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer listener.Release()
	if _, e = listener.Exec(ctx, "LISTEN "+m.OutboxChannel); e != nil {
		t.Fatal(e)
	}
	// Business-independent repository fixture observes the public snapshot and relay ports.
	tx, e := repo.Pool.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	if e = change(tx, "rolled-back", 1); e != nil {
		t.Fatal(e)
	}
	if e = tx.Rollback(ctx); e != nil {
		t.Fatal(e)
	}
	wait, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
	_, e = listener.Conn().WaitForNotification(wait)
	cancel()
	if !errors.Is(e, context.DeadlineExceeded) {
		t.Fatal("rollback notified", e)
	}
	var pendingCount int
	if e = repo.Pool.QueryRow(ctx, `SELECT count(*) FROM favorites.outbox_events WHERE status='pending'`).Scan(&pendingCount); e != nil || pendingCount != 0 {
		t.Fatal(pendingCount, e)
	}
	if e = apply("a", 1); e != nil {
		t.Fatal(e)
	}
	if e = apply("b", 1); e != nil {
		t.Fatal(e)
	}
	wait, cancel = context.WithTimeout(ctx, time.Second)
	notification, e := listener.Conn().WaitForNotification(wait)
	cancel()
	if e != nil {
		t.Fatal(e)
	}
	if notification.Channel != m.OutboxChannel || notification.Payload != "favorites" {
		t.Error(notification)
	}
	late, e := repo.Pool.Begin(ctx)
	if e != nil {
		t.Fatal(e)
	}
	defer late.Rollback(ctx)
	if e = change(late, "z-late", 1); e != nil {
		t.Fatal(e)
	}
	page, cursor, e := repo.ActivitySnapshot(ctx, day, day.AddDate(0, 0, 1), "", 1)
	if e != nil || len(page) != 1 || cursor == "" {
		t.Fatal(page, cursor, e)
	}
	firstCursor := cursor
	// Empty cleanup does not invalidate a reader when no history was removed.
	if n, e := cleaner.PruneActivityHistory(ctx, day, 1); e != nil || n != 0 {
		t.Fatal(n, e)
	}
	if _, _, e := repo.ActivitySnapshot(ctx, day, day.AddDate(0, 0, 1), firstCursor, 1); e != nil {
		t.Fatal("empty cleanup invalidated cursor", e)
	}
	if e = late.Commit(ctx); e != nil {
		t.Fatal(e)
	}
	if e = apply("b", -1); e != nil {
		t.Fatal(e)
	}
	seen := append([]m.Activity{}, page...)
	for cursor != "" {
		before := cursor
		page, cursor, e = repo.ActivitySnapshot(ctx, day, day.AddDate(0, 0, 1), cursor, 1)
		if e != nil || cursor == before {
			t.Fatal(page, cursor, e)
		}
		seen = append(seen, page...)
	}
	if len(seen) != 2 || !seen[1].Visible || seen[1].Revision != 1 {
		t.Fatal(seen)
	}
	fresh, _, e := repo.ActivitySnapshot(ctx, day, day.AddDate(0, 0, 1), "", 100)
	if e != nil || len(fresh) != 3 || fresh[1].Visible || fresh[1].Revision != 2 {
		t.Fatal(fresh, e)
	}
	for _, n := range fresh[1].Metrics {
		if n != 0 {
			t.Fatal("tombstone retained a count", fresh[1])
		}
	}
	if _, _, e = repo.ActivitySnapshot(ctx, day, day.AddDate(0, 0, 2), firstCursor, 1); e == nil {
		t.Fatal("window changed")
	}
	if _, _, e = repo.ActivitySnapshot(ctx, day, day.AddDate(0, 0, 1), firstCursor, 2); e == nil {
		t.Fatal("limit changed")
	}
	if _, _, e = repo.ActivitySnapshot(ctx, day.Add(time.Hour), day.AddDate(0, 0, 1), "", 1); e == nil {
		t.Fatal("non-midnight accepted")
	}
	pin, e := os.ReadFile("../contracts/discovery-activity.source.json")
	if e != nil {
		t.Fatal(e)
	}
	var activitySource struct {
		Provider string `json:"provider"`
		Commit   string `json:"source_commit"`
		Path     string `json:"path"`
		SHA256   string `json:"sha256"`
	}
	if e = json.Unmarshal(pin, &activitySource); e != nil {
		t.Fatal(e)
	}
	commit, e := hex.DecodeString(activitySource.Commit)
	if e != nil || len(commit) != 20 || activitySource.Provider != "search" ||
		activitySource.Path != "contracts/discovery-activity.schema.json" {
		t.Fatal("invalid discovery activity source metadata")
	}
	raw, e := os.ReadFile("../" + activitySource.Path)
	if e != nil {
		t.Fatal(e)
	}
	if digest := fmt.Sprintf("%x", sha256.Sum256(raw)); digest != activitySource.SHA256 {
		t.Fatalf("activity contract drift: actual sha256 %s, pinned %s", digest, activitySource.SHA256)
	}
	var definition any
	if e = json.Unmarshal(raw, &definition); e != nil {
		t.Fatal(e)
	}
	compiler := jsonschema.NewCompiler()
	if e = compiler.AddResource("urn:activity", definition); e != nil {
		t.Fatal(e)
	}
	schema, e := compiler.Compile("urn:activity")
	if e != nil {
		t.Fatal(e)
	}
	q, e := outbox.New("favorites")
	if e != nil {
		t.Fatal(e)
	}
	var pending []m.Envelope
	for {
		n, err := q.RelayBatch(ctx, repo.Pool, 100, func(_ context.Context, ev outbox.Event) error {
			var env m.Envelope
			if err := json.Unmarshal(ev.Payload, &env); err != nil {
				return err
			}
			pending = append(pending, env)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	for _, event := range pending {
		raw, e := json.Marshal(event)
		if e != nil {
			t.Fatal(e)
		}
		var value any
		if e = json.Unmarshal(raw, &value); e != nil {
			t.Fatal(e)
		}
		if e = schema.Validate(value); e != nil {
			t.Fatal(e, string(raw))
		}
		var envelope struct {
			Subject string     `json:"subject"`
			Data    m.Activity `json:"data"`
		}
		if e = json.Unmarshal(raw, &envelope); e != nil {
			t.Fatal(e)
		}
		if envelope.Subject != envelope.Data.ID || envelope.Data.ID != m.ActivityID(envelope.Data.Target.Kind, envelope.Data.Target.ID, day) {
			t.Fatal(envelope)
		}
		if strings.Contains(string(raw), "owner") || strings.Contains(string(raw), "actor") {
			t.Fatal("identity leaked", string(raw))
		}
	}
	if e = apply("a", 1); e != nil {
		t.Fatal(e)
	}
	if e = apply("a", 1); e != nil {
		t.Fatal(e)
	}
	n, e := cleaner.PruneActivityHistory(ctx, day.AddDate(0, 0, 1), 1)
	if e != nil || n != 1 {
		t.Fatal(n, e)
	}
	if _, _, e = repo.ActivitySnapshot(ctx, day, day.AddDate(0, 0, 1), firstCursor, 1); !errors.Is(e, m.ErrUnavailable) {
		t.Fatal("retention didn't invalidate", e)
	}
	current, e := repo.ReadActivity(ctx, m.ActivityID("course", "b", day))
	if e != nil || current.Visible {
		t.Fatal("latest tombstone removed", current, e)
	}
	// A failed outbox insert cannot leave a partial counter revision.
	if _, e = dbConn.Exec(`ALTER TABLE favorites.outbox_events ADD CONSTRAINT fail_activity CHECK(payload->>'type'<>'discovery.activity.v2') NOT VALID`); e != nil {
		t.Fatal(e)
	}
	current, e = repo.ReadActivity(ctx, m.ActivityID("course", "a", day))
	if e != nil {
		t.Fatal(e)
	}
	if e = apply("a", 1); e == nil {
		t.Fatal("outbox failure ignored")
	}
	after, e := repo.ReadActivity(ctx, current.ID)
	if e != nil || after.Revision != current.Revision {
		t.Fatal(after, e)
	}
	cancelled, stop := context.WithCancel(ctx)
	stop()
	if _, _, e = repo.ActivitySnapshot(cancelled, day, day.AddDate(0, 0, 1), "", 1); !errors.Is(e, context.Canceled) {
		t.Fatal(e)
	}
}
