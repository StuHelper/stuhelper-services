package informationquery_test

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/admin"
	iq "github.com/StuHelper/stuhelper-services/informationquery"
	"slices"
	"strings"
	"testing"
	"time"
)

var actor = account.Principal{Issuer: "test", Subject: "operator"}
var scope = admin.Scope{School: "school-a", Group: "group-a", Module: "profiles"}

type auth struct {
	caps     map[string]bool
	scope    admin.Scope
	platform bool
}

func (a *auth) Evaluate(_ context.Context, p account.Principal, c string, s admin.Scope) error {
	if !p.Valid() {
		return iq.ErrUnauthenticated
	}
	if a.platform || a.caps[c] && a.scope.Contains(s) {
		return nil
	}
	return iq.ErrForbidden
}

type repo struct {
	records []iq.Audit
	fail    bool
}

func (r *repo) Append(_ context.Context, a iq.Audit) error {
	if r.fail {
		return errors.New("offline")
	}
	r.records = append(r.records, a)
	return nil
}
func (r *repo) Read(context.Context, iq.AuditFilter) (iq.AuditPage, error) {
	return iq.AuditPage{Items: r.records}, nil
}

type provider struct {
	items []iq.Record
	calls int
}

func (p *provider) Query(_ context.Context, _ account.Principal, _ iq.Query) ([]iq.Record, error) {
	p.calls++
	return p.items, nil
}
func fixture() (*iq.Service, *repo, *auth, *provider, iq.Query) {
	r := &repo{}
	a := &auth{caps: map[string]bool{"information-query.profiles.read": true}, scope: scope}
	p := &provider{items: []iq.Record{{ID: "profiles:1", Subject: (account.Principal{Issuer: "test", Subject: "user"}).Key(), Scope: scope, Source: "qq-binding", Current: true, ChangedAt: time.Now(), Fields: []iq.Field{{Name: "name", Category: "identity", Value: "同名"}, {Name: "qq", Category: "identity", Value: "123456789"}, {Name: "document", Category: "document", Value: "private-document"}, {Name: "material", Category: "material", Value: "private-material"}, {Name: "refund_payee", Category: "refund_payee", Value: "private-refund"}}}}}
	s := &iq.Service{Auth: a, Repo: r, Providers: map[string]iq.Provider{"profiles": p}}
	q := iq.Query{Kind: "account", Value: (account.Principal{Issuer: "test", Subject: "user"}).Key(), Scope: scope, Domains: []string{"profiles"}, Fields: []string{}, Purpose: "investigation", Limit: 20}
	return s, r, a, p, q
}
func run(s *iq.Service, q iq.Query) (iq.Result, error) {
	return s.Query(context.Background(), actor, "request-1", iq.Delivery{Channel: "admin"}, q)
}
func TestPlatformSensitiveFields(t *testing.T) {
	s, r, a, _, q := fixture()
	a.platform = true
	q.Fields = []string{"identity", "document", "material", "refund_payee"}
	out, e := run(s, q)
	if e != nil || recordCount(out) != 1 || len(out.Groups[0].Items[0].Fields) != 5 || len(r.records) != 1 {
		t.Fatalf("%+v %v", out, e)
	}

}
func TestScopeAndDomainIsolation(t *testing.T) {
	s, r, _, p, q := fixture()
	q.Scope.School = "school-b"
	if _, e := run(s, q); !errors.Is(e, iq.ErrForbidden) || p.calls != 0 || r.records[0].Result != "denied" {
		t.Fatal(e)
	}
	q.Scope = scope
	p.items[0].Scope.School = "school-b"
	out, e := run(s, q)
	if !errors.Is(e, iq.ErrUnavailable) || recordCount(out) != 0 {
		t.Fatal("provider scope leaked", e)
	}
	s, _, _, p, q = fixture()
	q.Scope.Module = "*"
	q.Domains = []string{"profiles", "billing"}
	out, e = run(s, q)
	if !errors.Is(e, iq.ErrForbidden) || recordCount(out) > 0 {
		t.Fatal("wallet permission bypass", e)
	}
}
func TestSensitiveMaskAuditAndFailure(t *testing.T) {
	s, r, a, p, q := fixture()
	identities := []iq.Field{
		{Name: "name", Category: "identity", Value: "同名"},
		{Name: "student_id", Category: "identity", Value: "STUD-TEST-001"},
		{Name: "phone", Category: "identity", Value: "19900001234"},
		{Name: "qq", Category: "identity", Value: "123456789"},
	}
	p.items[0].Fields = append(slices.Clone(identities), p.items[0].Fields[2:]...)
	out, e := run(s, q)
	if e != nil || recordCount(out) != 1 || len(out.Groups[0].Items[0].Fields) != len(identities) {
		t.Fatal("mask", e)
	}
	for i, field := range out.Groups[0].Items[0].Fields {
		if field.Name != identities[i].Name || field.Value != "***" || !field.Masked {
			t.Errorf("identity field %d was not masked", i)
		}
	}
	q.Fields = []string{"identity"}
	if denied, err := run(s, q); !errors.Is(err, iq.ErrForbidden) || recordCount(denied) != 0 {
		t.Fatalf("identity disclosure without a sensitive grant: %v", err)
	}
	a.caps["information-query.identity.read"] = true
	out, e = run(s, q)
	lastAudit := r.records[len(r.records)-1]
	if e != nil || recordCount(out) != 1 || !slices.Equal(out.Groups[0].Items[0].Fields, identities) ||
		lastAudit.Count != 1 || !slices.Equal(lastAudit.Fields, []string{"identity"}) {
		t.Fatal("disclosure", e)
	}
	for _, category := range []string{"document", "material", "refund_payee"} {
		q.Fields = []string{category}
		if _, e = run(s, q); !errors.Is(e, iq.ErrForbidden) {
			t.Fatal("independent capability", category, e)
		}
	}
	q.Fields = []string{"identity"}
	r.fail = true
	out, e = run(s, q)
	if !errors.Is(e, iq.ErrUnavailable) || recordCount(out) != 0 {
		t.Fatal("audit failure disclosed", e)
	}
}
func TestBotDefaultAndGroupDelivery(t *testing.T) {
	s, r, a, _, q := fixture()
	s.GroupMember = func(context.Context, string, string, string) (bool, error) { return true, nil }
	d := iq.Delivery{Channel: "bot_group", Group: q.Scope.Group}
	if _, e := s.Query(context.Background(), actor, "r", d, q); !errors.Is(e, iq.ErrForbidden) {
		t.Fatal(e)
	}
	s.BotEnabled = true
	if _, e := s.Query(context.Background(), actor, "r", d, q); !errors.Is(e, iq.ErrForbidden) {
		t.Fatal(e)
	}
	a.caps["information-query.bot"] = true
	out, e := s.Query(context.Background(), actor, "r", d, q)
	last := r.records[len(r.records)-1]
	if e != nil || recordCount(out) != 1 || last.Channel != "bot_group" || last.TargetGroup != d.Group {
		t.Fatal(e)
	}
	a.caps["information-query.bot"] = false
	if _, e = s.Query(context.Background(), actor, "r", d, q); !errors.Is(e, iq.ErrForbidden) {
		t.Fatal("revocation", e)
	}
}
func TestBotGroupDeniesSensitiveFieldsAndOtherScopes(t *testing.T) {
	s, r, a, provider, q := fixture()
	a.platform = true
	s.BotEnabled = true
	s.GroupMember = func(context.Context, string, string, string) (bool, error) { return true, nil }
	d := iq.Delivery{Channel: "bot_group", Group: q.Scope.Group}
	ctx := context.Background()

	for _, f := range []string{"identity", "document", "material", "refund_payee"} {
		t.Run(f, func(t *testing.T) {
			q.Fields = []string{f}
			out, err := s.Query(ctx, actor, "group-sensitive", d, q)
			if !errors.Is(err, iq.ErrForbidden) || len(out.Groups) != 0 || provider.calls != 0 {
				t.Fatalf("group expansion: served %d groups, called provider %d times, error %v", len(out.Groups), provider.calls, err)
			}
			audit := r.records[len(r.records)-1]
			body, err := json.Marshal(audit)
			if err != nil || audit.Result != "denied" || audit.TargetGroup != d.Group || !strings.Contains(string(body), `"reason":"group_sensitive_forbidden"`) {
				t.Fatalf("incomplete denial audit: %s (%v)", body, err)
			}
		})
	}
	q.Fields = nil
	for _, otherGroup := range []string{"*", "another-group"} {
		q.Scope.Group = otherGroup
		out, err := s.Query(ctx, actor, "group-scope", d, q)
		if !errors.Is(err, iq.ErrForbidden) || len(out.Groups) != 0 {
			t.Fatalf("group scope %s: served %d groups, error %v", otherGroup, len(out.Groups), err)
		}
		if _, err := s.Capabilities(ctx, actor, d, iq.CapabilitiesRequest{Scope: &q.Scope}); !errors.Is(err, iq.ErrForbidden) {
			t.Fatalf("group scope %s was admitted by preflight: %v", otherGroup, err)
		}
	}

	q.Scope.Group = d.Group
	caps, err := s.Capabilities(ctx, actor, d, iq.CapabilitiesRequest{Scope: &q.Scope})
	if err != nil || len(caps.AllowedFieldsByDomain["profiles"]) != 0 {
		t.Fatalf("group preflight advertised sensitive fields: %+v %v", caps, err)
	}
	out, err := s.Query(ctx, actor, "group-masked", d, q)
	if err != nil || recordCount(out) != 1 {
		t.Fatalf("group-scoped masked query failed: %v", err)
	}
	for _, f := range out.Groups[0].Items[0].Fields {
		if f.Category != "identity" || f.Value != "***" || !f.Masked {
			t.Fatal("group received a sensitive value")
		}
	}
	q.Fields = []string{"document"}
	out, err = run(s, q)
	if err != nil || recordCount(out) != 1 || !slices.ContainsFunc(out.Groups[0].Items[0].Fields, func(f iq.Field) bool {
		return f.Category == "document" && !f.Masked
	}) {
		t.Fatalf("authorized Admin lost document view: %v", err)
	}
}

