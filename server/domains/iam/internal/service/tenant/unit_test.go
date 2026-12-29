package tenant_test

import (
	"testing"
	"time"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/service/tenant"
	"github.com/felinics/memoh/v2/server/domains/iam/internal/store"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
)

func TestSingleTenantScanExpiredPendingDeletionTenantsSkipsWithoutCrossRead(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	st := store.New()

	singleSvc := tenant.New(tenant.Deps{
		Store: st,
		Clock: shared.NewClock(func() time.Time { return now }),
		Settings: shared.CustomerSettings{
			TenancyMode: public.TenancyModeSingle,
		},
	})
	ids, next, hasMore, err := singleSvc.ScanExpiredPendingDeletionTenants(t.Context(), now, domain.TenantPurgeCursor{}, 50)
	if err != nil || len(ids) != 0 || hasMore || !next.DeleteAfter.IsZero() {
		t.Fatalf("single-tenant scan without cross-tenant reader = (%v, %+v, %v, %v), want empty nil error", ids, next, hasMore, err)
	}

	multiSvc := tenant.New(tenant.Deps{
		Store: st,
		Clock: shared.NewClock(func() time.Time { return now }),
		Settings: shared.CustomerSettings{
			TenancyMode: public.TenancyModeMulti,
		},
	})
	multiIDs, _, multiMore, err := multiSvc.ScanExpiredPendingDeletionTenants(t.Context(), now, domain.TenantPurgeCursor{}, 50)
	_ = apperrtest.RequireError(t, err, apperr.KindInternal, public.CodeStoreFailed)
	if len(multiIDs) != 0 || multiMore {
		t.Fatalf("multi-tenant scan error result = (%v, %v), want empty/false", multiIDs, multiMore)
	}
}

func TestTenantPreDBValidationAndSingleTenantGuards(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	st := store.New()
	singleSvc := tenant.New(tenant.Deps{
		Store: st,
		Clock: shared.NewClock(func() time.Time { return now }),
		Settings: shared.CustomerSettings{
			TenancyMode:         public.TenancyModeSingle,
			TenantDeletionGrace: 7 * 24 * time.Hour,
		},
	})
	actor := public.TenantActor{TenantID: public.NewTenantID(), ActorID: public.NewUserID()}

	// Single-tenant mode blocks multi-tenant lifecycle operations before touching DB.
	_, err := singleSvc.CreateTenant(t.Context(), public.CreateTenantInput{OwnerID: actor.ActorID, Slug: "extra", DisplayName: "Extra"})
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeSingleTenantMode)
	err = singleSvc.LeaveTenant(t.Context(), actor)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeSingleTenantMode)
	_, err = singleSvc.ScheduleTenantDeletion(t.Context(), actor)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeSingleTenantMode)
	_, err = singleSvc.RestoreTenant(t.Context(), actor)
	_ = apperrtest.RequireError(t, err, apperr.KindPrecondition, public.CodeSingleTenantMode)

	// Multi-tenant pre-DB validation: blank display_name when auto-generating slug, zero IDs, nil transactor fail-closed.
	multiSvc := tenant.New(tenant.Deps{
		Store: st,
		Clock: shared.NewClock(func() time.Time { return now }),
		Settings: shared.CustomerSettings{
			TenancyMode: public.TenancyModeMulti,
		},
	})
	_, err = multiSvc.CreateTenant(t.Context(), public.CreateTenantInput{OwnerID: actor.ActorID, DisplayName: "   "})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	_, err = multiSvc.IsTenantMember(t.Context(), public.TenantID{}, actor.ActorID)
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	_, err = multiSvc.FilterActiveTenantMembers(t.Context(), public.TenantID{}, []public.UserID{actor.ActorID})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)
	if got, emptyErr := multiSvc.FilterActiveTenantMembers(t.Context(), actor.TenantID, []public.UserID{{}}); emptyErr != nil || len(got) != 0 {
		t.Fatalf("FilterActiveTenantMembers(zero-only) = (%v, %v), want (empty, nil)", got, emptyErr)
	}
	_, err = multiSvc.IsTenantMember(t.Context(), actor.TenantID, public.UserID{})
	_ = apperrtest.RequireError(t, err, apperr.KindInvalidInput, public.CodeInvalidInput)

	unconfigured := tenant.New(tenant.Deps{})
	if _, err = unconfigured.IsTenantMember(t.Context(), actor.TenantID, actor.ActorID); err == nil {
		t.Fatal("expected fail-closed error when transactor is nil")
	}
	if _, err = unconfigured.FilterActiveTenantMembers(t.Context(), actor.TenantID, []public.UserID{actor.ActorID}); err == nil {
		t.Fatal("expected fail-closed error when transactor is nil for FilterActiveTenantMembers")
	}
}
