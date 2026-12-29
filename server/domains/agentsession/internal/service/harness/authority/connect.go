package authority

import (
	"context"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/harness/turncontrol"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

// ResolveConnect verifies an ordinary tool call. Enrollment can precede the
// first workspace binding, so it cannot require a bound directory or machine.
func (r *Resolver) ResolveConnect(ctx context.Context, req public.WorkspaceConnectRequest) (public.WorkspaceConnectRequest, func(context.Context) error, error) {
	var empty public.WorkspaceConnectRequest
	if !req.ValidTarget() {
		return empty, nil, denied()
	}
	snapshot, owner, err := r.readTurn(ctx, req.TenantID, req.SessionID, req.WorkerFence, nil)
	if err != nil {
		return empty, nil, err
	}
	intent, err := connectIntent(req, owner, snapshot)
	if err != nil {
		return empty, nil, err
	}
	if err = r.turns.VerifyTurnLease(ctx, owner); err != nil {
		return empty, nil, authorityError(err)
	}
	return intent, r.leaseCheck(snapshot.Session, owner, req.WorkerFence), nil
}

func connectIntent(req public.WorkspaceConnectRequest, owner store.TurnOwner, snapshot store.TurnSnapshotResult) (public.WorkspaceConnectRequest, error) {
	id, err := turncontrol.SessionID(req.TenantID, owner.ActorID, owner.ConversationID.String())
	if err != nil || id != req.SessionID || snapshot.Session.ID != id || snapshot.Session.TenantID != req.TenantID || !snapshot.Session.TurnOpen {
		return public.WorkspaceConnectRequest{}, denied()
	}
	for _, call := range snapshot.State.PendingCalls {
		if call.InstanceID != req.InstanceID || call.Kind != domain.PendingCallKindTool || call.Name != domain.WorkspaceConnectToolName || call.Validate() != nil {
			continue
		}
		args, parseErr := domain.ParseWorkspaceConnectArgs(call.Arguments)
		if parseErr != nil {
			return public.WorkspaceConnectRequest{}, denied()
		}
		req.ActorID, req.Name, req.Workdir = owner.ActorID, args.Name, args.Workdir
		req.PowerShell = args.PowerShell
		return req, nil
	}
	return public.WorkspaceConnectRequest{}, denied()
}
