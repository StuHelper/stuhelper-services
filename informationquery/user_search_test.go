package informationquery_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/admin"
	iq "github.com/StuHelper/stuhelper-services/informationquery"
)

type userDirectory struct {
	rows       []iq.UserMatch
	scope      admin.Scope
	lastQuery  string
	searches   int
	eligible   map[string]bool
	factsError error
}

func (d *userDirectory) SearchUsers(_ context.Context, _ account.Principal, query string, opts iq.UserSearchOptions) ([]iq.UserMatch, bool, error) {
	d.searches++
	d.scope = opts.Scope
	d.lastQuery = query
	return d.rows[:min(opts.Limit, len(d.rows))], len(d.rows) > opts.Limit, nil
}

func (d *userDirectory) ContainsUser(_ context.Context, _ account.Principal, key string, _ admin.Scope) (bool, error) {
	return d.eligible[key], d.factsError
}

func TestUserSearchUsesCurrentSchoolScopeAndCommitsAudit(t *testing.T) {
	ctx := context.Background()
	inside := (account.Principal{Issuer: "test", Subject: "inside"}).Key()
	outside := (account.Principal{Issuer: "test", Subject: "outside"}).Key()
	fromSchool := admin.Scope{School: "school-a", Group: "*", Module: "*"}
	bound := true
	directory := &userDirectory{
		rows: []iq.UserMatch{
			{Account: inside, Nickname: "合成用户", ShortID: "example", School: "合成大学", Phone: "1234567890", Email: "synthetic@example.test", QQ: "123456789", VerificationStatus: "verified", QQBound: &bound},
			{Account: outside, Nickname: "外校用户", ShortID: "outside", School: "外校"},
		},
		eligible: map[string]bool{inside: true},
	}
	audit := &repo{}
	allowed := &auth{caps: map[string]bool{"information-query.profiles.read": true, "information-query.verification.read": true}, scope: fromSchool}
	service := iq.Service{Auth: allowed, Repo: audit, Users: directory, Scopes: func(_ context.Context, _ account.Principal, cap string) ([]admin.Scope, error) {
		if !allowed.caps[cap] {
			return nil, iq.ErrForbidden
		}
		return []admin.Scope{fromSchool}, nil
	}}
	delivery := iq.Delivery{Channel: "admin"}
	out, err := service.SearchUsers(ctx, actor, "request-search", delivery, iq.UserSearchRequest{Query: " 123456789 "})
	if err != nil || len(out.Items) != 1 || out.Items[0].Account != inside {
		t.Fatalf("authorized results = %v, %v", out, err)
	}
	if directory.scope.School != "school-a" || directory.scope.Group != "*" || directory.lastQuery != "123456789" {
		t.Fatal("directory call did not use the current school and normalized query")
	}
	row := out.Items[0]
	if row.Phone == "1234567890" || row.Email == "synthetic@example.test" || row.QQ == "123456789" || row.VerificationStatus != "verified" || row.QQBound == nil || !*row.QQBound {
		t.Fatal("details missing or raw identities returned")
	}
	gotAudit := audit.records[0]
	body, err := json.Marshal(gotAudit)
	if err != nil || strings.Contains(string(body), "123456789") || strings.Contains(string(body), "合成用户") ||
		gotAudit.Actor != actor.Key() || gotAudit.Action != "users.search" || gotAudit.CreatedAt.IsZero() ||
		!slices.Equal(gotAudit.Targets, []string{inside}) || gotAudit.Scope.School != fromSchool.School {
		t.Fatalf("invalid search audit structure: %v", err)
	}
	directory.factsError = errors.New("qualification offline")
	if out, err = service.SearchUsers(ctx, actor, "facts-down", delivery, iq.UserSearchRequest{Query: "123456789"}); !errors.Is(err, iq.ErrUnavailable) || len(out.Items) != 0 {
		t.Fatalf("qualification failure disclosed data: %v", err)
	}
	directory.factsError = nil
	audit.fail = true
	if out, err = service.SearchUsers(ctx, actor, "no-audit", delivery, iq.UserSearchRequest{Query: "123456789"}); !errors.Is(err, iq.ErrUnavailable) || len(out.Items) != 0 {
		t.Fatalf("audit failure disclosed data: %v", err)
	}
}

