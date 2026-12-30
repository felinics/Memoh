package authority

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/agentsession/internal/store"
	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	llm "github.com/felinics/memoh/v2/server/domains/agentsession/public/llmprovider"
	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

// ResolveACP verifies the live session binding, ACP provider target, and worker lease,
// recovering actor, directory, command, and arguments strictly from committed state.
// The returned check confirms that the original lease remains active without failing
// solely because normal session commits advance CommitSeq.
func (r *Resolver) ResolveACP(ctx context.Context, target public.ACPOpenRequest) (public.ACPOpenRequest, func(context.Context) error, error) {
	bindingReq, expectedProviderID, expectedFence, err := parseACPTarget(target)
	if err != nil {
		return public.ACPOpenRequest{}, nil, err
	}
	verified, err := r.verifyBinding(ctx, bindingReq, func(_ context.Context, _ db.Reader, snapshot store.TurnSnapshotResult) error {
		settings, ok := snapshot.Settings.Payload.(domain.LlmSettingsSnapshotPayload)
		if !snapshot.HasSettings || !ok || settings.Protocol != llm.ProtocolACP || settings.ProviderID != expectedProviderID ||
			snapshot.Session.TurnClock != expectedFence.TurnClock || snapshot.Session.RevertClock != expectedFence.RevertClock {
			return denied()
		}
		return nil
	})
	if err != nil {
		return public.ACPOpenRequest{}, nil, err
	}
	// Read the provider under the verified session owner after verifyBinding closes its
	// read transaction so tenant-role RLS enforces per-user provider visibility.
	var providerView store.ProviderView
	if err = db.WithinTenantActorRead(ctx, r.pool, bindingReq.TenantID, verified.owner.ActorID, func(txCtx context.Context, reader db.Reader) error {
		var loadErr error
		providerView, loadErr = r.store.GetProvider(txCtx, reader, bindingReq.TenantID, expectedProviderID)
		if ae, isAppErr := errors.AsType[*apperr.Error](loadErr); isAppErr && ae.Kind == apperr.KindNotFound {
			return denied()
		}
		return loadErr
	}); err != nil {
		return public.ACPOpenRequest{}, nil, err
	}
	resolved, err := buildACPOpenRequest(bindingReq, expectedProviderID, verified, providerView)
	if err != nil {
		return public.ACPOpenRequest{}, nil, err
	}
	// Recheck the original session snapshot and lease before opening the stream.
	if err = r.leaseCheck(verified.session, verified.owner, bindingReq.WorkerFence)(ctx); err != nil {
		return public.ACPOpenRequest{}, nil, err
	}
	return resolved, r.acpLeaseCheck(verified.session, verified.owner, bindingReq.WorkerFence), nil
}

func parseACPTarget(target public.ACPOpenRequest) (public.BindingRequest, llm.ProviderID, domain.SessionFence, error) {
	bindingReq := public.BindingRequest{
		TenantID:    target.TenantID,
		SessionID:   target.SessionID,
		WorkspaceID: target.WorkspaceID,
		WorkerFence: target.WorkerFence,
	}
	if !bindingReq.Valid() || target.ExpectedTurnClock < 0 || target.ExpectedRevertClock < 0 {
		return public.BindingRequest{}, llm.ProviderID{}, domain.SessionFence{}, denied()
	}
	providerID, err := llm.ParseProviderID(target.ExpectedProviderID)
	if err != nil {
		return public.BindingRequest{}, llm.ProviderID{}, domain.SessionFence{}, denied()
	}
	return bindingReq, providerID, domain.SessionFence{
		TurnClock:   target.ExpectedTurnClock,
		RevertClock: target.ExpectedRevertClock,
	}, nil
}

func buildACPOpenRequest(
	bindingReq public.BindingRequest,
	expectedProviderID llm.ProviderID,
	verified verifiedBinding,
	view store.ProviderView,
) (public.ACPOpenRequest, error) {
	if view.TenantID != bindingReq.TenantID || view.ID != expectedProviderID {
		return public.ACPOpenRequest{}, denied()
	}
	acpCfg, err := shared.ResolveACPProviderConfig(view, verified.owner.ActorID)
	if err != nil {
		return public.ACPOpenRequest{}, err
	}
	wsID, err := workspace.ParseWorkspaceID(acpCfg.EnvironmentID)
	if err != nil || wsID != bindingReq.WorkspaceID {
		return public.ACPOpenRequest{}, denied()
	}
	if strings.TrimSpace(acpCfg.Command) == "" || strings.ContainsRune(acpCfg.Command, 0) ||
		slices.ContainsFunc(acpCfg.Args, func(arg string) bool { return strings.ContainsRune(arg, 0) }) {
		return public.ACPOpenRequest{}, denied()
	}
	dir := "."
	if strings.TrimSpace(verified.directory) != "" {
		dir = verified.directory
	}
	return public.ACPOpenRequest{
		TenantID:            verified.session.TenantID,
		ActorID:             verified.owner.ActorID,
		SessionID:           verified.session.ID,
		WorkspaceID:         bindingReq.WorkspaceID,
		Directory:           dir,
		Command:             acpCfg.Command,
		Args:                slices.Clone(acpCfg.Args),
		WorkerFence:         bindingReq.WorkerFence,
		ExpectedProviderID:  expectedProviderID.String(),
		ExpectedTurnClock:   verified.session.TurnClock,
		ExpectedRevertClock: verified.session.RevertClock,
	}, nil
}

func (r *Resolver) acpLeaseCheck(session domain.Session, owner store.TurnOwner, workerFence string) func(context.Context) error {
	// Omit CommitSeq so normal commits within the same turn do not break the active ACP stream.
	fence := domain.Session{
		TenantID: session.TenantID, ID: session.ID,
		TurnClock: session.TurnClock, RevertClock: session.RevertClock,
	}
	return func(ctx context.Context) error {
		err := r.pool.WithinTenantRead(ctx, fence.TenantID, func(ctx context.Context, reader db.Reader) error {
			baseline, readErr := r.store.GetSessionBaseline(ctx, reader, fence.TenantID, fence.ID)
			if readErr != nil {
				return readErr
			}
			if !baseline.Exists || !baseline.TurnOpen ||
				baseline.TurnClock != fence.TurnClock ||
				baseline.RevertClock != fence.RevertClock ||
				workerFence == "" ||
				baseline.LeaseTokenHash != workerFence {
				return denied()
			}
			return nil
		})
		if err != nil {
			return authorityError(err)
		}
		return authorityError(r.turns.VerifyTurnLease(ctx, owner))
	}
}
