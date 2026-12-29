package clientconnector

import (
	"context"
	"strings"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	operationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
)

// ConnectResolver resolves a leased tool target into a connect intent and returns a post-mint lease verifier.
type ConnectResolver interface {
	ResolveConnect(ctx context.Context, target sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectRequest, func(context.Context) error, error)
}

// ConnectMinter mints a short-lived one-line connect command for an authorized agent connect intent.
type ConnectMinter interface {
	IssueAgentConnectCommand(ctx context.Context, req sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectCommand, error)
}

// NewConnectIssuer orchestrates lease resolution, connect command minting, and lease re-verification
// before returning a bearer enrollment command. A lost reply leaves the enrollment to expire; never retry.
func NewConnectIssuer(resolver ConnectResolver, minter ConnectMinter) sessionpub.WorkspaceConnectIssuer {
	if resolver == nil || minter == nil {
		return nil
	}
	return func(ctx context.Context, target sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectCommand, error) {
		intent, verify, err := resolver.ResolveConnect(ctx, target)
		if err != nil {
			return sessionpub.WorkspaceConnectCommand{}, err
		}
		cmd, err := minter.IssueAgentConnectCommand(ctx, intent)
		if err != nil {
			return sessionpub.WorkspaceConnectCommand{}, err
		}
		if err = verify(ctx); err != nil {
			return sessionpub.WorkspaceConnectCommand{}, err
		}
		return cmd, nil
	}
}

func (c client) IssueConnectCommand(ctx context.Context, req sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectCommand, error) {
	var empty sessionpub.WorkspaceConnectCommand
	if !req.ValidTarget() {
		return empty, invalidRequest()
	}
	target := &operationsv1.IssueConnectCommandRequest{
		TenantId: iampub.FormatTenantID(req.TenantID), SessionId: req.SessionID.String(),
		InstanceId: req.InstanceID, WorkerFence: req.WorkerFence,
	}
	res, err := c.rpc.IssueConnectCommand(outbound(ctx), target)
	if err != nil {
		return empty, rpcFailure(ctx, err, unavailable)
	}
	if !clean(res) || !proto.Equal(target, res.GetTarget()) || !clean(res.GetExpiresAt()) || !res.GetExpiresAt().IsValid() {
		return empty, unavailable()
	}
	cmd := sessionpub.WorkspaceConnectCommand{
		EnrollmentID: res.GetEnrollmentId(), Command: res.GetCommand(), ServerOrigin: res.GetServerOrigin(),
		ExpiresAt: res.GetExpiresAt().AsTime(), Name: res.GetName(),
	}
	if !validCommand(cmd) {
		return empty, unavailable()
	}
	return cmd, nil
}

func (h handler) IssueConnectCommand(ctx context.Context, req *operationsv1.IssueConnectCommandRequest) (*operationsv1.IssueConnectCommandResponse, error) {
	if info, ok := connect.CallInfoForServerContext(ctx); ok {
		info.ResponseHeader().Set("Cache-Control", "no-store")
	}
	tenant, tenantErr := iampub.ParseTenantID(req.GetTenantId())
	session, sessionErr := sessionpub.ParseSessionID(req.GetSessionId())
	target := sessionpub.WorkspaceConnectRequest{
		TenantID: tenant.UUID(), SessionID: session, InstanceID: req.GetInstanceId(), WorkerFence: req.GetWorkerFence(),
	}
	if err := checkRequest(ctx, req, tenantErr == nil && sessionErr == nil && target.ValidTarget()); err != nil {
		return nil, err
	}
	if h.issuer == nil {
		return nil, unavailable()
	}
	cmd, err := h.issuer(ctx, target)
	if err != nil {
		return nil, serviceFailure(err, unavailable)
	}
	if !validCommand(cmd) {
		return nil, unavailable()
	}
	return &operationsv1.IssueConnectCommandResponse{
		Target: req, EnrollmentId: cmd.EnrollmentID, Command: cmd.Command, ServerOrigin: cmd.ServerOrigin,
		ExpiresAt: timestamppb.New(cmd.ExpiresAt), Name: cmd.Name,
	}, nil
}

func validCommand(cmd sessionpub.WorkspaceConnectCommand) bool {
	return cmd.EnrollmentID != "" && cmd.ServerOrigin != "" && !cmd.ExpiresAt.IsZero() &&
		(strings.Contains(cmd.Command, cmd.ServerOrigin+"/connect.sh") || strings.Contains(cmd.Command, cmd.ServerOrigin+"/connect.ps1")) && !strings.ContainsAny(cmd.Command, "\r\n\x00")
}