func TestUserSelectorUsesRolePermissionWithoutDetailedDisclosure(t *testing.T) {
	ctx := context.Background()
	target := (account.Principal{Issuer: "test", Subject: "candidate"}).Key()
	platformScope := admin.Scope{School: "*", Group: "*", Module: "platform"}
	directory := &userDirectory{rows: []iq.UserMatch{{Account: target, Nickname: "合成昵称", ShortID: "short123", Phone: "1234567890", VerificationStatus: "verified"}}}
	audit := &repo{}
	allowed := &auth{caps: map[string]bool{"platform.authorization.read": true}, scope: platformScope}
	service := iq.Service{Auth: allowed, Repo: audit, Users: directory, Scopes: func(_ context.Context, _ account.Principal, cap string) ([]admin.Scope, error) {
		if !allowed.caps[cap] {
			return nil, iq.ErrForbidden
		}
		return []admin.Scope{platformScope}, nil
	}}
	delivery := iq.Delivery{Channel: "admin"}
	if _, err := service.SearchUsers(ctx, actor, "not-details", delivery, iq.UserSearchRequest{Query: "合成昵称"}); !errors.Is(err, iq.ErrForbidden) || directory.searches != 0 {
		t.Fatalf("detail query bypassed permission: %v", err)
	}
	out, err := service.SearchUsers(ctx, actor, "select", delivery, iq.UserSearchRequest{Query: "合成昵称", Mode: "selector"})
	if err != nil || len(out.Items) != 1 || out.Items[0].Nickname != "合成昵称" || out.Items[0].Phone != "" ||
		out.Items[0].VerificationStatus != "" || directory.scope.School != "*" {
		t.Fatalf("role selector failed: %v", err)
	}
	if _, err := service.SearchUsers(ctx, actor, "bot", iq.Delivery{Channel: "bot_private"}, iq.UserSearchRequest{Query: "合成昵称", Mode: "selector"}); !errors.Is(err, iq.ErrForbidden) || directory.searches != 1 {
		t.Fatalf("bot queried Admin directory: %v", err)
	}
	allowed.caps["platform.authorization.read"] = false
	if _, err := service.SearchUsers(ctx, actor, "after-revoke", delivery, iq.UserSearchRequest{Query: "合成昵称", Mode: "selector"}); !errors.Is(err, iq.ErrForbidden) || directory.searches != 1 {
		t.Fatalf("revoked rights were reused: %v", err)
	}
}

func TestFeedbackAssigneeLookupRequiresGlobalManage(t *testing.T) {
	target := (account.Principal{Issuer: "test", Subject: "candidate"}).Key()
	directory := &userDirectory{rows: []iq.UserMatch{{Account: target, Nickname: "Operator", ShortID: "operator", Email: "operator@example.test"}}}
	grant := admin.Scope{School: "*", Group: "*", Module: "moderation"}
	audit := &repo{}
	authority := &auth{caps: make(map[string]bool), scope: grant}
	service := iq.Service{Auth: authority, Repo: audit, Users: directory, Scopes: func(_ context.Context, _ account.Principal, cap string) ([]admin.Scope, error) {
		if authority.caps[cap] {
			return []admin.Scope{grant}, nil
		}
		return nil, iq.ErrForbidden
	}}
	request := iq.UserSearchRequest{Query: "Operator", Mode: "selector"}
	delivery := iq.Delivery{Channel: "admin"}
	for _, scenario := range []struct {
		capability, school string
	}{
		{"moderation.feedback.read", "*"},
		{"moderation.feedback.manage", "school-a"},
	} {
		grant.School = scenario.school
		authority.scope = grant
		authority.caps = map[string]bool{scenario.capability: true}
		if _, err := service.SearchUsers(t.Context(), actor, "unauthorized-feedback", delivery, request); !errors.Is(err, iq.ErrForbidden) || directory.searches != 0 {
			t.Fatalf("feedback selector accepted %s at %s: %v", scenario.capability, scenario.school, err)
		}
	}
	grant.School = "*"
	authority.scope = grant
	out, err := service.SearchUsers(t.Context(), actor, "feedback-assignee", delivery, request)
	if err != nil || len(out.Items) != 1 || out.Items[0].Account != target || out.Items[0].Email != "" {
		t.Fatalf("feedback selector did not return a minimal candidate: %+v %v", out, err)
	}
	request.Mode = ""
	if _, err := service.SearchUsers(t.Context(), actor, "feedback-details", delivery, request); !errors.Is(err, iq.ErrForbidden) || directory.searches != 1 {
		t.Fatalf("feedback management granted full lookup: %v", err)
	}
	if !slices.Contains(audit.records[2].Basis, "moderation.feedback.manage") {
		t.Fatal("audit did not capture the current feedback permission")
	}
}
