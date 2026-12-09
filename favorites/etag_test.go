package favorites_test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	f "github.com/StuHelper/stuhelper-services/favorites"
	"github.com/StuHelper/stuhelper-services/favorites/httpapi"
)

func TestFavoritesConditionalETagAndLiveAuth(t *testing.T) {
	x := setup(t)
	denied := false
	h := httpapi.Handler{
		Service: x.s,
		Authenticate: func(r *http.Request) (string, error) {
			if denied {
				return "", f.ErrForbidden
			}
			return "alice", nil
		},
	}

	for _, target := range []string{"/api/v1/favorites/folders", "/api/v1/favorites/items"} {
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

	wExport := httptest.NewRecorder()
	h.ServeHTTP(wExport, httptest.NewRequest(http.MethodGet, "/api/v1/favorites/export", nil))
	if wExport.Code != http.StatusOK || wExport.Header().Get("Cache-Control") != "no-store" || wExport.Header().Get("ETag") != "" {
		t.Fatalf("export expected 200 no-store no-etag, got %d cc=%q etag=%q", wExport.Code, wExport.Header().Get("Cache-Control"), wExport.Header().Get("ETag"))
	}
}
