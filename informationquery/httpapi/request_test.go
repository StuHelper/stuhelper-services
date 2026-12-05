package httpapi_test

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/StuHelper/stuhelper-platform/account"
	iq "github.com/StuHelper/stuhelper-services/informationquery"
	"github.com/StuHelper/stuhelper-services/informationquery/httpapi"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type observedRepo struct {
	auditRepo
	entries []iq.Audit
}

func (s *observedRepo) Append(_ context.Context, a iq.Audit) error {
	s.entries = append(s.entries, a)
	return nil
}

type observedBody struct {
	strings.Reader
	read bool
}

func (b *observedBody) Read(p []byte) (int, error) { b.read = true; return b.Reader.Read(p) }
func TestRequestBoundariesAndRejectionAudit(t *testing.T) {
	const query = "/api/v1/information-query/query"
	const audit = "/api/v1/information-query/audit/query"
	for _, tc := range []struct {
		method, path, media, channel string
		anon                         bool
		status                       int
		action                       string
		read                         bool
	}{
		{"POST", query, "application/json", "admin", true, 401, "", false},
		{"POST", audit, "application/json", "admin", true, 401, "", false},
		{"GET", query, "", "admin", false, 405, "", false},
		{"POST", "/unknown", "", "admin", false, 404, "", false},
		{"POST", query, "text/plain", "admin", false, 415, "query.rejected", false},
		{"POST", audit, "", "admin", false, 415, "audit.rejected", false},
		{"POST", query, "application/json; charset=utf-8", "admin", false, 400, "query.rejected", true},
		{"POST", audit, "application/json", "admin", false, 400, "audit.rejected", true},
		{"POST", audit, "application/json", "bot_private", false, 403, "audit.rejected", false},
	} {
		t.Run(tc.method+tc.path+tc.media+tc.channel, func(t *testing.T) {
			repo := &observedRepo{}
			h := httpapi.Handler{Service: &iq.Service{Repo: repo}, Identity: func(*http.Request) (account.Principal, iq.Delivery, string) {
				p := account.Principal{Issuer: "test", Subject: "operator"}
				if tc.anon {
					p = account.Principal{}
				}
				return p, iq.Delivery{Channel: tc.channel}, "request"
			}}
			body := &observedBody{Reader: *strings.NewReader("{")}
			r := httptest.NewRequest(tc.method, tc.path, body)
			r.Header.Set("Content-Type", tc.media)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			var msg struct{ Code string }
			if w.Code != tc.status || json.Unmarshal(w.Body.Bytes(), &msg) != nil || msg.Code == "" || body.read != tc.read || (w.Code == 405 && w.Header().Get("Allow") != "POST") {
				t.Fatalf("status=%d body=%s read=%v", w.Code, w.Body, body.read)
			}
			if tc.action == "" {
				if len(repo.entries) != 0 {
					t.Fatal(repo.entries)
				}
			} else if len(repo.entries) != 1 || repo.entries[0].Action != tc.action || (tc.status == 403 && repo.entries[0].Reason != "channel_forbidden") || repo.entries[0].Actor == "" || len(repo.entries[0].Targets) != 0 {
				t.Fatal(repo.entries)
			}
		})
	}
}

type inputResolver struct{ err error }

func (p inputResolver) Resolve(context.Context, account.Principal, iq.Lead) ([]iq.Candidate, string, error) {
	return nil, "", p.err
}

