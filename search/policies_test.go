package search_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/StuHelper/stuhelper-platform/policy"
	s "github.com/StuHelper/stuhelper-services/search"
	"github.com/StuHelper/stuhelper-services/search/httpapi"
)

type stubSearchPolicyRepo struct {
	policy.Repository
	values map[policy.Target]json.RawMessage
	err    error
}

func (r *stubSearchPolicyRepo) Effective(_ context.Context, target policy.Target) (policy.Persisted, error) {
	if r.err != nil {
		return policy.Persisted{}, r.err
	}
	if v, ok := r.values[target]; ok {
		return policy.Persisted{Target: target, Revision: policy.Revision{Revision: 1, Value: v}}, nil
	}
	return policy.Persisted{}, policy.ErrNotFound
}

type policyCountingSource struct {
	*source
	activityCalls atomic.Int32
}

func (c *policyCountingSource) CurrentActivity(ctx context.Context, user, src, id string) (s.ActivitySnapshot, bool, error) {
	c.activityCalls.Add(1)
	return c.source.CurrentActivity(ctx, user, src, id)
}

func TestSearchPopularCachePolicyAndConditionalETag(t *testing.T) {
	reg := policy.NewPlatformRegistry()
	for _, d := range s.PolicyDescriptors() {
		if err := reg.Register(d); err != nil {
			t.Fatalf("register %s: %v", d.Key, err)
		}
	}
	policyRepo := &stubSearchPolicyRepo{values: map[policy.Target]json.RawMessage{}}
	store := policy.NewStore(reg, policyRepo, time.Minute)

	// Reject out-of-range popular cache TTL at write time.
	for _, bad := range []string{`29`, `3601`, `0`} {
		if _, err := store.Update(context.Background(), policy.Change{
			Target:         policy.Target{Key: s.PolicyPopularCacheTTLSeconds},
			Actor:          "admin",
			IdempotencyKey: "bad-ttl-" + bad,
			Reason:         "bounds check",
		}, json.RawMessage(bad)); !errors.Is(err, policy.ErrInvalid) {
			t.Fatalf("expected policy.ErrInvalid for %s, got %v", bad, err)
		}
	}

	_, repo, baseSrc, _ := setup(t)
	counted := &policyCountingSource{source: baseSrc}
	clock := now
	svc, err := s.New(repo, counted, s.Config{
		QueryTimeout:       5 * time.Second,
		HeatWindow:         7 * 24 * time.Hour,
		HeatWeights:        [4]float64{1, 1, 1, 1},
		MinimumHeatSamples: 1,
		Now:                func() time.Time { return clock },
		Policies:           store,
	})
	if err != nil {
		t.Fatal(err)
	}

	c1 := doc("catalog", "course", "course-pop-1")
	add(t, svc, baseSrc, c1)
	act := s.ActivitySnapshot{
		Source:   "catalog",
		ID:       s.ActivityID(c1.Target, "2026-11-09"),
		Target:   c1.Target,
		Day:      "2026-11-09",
		Revision: 1,
		Visible:  true,
		Metrics:  map[string]int64{"views": 10},
	}
	baseSrc.activities[act.Source+"/"+act.ID] = act
	if err := svc.ConsumeActivity(context.Background(), s.ActivityEvent{
		SpecVersion: "1.0",
		ID:          "act-cache-1",
		Source:      act.Source,
		Type:        s.ActivityEventType,
		Subject:     act.ID,
		Time:        clock,
		Data:        act,
	}); err != nil {
		t.Fatal(err)
	}

	// Set TTL to 60s; first call populates L3 ReadThroughCache, second call within 30s hits cache.
	policyRepo.values[policy.Target{Key: s.PolicyPopularCacheTTLSeconds}] = json.RawMessage(`60`)
	store.Invalidate(s.PolicyPopularCacheTTLSeconds)

	page1, err := svc.PopularWithParams(context.Background(), "alice", s.PopularParams{Kind: "course", Limit: 10})
	if err != nil || len(page1.Items) != 1 {
		t.Fatalf("first popular call: %+v err=%v", page1, err)
	}
	if calls := counted.activityCalls.Load(); calls != 1 {
		t.Fatalf("expected 1 CurrentActivity call, got %d", calls)
	}
	clock = clock.Add(30 * time.Second)
	page2, err := svc.PopularWithParams(context.Background(), "alice", s.PopularParams{Kind: "course", Limit: 10})
	if err != nil || len(page2.Items) != 1 {
		t.Fatalf("second popular call: %+v err=%v", page2, err)
	}
	if calls := counted.activityCalls.Load(); calls != 1 {
		t.Fatalf("expected L3 cache hit (still 1 call), got %d", calls)
	}

	// After TTL elapses (total +61s), cache expires and refreshes.
	clock = clock.Add(31 * time.Second)
	if _, err := svc.PopularWithParams(context.Background(), "alice", s.PopularParams{Kind: "course", Limit: 10}); err != nil {
		t.Fatalf("post-TTL popular call: %v", err)
	}
	if calls := counted.activityCalls.Load(); calls != 2 {
		t.Fatalf("expected cache refresh after TTL (2 calls), got %d", calls)
	}

	// Conditional HTTP ETag / 304 and live auth check before If-None-Match.
	denied := false
	h := httpapi.Handler{
		Service: svc,
		Authenticate: func(r *http.Request) (string, error) {
			if denied {
				return "", s.ErrForbidden
			}
			return "alice", nil
		},
	}
	for _, target := range []string{"/api/v1/search?q=course", "/api/v1/search/popular?kind=course"} {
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
		// Visibility can change while the user and the index revision are unchanged.
		baseSrc.denied["alice/"+c1.Target.ID] = true
		hidden := httptest.NewRecorder()
		h.ServeHTTP(hidden, req2)
		delete(baseSrc.denied, "alice/"+c1.Target.ID)
		var page s.Page
		if err := json.Unmarshal(hidden.Body.Bytes(), &page); err != nil || hidden.Code != http.StatusOK || len(page.Items) != 0 ||
			hidden.Header().Get("ETag") == "" || hidden.Header().Get("ETag") == w1.Header().Get("ETag") {
			t.Fatal(target, err, hidden.Code, hidden.Header(), hidden.Body)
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

	// /api/v1/search/my-votes remains strictly no-store without ETag.
	wVotes := httptest.NewRecorder()
	h.ServeHTTP(wVotes, httptest.NewRequest(http.MethodGet, "/api/v1/search/my-votes", nil))
	if wVotes.Code != http.StatusOK || wVotes.Header().Get("Cache-Control") != "no-store" || wVotes.Header().Get("ETag") != "" {
		t.Fatalf("my-votes expected 200 no-store no-etag, got %d cc=%q etag=%q", wVotes.Code, wVotes.Header().Get("Cache-Control"), wVotes.Header().Get("ETag"))
	}

	// Policy store outage fails closed.
	policyRepo.err = errors.New("policy db down")
	store.Invalidate(s.PolicyPopularCacheTTLSeconds)
	if _, err := svc.PopularWithParams(context.Background(), "alice", s.PopularParams{Kind: "course", Limit: 10}); !errors.Is(err, s.ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable on policy store outage, got %v", err)
	}
}

type failingSearchRepo struct {
	s.Repository
	err error
}

func (r failingSearchRepo) IndexRevision(context.Context) (string, bool, error) {
	return "idx-rev-1", true, nil
}

func (r failingSearchRepo) Candidates(context.Context, s.Filter) ([]s.Candidate, error) {
	return nil, r.err
}

func TestSearchConditionalGetPreservesErrorsWithoutDirtyETag(t *testing.T) {
	_, repo, baseSrc, _ := setup(t)
	for _, tc := range []struct {
		name       string
		err        error
		query      string
		wantStatus int
	}{
		{name: "index_building", err: s.ErrIndexBuilding, query: "/api/v1/search?q=course", wantStatus: http.StatusServiceUnavailable},
		{name: "forbidden", err: s.ErrForbidden, query: "/api/v1/search?q=course", wantStatus: http.StatusForbidden},
		{name: "invalid_input", err: s.ErrInput, query: "/api/v1/search?q=course", wantStatus: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, err := s.New(failingSearchRepo{Repository: repo, err: tc.err}, baseSrc, s.Config{
				QueryTimeout:       5 * time.Second,
				HeatWindow:         7 * 24 * time.Hour,
				HeatWeights:        [4]float64{1, 1, 1, 1},
				MinimumHeatSamples: 1,
				Now:                func() time.Time { return now },
			})
			if err != nil {
				t.Fatal(err)
			}
			h := httpapi.Handler{
				Service: svc,
				Authenticate: func(*http.Request) (string, error) {
					return "alice", nil
				},
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.query, nil))
			if rec.Code != tc.wantStatus {
				t.Fatalf("got status %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if rec.Header().Get("ETag") != "" {
				t.Fatalf("unexpected dirty ETag %q on error response", rec.Header().Get("ETag"))
			}
			if rec.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("expected Cache-Control: no-store, got %q", rec.Header().Get("Cache-Control"))
			}
		})
	}
}

