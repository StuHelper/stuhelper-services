package favorites_test

import (
	"context"
	"errors"
	"testing"

	f "github.com/StuHelper/stuhelper-services/favorites"
)

func itemRevisions(items ...f.Item) []f.ItemRevision {
	out := make([]f.ItemRevision, len(items))
	for i, item := range items {
		out[i] = f.ItemRevision{ID: item.ID, Revision: item.Revision}
	}
	return out
}

func TestBatchMutationsRejectStaleItemsWithoutChangingFreshItems(t *testing.T) {
	for _, operation := range []string{"move", "remove"} {
		t.Run(operation, func(t *testing.T) {
			x := setup(t)
			ctx := context.Background()
			destination, err := x.s.CreateFolder(ctx, "owner", "folder", "Destination")
			if err != nil {
				t.Fatal(err)
			}
			fresh, err := x.s.Add(ctx, "owner", "fresh", f.Add{Kind: "course", TargetID: "cs101"})
			if err != nil {
				t.Fatal(err)
			}
			before, err := x.s.Add(ctx, "owner", "stale", f.Add{Kind: "teacher", TargetID: "teacher"})
			if err != nil {
				t.Fatal(err)
			}
			after, err := x.s.Move(ctx, "owner", "other-device", before.ID, f.Move{FolderID: destination.ID, Revision: before.Revision})
			if err != nil || after.Revision != before.Revision+1 {
				t.Fatal(after, err)
			}
			run := func(items []f.ItemRevision) error {
				if operation == "move" {
					_, err := x.s.BatchMove(ctx, "owner", "batch", f.BatchMove{Items: items, FolderID: destination.ID})
					return err
				}
				_, err := x.s.BatchRemove(ctx, "owner", "batch", f.BatchRemove{Items: items})
				return err
			}
			err = run(itemRevisions(fresh, before))
			if !errors.Is(err, f.ErrConflict) || f.ErrorReason(err) != f.ReasonRevisionConflict {
				t.Errorf("batch %s should return revision_conflict: %v", operation, err)
			}
			result, err := x.s.List(ctx, "owner", f.Filter{Limit: 10})
			if err != nil || len(result.Items) != 2 {
				t.Fatalf("failed batch changed the item count: %+v, %v", result, err)
			}
			for _, got := range result.Items {
				if got.ID == fresh.ID && (got.FolderID != fresh.FolderID || got.Revision != fresh.Revision) ||
					got.ID == after.ID && (got.FolderID != after.FolderID || got.Revision != after.Revision) {
					t.Fatalf("failed batch changed the stored item: %+v", got)
				}
			}
			for range 2 {
				if err := run(itemRevisions(fresh, after)); err != nil {
					t.Fatalf("current batch or its replay failed: %v", err)
				}
			}
			var audits int
			err = x.db.QueryRow(`SELECT count(*) FROM favorites.events WHERE owner_key=$1 AND kind=$2`, "owner", "item.batch_"+operation).Scan(&audits)
			if err != nil || audits != 1 {
				t.Fatalf("expected one audit for the successful batch, got %d: %v", audits, err)
			}
			result, err = x.s.List(ctx, "owner", f.Filter{Limit: 10})
			if err != nil {
				t.Fatal(err)
			}
			if operation == "remove" {
				if len(result.Items) != 0 {
					t.Fatalf("successful remove left items: %+v", result)
				}
				return
			}
			if len(result.Items) != 2 {
				t.Fatal(result.Items)
			}
			for _, got := range result.Items {
				if got.FolderID != destination.ID || got.Revision != 2 {
					t.Fatalf("unexpected item after current move and replay: %+v", got)
				}
			}
		})
	}
}

func TestConcurrentBatchMovesAcceptOnlyOneSharedRevision(t *testing.T) {
	x := setup(t)
	ctx := context.Background()
	destination, err := x.s.CreateFolder(ctx, "owner", "folder", "Destination")
	if err != nil {
		t.Fatal(err)
	}
	item, err := x.s.Add(ctx, "owner", "favorite", f.Add{Kind: "course", TargetID: "cs101"})
	if err != nil {
		t.Fatal(err)
	}
	in := f.BatchMove{Items: itemRevisions(item), FolderID: destination.ID}
	start := make(chan struct{})
	results := make(chan error, 2)
	for _, key := range []string{"first", "second"} {
		go func() {
			<-start
			_, err := x.s.BatchMove(ctx, "owner", key, in)
			results <- err
		}()
	}
	close(start)
	var successes, conflicts int
	for range 2 {
		err := <-results
		switch {
		case err == nil:
			successes++
		case errors.Is(err, f.ErrConflict) && f.ErrorReason(err) == f.ReasonRevisionConflict:
			conflicts++
		default:
			t.Fatal(err)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("successes=%d conflicts=%d", successes, conflicts)
	}
	result, err := x.s.List(ctx, "owner", f.Filter{Limit: 10})
	if err != nil || len(result.Items) != 1 || result.Items[0].FolderID != destination.ID || result.Items[0].Revision != item.Revision+1 {
		t.Fatal(result, err)
	}
}
