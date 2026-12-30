package clientconnector

import (
	"context"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	operationsv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/operations/v1"
	"github.com/felinics/memoh/v2/cli/connectcommand"
	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
)

// ConnectResolver resolves a leased tool target into a connect intent and returns a post-check lease verifier.
type ConnectResolver interface {
	ResolveConnect(ctx context.Context, target sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectRequest, func(context.Context) error, error)
}

// ConnectMinter builds secret-free npm install-and-setup instructions for an authorized agent connect intent.
type ConnectMinter interface {
	IssueAgentConnectCommand(ctx context.Context, req sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectCommand, error)
}

// NewConnectIssuer orchestrates lease resolution, secret-free command formatting, and lease re-verification.
// It rejects any response containing enrollment metadata or a command that does not match the authoritative intent.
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
		if !validIntentCommand(cmd, intent) {
			return sessionpub.WorkspaceConnectCommand{}, unavailable()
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
	if !clean(res) || !proto.Equal(target, res.GetTarget()) {
		return empty, unavailable()
	}
	// Reject legacy peers that still populate deprecated enrollment fields.
	if hasDeprecatedConnectFields(res) {
		return empty, unavailable()
	}
	cmd := sessionpub.WorkspaceConnectCommand{
		Command: res.GetCommand(), ServerOrigin: res.GetServerOrigin(), Name: res.GetName(),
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
		Target: req, Command: cmd.Command, ServerOrigin: cmd.ServerOrigin, Name: cmd.Name,
	}, nil
}

func hasDeprecatedConnectFields(res *operationsv1.IssueConnectCommandResponse) bool {
	msg := res.ProtoReflect()
	fields := msg.Descriptor().Fields()
	enrollmentField := fields.ByName("enrollment_id")
	expiresField := fields.ByName("expires_at")
	return enrollmentField == nil || expiresField == nil || msg.Has(enrollmentField) || msg.Has(expiresField)
}

func validIntentCommand(cmd sessionpub.WorkspaceConnectCommand, intent sessionpub.WorkspaceConnectRequest) bool {
	if !validCommand(cmd) {
		return false
	}
	expected, err := connectcommand.Format(cmd.ServerOrigin, intent.Workdir, false, intent.PowerShell)
	return err == nil && cmd.Command == expected
}

func validCommand(cmd sessionpub.WorkspaceConnectCommand) bool {
	if cmd.EnrollmentID != "" || !cmd.ExpiresAt.IsZero() {
		return false
	}
	if connectcommand.HasDisallowedControl(cmd.Name) || connectcommand.ContainsSecretMarker(cmd.Name) {
		return false
	}
	return connectcommand.VerifyExact(cmd.ServerOrigin, cmd.Command, false)
}
