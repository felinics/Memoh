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

func clientExecutionAccess(tenant uuid.UUID, revision int64) shared.ForwardAccess {
	actor := uuid.NewV7()
	return shared.ForwardAccess{
		Tenant: tenant, Principal: actor, Revision: revision,
		Scope: domain.Caller{MemberID: actor, Session: true},
	}
}

func TestForwardedOutputRequiresMatchingRouteAndRange(t *testing.T) {
	t.Parallel()
	req := process.ReadOutputRequest{
		TenantID: uuid.NewV7(), WorkspaceID: public.NewWorkspaceID(), ExecutionID: domain.NewExecutionID(),
		CredentialID: domain.NewCredentialID(), BootSequence: 3, Offset: 7, Limit: 2,
	}
	route := shared.Route{Holder: uuid.NewV7(), Credential: req.CredentialID, Start: req.BootSequence, Epoch: 4}
	access := clientExecutionAccess(req.TenantID, 5)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ordinary := req
	req = req.WithClientAccess(ctx, access)
	if got, ok := req.ClientAccess(); !ok || got != access {
		t.Fatal("missing access for the original range")
	}
	forwarder := Forwarder{Base: &shared.Base{}}
	for _, tc := range []struct {
		name   string
		change func(*shared.Route)
		want   error
	}{
		{"missing holder", func(r *shared.Route) { r.Holder = uuid.Nil() }, process.ErrNotConnected},
		{"missing epoch", func(r *shared.Route) { r.Epoch = 0 }, process.ErrNotConnected},
		{"zero credential", func(r *shared.Route) { r.Credential = domain.CredentialID{} }, process.ErrNotConnected},
		{"changed credential", func(r *shared.Route) { r.Credential = domain.NewCredentialID() }, process.ErrBootChanged},
		{"older route", func(r *shared.Route) { r.Start-- }, process.ErrBootChanged},
		{"newer boot", func(r *shared.Route) { r.Start++ }, process.ErrBootChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := route
			tc.change(&target)
			got, err := forwarder.ReadOutput(ctx, target, req)
			if !errors.Is(err, tc.want) || len(got.Data) != 0 || got.NextOffset != 0 {
				t.Fatalf("read returned %v, want %v and no output", err, tc.want)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		change func(*process.ReadOutputRequest)
	}{
		{"other execution", func(r *process.ReadOutputRequest) { r.ExecutionID = domain.NewExecutionID() }},
		{"other offset", func(r *process.ReadOutputRequest) { r.Offset++ }},
		{"wider range", func(r *process.ReadOutputRequest) { r.Limit++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := req
			tc.change(&other)
			got, err := forwarder.ReadOutput(ctx, route, other)
			_ = apperrtest.RequireCode(t, err, authctx.CodeUnauthenticated)
			if len(got.Data) != 0 || got.NextOffset != 0 {
				t.Fatal("delivered output outside the bound range")
			}
		})
	}
	_, err := forwarder.ReadOutput(ctx, route, ordinary)
	_ = apperrtest.RequireCode(t, err, authctx.CodeUnauthenticated)
	cancel()
	_, err = forwarder.ReadOutput(t.Context(), route, req)
	_ = apperrtest.RequireCode(t, err, authctx.CodeUnauthenticated)
}
