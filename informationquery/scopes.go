package informationquery

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/admin"
)

// grantedScopes resolves current positive grants and intersects every dimension
// with the requested operation. A scope lookup failure never implies global access.
func (s Service) grantedScopes(ctx context.Context, p account.Principal, capability string, requested admin.Scope) ([]admin.Scope, error) {
	if s.Scopes == nil {
		ok, err := s.checkCapability(ctx, p, capability, requested)
		if !ok {
			return nil, err
		}
		return []admin.Scope{requested}, nil
	}
	grants, err := s.Scopes(ctx, p, capability)
	if errors.Is(err, ErrForbidden) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var scopes []admin.Scope
	for _, grant := range grants {
		if !grant.Valid() {
			return nil, ErrUnavailable
		}
		if sc, ok := grant.Intersection(requested); ok {
			addScope(&scopes, sc)
		}
	}
	return scopes, nil
}

func sortScopes(scopes []admin.Scope) {
	slices.SortFunc(scopes, func(a, b admin.Scope) int {
		// Prefer an unrestricted dimension over its narrower alternatives.
		for _, pair := range [][2]string{{a.School, b.School}, {a.Group, b.Group}, {a.Module, b.Module}} {
			switch {
			case pair[0] == pair[1]:
				continue
			case pair[0] == "*":
				return -1
			case pair[1] == "*":
				return 1
			default:
				return cmp.Compare(pair[0], pair[1])
			}
		}
		return 0
	})
}

func (s Service) queryDefaultScope(ctx context.Context, p account.Principal, selected []string, extra string) (admin.Scope, error) {
	candidates := []admin.Scope{admin.Global}
	if extra != "" {
		grants, err := s.grantedScopes(ctx, p, extra, admin.Global)
		if err != nil {
			return admin.Scope{}, scopeError(err, "domain_forbidden", "")
		}
		candidates = grants
	}
	for _, domain := range selected {
		grants, err := s.grantedScopes(ctx, p, "information-query."+domain+".read", admin.Scope{School: "*", Group: "*", Module: domain})
		if err != nil {
			return admin.Scope{}, scopeError(err, "domain_forbidden", domain)
		}
		var next []admin.Scope
		for _, c := range candidates {
			for _, grant := range grants {
				// Business domains differ. Preserve their common school and group.
				grant.Module = c.Module
				if intersection, ok := c.Intersection(grant); ok {
					addScope(&next, intersection)
				}
			}
		}
		candidates = next
	}
	if len(candidates) == 0 {
		return admin.Scope{}, detailErr(ErrForbidden, "domain_forbidden", "", "")
	}
	sortScopes(candidates)
	return candidates[0], nil
}

func (s Service) capabilitiesDefaultScope(ctx context.Context, p account.Principal) (admin.Scope, error) {
	candidates, err := s.grantedScopes(ctx, p, "information-query.audit.read", admin.Global)
	if err != nil {
		return admin.Scope{}, err
	}
	for _, domain := range domains {
		authorized, err := s.grantedScopes(ctx, p, "information-query."+domain+".read", admin.Scope{School: "*", Group: "*", Module: domain})
		if err != nil {
			return admin.Scope{}, err
		}
		for _, scope := range authorized {
			scope.Module = "*"
			addScope(&candidates, scope)
		}
	}
	if len(candidates) == 0 {
		return admin.Global, nil
	}
	sortScopes(candidates)
	return candidates[0], nil
}