func TestBotGroupUsesCurrentAudience(t *testing.T) {
	s, r, a, provider, q := fixture()
	a.platform = true
	s.BotEnabled = true
	delivery := iq.Delivery{Channel: "bot_group", Group: q.Scope.Group}
	ctx := context.Background()
	members := map[string]bool{actor.Key(): true}
	s.GroupMember = func(_ context.Context, group, school, owner string) (bool, error) {
		if group != q.Scope.Group || school != q.Scope.School {
			t.Fatalf("membership lookup used another range: %s / %s", school, group)
		}
		return members[owner], nil
	}

	out, err := s.Query(ctx, actor, "outsider", delivery, q)
	if err != nil || len(out.Groups) != 0 || provider.calls != 0 || len(r.records[0].Targets) != 0 {
		t.Fatalf("non-member exposed: groups=%d calls=%d error=%v", len(out.Groups), provider.calls, err)
	}
	members[q.Value] = true
	if out, err = s.Query(ctx, actor, "joined", delivery, q); err != nil || recordCount(out) != 1 {
		t.Fatalf("joined member unavailable: records=%d error=%v", recordCount(out), err)
	}
	delete(members, actor.Key())
	if out, err = s.Query(ctx, actor, "former-member", delivery, q); !errors.Is(err, iq.ErrForbidden) || len(out.Groups) != 0 {
		t.Fatalf("former requester was admitted: groups=%d error=%v", len(out.Groups), err)
	}
	if got := r.records[len(r.records)-1].Reason; got != "group_scope_forbidden" {
		t.Fatalf("denial audit reason=%q", got)
	}
	if _, err := s.Capabilities(ctx, actor, delivery, iq.CapabilitiesRequest{Scope: &q.Scope}); !errors.Is(err, iq.ErrForbidden) {
		t.Fatalf("former requester passed preflight: %v", err)
	}
	s.GroupMember = nil
	if out, err = s.Query(ctx, actor, "no-membership-source", delivery, q); !errors.Is(err, iq.ErrUnavailable) || len(out.Groups) != 0 {
		t.Fatalf("missing membership source disclosed a result: groups=%d error=%v", len(out.Groups), err)
	}
	if got := r.records[len(r.records)-1].Reason; got != "group_unavailable" {
		t.Fatalf("missing membership audit reason=%q", got)
	}
}

