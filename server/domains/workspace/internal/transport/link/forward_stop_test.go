package link

import (
	"context"
	"errors"
	"testing"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
)

func TestForwardedStopRequiresMatchingRouteAndOperation(t *testing.T) {
	t.Parallel()
	req := process.KillRequest{
		TenantID: uuid.NewV7(), WorkspaceID: public.NewWorkspaceID(), ExecutionID: domain.NewExecutionID(),
		CredentialID: domain.NewCredentialID(), BootSequence: 3,
	}
	route := shared.Route{Holder: uuid.NewV7(), Credential: req.CredentialID, Start: req.BootSequence, Epoch: 4}
	access := clientExecutionAccess(req.TenantID, 7)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ordinary := req
	req = req.WithClientAccess(ctx, access)
	f := Forwarder{Base: &shared.Base{}}
	bound, ok := req.ClientAccess()
	if !ok || bound != access {
		t.Fatal("stop lost the original access revision")
	}
	var err error
	if err = f.Kill(ctx, route, req); !errors.Is(err, process.ErrNotConnected) {
		t.Fatalf("expected a missing peer, got %v", err)
	}
	other := route
	other.Start++
	if err = f.Kill(ctx, other, req); !errors.Is(err, process.ErrBootChanged) {
		t.Fatalf("stop followed a replacement boot: %v", err)
	}
	other = route
	other.Credential = domain.NewCredentialID()
	if err = f.Kill(ctx, other, req); !errors.Is(err, process.ErrBootChanged) {
		t.Fatalf("stop followed a replacement credential: %v", err)
	}
	read := process.ReadOutputRequest{
		TenantID: req.TenantID, WorkspaceID: req.WorkspaceID, ExecutionID: req.ExecutionID,
		BootSequence: req.BootSequence, CredentialID: req.CredentialID, Limit: 1,
	}
	_, err = f.ReadOutput(ctx, route, read)
	_ = apperrtest.RequireCode(t, err, authctx.CodeUnauthenticated)
	_ = apperrtest.RequireCode(t, f.Kill(ctx, route, ordinary), authctx.CodeUnauthenticated)
	otherReq := req
	otherReq.ExecutionID = domain.NewExecutionID()
	_ = apperrtest.RequireCode(t, f.Kill(ctx, route, otherReq), authctx.CodeUnauthenticated)
	cancel()
	_ = apperrtest.RequireCode(t, f.Kill(t.Context(), route, req), authctx.CodeUnauthenticated)
}
