package notifications_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	n "github.com/StuHelper/stuhelper-services/notifications"
	"github.com/StuHelper/stuhelper-services/notifications/httpapi"
	"github.com/StuHelper/stuhelper-services/notifications/postgres"
)

func TestNotificationSettingsLiveRevisionAndAudit(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	if err := f.s.InitializeSettings(ctx); err != nil {
		t.Fatal(err)
	}
	initial, err := f.s.Settings(ctx)
	if err != nil || initial.Revision != 1 || initial.ReadRetentionSeconds != 86400 || initial.AggregationSeconds != 3600 {
		t.Fatalf("preserve deployed bootstrap values: %+v %v", initial, err)
	}
	deliver(t, f, delivery("first", "interaction"))
	f.now = f.now.Add(10 * time.Second)
	next := n.Settings{Revision: 1, ReadRetentionSeconds: 25, UnreadRetentionSeconds: 8, AggregationSeconds: 2}
	changed, err := f.s.UpdateSettings(ctx, "synthetic-admin", "settings-update-1", next)
	if err != nil || changed.Revision != 2 {
		t.Fatalf("update: %+v %v", changed, err)
	}
	if summary, err := f.s.UnreadSummary(ctx, "alice"); err != nil || summary.Count != 0 {
		t.Fatalf("live unread expiry: %+v %v", summary, err)
	}
	if deleted, err := f.s.Cleanup(ctx); err != nil || deleted != 1 {
		t.Fatalf("live cleanup: %v %v", deleted, err)
	}
	firstNew := deliver(t, f, delivery("second", "interaction"))
	f.now = f.now.Add(3 * time.Second)
	secondNew := deliver(t, f, delivery("third", "interaction"))
	if firstNew.Recipients[0].ID == secondNew.Recipients[0].ID {
		t.Fatal("new aggregation window did not take effect")
	}
	if saved, err := f.s.UpdateSettings(ctx, "synthetic-admin", "settings-update-1", next); err != nil || saved != changed {
		t.Fatalf("idempotent retry: %+v %v", saved, err)
	}
	next.AggregationSeconds++
	if _, err := f.s.UpdateSettings(ctx, "synthetic-admin", "settings-update-1", next); !errors.Is(err, n.ErrConflict) {
		t.Fatalf("changed replay was accepted: %v", err)
	}
	if _, err := f.s.UpdateSettings(ctx, "synthetic-admin", "settings-update-2", next); !errors.Is(err, n.ErrSettingsRevision) {
		t.Fatalf("stale revision was accepted: %v", err)
	}
	var actor string
	var previous int
	var savedAt time.Time
	err = f.db.QueryRow("SELECT actor, (previous->>'unread_retention_seconds')::int, occurred_at FROM notifications.settings_revisions WHERE revision=2").Scan(&actor, &previous, &savedAt)
	if err != nil || actor != "synthetic-admin" || previous != 86400 || savedAt.IsZero() {
		t.Fatalf("audit metadata: %q %d %v %v", actor, previous, savedAt, err)
	}
	if got := count(t, f, "settings_revisions"); got != 2 {
		t.Fatalf("bootstrap plus unique change: %d", got)
	}
}

