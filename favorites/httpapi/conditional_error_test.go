package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	f "github.com/StuHelper/stuhelper-services/favorites"
)

type failingFavoritesRepo struct {
	err error
}

func (r failingFavoritesRepo) OwnerRevision(context.Context, string) (string, error) {
	return "owner-rev-1", nil
}

func (r failingFavoritesRepo) Transaction(context.Context, string, func(f.Transaction) error) error {
	return r.err
}

func TestConditionalGetPreservesErrorStatusWithoutDirtyETag(t *testing.T) {
	h := Handler{
		Service: &f.Service{Repo: failingFavoritesRepo{err: f.ErrUnavailable}},
		Authenticate: func(*http.Request) (string, error) {
			return "alice", nil
		},
	}

	for _, path := range []string{"/api/v1/favorites/folders", "/api/v1/favorites/items"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s: got status %d, want 503 (body=%s)", path, rec.Code, rec.Body.String())
		}
		if rec.Header().Get("ETag") != "" {
			t.Fatalf("%s: unexpected dirty ETag %q on error response", path, rec.Header().Get("ETag"))
		}
		if rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: expected Cache-Control: no-store, got %q", path, rec.Header().Get("Cache-Control"))
		}
	}
}
