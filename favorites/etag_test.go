package favorites_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/StuHelper/stuhelper-platform/transport"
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

	if _, err := x.s.CreateFolder(t.Context(), "alice", "new-folder", "Study"); err != nil {
		t.Fatal(err)
	}
	page, err := x.s.ListFolders(t.Context(), "alice", "", 1)
	if err != nil || page.Next == "" {
		t.Fatalf("missing folder cursor: %v %v", page, err)
	}
	for _, target := range []string{"/api/v1/favorites/folders", "/api/v1/favorites/items", "/api/v1/favorites/folders?after=" + page.Next} {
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

	// Brand-new owner visiting /items before /folders must still receive a digest-backed ETag and 304.
	hNew := httpapi.Handler{
		Service:      x.s,
		Authenticate: func(*http.Request) (string, error) { return "bob", nil },
	}
	wNew1 := httptest.NewRecorder()
	hNew.ServeHTTP(wNew1, httptest.NewRequest(http.MethodGet, "/api/v1/favorites/items", nil))
	if wNew1.Code != http.StatusOK || wNew1.Header().Get("Cache-Control") != "private, no-cache" || wNew1.Header().Get("ETag") == "" {
		t.Fatalf("first GET /items expected 200 private,no-cache + ETag, got %d cc=%q etag=%q", wNew1.Code, wNew1.Header().Get("Cache-Control"), wNew1.Header().Get("ETag"))
	}
	reqNew2 := httptest.NewRequest(http.MethodGet, "/api/v1/favorites/items", nil)
	reqNew2.Header.Set("If-None-Match", wNew1.Header().Get("ETag"))
	wNew2 := httptest.NewRecorder()
	hNew.ServeHTTP(wNew2, reqNew2)
	if wNew2.Code != http.StatusNotModified || wNew2.Body.Len() != 0 {
		t.Fatalf("second GET /items expected 304 empty body, got %d len=%d", wNew2.Code, wNew2.Body.Len())
	}
}

func TestFavoritesFilteredConditionalReadAndClosure(t *testing.T) {
	x := setup(t)
	h := httpapi.Handler{
		Service:      x.s,
		Authenticate: func(*http.Request) (string, error) { return "alice", nil },
	}
	read := func(tag string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/api/v1/favorites/items?kind=course&target_ids=course-1,course-2", nil)
		r.Header.Set("If-None-Match", tag)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	first := read("")
	tag := first.Header().Get("ETag")
	if first.Code != 200 || tag == "" || first.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatal(first.Code, first.Header(), first.Body)
	}
	if hit := read(tag); hit.Code != 304 || hit.Body.Len() != 0 || hit.Header().Get("ETag") != tag {
		t.Fatal(hit.Code, hit.Header(), hit.Body)
	}
	if _, err := x.s.Add(t.Context(), "alice", "first-course", f.Add{Kind: "course", TargetID: "course-1"}); err != nil {
		t.Fatal(err)
	}
	changed := read(tag)
	if changed.Code != 200 || changed.Header().Get("ETag") == "" || changed.Header().Get("ETag") == tag || changed.Body.String() == first.Body.String() {
		t.Fatal(changed.Code, changed.Header(), changed.Body)
	}
	if err := x.s.CloseOwner(t.Context(), "alice", "11111111-1111-4111-8111-111111111111"); err != nil {
		t.Fatal(err)
	}
	denied := read(changed.Header().Get("ETag"))
	var problem struct {
		transport.ProblemDetails
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(denied.Body.Bytes(), &problem); err != nil || denied.Code != 403 || problem.Status != 403 ||
		problem.Code != "forbidden" || problem.Reason != "owner_closed" || problem.RequestID == "" ||
		denied.Header().Get("Content-Type") != "application/problem+json" || denied.Header().Get("ETag") != "" || denied.Header().Get("Cache-Control") != "no-store" {
		t.Fatal(err, denied.Code, denied.Header(), denied.Body)
	}
}
