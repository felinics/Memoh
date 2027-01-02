package provider

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/shared"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

func TestCheckEnvironmentManagedDoesNotBypassWhenCheckWorkspaceBindingIsNil(t *testing.T) {
	t.Parallel()
	tenantID := uuid.NewV7()
	memberID := uuid.NewV7()
	wsID := workspace.NewWorkspaceID()
	cfg := llm.ACPConfig{EnvironmentID: wsID.String(), Command: "/bin/sh"}

	managedCtx := authctx.WithContext(t.Context(), authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialMachine,
		TenantID:       tenantID,
		ActorID:        uuid.NewV7(),
	})
	managedCtx = shared.WithProviderActor(managedCtx, memberID)

	// 1. Both callbacks nil -> managed caller MUST be denied (never silently skipped).
	svcMissing := New(Options{}, Dependencies{})
	if err := svcMissing.checkEnvironment(managedCtx, cfg); err == nil {
		t.Fatal("checkEnvironment allowed managed caller when both binding callbacks are nil")
	} else if ae, ok := errors.AsType[*apperr.Error](err); !ok || ae.Kind != apperr.KindPermissionDenied {
		t.Fatalf("expected PermissionDenied, got %v", err)
	}

	// 2. Only CheckMemberWorkspaceBinding set (CheckWorkspaceBinding == nil) -> MUST call member callback.
	var gotTenant, gotMember uuid.UUID
	var gotWS workspace.WorkspaceID
	svcMemberOnly := New(Options{}, Dependencies{
		CheckMemberWorkspaceBinding: func(_ context.Context, tID, mID uuid.UUID, id workspace.WorkspaceID) error {
			gotTenant, gotMember, gotWS = tID, mID, id
			return nil
		},
	})
	if err := svcMemberOnly.checkEnvironment(managedCtx, cfg); err != nil {
		t.Fatalf("checkEnvironment with CheckMemberWorkspaceBinding only failed: %v", err)
	}
	if gotTenant != tenantID || gotMember != memberID || gotWS != wsID {
		t.Fatalf("member binding callback args = (%s, %s, %s), want (%s, %s, %s)", gotTenant, gotMember, gotWS, tenantID, memberID, wsID)
	}
}