func TestAuditIndependentAndUnavailableProvider(t *testing.T) {
	s, r, a, _, q := fixture()
	f := iq.AuditFilter{Scope: scope, Limit: 10}
	if _, e := s.Audit(context.Background(), actor, "r", f); !errors.Is(e, iq.ErrForbidden) {
		t.Fatal(e)
	}
	a.caps["information-query.audit.read"] = true
	if _, e := s.Audit(context.Background(), actor, "r", f); e != nil {
		t.Fatal(e)
	}
	from := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	until := from.Add(-time.Second)
	if _, e := s.Audit(context.Background(), actor, "r", iq.AuditFilter{Scope: scope, Limit: 10, CreatedFrom: &from, CreatedUntil: &until}); !errors.Is(e, iq.ErrInvalid) {
		t.Fatal("inverted time range accepted", e)
	}
	if _, e := s.Audit(context.Background(), actor, "r", iq.AuditFilter{Scope: scope, Limit: 10, Target: "bad\nvalue"}); !errors.Is(e, iq.ErrInvalid) {
		t.Fatal("control character in filter accepted", e)
	}
	s.Providers = nil
	out, e := run(s, q)
	if e != nil || len(out.UnavailableDomains) != 1 || len(r.records) != 5 {
		t.Fatal(e)
	}
}
func TestInvalidAndAnonymous(t *testing.T) {
	s, r, _, p, q := fixture()
	if _, e := s.Query(context.Background(), account.Principal{}, "r", iq.Delivery{Channel: "admin"}, q); !errors.Is(e, iq.ErrUnauthenticated) {
		t.Fatal(e)
	}
	q.Kind = "student_id"
	q.Scope.School = "*"
	if _, e := run(s, q); !errors.Is(e, iq.ErrInvalid) || p.calls != 0 || len(r.records) != 2 {
		t.Fatal(e)
	}
	q.Kind = "staff_id"
	if _, e := run(s, q); !errors.Is(e, iq.ErrInvalid) || p.calls != 0 || len(r.records) != 3 {
		t.Fatal("staff_id must require explicit school", e)
	}
}

