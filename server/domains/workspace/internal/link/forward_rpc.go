package link

import (
	"context"
	"encoding/json/v2"
	"errors"
	"uuid"

	"connectrpc.com/connect/v2"

	forwardingv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1/forwardingv1connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// SpawnForwarder selects an already configured client by holder ID. Neither
// a route nor a command can supply an address or cause a second delivery attempt.
type SpawnForwarder struct {
	Routes RedisRoutes
	Peers  map[uuid.UUID]forwardingv1connect.SpawnServiceClient
}

// SpawnRPC serves one holder on an explicitly configured internal listener.
type SpawnRPC struct {
	Routes   RedisRoutes
	Receiver SpawnReceiver
}

// Resolve selects a trusted peer before any command is sealed.
func (s SpawnForwarder) Resolve(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID) (Route, error) {
	if s.Routes.Client == nil {
		return Route{}, errNotConfigured
	}
	target, found, err := s.Routes.Lookup(ctx, tenant, workspace)
	if err != nil {
		return Route{}, err
	}
	if !found || s.Peers[target.Holder] == nil {
		return Route{}, process.ErrNotConnected
	}
	return target, nil
}

// ForwardSpawn checks the chosen route without redirecting the command.
func (s SpawnForwarder) ForwardSpawn(ctx context.Context, target Route, workspace public.WorkspaceID, job shared.ForwardedSpawn) (bool, error) {
	current, err := s.Resolve(ctx, job.TenantID, workspace)
	if err != nil || current != target {
		return false, process.ErrNotSent
	}
	peer := s.Peers[target.Holder]
	raw, err := json.Marshal(job)
	if err != nil || job.Command.IsZero() {
		return false, process.ErrCommandUnreadable
	}
	_, err = peer.ForwardSpawn(ctx, &forwardingv1.ForwardSpawnRequest{
		HolderId: target.Holder.String(), WorkspaceId: workspace.String(), CredentialId: target.Credential.String(),
		StartSequence: target.Start, Epoch: target.Epoch, SealedCommandJson: raw,
	})
	if detail, ok := rpckit.ExtractErrorDetail(err); ok {
		switch detail.GetCode() {
		case public.CodeStartFailed:
			return true, public.ErrStartFailed
		case public.CodeWorkspaceOffline:
			return true, process.ErrNotSent
		}
	}
	return true, err
}

// RegisterInternal requires the internal plane's workload interceptor. The
// shared token authenticates membership only, not a particular sending peer.
func (s SpawnRPC) RegisterInternal(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	sd := forwardingv1.File_memoh_workspace_forwarding_v1_forwarding_proto.Services().ByName("SpawnService")
	reg.MountRouter(router, sd, func(server *connect.Server) {
		forwardingv1connect.RegisterSpawnServiceHandler(server, s)
	})
}

// ForwardSpawn rejects stale routing hints even if the holder still has a
// working socket. SpawnReceiver then validates the claim and the exact socket.
func (s SpawnRPC) ForwardSpawn(ctx context.Context, req *forwardingv1.ForwardSpawnRequest) (*forwardingv1.ForwardSpawnResponse, error) {
	target, workspace, valid := decodeSpawnTarget(req)
	if !valid {
		return nil, apperr.FieldError(public.CodeInvalidInput, "invalid spawn target", "request", apperr.ViolationInvalidFormat, "a complete connection identity is required")
	}
	job, sealed := decodeSpawnCommand(req.GetSealedCommandJson())
	if !sealed {
		return nil, apperr.FieldError(public.CodeInvalidInput, "invalid forwarded spawn", "sealed_command_json", apperr.ViolationInvalidFormat, "a sealed command is required")
	}
	unavailable := apperr.New(apperr.KindPrecondition, public.CodeDaemonFailed, "spawn target is unavailable")
	if s.Routes.Client == nil || target.Holder != s.Receiver.Holder {
		return nil, unavailable
	}
	current, found, err := s.Routes.Lookup(ctx, job.TenantID, workspace)
	if err != nil {
		return nil, apperr.New(apperr.KindPrecondition, public.CodeDaemonFailed, "spawn route lookup failed")
	}
	if !found || current != target {
		return nil, unavailable
	}
	if err = s.Receiver.ForwardSpawn(ctx, target, workspace, job); err != nil {
		if errors.Is(err, process.ErrNotSent) {
			return nil, apperr.New(apperr.KindPrecondition, public.CodeWorkspaceOffline, "connection closed before startup")
		}
		if errors.Is(err, public.ErrStartFailed) {
			return nil, apperr.New(apperr.KindPrecondition, public.CodeStartFailed, "command failed to start")
		}
		if errors.Is(err, process.ErrNotConnected) || errors.Is(err, process.ErrCommandUnreadable) {
			return nil, unavailable
		}
		return nil, apperr.New(apperr.KindPrecondition, public.CodeOutcomeUnknown, "spawn delivery was not confirmed")
	}
	return &forwardingv1.ForwardSpawnResponse{}, nil
}

func decodeSpawnTarget(req *forwardingv1.ForwardSpawnRequest) (Route, public.WorkspaceID, bool) {
	holder, holderErr := uuid.Parse(req.GetHolderId())
	workspace, workspaceErr := public.ParseWorkspaceID(req.GetWorkspaceId())
	credential, credentialErr := domain.ParseCredentialID(req.GetCredentialId())
	target := Route{Holder: holder, Credential: credential, Start: req.GetStartSequence(), Epoch: req.GetEpoch()}
	valid := holderErr == nil && holder != uuid.Nil() && workspaceErr == nil && credentialErr == nil && target.Start > 0 && target.Epoch > 0
	return target, workspace, valid
}

func decodeSpawnCommand(raw []byte) (shared.ForwardedSpawn, bool) {
	var job shared.ForwardedSpawn
	err := json.Unmarshal(raw, &job, json.RejectUnknownMembers(true))
	return job, err == nil && job.TenantID != uuid.Nil() && job.TerminalID != uuid.Nil() && !job.Command.IsZero()
}
