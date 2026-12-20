package identity

import (
	"context"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// GetTenantLifecycleState reads authoritative tenant lifecycle status inside a single-tenant
// forced-RLS read transaction without exposing secrets or requiring a customer bearer token.
func (s *Service) GetTenantLifecycleState(ctx context.Context, tenantID public.TenantID) (public.TenantLifecycleState, error) {
	if tenantID.IsZero() {
		return public.TenantLifecycleState{}, domain.FieldError("tenant_id", apperr.ViolationRequired, "tenant_id is required")
	}
	if s.tx == nil || s.tenants == nil {
		return public.TenantLifecycleState{}, shared.NotConfigured("tenant repository")
	}
	now := s.clock.Now().UTC()
	var tenant public.Tenant
	err := db.SingleTenantRead(ctx, s.tx, tenantID.UUID(), func(rCtx context.Context, r db.Reader) error {
		var readErr error
		tenant, readErr = s.tenants.GetTenantByID(rCtx, r, tenantID)
		return readErr
	})
	if err != nil {
		if shared.HasCode(err, public.CodeTenantNotFound) {
			return public.TenantLifecycleState{
				Found:      false,
				TenantID:   tenantID,
				ResolvedAt: now,
			}, nil
		}
		return public.TenantLifecycleState{}, err
	}
	return public.TenantLifecycleState{
		Found:       true,
		TenantID:    tenant.ID,
		Status:      tenant.Status,
		Suspended:   tenant.IsSuspended(),
		SuspendedAt: cloneUTCTimePtr(tenant.SuspendedAt),
		DeleteAfter: cloneUTCTimePtr(tenant.DeleteAfter),
		ResolvedAt:  now,
	}, nil
}

// GetUserLifecycleState reads authoritative user lifecycle status from public.iam_users
// without querying credential/secret tables or requiring a customer bearer token.
func (s *Service) GetUserLifecycleState(ctx context.Context, userID public.UserID) (public.UserLifecycleState, error) {
	if userID.IsZero() {
		return public.UserLifecycleState{}, domain.FieldError("user_id", apperr.ViolationRequired, "user_id is required")
	}
	if (s.globalRead == nil && s.sessions == nil) || s.users == nil {
		return public.UserLifecycleState{}, shared.NotConfigured("user repository")
	}
	now := s.clock.Now().UTC()
	var user public.User
	err := s.readGlobal(ctx, func(rCtx context.Context, r db.GlobalReader) error {
		var readErr error
		user, readErr = s.users.GetUserByID(rCtx, r, userID)
		return readErr
	})
	if err != nil {
		if shared.HasCode(err, public.CodeUserNotFound) {
			return public.UserLifecycleState{
				Found:      false,
				UserID:     userID,
				ResolvedAt: now,
			}, nil
		}
		return public.UserLifecycleState{}, err
	}
	suspended := user.Status == public.UserSuspended
	var suspendedAt *time.Time
	if suspended && !user.UpdatedAt.IsZero() {
		t := user.UpdatedAt.UTC()
		suspendedAt = &t
	}
	return public.UserLifecycleState{
		Found:       true,
		UserID:      user.ID,
		Status:      user.Status,
		Suspended:   suspended,
		SuspendedAt: suspendedAt,
		ResolvedAt:  now,
	}, nil
}

func cloneUTCTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
