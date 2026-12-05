package informationquery

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/admin"
)

type UserSearchRequest struct {
	Query string `json:"query"`
	Limit *int   `json:"limit,omitempty"`
	Mode  string `json:"mode,omitempty"`
}

func (UserSearchRequest) String() string     { return "informationquery.UserSearchRequest{redacted}" }
func (q UserSearchRequest) GoString() string { return q.String() }

type UserMatch struct {
	Account            string `json:"account"`
	Nickname           string `json:"nickname"`
	ShortID            string `json:"short_id"`
	School             string `json:"school,omitempty"`
	VerificationStatus string `json:"verification_status,omitempty"`
	Phone              string `json:"phone,omitempty"`
	Email              string `json:"email,omitempty"`
	QQ                 string `json:"qq,omitempty"`
	PhoneBound         *bool  `json:"phone_bound,omitempty"`
	EmailBound         *bool  `json:"email_bound,omitempty"`
	QQBound            *bool  `json:"qq_bound,omitempty"`
}

func (UserMatch) String() string     { return "informationquery.UserMatch{redacted}" }
func (u UserMatch) GoString() string { return u.String() }

type UserSearchResult struct {
	Items   []UserMatch `json:"items"`
	HasMore bool        `json:"has_more"`
}

type UserSearchOptions struct {
	Scope               admin.Scope
	Limit               int
	Selector            bool
	IncludeVerification bool
}

// UserDirectory implements current identity lookup through the modules that own
// each identifier. It applies the supplied school and group before limiting
// records. The browser never supplies the scope.
type UserDirectory interface {
	SearchUsers(context.Context, account.Principal, string, UserSearchOptions) ([]UserMatch, bool, error)
	ContainsUser(context.Context, account.Principal, string, admin.Scope) (bool, error)
}

type searchPermission struct {
	capability string
	module     string
	global     bool
}

var detailSearchPermission = searchPermission{"information-query.profiles.read", "profiles", false}

// These permissions correspond to Admin operations that need a user identifier.
var selectorPermissions = []searchPermission{
	detailSearchPermission,
	{"information-query.audit.read", "*", false},
	{"platform.authorization.read", "platform", false},
	{"guard.evidence.read", "guard", true},
	{"guard.cases.decide", "guard", true},
	{"billing.manage", "billing", true},
	{"moderation.manage", "moderation", false},
	{"moderation.feedback.manage", "moderation", true},
	{"qq-binding.manage", "qq-binding", true},
	{"resources.grants.manage", "resources", false},
	{"storage.admissions.manage", "storage", false},
}

func (s Service) userSearchScopes(ctx context.Context, p account.Principal, selector bool, a *Audit) ([]admin.Scope, error) {
	permissions := []searchPermission{detailSearchPermission}
	if selector {
		permissions = selectorPermissions
	}
	var out []admin.Scope
	for _, permission := range permissions {
		requested := admin.Global
		requested.Module = permission.module
		scopes, err := s.grantedScopes(ctx, p, permission.capability, requested)
		if err != nil {
			return nil, err
		}
		for _, scope := range scopes {
			if permission.global && (scope.School != "*" || scope.Group != "*") {
				continue
			}
			allowed, err := s.checkCapability(ctx, p, permission.capability, scope)
			if err != nil {
				return nil, err
			}
			if !allowed {
				continue
			}
			a.Basis = append(a.Basis, permission.capability)
			scope.Module = "profiles"
			addScope(&out, scope)
			if scope.School == "*" && scope.Group == "*" {
				return []admin.Scope{scope}, nil
			}
		}
	}
	if len(out) == 0 {
		return nil, ErrForbidden
	}
	sortScopes(out)
	return out, nil
}

