package informationquery

import (
	"context"

	"github.com/StuHelper/stuhelper-platform/account"
	"github.com/StuHelper/stuhelper-platform/admin"
)

func (s Service) inGroup(ctx context.Context, scope admin.Scope, owner string) (bool, error) {
	if s.GroupMember == nil {
		return false, detailErr(ErrUnavailable, "group_unavailable", "", "")
	}
	joined, err := s.GroupMember(ctx, scope.Group, scope.School, owner)
	if err != nil {
		return false, detailErr(ErrUnavailable, "group_unavailable", "", "")
	}
	return joined, nil
}

func (s Service) checkGroupCaller(ctx context.Context, delivery Delivery, scope admin.Scope, principal account.Principal) error {
	if delivery.Channel != "bot_group" {
		return nil
	}
	joined, err := s.inGroup(ctx, scope, principal.Key())
	if err != nil {
		return err
	}
	if !joined {
		return detailErr(ErrForbidden, "group_scope_forbidden", "", "")
	}
	return nil
}