func TestPopularEncodedInvalidatesOnTeacherIDsAndFormerNamesUpdate(t *testing.T) {
	_, repo, baseSrc, _ := setup(t)
	svc, err := s.New(repo, baseSrc, s.Config{
		QueryTimeout:       5 * time.Second,
		HeatWindow:         7 * 24 * time.Hour,
		HeatWeights:        [4]float64{1, 1, 1, 1},
		MinimumHeatSamples: 1,
		Now:                func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	c1 := doc("catalog", "course", "c-meta")
	c1.Title = "Compilers"
	c1.Code = "CS401"
	c1.FormerCodes = []string{"CS301"}
	c1.FormerNames = []string{"Compiler Principles"}
	c1.TeacherIDs = []string{"t-1"}
	add(t, svc, baseSrc, c1)
	act := s.ActivitySnapshot{
		Source:   "catalog",
		ID:       s.ActivityID(c1.Target, "2026-11-09"),
		Target:   c1.Target,
		Day:      "2026-11-09",
		Revision: 1,
		Visible:  true,
		Metrics:  map[string]int64{"views": 20},
	}
	baseSrc.activities[act.Source+"/"+act.ID] = act
	if err := svc.ConsumeActivity(context.Background(), s.ActivityEvent{
		SpecVersion: "1.0",
		ID:          "act-meta-1",
		Source:      act.Source,
		Type:        s.ActivityEventType,
		Subject:     act.ID,
		Time:        now,
		Data:        act,
	}); err != nil {
		t.Fatal(err)
	}
	params := s.PopularParams{Kind: "course", Limit: 10}
	p1, err := svc.PopularEncoded(context.Background(), "alice", params)
	if err != nil {
		t.Fatal(err)
	}

	// Mutate ONLY TeacherIDs, FormerCodes, and FormerNames while keeping Title/Code/ID identical.
	c1.TeacherIDs = []string{"t-1", "t-2"}
	c1.FormerCodes = []string{"CS301", "CS201"}
	c1.FormerNames = []string{"Compiler Principles", "Translators"}
	baseSrc.docs[c1.Target] = c1

	p2, err := svc.PopularEncoded(context.Background(), "alice", params)
	if err != nil {
		t.Fatal(err)
	}
	if p1.ETagRevision == p2.ETagRevision {
		t.Fatalf("expected new ETagRevision after TeacherIDs/FormerCodes/FormerNames update, still got %q", p2.ETagRevision)
	}
	var page s.Page
	if err := json.Unmarshal(p2.RawJSON, &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || len(page.Items[0].TeacherIDs) != 2 || len(page.Items[0].FormerNames) != 2 || len(page.Items[0].FormerCodes) != 2 {
		t.Fatalf("expected updated TeacherIDs/FormerNames/FormerCodes in PopularEncoded JSON, got %+v", page.Items)
	}
}
