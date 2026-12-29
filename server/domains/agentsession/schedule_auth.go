package agentsession

import (
	"context"
	"uuid"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

// TenantMemberChecker reports whether a user currently holds an active membership in a tenant.
type TenantMemberChecker interface {
	IsTenantMember(ctx context.Context, tenantID iampub.TenantID, userID iampub.UserID) (bool, error)
}

// NewScheduleMemberAuthorizer adapts a TenantMemberChecker into a background schedule authorizer
// that verifies active tenant membership for the schedule owner.
func NewScheduleMemberAuthorizer(checker TenantMemberChecker) func(ctx context.Context, tenant, owner, conversation uuid.UUID) error {
	if checker == nil {
		return nil
	}
	return func(ctx context.Context, tenant, owner, _ uuid.UUID) error {
		ok, err := checker.IsTenantMember(ctx, iampub.TenantIDFromUUID(tenant), iampub.UserIDFromUUID(owner))
		if err != nil {
			return err
		}
		if !ok {
			return apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "schedule owner is not an active tenant member")
		}
		return nil
	}
}