type platformIdentity struct{}

func (platformIdentity) PlatformAdmin(context.Context, account.Principal) (bool, error) {
	return true, nil
}

type platformRepo struct{}

func (platformRepo) View(context.Context, func(admin.Store) error) error {
	panic("platform administrator must not need grants")
}
func (platformRepo) Write(context.Context, func(admin.Store) error) error { panic("unexpected write") }
func TestPlatformEvaluateIntegration(t *testing.T) {
	s, _, _, _, q := fixture()
	s.Auth = admin.Service{Identity: platformIdentity{}, Repo: platformRepo{}}
	q.Fields = []string{"identity", "document", "material", "refund_payee"}
	out, e := run(s, q)
	if e != nil || len(out.Groups[0].Items[0].Fields) != 5 {
		t.Fatal("platform full capabilities", e)
	}
}

func recordCount(out iq.Result) int {
	n := 0
	for _, g := range out.Groups {
		n += len(g.Items)
	}
	return n
}

func TestAutomaticAuditForQueryAndAuditRead(t *testing.T) {
	s, r, auth, _, q := fixture()
	auth.caps["information-query.audit.read"] = true
	s.Scopes = func(_ context.Context, _ account.Principal, cap string) ([]admin.Scope, error) {
		if !auth.caps[cap] {
			return nil, iq.ErrForbidden
		}
		return []admin.Scope{scope}, nil
	}
	q.Scope = admin.Scope{}
	if _, err := run(s, q); err != nil {
		t.Fatal("default school query", err)
	}
	if _, err := s.Audit(context.Background(), actor, "audit", iq.AuditFilter{Limit: 10}); err != nil {
		t.Fatal("default school audit", err)
	}
	if len(r.records) != 2 || r.records[0].Scope.School != scope.School ||
		r.records[0].Purpose != "support" || r.records[0].TicketReference != "" ||
		!slices.Equal(r.records[0].Targets, []string{q.Value}) || r.records[1].Scope != scope ||
		r.records[1].Action != "audit.query" || r.records[1].Purpose != "compliance" || r.records[1].TicketReference != "" {
		t.Fatal("audit did not retain the system-generated context and target")
	}
}