func (s Service) SearchUsers(ctx context.Context, p account.Principal, id string, d Delivery, req UserSearchRequest) (out UserSearchResult, err error) {
	a := s.start(p, id, "users.search", admin.Global, d)
	defer func() {
		err = s.finish(ctx, a, err)
		if err != nil {
			out = UserSearchResult{}
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if !p.Valid() {
		return out, detailErr(ErrUnauthenticated, "unauthenticated", "", "")
	}
	if d != (Delivery{Channel: "admin"}) {
		return out, detailErr(ErrForbidden, "channel_forbidden", "", "")
	}
	value := strings.TrimSpace(req.Query)
	limit := 20
	if req.Limit != nil {
		limit = *req.Limit
	}
	selector := req.Mode == "selector"
	if !clean(id, 128) || !validLeadText(value) || limit < 1 || limit > 50 ||
		(req.Mode != "" && req.Mode != "details" && !selector) {
		return out, detailErr(ErrInvalid, "invalid_parameter", "", "")
	}
	scopes, err := s.userSearchScopes(ctx, p, selector, &a)
	if err != nil {
		return out, scopeError(err, "domain_forbidden", "profiles")
	}
	if s.Users == nil {
		return out, detailErr(ErrUnavailable, "provider_unavailable", "profiles", "")
	}
	a.Scope = scopes[0]
	out.Items = make([]UserMatch, 0, limit)
	seen := map[string]bool{}
	for _, scope := range scopes {
		addScope(&a.Scopes, scope)
		verificationAllowed := false
		if !selector {
			verification := scope
			verification.Module = "verification"
			verificationAllowed, err = s.checkCapability(ctx, p, "information-query.verification.read", verification)
			if err != nil {
				return out, scopeError(err, "domain_forbidden", "verification")
			}
			if verificationAllowed && !slices.Contains(a.Basis, "information-query.verification.read") {
				a.Basis = append(a.Basis, "information-query.verification.read")
			}
		}
		rows, more, err := s.Users.SearchUsers(ctx, p, value, UserSearchOptions{Scope: scope, Limit: limit, Selector: selector, IncludeVerification: verificationAllowed})
		if err != nil {
			return out, s.providerQueryError(err, id, "profiles", "", 0)
		}
		if len(rows) > limit {
			return out, detailErr(ErrUnavailable, "provider_unavailable", "profiles", "")
		}
		allAuthorized := true
		for _, row := range rows {
			if !validUserMatch(row) {
				return out, detailErr(ErrUnavailable, "provider_unavailable", "profiles", "")
			}
			if scope.School != "*" || scope.Group != "*" {
				allowed, err := s.Users.ContainsUser(ctx, p, row.Account, scope)
				if err != nil {
					return out, detailErr(ErrUnavailable, "auth_unavailable", "profiles", "")
				}
				if !allowed {
					allAuthorized = false
					continue
				}
			}
			if seen[row.Account] {
				addTargetScope(a.TargetScopes, row.Account, scope)
				continue
			}
			if len(out.Items) == limit {
				out.HasMore = true
				continue
			}
			seen[row.Account] = true
			addTargetScope(a.TargetScopes, row.Account, scope)
			a.Targets = append(a.Targets, row.Account)
			out.Items = append(out.Items, userMatchView(row, selector, verificationAllowed))
		}
		out.HasMore = out.HasMore || (more && allAuthorized)
	}
	a.Count = len(out.Items)
	return out, nil
}

func (s Service) RejectUserSearch(ctx context.Context, p account.Principal, id string, d Delivery, cause error) error {
	return s.reject(ctx, p, id, d, "users.search", cause)
}

func validUserMatch(row UserMatch) bool {
	if _, err := account.Parse(row.Account); err != nil {
		return false
	}
	return clean(row.ShortID, 256) &&
		(row.Nickname == "" || clean(row.Nickname, 256)) &&
		(row.School == "" || clean(row.School, 256)) &&
		(row.VerificationStatus == "" || clean(row.VerificationStatus, 64))
}

func userMatchView(row UserMatch, selector, verificationAllowed bool) UserMatch {
	if selector {
		return UserMatch{Account: row.Account, Nickname: row.Nickname, ShortID: row.ShortID, School: row.School}
	}
	if !verificationAllowed {
		row.VerificationStatus = ""
	}
	row.Phone = maskNumber(row.Phone)
	row.QQ = maskNumber(row.QQ)
	if row.Email != "" {
		row.Email = "***"
	}
	return row
}

func maskNumber(value string) string {
	if value == "" {
		return ""
	}
	if len(value) < 7 || strings.ContainsFunc(value, func(r rune) bool { return r < '0' || r > '9' }) {
		return "***"
	}
	return "***" + value[len(value)-4:]
}

func scopeError(err error, forbidden, domain string) error {
	switch {
	case errors.Is(err, ErrForbidden):
		return detailErr(ErrForbidden, forbidden, domain, "")
	case errors.Is(err, ErrUnauthenticated):
		return detailErr(ErrUnauthenticated, "unauthenticated", "", "")
	default:
		return detailErr(ErrUnavailable, "auth_unavailable", domain, "")
	}
}
