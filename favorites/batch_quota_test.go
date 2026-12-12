package favorites_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	f "github.com/StuHelper/stuhelper-services/favorites"
	"github.com/StuHelper/stuhelper-services/favorites/httpapi"
	"github.com/StuHelper/stuhelper-services/favorites/sdk"
)

func TestBatchMoveRemoveAtomicityActivityAggregationAndOwnerQuotas(t *testing.T) {
	x := setup(t)
	ctx := context.Background()

	if f.DefaultMaxFolders != 200 || f.DefaultMaxItems != 10000 {
		t.Fatalf("unexpected default quotas: %d / %d", f.DefaultMaxFolders, f.DefaultMaxItems)
	}

	// 1. Folder & Item Quotas (including concurrency at boundary).
	x.s.MaxFolders = 3 // 1 default + up to 2 custom folders
	x.s.MaxItems = 4

	var wg sync.WaitGroup
	folderErrs := make(chan error, 4)
	for i := range 4 {
		wg.Go(func() {
			_, err := x.s.CreateFolder(ctx, "alice", fmt.Sprintf("cf-%d", i), fmt.Sprintf("夹-%d", i))
			folderErrs <- err
		})
	}
	wg.Wait()
	close(folderErrs)
	okCount, conflictCount := 0, 0
	for err := range folderErrs {
		if err == nil {
			okCount++
		} else if errors.Is(err, f.ErrConflict) {
			conflictCount++
		} else {
			t.Fatal(err)
		}
	}
	if okCount != 2 || conflictCount != 2 {
		t.Fatalf("expected 2 created and 2 quota conflicts, got %d / %d", okCount, conflictCount)
	}

	folders, err := x.s.ListFolders(ctx, "alice", "", 10)
	if err != nil || len(folders.Items) != 3 {
		t.Fatal(folders, err)
	}
	var defFolder, customA, customB f.Folder
	for _, fld := range folders.Items {
		if fld.Default {
			defFolder = fld
		} else if customA.ID == "" {
			customA = fld
		} else {
			customB = fld
		}
	}

	// Fill the item quota with four distinct canonical targets: "old-alias", "other-course", "t1" (teacher), "r1" (resource).
	itemAlias, err := x.s.Add(ctx, "alice", "add-alias", f.Add{Kind: "course", TargetID: "old-alias", FolderID: defFolder.ID})
	if err != nil {
		t.Fatal(err)
	}
	itemCourse, err := x.s.Add(ctx, "alice", "add-course", f.Add{Kind: "course", TargetID: "other-course", FolderID: customA.ID})
	if err != nil {
		t.Fatal(err)
	}
	itemTeacher, err := x.s.Add(ctx, "alice", "add-teacher", f.Add{Kind: "teacher", TargetID: "t1", FolderID: defFolder.ID})
	if err != nil {
		t.Fatal(err)
	}
	itemResource, err := x.s.Add(ctx, "alice", "add-res", f.Add{Kind: "resource", TargetID: "r1", FolderID: defFolder.ID})
	if err != nil {
		t.Fatal(err)
	}

	// 5th distinct item hits MaxItems=4 -> 409 Conflict; re-adding existing item still succeeds!
	if _, err := x.s.Add(ctx, "alice", "over-quota", f.Add{Kind: "resource", TargetID: "r2"}); !errors.Is(err, f.ErrConflict) {
		t.Fatal("expected item quota conflict", err)
	}
	reAdd, err := x.s.Add(ctx, "alice", "readd-at-quota", f.Add{Kind: "resource", TargetID: "r1"})
	if err != nil || reAdd.ID != itemResource.ID {
		t.Fatal("existing item add blocked by quota", reAdd, err)
	}

	bobItem, err := x.s.Add(ctx, "bob", "bob-add", f.Add{Kind: "course", TargetID: "course"})
	if err != nil {
		t.Fatal(err)
	}

	// 2. BatchMove atomicity: including Bob's item ID must fail with 404 and roll back ALL moves.
	if _, err := x.s.BatchMove(ctx, "alice", "bm-rollback", f.BatchMove{
		Items:    itemRevisions(itemAlias, bobItem),
		FolderID: customA.ID,
	}); !errors.Is(err, f.ErrNotFound) {
		t.Fatal("expected 404 for foreign item in batch move", err)
	}
	checkUnmoved, err := x.s.List(ctx, "alice", f.Filter{Kind: "course", TargetIDs: []string{"course"}, Limit: 10})
	if err != nil || checkUnmoved.Items[0].FolderID != defFolder.ID || checkUnmoved.Items[0].Revision != 1 {
		t.Fatal("failed batch move left partial update", checkUnmoved, err)
	}

	actCourseBefore, err := x.repo.ReadActivity(ctx, f.ActivityID("course", "course", x.s.Now()))
	if err != nil || actCourseBefore.Metrics["favorites"] != 2 {
		t.Fatal(actCourseBefore, err)
	}

	// Valid BatchMove: itemCourse is already in customA (revision stays 1), itemAlias & itemResource move into customA (revision becomes 2).
	moved, err := x.s.BatchMove(ctx, "alice", "bm-ok", f.BatchMove{
		Items:    itemRevisions(itemResource, itemCourse, itemAlias, itemResource),
		FolderID: customA.ID,
	})
	if err != nil || len(moved.Items) != 3 {
		t.Fatal(moved, err)
	}
	if moved.Items[0].ID != itemResource.ID || moved.Items[0].Revision != 2 ||
		moved.Items[1].ID != itemCourse.ID || moved.Items[1].Revision != 1 ||
		moved.Items[2].ID != itemAlias.ID || moved.Items[2].Revision != 2 {
		t.Fatal("unexpected batch move result order or revisions", moved.Items)
	}
	actCourseAfterMove, err := x.repo.ReadActivity(ctx, f.ActivityID("course", "course", x.s.Now()))
	if err != nil || actCourseAfterMove.Revision != actCourseBefore.Revision {
		t.Fatal("batch move altered activity bucket", actCourseAfterMove, err)
	}

	// 3. BatchRemove rollback on outbox failure & coalesced canonical activity update on success.
	if _, err := x.db.Exec(`ALTER TABLE favorites.outbox_events ADD CONSTRAINT fail_batch_outbox CHECK(false) NOT VALID`); err != nil {
		t.Fatal(err)
	}
	itemResource, itemCourse, itemAlias = moved.Items[0], moved.Items[1], moved.Items[2]
	if _, err := x.s.BatchRemove(ctx, "alice", "br-fail", f.BatchRemove{Items: itemRevisions(itemAlias, itemCourse)}); err == nil {
		t.Fatal("expected outbox failure to roll back batch remove")
	}
	if _, err := x.db.Exec(`ALTER TABLE favorites.outbox_events DROP CONSTRAINT fail_batch_outbox`); err != nil {
		t.Fatal(err)
	}
	stillFour, err := x.s.List(ctx, "alice", f.Filter{Limit: 10})
	if err != nil || len(stillFour.Items) != 4 {
		t.Fatal("batch remove was not rolled back", stillFour, err)
	}

	for _, foreign := range []f.Item{bobItem, {ID: "already-gone", Revision: 1}} {
		_, err := x.s.BatchRemove(ctx, "alice", "br-missing-"+foreign.ID, f.BatchRemove{
			Items: itemRevisions(itemAlias, foreign),
		})
		if !errors.Is(err, f.ErrNotFound) {
			t.Fatalf("expected 404 for missing or foreign item: %v", err)
		}
	}
	// Remove two distinct courses, the teacher and the resource.
	removed, err := x.s.BatchRemove(ctx, "alice", "br-ok", f.BatchRemove{
		Items: itemRevisions(itemAlias, itemCourse, itemTeacher, itemResource),
	})
	if err != nil || removed.RemovedCount != 4 || len(removed.IDs) != 4 {
		t.Fatal(removed, err)
	}
	// Coalesced canonical course activity: Revision increments by exactly 1 (not 2!), and count drops from 2 to 1 (Bob's).
	actCourseAfterRemove, err := x.repo.ReadActivity(ctx, f.ActivityID("course", "course", x.s.Now()))
	if err != nil || actCourseAfterRemove.Metrics["favorites"] != 1 || actCourseAfterRemove.Revision != actCourseBefore.Revision+1 {
		t.Fatal("expected coalesced single bucket revision update", actCourseAfterRemove, actCourseBefore, err)
	}
	bobList, err := x.s.List(ctx, "bob", f.Filter{Limit: 10})
	if err != nil || len(bobList.Items) != 1 {
		t.Fatal("bob item affected by alice batch remove", bobList, err)
	}

	// Quota freed after removal and folder deletion!
	if _, err := x.s.DeleteFolder(ctx, "alice", "del-b", customB.ID, customB.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := x.s.CreateFolder(ctx, "alice", "new-after-del", "释放配额后新建"); err != nil {
		t.Fatal("folder quota not freed after delete", err)
	}

	// 4. End-to-end HTTP + SDK verification with 100 explicit item revisions.
	x.s.MaxItems = 200
	srv := httptest.NewServer(httpapi.Handler{
		Service: x.s,
		Authenticate: func(r *http.Request) (string, error) {
			return r.Header.Get("Test-Session"), nil
		},
	})
	defer srv.Close()
	client, err := sdk.NewClientWithResponses(srv.URL, sdk.WithRequestEditorFn(func(_ context.Context, req *http.Request) error {
		req.Header.Set("Test-Session", "alice")
		return nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	longPrefix := strings.Repeat("r", 140)
	batch := make([]sdk.ItemRevision, 0, 100)
	for i := range 100 {
		added, err := x.s.Add(ctx, "alice", fmt.Sprintf("bulk-%d", i), f.Add{
			Kind:     "resource",
			TargetID: fmt.Sprintf("%s-%03d", longPrefix, i),
		})
		if err != nil {
			t.Fatal(err)
		}
		batch = append(batch, sdk.ItemRevision{Id: added.ID, Revision: added.Revision})
	}

	bmRes, err := client.BatchMoveFavoritesWithResponse(ctx, &sdk.BatchMoveFavoritesParams{IdempotencyKey: "sdk-bm"}, sdk.BatchMove{
		FolderId: customA.ID,
		Items:    batch,
	})
	if err != nil || bmRes.StatusCode() != http.StatusOK || bmRes.JSON200 == nil || len(bmRes.JSON200.Items) != 100 {
		t.Fatal(err, bmRes)
	}
	stale, err := client.BatchRemoveFavoritesWithResponse(ctx, &sdk.BatchRemoveFavoritesParams{IdempotencyKey: "sdk-br"}, sdk.BatchRemove{Items: batch})
	if err != nil || stale.StatusCode() != http.StatusConflict || stale.ApplicationproblemJSON409 == nil || stale.ApplicationproblemJSON409.Reason == nil || string(*stale.ApplicationproblemJSON409.Reason) != string(f.ReasonRevisionConflict) {
		t.Fatal(err, stale)
	}
	for i, item := range bmRes.JSON200.Items {
		batch[i].Revision = item.Revision
	}
	brRes, err := client.BatchRemoveFavoritesWithResponse(ctx, &sdk.BatchRemoveFavoritesParams{IdempotencyKey: "sdk-br"}, sdk.BatchRemove{
		Items: batch,
	})
	if err != nil || brRes.StatusCode() != http.StatusOK || brRes.JSON200 == nil || brRes.JSON200.RemovedCount != 100 {
		t.Fatal(err, brRes)
	}

	badRequests := [][]sdk.ItemRevision{
		nil,
		append(batch, batch[0]),
		{{Id: batch[0].Id}},
		{batch[0], {Id: batch[0].Id, Revision: batch[0].Revision + 1}},
	}
	for i, bad := range badRequests {
		badMove, err := client.BatchMoveFavoritesWithResponse(ctx, &sdk.BatchMoveFavoritesParams{IdempotencyKey: fmt.Sprintf("sdk-bad-%d", i)}, sdk.BatchMove{
			FolderId: customA.ID,
			Items:    bad,
		})
		if err != nil || badMove.StatusCode() != http.StatusBadRequest {
			t.Fatal(err, badMove)
		}
	}
}

// Both multi-target mutations must take shared bucket locks in identical activity-ID order.
// These target IDs reverse order after base64url encoding.
func TestBatchRemovalMatchesClosureActivityOrder(t *testing.T) {
	x := setup(t)
	ctx := context.Background()
	var items []f.Item
	for _, owner := range []string{"batch-owner", "closing-owner"} {
		for _, target := range []string{"c", "cA"} {
			item, err := x.s.Add(ctx, owner, "add-"+target, f.Add{Kind: "course", TargetID: target})
			if err != nil {
				t.Fatal(err)
			}
			if owner == "batch-owner" {
				items = append(items, item)
			}
		}
	}
	check := func(revision int) {
		rows, err := x.db.Query(`SELECT payload->'data'->'target'->>'id' FROM favorites.outbox_events WHERE payload->>'type'='discovery.activity.v2' AND (payload->'data'->>'revision')::bigint=$1 ORDER BY seq`, revision)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			got = append(got, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0] != "cA" || got[1] != "c" {
			t.Fatalf("revision %d: %v", revision, got)
		}
	}
	if _, err := x.s.BatchRemove(ctx, "batch-owner", "batch", f.BatchRemove{Items: itemRevisions(items...)}); err != nil {
		t.Fatal(err)
	}
	check(3)
	if err := x.s.CloseOwner(ctx, "closing-owner", "11111111-1111-4111-8111-111111111111"); err != nil {
		t.Fatal(err)
	}
	check(4)
}

func TestBatchRemovalCoalescesLegacyCanonicalDuplicates(t *testing.T) {
	x := setup(t)
	ctx := context.Background()
	first, err := x.s.Add(ctx, "owner", "first", f.Add{Kind: "course", TargetID: "old-alias"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = x.db.Exec("DROP INDEX favorites.favorites_items_canonical"); err != nil {
		t.Fatal(err)
	}
	duplicate := first
	duplicate.ID = "old-duplicate"
	if err = x.repo.Transaction(ctx, "owner", func(tx f.Transaction) error { return tx.SaveItem(duplicate) }); err != nil {
		t.Fatal(err)
	}
	if _, err = x.s.BatchRemove(ctx, "owner", "remove", f.BatchRemove{Items: itemRevisions(first, duplicate)}); err != nil {
		t.Fatal(err)
	}
	a, err := x.repo.ReadActivity(ctx, f.ActivityID("course", "course", x.s.Now()))
	if err != nil || a.Revision != 3 || a.Metrics["favorites"] != 0 || a.Visible {
		t.Fatal(a, err)
	}
}