func TestNotificationSettingsConcurrentAndHTTPAuthorization(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	if err := f.s.InitializeSettings(ctx); err != nil {
		t.Fatal(err)
	}
	allowed := false
	handler := httpapi.Handler{
		Service:      f.s,
		Authenticate: func(*http.Request) (string, error) { return "synthetic-admin", nil },
		AuthorizeSettings: func(*http.Request) error {
			if !allowed {
				return n.ErrForbidden
			}
			return nil
		},
	}
	var tag string
	request := func(method, payload string, expected int) {
		t.Helper()
		r := httptest.NewRequest(method, "/api/v1/notifications/admin/settings", strings.NewReader(payload))
		r.Header.Set("Idempotency-Key", "settings-http-01")
		if method == http.MethodGet && tag != "" {
			r.Header.Set("If-None-Match", tag)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != expected {
			t.Fatalf("status = %d, want %d: %s", w.Code, expected, w.Body)
		}
		if method == http.MethodGet && expected < 400 {
			next := w.Header().Get("ETag")
			if next == "" || w.Header().Get("Cache-Control") != "private, no-cache" ||
				(expected == 304 && (next != tag || w.Body.Len() != 0)) || (expected == 200 && next == tag) {
				t.Fatal(w.Code, w.Header(), w.Body)
			}
			tag = next
		} else if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("ETag") != "" ||
			(expected >= 400 && (w.Header().Get("Content-Type") != "application/problem+json" || w.Header().Get("X-Request-ID") == "")) {
			t.Fatal(w.Code, w.Header(), w.Body)
		}
	}
	request(http.MethodGet, "", 403)
	request(http.MethodPut, `{"revision":1,"read_retention_seconds":10,"unread_retention_seconds":20,"aggregation_seconds":5}`, 403)
	allowed = true
	request(http.MethodGet, "", 200)
	request(http.MethodGet, "", 304)
	request(http.MethodPut, `{"revision":1,"read_retention_seconds":10,"unread_retention_seconds":20,"aggregation_seconds":5,"reason":"must reject"}`, 400)
	request(http.MethodPut, `{"revision":1,"read_retention_seconds":10,"unread_retention_seconds":20,"aggregation_seconds":25}`, 400)
	var wg sync.WaitGroup
	outcomes := make(chan error, 2)
	for i := range 2 {
		wg.Go(func() {
			_, err := f.s.UpdateSettings(ctx, "synthetic-admin", fmt.Sprintf("settings-race-%04d", i), n.Settings{
				Revision: 1, ReadRetentionSeconds: 100, UnreadRetentionSeconds: 200, AggregationSeconds: 10,
			})
			outcomes <- err
		})
	}
	wg.Wait()
	close(outcomes)
	results := map[error]int{}
	for err := range outcomes {
		results[err]++
	}
	if results[nil] != 1 || results[n.ErrSettingsRevision] != 1 {
		t.Fatalf("expected one save and one conflict: %v", results)
	}
	request(http.MethodGet, "", 200)
	allowed = false
	request(http.MethodGet, "", 403)
}

func TestNotificationSettingsAuditPinsRevisionAndFilters(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	if err := f.s.InitializeSettings(ctx); err != nil {
		t.Fatal(err)
	}
	setting := n.Settings{Revision: 1, ReadRetentionSeconds: 10, UnreadRetentionSeconds: 20, AggregationSeconds: 5}
	save := func(actor, key string) n.Settings {
		t.Helper()
		next, err := f.s.UpdateSettings(ctx, actor, key, setting)
		if err != nil {
			t.Fatal(err)
		}
		setting = next
		return next
	}
	save("first-admin", "settings-audit-first")
	second := save("other-admin", "settings-audit-other")
	repo := &postgres.Repository{Pool: f.runtimePool}
	filter := n.SettingsAuditFilter{From: time.Now().Add(-time.Hour), Until: time.Now().Add(time.Hour), Limit: 1}
	initial, err := repo.ReadSettingsAudit(ctx, filter)
	if err != nil || len(initial.Records) != 1 || initial.Records[0].Revision != second.Revision {
		t.Fatalf("first page: %+v %v", initial, err)
	}
	save("first-admin", "settings-audit-after")
	filter.Snapshot = initial.Snapshot
	filter.Before = &n.SettingsAuditPosition{Time: initial.Records[0].Time, BeforeRevision: second.Revision}
	filter.Actor = "first-admin"
	following, err := repo.ReadSettingsAudit(ctx, filter)
	if err != nil || len(following.Records) != 1 || following.Records[0].Revision != 2 || following.Records[0].Actor != "first-admin" {
		t.Fatalf("snapshot and filter: %+v %v", following, err)
	}
}
