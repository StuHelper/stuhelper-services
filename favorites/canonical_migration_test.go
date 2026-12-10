package favorites_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	f "github.com/StuHelper/stuhelper-services/favorites"
	"github.com/StuHelper/stuhelper-services/favorites/postgres"
	"github.com/StuHelper/stuhelper-services/favorites/postgres/testdb"
)

func TestLegacyStoredAliasesUseCanonicalFavoriteIdentity(t *testing.T) {
	x := setup(t)
	ctx := context.Background()
	requestDigest := fmt.Sprintf("%x", sha256.Sum256([]byte(`["item.add",{"kind":"course","target_id":"old-alias"}]`)))
	if _, err := x.db.Exec(`
ALTER TABLE favorites.items ADD COLUMN IF NOT EXISTS target_id text;
INSERT INTO favorites.owners(owner_key) VALUES('alice'),('bob');
INSERT INTO favorites.folders(owner_key,id,name,is_default,revision) VALUES('alice','folder','',true,1),('bob','folder','',true,1);
INSERT INTO favorites.items(owner_key,id,kind,target_id,canonical_target_id,title,folder_id,revision,created_at)
VALUES ('alice','original','course','old-alias','course','Original snapshot','folder',3,'2026-11-01T00:00:00Z'),
       ('bob','foreign','course','old-alias','course','Foreign snapshot','folder',1,'2026-11-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := x.db.Exec(`INSERT INTO favorites.requests(owner_key,key,digest,result)
VALUES('alice','old-key',$1,'{"id":"original","kind":"course","target_id":"old-alias","title":"Original snapshot","folder_id":"folder","revision":3,"created_at":"2026-11-01T00:00:00Z"}')`, requestDigest); err != nil {
		t.Fatal(err)
	}
	if err := x.reapplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	if err := postgres.Migrate(ctx, x.adminPool); err != nil {
		t.Fatal(err)
	}

	x.source.state.Store(1)
	filter := f.Filter{Kind: "course", TargetIDs: []string{"course"}, Limit: 10}
	assertCanonical := func(items []f.Item, err error) {
		t.Helper()
		if err != nil || len(items) != 1 || items[0].ID != "original" || items[0].TargetID != "course" || items[0].Title != "Original snapshot" || items[0].FolderID != "folder" || items[0].Revision != 3 {
			t.Fatal(items, err)
		}
	}
	list, err := x.s.List(ctx, "alice", filter)
	assertCanonical(list.Items, err)
	if err := x.repo.Transaction(ctx, "alice", func(tx f.Transaction) error {
		assertCanonical(tx.Items(filter, f.Position{}))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	replay, err := x.s.Add(ctx, "alice", "old-key", f.Add{Kind: "course", TargetID: "old-alias"})
	assertCanonical([]f.Item{replay}, err)
	canonical, err := x.s.Add(ctx, "alice", "canonical-add", f.Add{Kind: "course", TargetID: "course"})
	assertCanonical([]f.Item{canonical}, err)
	references, err := x.s.CourseReferences(ctx, "alice", []string{"course", "old-alias"})
	if err != nil || len(references) != 1 || references[0] != "course" || x.source.calls.Load() != 0 {
		t.Fatal(references, err, x.source.calls.Load())
	}
}

func TestCanonicalTargetDeduplicationAndLegacyMigration(t *testing.T) {
	x := setup(t)
	ctx := context.Background()
	day := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	x.s.Now = func() time.Time { return day }

	// A-02: Adding via alias ("old-alias" -> canonical "course") then via canonical ID ("course")
	// must return the existing favorite without inserting a second row or double-counting activity.
	first, err := x.s.Add(ctx, "alice", "add-alias", f.Add{Kind: "course", TargetID: "old-alias"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := x.s.Add(ctx, "alice", "add-canonical", f.Add{Kind: "course", TargetID: "course"})
	if err != nil {
		t.Fatalf("expected existing item on canonical duplicate, got err=%v", err)
	}
	if second.ID != first.ID || second.TargetID != "course" {
		t.Fatalf("expected original receipt %+v, got %+v", first, second)
	}
	list, err := x.s.List(ctx, "alice", f.Filter{Kind: "course", TargetIDs: []string{"course"}, Limit: 10})
	if err != nil || len(list.Items) != 1 || list.Items[0].ID != first.ID || list.Items[0].TargetID != "course" {
		t.Fatalf("canonical lookup should return the existing favorite: %+v %v", list, err)
	}
	otherFolder, err := x.s.CreateFolder(ctx, "alice", "mk-folder", "备选")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.Add(ctx, "alice", "add-canonical-conflict", f.Add{Kind: "course", TargetID: "course", FolderID: otherFolder.ID}); !errors.Is(err, f.ErrConflict) {
		t.Fatalf("expected ErrConflict when canonical duplicate specifies different folder, got %v", err)
	}
	var itemCount int
	if err := x.db.QueryRow(`SELECT count(*) FROM favorites.items WHERE owner_key='alice'`).Scan(&itemCount); err != nil || itemCount != 1 {
		t.Fatalf("expected 1 item for alice, got %d (err=%v)", itemCount, err)
	}
	act, err := x.repo.ReadActivity(ctx, f.ActivityID("course", "course", day))
	if err != nil || act.Metrics["favorites"] != 1 {
		t.Fatalf("expected canonical activity favorites=1, got %+v (err=%v)", act, err)
	}

	// Database-level unique index must also reject direct duplicate canonical_target_id inserts.
	if _, err := x.db.Exec(`INSERT INTO favorites.items(owner_key,id,kind,canonical_target_id,title,folder_id,revision,created_at) VALUES('alice','manual-dup','course','course','Title', $1, 1, now())`, first.FolderID); err == nil {
		t.Fatal("expected unique index violation on duplicate (owner_key, kind, canonical_target_id)")
	}

	// A-03 Part 1: Incremental Migrate on a legacy database whose favorites.items lacks canonical_target_id.
	dsn := os.Getenv("STUHELPER_FAVORITES_TEST_DSN")
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	legacyDBName := fmt.Sprintf("favorites_legacy_%d", time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE DATABASE ` + legacyDBName); err != nil {
		t.Fatal(err)
	}
	legacyOwner, err := sql.Open("pgx", dsn+" dbname="+legacyDBName)
	if err != nil {
		t.Fatal(err)
	}
	legacyRole := legacyDBName + "_runtime"
	t.Cleanup(func() {
		legacyOwner.Close()
		_, _ = admin.Exec(`DROP DATABASE ` + legacyDBName + ` WITH(FORCE)`)
		_, _ = admin.Exec(`DROP ROLE ` + legacyRole)
	})

	legacySchema := `
CREATE SCHEMA favorites;
CREATE TABLE favorites.owners(owner_key text PRIMARY KEY,closure_id text);
CREATE TABLE favorites.folders(owner_key text NOT NULL REFERENCES favorites.owners(owner_key),id text NOT NULL,name text NOT NULL CHECK(char_length(name)<=20),is_default boolean NOT NULL,revision bigint NOT NULL CHECK(revision>0),PRIMARY KEY(owner_key,id));
CREATE TABLE favorites.items(owner_key text NOT NULL,id text NOT NULL,kind text NOT NULL CHECK(kind IN('course','teacher','resource')),target_id text NOT NULL,title text NOT NULL CHECK(char_length(title)<=500),folder_id text NOT NULL,revision bigint NOT NULL CHECK(revision>0),created_at timestamptz NOT NULL,PRIMARY KEY(owner_key,id),UNIQUE(owner_key,kind,target_id),FOREIGN KEY(owner_key,folder_id) REFERENCES favorites.folders(owner_key,id));
INSERT INTO favorites.owners(owner_key) VALUES('legacy-a'),('legacy-b');
INSERT INTO favorites.folders(owner_key,id,name,is_default,revision) VALUES('legacy-a','f-a','',true,1),('legacy-b','f-b','',true,1);
INSERT INTO favorites.items(owner_key,id,kind,target_id,title,folder_id,revision,created_at) VALUES
  ('legacy-a','item-a','course','legacy-course-1','Legacy Course 1','f-a',1,'2026-11-01T00:00:00Z'),
  ('legacy-b','item-b','teacher','legacy-teacher-1','Legacy Teacher 1','f-b',1,'2026-11-01T00:00:00Z');
`
	if _, err := legacyOwner.Exec(legacySchema); err != nil {
		t.Fatal(err)
	}
	legacyOwnerPool := openPoolDSN(t, dsn+" dbname="+legacyDBName)
	for range 2 {
		if err := postgres.Migrate(ctx, legacyOwnerPool); err != nil {
			t.Fatalf("Migrate on legacy schema failed: %v", err)
		}
	}
	if _, err := legacyOwner.Exec(`CREATE ROLE ` + legacyRole + ` LOGIN;REVOKE ALL ON SCHEMA public FROM PUBLIC;` + testdb.RuntimeGrants(legacyRole)); err != nil {
		t.Fatal(err)
	}
	legacyRuntimePool := openPoolDSN(t, dsn+" dbname="+legacyDBName+" user="+legacyRole)
	legacyRepo := &postgres.Repository{Pool: legacyRuntimePool}
	legacySvc := &f.Service{Repo: legacyRepo, Source: x.source, Now: func() time.Time { return day }}

	listed, err := legacySvc.List(ctx, "legacy-a", f.Filter{Limit: 10})
	if err != nil || len(listed.Items) != 1 || listed.Items[0].TargetID != "legacy-course-1" {
		t.Fatalf("List after legacy migration failed: %+v, %v", listed, err)
	}
	if _, err := legacySvc.Remove(ctx, "legacy-a", "rm-legacy", "item-a", 1); err != nil {
		t.Fatalf("Remove after legacy migration failed: %v", err)
	}
	if err := legacySvc.CloseOwner(ctx, "legacy-b", "44444444-4444-4444-8444-444444444444"); err != nil {
		t.Fatalf("CloseOwner after legacy migration failed: %v", err)
	}

}

