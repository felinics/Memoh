package link

import (
	"context"
	"errors"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1/forwardingv1connect"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/routing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

const (
	deniedBeforeClaim = "spawn_denied_before_claim"
	failedStart       = "failed_spawn_attempt"
)

// Forwarder sends to a configured peer. It can reject a stale assignment
// before a spawn but cannot discover a replacement.
type Forwarder struct {
	Base         *shared.Base
	Keyring      *crypto.Keyring
	RouteCurrent func(context.Context, uuid.UUID, public.WorkspaceID, shared.Route) bool
	Peers        map[uuid.UUID]forwardingv1connect.HolderServiceClient
	StreamPeers  map[uuid.UUID]forwardingv1connect.HolderServiceClient
}

// HolderRPC serves one holder on an explicitly configured internal listener.
type HolderRPC struct {
	Nodes    *Nodes
	Routes   routing.Table
	Receiver HolderReceiver

	// Optional test seams; nil in production (defaults to Routes.Lookup and Receiver.Executions.CheckLinkTarget).
	routeLookup func(context.Context, uuid.UUID, public.WorkspaceID) (shared.Route, bool, error)
	checkTarget func(context.Context, shared.ForwardAccess, shared.OperationTarget) (domain.Execution, error)
	openBridge  func(context.Context, *serverConn, sessionpub.ACPOpenRequest, ACPToolOptions) (sessionpub.ACPSession, error)
}

// HasPeer checks the fixed peer list, not the workspace's current location.
func (s Forwarder) HasPeer(holder uuid.UUID) bool { return s.Peers[holder] != nil }

// ForwardSpawn checks the chosen route without redirecting the command.
func (s Forwarder) ForwardSpawn(ctx context.Context, target shared.Route, workspace public.WorkspaceID, job shared.ForwardedSpawn) (bool, error) {
	peer := s.Peers[target.Holder]
	if peer == nil || !target.ValidForward() || s.RouteCurrent == nil || !s.RouteCurrent(ctx, job.TenantID, workspace, target) {
		return false, process.ErrNotSent
	}
	req, err := SealSpawn(s.Keyring, target, workspace, job)
	if err != nil {
		return false, process.ErrCommandUnreadable
	}
	if job.ExpiresAt <= clockNow(s.Base).UnixMilli() || ctx.Err() != nil {
		return false, process.ErrNotSent
	}
	reply, err := peer.ForwardSpawn(ctx, req)
	if job.ExpiresAt <= clockNow(s.Base).UnixMilli() {
		return true, public.ErrOutcomeUnknown
	}
	if err == nil && confirmedSpawn(s.Keyring, reply, job, spawnBinding(target, workspace, job)) {
		return true, nil
	}
	return forwardedSpawnFailure(err, job.ExecutionID)
}

func clockNow(base *shared.Base) time.Time {
	if base != nil && base.Now != nil {
		return base.Now()
	}
	return time.Now().UTC()
}

// Only the holder's explicit verdict for this attempt can rule out a
// claim. Neither an offline status nor a local transport error does so.
func forwardedSpawnFailure(err error, execution domain.ExecutionID) (bool, error) {
	rpcErr, ok := errors.AsType[*connect.Error](err)
	if !ok || !rpcErr.IsRemote() {
		return true, public.ErrOutcomeUnknown
	}
	if detail, ok := rpckit.ExtractErrorDetail(rpcErr); ok {
		switch {
		case rpcErr.Code() == connect.CodePermissionDenied && detail.GetCode() == authctx.CodeForbidden && detail.GetMetadata()[deniedBeforeClaim] == execution.String():
			return false, errors.Join(process.ErrNotSent, shared.Forbidden())
		case rpcErr.Code() == connect.CodeFailedPrecondition && detail.GetCode() == public.CodeStartFailed && detail.GetMetadata()[failedStart] == execution.String():
			return true, public.ErrStartFailed
		}
	}
	return true, public.ErrOutcomeUnknown
}

// RegisterInternal requires the internal plane's workload interceptor. The
// shared token authenticates membership only, not a particular sending peer.
func (s HolderRPC) RegisterInternal(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	sd := forwardingv1.File_memoh_workspace_forwarding_v1_forwarding_proto.Services().ByName("HolderService")
	reg.MountRouter(router, sd, func(server *connect.Server) {
		forwardingv1connect.RegisterHolderServiceHandler(server, s)
	})
}

// ForwardSpawn rejects stale routing hints even if the holder still has a
// working socket. HolderReceiver then validates the claim and the exact socket.
func (s HolderRPC) ForwardSpawn(ctx context.Context, req *forwardingv1.ForwardSpawnRequest) (*forwardingv1.ForwardSpawnResponse, error) {
	target, workspace, valid := decodeTarget(req.GetTarget())
	if !valid {
		return nil, apperr.FieldError(public.CodeInvalidInput, "invalid spawn target", "request", apperr.ViolationInvalidFormat, "a complete connection identity is required")
	}
	job, sealed := spawnHeader(req)
	if !sealed {
		return nil, apperr.FieldError(public.CodeInvalidInput, "invalid forwarded spawn", "sealed_command", apperr.ViolationInvalidFormat, "a sealed command is required")
	}
	unavailable := apperr.New(apperr.KindPrecondition, public.CodeDaemonFailed, "spawn target is unavailable")
	if !s.accepts(target) {
		return nil, unavailable
	}
	current, found, err := s.Routes.Lookup(ctx, job.TenantID, workspace)
	if err != nil {
		return nil, apperr.New(apperr.KindPrecondition, public.CodeDaemonFailed, "spawn route lookup failed")
	}
	if !found || current != target {
		return nil, unavailable
	}
	if err = s.Receiver.ForwardSpawn(ctx, target, workspace, req); err != nil {
		if errors.Is(err, process.ErrSpawnClaimDenied) {
			return nil, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "spawn denied before claim").WithField(deniedBeforeClaim, job.ExecutionID.String())
		}
		if errors.Is(err, public.ErrStartFailed) {
			return nil, apperr.New(apperr.KindPrecondition, public.CodeStartFailed, "command failed to start").WithField(failedStart, job.ExecutionID.String())
		}
		if errors.Is(err, process.ErrNotConnected) || errors.Is(err, process.ErrCommandUnreadable) {
			return nil, unavailable
		}
		return nil, apperr.New(apperr.KindPrecondition, public.CodeOutcomeUnknown, "spawn delivery was not confirmed")
	}
	reply, err := spawnReceipt(s.Receiver.Keyring, job, spawnBinding(target, workspace, job))
	if err != nil {
		return nil, unavailable
	}
	return reply, nil
}

func (s HolderRPC) accepts(r shared.Route) bool {
	return s.Routes.Client != nil && r.Holder == s.Receiver.Holder
}
