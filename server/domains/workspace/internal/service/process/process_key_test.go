package process

import (
	"errors"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
)

func processWithoutStore(enabled bool) *Service {
	base := shared.New(shared.Deps{Flags: flags.NewStore(nil, []flags.ReleaseRule{{
		Key: shared.FlagEnabled, Scope: flags.ScopeTenant, Enabled: enabled, RolloutBasisPt: flags.MaxRolloutBasisPoints,
	}})})
	return New(Dependencies{Base: base})
}

func TestGetProcessRequiresUseScopeBeforeLookup(t *testing.T) {
	t.Parallel()
	key := spi.ProcessKey{WorkspaceID: public.NewWorkspaceID(), ExecutionID: public.NewExecutionID()}
	user, tenant := uuid.NewV7(), uuid.NewV7()
	member := authctxtest.Customer(user, tenant, public.PermUse)
	suspended := member
	suspended.TenantSuspended = true
	for _, tc := range []struct {
		ac      authctx.AuthContext
		enabled bool
		code    string
	}{
		{member, false, public.CodeFeatureBlocked},
		{suspended, true, authctx.CodeForbidden},
		{authctxtest.Customer(user, tenant, public.PermConnect), true, authctx.CodeForbidden},
		{authctxtest.Machine(user, tenant, authctx.CredentialMachine, public.PermUse), true, authctx.CodeForbidden},
		{authctxtest.Machine(user, tenant, authctx.CredentialPAT, public.PermUse), true, authctx.CodeForbidden},
		{authctxtest.Machine(user, tenant, authctx.CredentialTenantAPIKey, public.PermUse), true, authctx.CodeForbidden},
	} {
		ctx := authctx.WithContext(t.Context(), tc.ac)
		info, err := processWithoutStore(tc.enabled).GetProcess(ctx, key)
		_ = apperrtest.RequireCode(t, err, tc.code)
		if info != (spi.ProcessInfo{}) {
			t.Fatal("denied caller received process evidence")
		}
	}
}

func TestGetProcessRequiresStoredEvidenceEvenWithUse(t *testing.T) {
	t.Parallel()
	svc := processWithoutStore(true)
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), uuid.NewV7(), public.PermUse)
	workspace, id := public.NewWorkspaceID(), public.NewExecutionID()
	for _, key := range []spi.ProcessKey{{WorkspaceID: workspace}, {ExecutionID: id}} {
		if info, err := svc.GetProcess(ctx, key); !errors.Is(err, public.ErrProcessNotFound) || info != (spi.ProcessInfo{}) {
			t.Fatal("incomplete process key reached persistence", err)
		}
	}
	// A well-formed ID without persistence fails closed before reading Redis.
	info, err := svc.GetProcess(ctx, spi.ProcessKey{WorkspaceID: workspace, ExecutionID: id})
	_ = apperrtest.RequireCode(t, err, public.CodeStoreFailed)
	if info != (spi.ProcessInfo{}) {
		t.Fatal("an execution ID alone produced process evidence")
	}
}
