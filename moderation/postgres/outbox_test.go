package postgres

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

const explainPendingOutboxSQL = `SELECT o.payload
FROM moderation.outbox_events o
WHERE o.status = 'pending'
  AND o.next_attempt_at <= clock_timestamp()
  AND NOT (o.aggregate_id = ANY($2::text[]))
  AND NOT EXISTS (
      SELECT 1
      FROM moderation.outbox_events earlier
      WHERE earlier.aggregate_id = o.aggregate_id
        AND earlier.seq < o.seq
        AND (
            earlier.status IN ('delivering', 'dead_letter')
            OR (earlier.status = 'pending' AND earlier.next_attempt_at > clock_timestamp())
        )
  )
ORDER BY o.aggregate_id, o.revision, (o.payload->>'id')
LIMIT $1`

// Exercise the exact production query with normal planner settings and a
// representative mix of retained confirmations and pending subjects.
func TestPendingOutboxPlanUsesPartialIndex(t *testing.T) {
	dsn := os.Getenv("STUHELPER_MODERATION_TEST_DSN")
	if dsn == "" {
		t.Fatal("isolated PostgreSQL DSN required")
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid test DSN")
	}
	admin, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	random := make([]byte, 6)
	if _, err := rand.Read(random); err != nil {
		t.Fatal(err)
	}
	name := "outbox_plan_" + hex.EncodeToString(random)
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), `DROP DATABASE `+name+` WITH (FORCE)`); err != nil {
			t.Error(err)
		}
	})
	local := cfg.Copy()
	local.ConnConfig.Database = name
	pool, err := pgxpool.NewWithConfig(ctx, local)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if err := Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO moderation.outbox_events(topic,aggregate_id,revision,payload,status,sent_at)
 SELECT 'moderation.event.v1','history',i,jsonb_build_object('id','sent-'||i,'subject','history','data',jsonb_build_object('revision',i),'payload',repeat('x',128)),'delivered',now()
 FROM generate_series(1,20000) i;
 INSERT INTO moderation.outbox_events(topic,aggregate_id,revision,payload,status)
 SELECT 'moderation.event.v1','subject-'||lpad(i::text,4,'0'),1,jsonb_build_object('id','pending-'||i,'subject','subject-'||lpad(i::text,4,'0'),'data',jsonb_build_object('revision',1)),'pending'
 FROM generate_series(0,1199) i;
 ANALYZE moderation.outbox_events`); err != nil {
		t.Fatal(err)
	}
	excluded := make([]string, 1000)
	for i := range excluded {
		excluded[i] = fmt.Sprintf("subject-%04d", i)
	}
	for _, subjects := range [][]string{{}, {"subject-0000"}, excluded} {
		var raw []byte
		if err := pool.QueryRow(ctx, `EXPLAIN (ANALYZE, FORMAT JSON) `+explainPendingOutboxSQL, 100, subjects).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		type planNode struct {
			NodeType  string `json:"Node Type"`
			IndexName string `json:"Index Name"`
			Plans     []planNode
		}
		var plans []struct{ Plan planNode }
		if err := json.Unmarshal(raw, &plans); err != nil {
			t.Fatal(err)
		}
		found := false
		var visit func(planNode)
		visit = func(plan planNode) {
			if plan.NodeType == "Seq Scan" {
				t.Errorf("full scan: %s", raw)
			}
			if plan.IndexName == "moderation_outbox_pending" {
				found = true
			}
			for _, child := range plan.Plans {
				visit(child)
			}
		}
		visit(plans[0].Plan)
		if !found {
			t.Fatalf("pending partial index missing: %s", raw)
		}
	}
}
