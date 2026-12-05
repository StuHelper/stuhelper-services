package notifications_test

import (
	"context"
	"errors"
	"reflect"
	"testing"

	n "github.com/StuHelper/stuhelper-services/notifications"
	"github.com/StuHelper/stuhelper-services/notifications/postgres"
)

func TestReportReceiptUsesRecipientRoleAndOpaqueTarget(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	event := n.Event{
		Source: "moderation", ID: "moderation-result", EventType: "moderation.result.v1", Subject: "task/23", Revision: 1,
		Recipients: []string{"alice", "bob"}, Type: "business", Target: n.Target{Kind: "resource_request", ID: "request-47"},
		TitleKey: "notifications.report.approved", TitleParams: map[string]string{"report_id": "request-47"},
		Presentations: map[string]n.Presentation{"bob": {
			Target: n.Target{Kind: "report", ID: "task-23"}, TitleKey: "notifications.report.content_reviewed",
			TitleParams: map[string]string{"report_id": "task-23"},
		}},
	}
	if _, err := f.db.Exec(`ALTER TABLE notifications.items ADD CHECK (owner<>'bob')`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Consume(ctx, event); !errors.Is(err, n.ErrUnavailable) || count(t, f, "items") != 0 || count(t, f, "inbox") != 0 {
		t.Fatalf("failure for one recipient must roll back the event: %v", err)
	}
	if _, err := f.db.Exec(`ALTER TABLE notifications.items DROP CONSTRAINT items_owner_check`); err != nil {
		t.Fatal(err)
	}
	first := deliver(t, f, event)
	replay := deliver(t, f, event)
	if !reflect.DeepEqual(first, replay) || count(t, f, "items") != 2 || count(t, f, "inbox") != 1 {
		t.Fatalf("role-specific result must retain producer identity: first=%+v replay=%+v", first, replay)
	}
	for owner, want := range map[string]n.Presentation{"alice": event.PresentationFor("alice"), "bob": event.PresentationFor("bob")} {
		page, err := f.s.ListFiltered(ctx, owner, n.ListQuery{Limit: 2, Box: n.BoxReview})
		if err != nil || len(page.Items) != 1 || page.Items[0].TitleKey != want.TitleKey || page.Items[0].Target != want.Target || !reflect.DeepEqual(page.Items[0].TitleParams, want.TitleParams) {
			t.Fatalf("receipt for %s: %+v (%v)", owner, page, err)
		}
	}
	event.Presentations["charlie"] = event.Presentations["bob"]
	if _, err := f.s.Consume(ctx, event); !errors.Is(err, n.ErrInput) || count(t, f, "inbox") != 1 {
		t.Fatalf("presentation for unknown recipient accepted: %v", err)
	}
	if _, err := f.db.Exec(`UPDATE notifications.items SET target_kind='resource_removal_request' WHERE owner='alice'`); err != nil {
		t.Fatal(err)
	}
	if err := postgres.Migrate(ctx, f.db); err != nil {
		t.Fatal(err)
	}
	page, err := f.s.ListFiltered(ctx, "alice", n.ListQuery{Limit: 1})
	if err != nil || len(page.Items) != 1 || page.Items[0].Target != event.Target {
		t.Fatalf("resource receipt changed during migration: %+v (%v)", page, err)
	}
}
