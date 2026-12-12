package notifications_test

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	n "github.com/StuHelper/stuhelper-services/notifications"
	"github.com/StuHelper/stuhelper-services/notifications/httpapi"
	"github.com/StuHelper/stuhelper-services/notifications/postgres"
)

func TestNotificationsConditionalETagAndLiveAuth(t *testing.T) {
	f := setup(t)
	deliver(t, f, delivery("etag-1", "interaction"))

	// Library callers may expose only Repository, without OwnerRevision.
	repo := struct{ n.Repository }{&postgres.Repository{Pool: f.runtimePool}}
	withoutRevision, err := n.New(repo, f.src, n.Config{
		ReadRetention: time.Hour, UnreadRetention: time.Hour, AggregationWindow: time.Minute, CleanupBatch: 2, ResolveTimeout: time.Second,
	}, func() time.Time { return f.now })
	if err != nil {
		t.Fatal(err)
	}
	for name, service := range map[string]*n.Service{"revision": f.s, "representation": withoutRevision} {
		t.Run(name, func(t *testing.T) {
			checkNotificationETags(t, service)
		})
	}
}

func checkNotificationETags(t *testing.T, service *n.Service) {
	t.Helper()
	denied := false
	h := httpapi.Handler{
		Service: service,
		Authenticate: func(r *http.Request) (string, error) {
			if denied {
				return "", n.ErrForbidden
			}
			return "alice", nil
		},
	}

	for _, target := range []string{"/api/v1/notifications", "/api/v1/notifications/unread-count", "/api/v1/notifications/preferences"} {
		w1 := httptest.NewRecorder()
		h.ServeHTTP(w1, httptest.NewRequest(http.MethodGet, target, nil))
		if w1.Code != http.StatusOK || w1.Header().Get("Cache-Control") != "private, no-cache" || w1.Header().Get("ETag") == "" {
			t.Fatalf("GET %s expected 200 private,no-cache + ETag, got %d cc=%q etag=%q", target, w1.Code, w1.Header().Get("Cache-Control"), w1.Header().Get("ETag"))
		}
		req2 := httptest.NewRequest(http.MethodGet, target, nil)
		req2.Header.Set("If-None-Match", w1.Header().Get("ETag"))
		w2 := httptest.NewRecorder()
		h.ServeHTTP(w2, req2)
		if w2.Code != http.StatusNotModified || w2.Body.Len() != 0 {
			t.Fatalf("conditional GET %s expected 304 empty body, got %d len=%d", target, w2.Code, w2.Body.Len())
		}
		denied = true
		req3 := httptest.NewRequest(http.MethodGet, target, nil)
		req3.Header.Set("If-None-Match", w1.Header().Get("ETag"))
		w3 := httptest.NewRecorder()
		h.ServeHTTP(w3, req3)
		denied = false
		if w3.Code != http.StatusForbidden || w3.Header().Get("Cache-Control") != "no-store" || w3.Header().Get("ETag") != "" {
			t.Fatalf("revoked conditional GET %s expected 403 no-store no-etag, got %d cc=%q etag=%q", target, w3.Code, w3.Header().Get("Cache-Control"), w3.Header().Get("ETag"))
		}
	}
}
