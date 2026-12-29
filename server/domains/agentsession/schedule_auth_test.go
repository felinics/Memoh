package agentsession_test

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

type stubTenantMemberChecker struct {
	fn func(ctx context.Context, tenantID iampub.TenantID, userID iampub.UserID) (bool, error)
}

func (s stubTenantMemberChecker) IsTenantMember(ctx context.Context, tenantID iampub.TenantID, userID iampub.UserID) (bool, error) {
	return s.fn(ctx, tenantID, userID)
}

func TestNewScheduleMemberAuthorizer(t *testing.T) {
	t.Parallel()
	if agentsession.NewScheduleMemberAuthorizer(nil) != nil {
		t.Fatal("expected nil authorizer for nil checker")
	}

	tenantID, ownerID, convID := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()

	allow := agentsession.NewScheduleMemberAuthorizer(stubTenantMemberChecker{
		fn: func(_ context.Context, tid iampub.TenantID, uid iampub.UserID) (bool, error) {
			if tid.UUID() != tenantID || uid.UUID() != ownerID {
				t.Errorf("unexpected IDs: tenant=%s owner=%s", tid, uid)
			}
			return true, nil
		},
	})
	if err := allow(t.Context(), tenantID, ownerID, convID); err != nil {
		t.Fatalf("active member rejected: %v", err)
	}

	deny := agentsession.NewScheduleMemberAuthorizer(stubTenantMemberChecker{
		fn: func(context.Context, iampub.TenantID, iampub.UserID) (bool, error) { return false, nil },
	})
	_ = apperrtest.RequireError(t, deny(t.Context(), tenantID, ownerID, convID), apperr.KindPermissionDenied, authctx.CodeForbidden)

	storeErr := errors.New("db unavailable")
	fail := agentsession.NewScheduleMemberAuthorizer(stubTenantMemberChecker{
		fn: func(context.Context, iampub.TenantID, iampub.UserID) (bool, error) { return false, storeErr },
	})
	if err := fail(t.Context(), tenantID, ownerID, convID); !errors.Is(err, storeErr) {
		t.Fatalf("expected propagated error, got %v", err)
	}
}