func TestPreviewAcceptsFullUnicodeBatchWithinBodyLimit(t *testing.T) {
	const path = "/api/v1/information-query/preview"
	svc := &iq.Service{Auth: allowAll{}, Repo: &auditRepo{}, Resolvers: map[string]iq.Resolver{"name": inputResolver{}}}
	h := httpapi.Handler{Service: svc, Identity: func(*http.Request) (account.Principal, iq.Delivery, string) {
		return account.Principal{Issuer: "test", Subject: "operator"}, iq.Delivery{Channel: "admin"}, "req-batch-limit"
	}}
	var values [20]string
	for i := range values {
		// A valid supplementary code point can occupy 12 JSON bytes when escaped.
		values[i] = fmt.Sprintf("\"%02d%s\"", i, strings.Repeat("\\ud840\\udc00", 254))
	}
	body := "{\"kind\":\"name\",\"values\":[" + strings.Join(values[:], ",") + "],\"scope\":{\"school\":\"*\",\"group\":\"*\",\"module\":\"*\"},\"domains\":[\"profiles\"]}"
	for _, tc := range []struct {
		padding int
		status  int
	}{{0, http.StatusOK}, {100 << 10, http.StatusBadRequest}} {
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body+strings.Repeat(" ", tc.padding)))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("padding=%d: status %d, want %d", tc.padding, w.Code, tc.status)
		}
		if tc.status == http.StatusOK {
			var out iq.BatchPreviewResult
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Entries) != len(values) || out.Entries[19].Value != "19"+strings.Repeat("𠀀", 254) {
				t.Fatal("preview did not round-trip the input at the Unicode limit", err)
			}
		}
	}
}

func TestResolverInputRejectionIsAuditedAndReturnsBadRequest(t *testing.T) {
	const base = "/api/v1/information-query/"
	repo := &observedRepo{}
	svc := &iq.Service{Auth: allowAll{}, Repo: repo, Resolvers: map[string]iq.Resolver{"qq": inputResolver{err: iq.ErrInvalid}}}
	h := httpapi.Handler{Service: svc, Identity: func(*http.Request) (account.Principal, iq.Delivery, string) {
		return account.Principal{Issuer: "test", Subject: "operator"}, iq.Delivery{Channel: "admin"}, "req-input"
	}}
	for _, tc := range []struct {
		path string
		body string
	}{
		{"query", "{\"kind\":\"qq\",\"value\":\"synthetic-input\",\"scope\":{\"school\":\"*\",\"group\":\"*\",\"module\":\"*\"},\"domains\":[\"profiles\"],\"limit\":20}"},
		{"preview", "{\"kind\":\"qq\",\"values\":[\"synthetic-input\"],\"scope\":{\"school\":\"*\",\"group\":\"*\",\"module\":\"*\"},\"domains\":[\"profiles\"]}"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, base+tc.path, strings.NewReader(tc.body))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "\"reason\":\"invalid_lead\"") || strings.Contains(w.Body.String(), "synthetic-input") {
				t.Fatalf("input classified incorrectly: status %d, body %s", w.Code, w.Body)
			}
			audit, err := json.Marshal(repo.entries[len(repo.entries)-1])
			if err != nil || !strings.Contains(string(audit), "\"reason\":\"invalid_lead\"") || strings.Contains(string(audit), "synthetic-input") {
				t.Fatalf("input rejection not recorded cleanly: %s, %v", audit, err)
			}
		})
	}
}

func TestQueryAndAuditRejectRemovedReasonFieldsWithoutStoringThem(t *testing.T) {
	repo := &observedRepo{}
	svc := &iq.Service{Auth: allowAll{}, Repo: repo}
	h := httpapi.Handler{Service: svc, Identity: func(*http.Request) (account.Principal, iq.Delivery, string) {
		return account.Principal{Issuer: "test", Subject: "operator"}, iq.Delivery{Channel: "admin"}, "req-purpose"
	}}
	accountKey := (account.Principal{Issuer: "test", Subject: "candidate"}).Key()
	for _, tc := range []struct {
		path string
		body string
	}{
		{"query", `{"kind":"account","value":"` + accountKey + `","domains":["profiles"],"limit":10,"purpose":"synthetic-input"}`},
		{"audit/query", `{"limit":10,"ticket_reference":"synthetic-input"}`},
		{"audit/query", `{"limit":10,"reason":"synthetic-input"}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/api/v1/information-query/"+tc.path, strings.NewReader(tc.body))
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			audit, err := json.Marshal(repo.entries[len(repo.entries)-1])
			if w.Code != http.StatusBadRequest || err != nil || strings.Contains(string(audit), "synthetic-input") {
				t.Fatalf("free-form audit purpose was not rejected cleanly: status %d, audit %s, %v", w.Code, audit, err)
			}
		})
	}
}