func TestMigrationKeepsOldestCanonicalFavoritePerOwner(t *testing.T) {
	x := setup(t)
	ctx := context.Background()
	_, err := x.db.Exec(`DROP INDEX favorites.favorites_items_canonical;
 INSERT INTO favorites.owners(owner_key) VALUES('one'),('two');
 INSERT INTO favorites.folders(owner_key,id,name,is_default,revision)
 VALUES('one','a','',true,1),('one','b','other',false,1),('two','a','',true,1);
 INSERT INTO favorites.items(owner_key,id,kind,canonical_target_id,title,folder_id,revision,created_at)
 VALUES('one','old','course','canonical','snapshot','a',3,'2024-01-01'),
 ('one','new','course','canonical','new','b',1,'2024-01-02'),
 ('two','other','course','canonical','snapshot','a',1,'2024-01-01')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.reapplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	if err := postgres.Migrate(ctx, x.adminPool); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		owner, id string
		rev       int64
	}{{"one", "old", 3}, {"two", "other", 1}} {
		items, err := x.s.List(ctx, tc.owner, f.Filter{Limit: 10})
		if err != nil || len(items.Items) != 1 || items.Items[0].ID != tc.id || items.Items[0].Revision != tc.rev || items.Items[0].FolderID != "a" {
			t.Fatal(tc, items, err)
		}
	}
}

func TestCanonicalMigrationPublishesDuplicateRemoval(t *testing.T) {
	x := setup(t)
	ctx := context.Background()
	var at time.Time
	if err := x.db.QueryRow("SELECT transaction_timestamp()").Scan(&at); err != nil {
		t.Fatal(err)
	}
	x.s.Now = func() time.Time { return at }
	first, err := x.s.Add(ctx, "owner", "alias", f.Add{Kind: "course", TargetID: "old-alias"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = x.db.Exec("DROP INDEX favorites.favorites_items_canonical"); err != nil {
		t.Fatal(err)
	}
	// Simulate a pre-upgrade duplicate no longer allowed by the unique constraint.
	dup := first
	dup.ID = "later"
	dup.CreatedAt = first.CreatedAt.Add(time.Microsecond)
	if err = x.repo.Transaction(ctx, "owner", func(tx f.Transaction) error { return tx.SaveItem(dup) }); err != nil {
		t.Fatal(err)
	}
	id := f.ActivityID("course", "course", at)
	if err = x.reapplyMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err = postgres.Migrate(ctx, x.adminPool); err != nil {
			t.Fatal(err)
		}
		act, err := x.repo.ReadActivity(ctx, id)
		if err != nil || act.Revision != 3 || act.Metrics["favorites"] != 1 {
			t.Fatalf("migration %d: activity %+v %v", i, act, err)
		}
		var published bool
		if err = x.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM favorites.outbox_events o JOIN favorites.activity_history h
 ON h.id=o.payload->>'subject' AND h.data=o.payload->'data' WHERE h.id=$1 AND h.revision=3 AND o.status='pending' AND o.sent_at IS NULL)`, id).Scan(&published); err != nil || !published {
			t.Fatalf("history/outbox: %t %v", published, err)
		}
	}
	if _, err = x.s.Remove(ctx, "owner", "remove", first.ID, first.Revision); err != nil {
		t.Fatal(err)
	}
	act, err := x.repo.ReadActivity(ctx, id)
	if err != nil || act.Visible || act.Metrics["favorites"] != 0 {
		t.Fatalf("after removing survivor: %+v %v", act, err)
	}
}