func TestAuditFieldsExcludeMaskedAndBusinessAndDeniedResult(t *testing.T) {
	s, r, a, p, q := fixture()
	p.items[0].Fields = append([]iq.Field{{Name: "title", Category: "business", Value: "course"}}, p.items[0].Fields...)
	q.Fields = []string{}
	out, e := run(s, q)
	if e != nil || recordCount(out) != 1 {
		t.Fatalf("default masked query failed: %v", e)
	}
	if len(r.records[0].Fields) != 0 {
		t.Fatalf("masked/business fields leaked into Audit.Fields: %v", r.records[0].Fields)
	}

	q.Fields = []string{"identity"}
	if _, e = run(s, q); !errors.Is(e, iq.ErrForbidden) {
		t.Fatalf("expected ErrForbidden, got %v", e)
	}
	deniedAudit := r.records[len(r.records)-1]
	if deniedAudit.Result != "denied" || !slices.Equal(deniedAudit.Fields, []string{"identity"}) {
		t.Fatalf("unexpected denied audit: result=%q fields=%v", deniedAudit.Result, deniedAudit.Fields)
	}

	a.caps["information-query.identity.read"] = true
	if _, e = run(s, q); e != nil {
		t.Fatalf("authorized identity query failed: %v", e)
	}
	disclosedAudit := r.records[len(r.records)-1]
	if disclosedAudit.Result != "success" || !slices.Equal(disclosedAudit.Fields, []string{"identity"}) {
		t.Fatalf("expected Audit.Fields=[identity], got result=%q fields=%v", disclosedAudit.Result, disclosedAudit.Fields)
	}

	var spec struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Enum  []string `json:"enum"`
					Items struct {
						Enum []string `json:"enum"`
					} `json:"items"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if e := json.Unmarshal(iq.OpenAPI(), &spec); e != nil {
		t.Fatal(e)
	}
	auditProps := spec.Components.Schemas["Audit"].Properties
	for _, field := range []string{"channel", "action", "result"} {
		if len(auditProps[field].Enum) == 0 {
			t.Fatalf("OpenAPI Audit.%s missing enum constraint", field)
		}
	}
	if len(auditProps["fields"].Items.Enum) == 0 {
		t.Fatal("OpenAPI Audit.fields.items missing enum constraint")
	}
}

type failingProvider struct{}

func (failingProvider) Query(context.Context, account.Principal, iq.Query) ([]iq.Record, error) {
	return nil, errors.New("provider timeout SECRET-CLUE")
}

func TestSanitizedObserveHookStagesAndZeroLeak(t *testing.T) {
	s, r, a, p, q := fixture()
	a.platform = true
	var events []iq.Event
	s.Observe = func(ev iq.Event) {
		events = append(events, ev)
	}
	q.Value = (account.Principal{Issuer: "test", Subject: "SECRET-USER-KEY"}).Key()
	p.items[0].Subject = q.Value
	p.items[0].Fields = []iq.Field{{Name: "id_num", Category: "document", Value: "SECRET-DOC-VALUE"}}
	q.Fields = []string{"document"}

	// 1. Successful query emits provider ok + audit success without leaking values.
	if _, err := s.Query(context.Background(), actor, "req-obs-1", iq.Delivery{Channel: "admin"}, q); err != nil {
		t.Fatal(err)
	}
	// 2. Missing resolver emits resolve stage resolver_missing.
	nameQ := q
	nameQ.Kind = "name"
	nameQ.Value = "SECRET-REAL-NAME"
	if _, err := s.Query(context.Background(), actor, "req-obs-2", iq.Delivery{Channel: "admin"}, nameQ); !errors.Is(err, iq.ErrUnavailable) {
		t.Fatal(err)
	}
	// 3. Provider failure emits provider stage provider_error with domain="profiles".
	s.Providers["profiles"] = failingProvider{}
	if _, err := s.Query(context.Background(), actor, "req-obs-3", iq.Delivery{Channel: "admin"}, q); !errors.Is(err, iq.ErrUnavailable) {
		t.Fatal(err)
	}
	// 4. Contract violation (wrong Subject) emits contract stage invalid_record.
	p.items[0].Subject = "wrong-subject"
	s.Providers["profiles"] = p
	if _, err := s.Query(context.Background(), actor, "req-obs-4", iq.Delivery{Channel: "admin"}, q); !errors.Is(err, iq.ErrUnavailable) {
		t.Fatal(err)
	}
	// 5. Audit failure emits audit stage audit_append_error.
	p.items[0].Subject = q.Value
	r.fail = true
	if _, err := s.Query(context.Background(), actor, "req-obs-5", iq.Delivery{Channel: "admin"}, q); !errors.Is(err, iq.ErrUnavailable) {
		t.Fatal(err)
	}

	seenStageCode := map[string]bool{}
	for _, ev := range events {
		seenStageCode[string(ev.Stage)+":"+ev.Code] = true
	}
	for _, want := range []string{
		"provider:ok",
		"audit:success",
		"resolve:resolver_missing",
		"provider:provider_error",
		"contract:invalid_record",
		"audit:audit_append_error",
	} {
		if !seenStageCode[want] {
			t.Fatalf("missing expected telemetry event %q in %+v", want, events)
		}
	}
	serialized, _ := json.Marshal(events)
	for _, secret := range []string{(account.Principal{Issuer: "test", Subject: "SECRET-USER-KEY"}).Key(), "SECRET-USER-KEY", "SECRET-DOC-VALUE", "SECRET-REAL-NAME", "SECRET-CLUE"} {
		if strings.Contains(string(serialized), secret) {
			t.Fatalf("telemetry leaked secret %q: %s", secret, string(serialized))
		}
	}
}

func TestOperatorCapabilitiesPreflight(t *testing.T) {
	s, r, a, _, query := fixture()
	s.Resolvers = map[string]iq.Resolver{"name": nil, "qq": dummyResolver{}}
	a.scope = admin.Scope{School: "school-a", Group: "*", Module: "profiles"}
	a.caps = map[string]bool{
		"information-query.profiles.read": true,
		"information-query.identity.read": true,
	}
	evalScope := admin.Scope{School: "school-a", Group: "*", Module: "*"}
	caps, err := s.Capabilities(context.Background(), actor, iq.Delivery{Channel: "admin"}, iq.CapabilitiesRequest{Scope: &evalScope})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.records) != 0 {
		t.Fatalf("capabilities must not append audit records, got %d", len(r.records))
	}
	if len(caps.AllowedDomains) != 1 || caps.AllowedDomains[0] != "profiles" {
		t.Fatalf("unexpected allowed domains: %+v", caps.AllowedDomains)
	}
	if !slices.Equal(caps.AllowedFieldsByDomain["profiles"], []string{"identity"}) {
		t.Fatalf("unexpected allowed fields: %+v", caps.AllowedFieldsByDomain)
	}
	if len(caps.AvailableDomains) != 1 || caps.AvailableDomains[0] != "profiles" {
		t.Fatalf("unexpected available domains: %+v", caps.AvailableDomains)
	}
	if len(caps.AvailableKinds) != 2 || caps.AvailableKinds[0] != "qq" || caps.AvailableKinds[1] != "account" {
		t.Fatalf("unexpected available kinds: %+v", caps.AvailableKinds)
	}
	if caps.AuditReadable || caps.BotEnabled {
		t.Fatalf("unexpected audit/bot flags: %+v", caps)
	}
	// Using preflight allowed_domains + allowed_fields directly succeeds without 403.
	out, err := s.Query(context.Background(), actor, "req-ok", iq.Delivery{Channel: "admin"}, iq.Query{
		Kind:    "account",
		Value:   query.Value,
		Scope:   evalScope,
		Domains: caps.AllowedDomains,
		Fields:  caps.AllowedFieldsByDomain["profiles"],
		Purpose: "investigation",
		Limit:   10,
	})
	if err != nil || recordCount(out) != 1 {
		t.Fatalf("query with preflight capabilities failed: %+v %v", out, err)
	}
	// Bot channel without BotEnabled is rejected on capabilities too.
	if _, err = s.Capabilities(context.Background(), actor, iq.Delivery{Channel: "bot_group", Group: "g1"}, iq.CapabilitiesRequest{}); !errors.Is(err, iq.ErrForbidden) {
		t.Fatalf("expected bot capabilities forbidden when disabled, got %v", err)
	}
}

type dummyResolver struct{}

func (dummyResolver) Resolve(context.Context, account.Principal, iq.Lead) ([]iq.Candidate, string, error) {
	return nil, "", nil
}

func TestCatalogRequiresOwnAccountInSpecificSchool(t *testing.T) {
	for _, check := range []struct{ name, kind, value, school, group string }{
		{"other account", "account", (account.Principal{Issuer: "test", Subject: "other"}).Key(), "school-a", "*"},
		{"unspecified school", "account", actor.Key(), "*", "*"},
		{"group scope", "account", actor.Key(), "school-a", "group-a"},
		{"name lookup", "name", "Synthetic", "school-a", "*"},
	} {
		t.Run(check.name, func(t *testing.T) {
			s, audit, auth, provider, q := fixture()
			auth.platform = true
			s.Providers["catalog"] = provider
			q.Kind, q.Value = check.kind, check.value
			q.Scope = admin.Scope{School: check.school, Group: check.group, Module: "*"}
			q.Domains = []string{"profiles", "catalog"}
			result, err := run(s, q)
			var detail *iq.ErrorDetail
			if !errors.Is(err, iq.ErrForbidden) || !errors.As(err, &detail) || detail.Reason != "catalog_self_only" || detail.Domain != "catalog" || len(result.Groups) != 0 || provider.calls != 0 || len(audit.records) != 1 {
				t.Fatalf("unexpected catalog rejection: result groups=%d err=%v audit=%d", len(result.Groups), err, len(audit.records))
			}
			preview, err := s.Preview(context.Background(), actor, "batch-catalog", iq.Delivery{Channel: "admin"}, iq.BatchQuery{Kind: q.Kind, Values: []string{q.Value}, Scope: q.Scope, Domains: q.Domains})
			if !errors.Is(err, iq.ErrForbidden) || !errors.As(err, &detail) || detail.Reason != "catalog_self_only" || len(preview.Entries) != 0 || len(audit.records) != 2 {
				t.Fatalf("unexpected preview result: %v", err)
			}
		})
	}
}

func TestCatalogSelfKeepsValidDomainResults(t *testing.T) {
	s, _, auth, profiles, q := fixture()
	auth.platform = true
	catalog := &provider{}
	s.Providers["catalog"] = catalog
	q.Scope.Group = "*"
	q.Scope.Module = "*"
	q.Scope.School = "school-a"
	q.Value = actor.Key()
	q.Domains = []string{"catalog", "profiles"}
	profiles.items[0].Subject = actor.Key()
	result, err := run(s, q)
	if err != nil || len(result.Groups) != 1 || len(result.Groups[0].Items) != 1 || catalog.calls != 1 || profiles.calls != 1 {
		t.Fatalf("self lookup: %v", err)
	}
	q.Domains = []string{"profiles"}
	q.Value = (account.Principal{Issuer: "test", Subject: "member"}).Key()
	profiles.items[0].Subject = q.Value
	result, err = run(s, q)
	if err != nil || len(result.Groups) != 1 || len(result.Groups[0].Items) != 1 || catalog.calls != 1 {
		t.Fatalf("other account lookup: %v", err)
	}
}
