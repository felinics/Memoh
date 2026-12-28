package transport_test

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protowire"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/cli/toolcli"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type stubToolAuth struct {
	fn    func(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) (toolcli.Caller, error)
	calls int
}

func (s *stubToolAuth) AuthorizeToolRun(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID) (toolcli.Caller, error) {
	s.calls++
	return s.fn(ctx, tenant, ws, id)
}

func TestCustomerSpawnCannotRequestToolAccess(t *testing.T) {
	t.Parallel()
	id := public.NewWorkspaceID()
	member := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermUse)
	member.TenantStatus = string(iampub.TenantActive)
	member.SessionID = iampub.NewSessionID().String()
	member.CredentialID = member.SessionID
	if !new(pb.SpawnProcessRequest).ProtoReflect().Descriptor().ReservedRanges().Has(8) {
		t.Fatal("the retired customer opt-in must stay reserved")
	}
	retired := protowire.AppendVarint(protowire.AppendTag(nil, 8, protowire.VarintType), 1)
	pat := authctxtest.Machine(member.ActorID, member.TenantID, authctx.CredentialPAT, member.Permissions...)
	patID := iampub.NewPersonalAccessTokenID()
	pat.CredentialID = patID.String()
	keyID := iampub.NewTenantAPIKeyID()
	key := authctxtest.Machine(keyID.UUID(), member.TenantID, authctx.CredentialTenantAPIKey, member.Permissions...)
	key.CredentialID, key.CredentialIssuerID = keyID.String(), member.ActorID
	unscoped := member
	unscoped.Permissions = nil
	daemon := authctxtest.Machine(uuid.NewV7(), member.TenantID, authctx.CredentialMachine, public.PermConnect)
	toolCaller := authctxtest.Machine(uuid.NewV7(), member.TenantID, authctx.CredentialMachine, public.PermTool)
	for name, tc := range map[string]struct {
		caller    authctx.AuthContext
		principal uuid.UUID
	}{
		"session":        {member, member.ActorID},
		"daemon":         {daemon, uuid.Nil()},
		"tool only":      {toolCaller, uuid.Nil()},
		"personal token": {pat, patID.UUID()},
		"tenant key":     {key, keyID.UUID()},
		"no scope":       {unscoped, uuid.Nil()},
	} {
		t.Run(name, func(t *testing.T) {
			auth := staticAuth{httpkit.AuthResult{Context: tc.caller}}
			p := &processStub{info: spi.ProcessInfo{ProcessKey: testProcessKey(t, id)}}
			client := workspacev1connect.NewProcessControlServiceClient(customerClient(t, transport.NewHandler(&fakeService{}, p), auth))
			req := &pb.SpawnProcessRequest{WorkspaceId: id.String(), Script: "echo hi"}
			req.ProtoReflect().SetUnknown(retired)
			resp, err := client.SpawnProcess(t.Context(), req)
			if tc.principal == uuid.Nil() {
				rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
				if resp != nil || p.starts != 0 {
					t.Fatal("caller without workspace access reached dispatch")
				}
				return
			}
			want := public.CommandSpec{Script: "echo hi"}
			if err != nil || resp.GetOutcome() != operationOK || p.starts != 1 || !reflect.DeepEqual(p.spec, want) ||
				p.last.principal != tc.principal || p.last.tenant != tc.caller.TenantID || p.last.key.WorkspaceID != id {
				t.Fatalf("expected one ordinary spawn for the authenticated caller: starts=%d, err=%v", p.starts, err)
			}
		})
	}
}

func TestToolServiceRunEnforcesBindingAndRechecksAtDelivery(t *testing.T) {
	t.Parallel()
	tenantID := iampub.NewTenantID()
	wsID := public.NewWorkspaceID()
	execID := public.NewExecutionID()
	memberID := uuid.NewV7()
	toolAC := authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialMachine,
		CredentialID:   transport.ToolCredentialIDPrefix + execID.String(),
		ActorID:        execID.UUID(),
		TenantID:       tenantID.UUID(),
		TenantStatus:   string(iampub.TenantActive),
		Permissions:    []authctx.Permission{public.PermTool},
	}
	caller := toolcli.Caller{
		TenantID: tenantID.UUID(), WorkspaceID: wsID.UUID(), ExecutionID: execID.UUID(),
		PrincipalID: memberID, MemberID: memberID, Origin: "session",
	}
	validReq := func() *pb.RunRequest {
		return &pb.RunRequest{
			TenantId: tenantID.String(), WorkspaceId: wsID.String(), ExecutionId: execID.String(),
			Args: []string{"list"},
		}
	}

	t.Run("succeeds with two authorization checks", func(t *testing.T) {
		authz := &stubToolAuth{fn: func(_ context.Context, gotTenant uuid.UUID, gotWS public.WorkspaceID, gotID domain.ExecutionID) (toolcli.Caller, error) {
			if gotTenant != tenantID.UUID() || gotWS != wsID || gotID != execID {
				t.Fatal("authorizer saw mismatched scope")
			}
			return caller, nil
		}}
		h := transport.NewHandler(&fakeService{}, nil)
		h.SetToolAuthorizer(authz)
		client := workspacev1connect.NewToolServiceClient(customerClient(t, h, authenticatedAuth(toolAC)))
		resp, err := client.Run(t.Context(), validReq())
		if err != nil || authz.calls != 2 || resp.GetExitCode() != 0 || string(resp.GetStdout()) != "help\nlist\n" {
			t.Fatalf("Run = (%v, %v), calls=%d", resp, err, authz.calls)
		}
	})

	t.Run("rejects wrong principals permissions and mismatched scope", func(t *testing.T) {
		extraPerm := toolAC
		extraPerm.Permissions = []authctx.Permission{public.PermTool, public.PermUse}
		customer := authctxtest.Customer(memberID, tenantID.UUID(), public.PermTool)
		pat := authctxtest.Machine(memberID, tenantID.UUID(), authctx.CredentialPAT, public.PermTool)
		badActor := toolAC
		badActor.ActorID = uuid.NewV7()
		suspended := toolAC
		suspended.TenantSuspended = true

		for name, tc := range map[string]struct {
			ac  authctx.AuthContext
			req *pb.RunRequest
		}{
			"extra permission": {extraPerm, validReq()},
			"customer plane":   {customer, validReq()},
			"pat credential":   {pat, validReq()},
			"mismatched actor": {badActor, validReq()},
			"suspended tenant": {suspended, validReq()},
			"wrong tenant req": {toolAC, &pb.RunRequest{TenantId: iampub.NewTenantID().String(), WorkspaceId: wsID.String(), ExecutionId: execID.String(), Args: []string{"list"}}},
			"wrong exec req":   {toolAC, &pb.RunRequest{TenantId: tenantID.String(), WorkspaceId: wsID.String(), ExecutionId: public.NewExecutionID().String(), Args: []string{"list"}}},
			"invalid ws req":   {toolAC, &pb.RunRequest{TenantId: tenantID.String(), WorkspaceId: "bad", ExecutionId: execID.String(), Args: []string{"list"}}},
		} {
			t.Run(name, func(t *testing.T) {
				authz := &stubToolAuth{fn: func(context.Context, uuid.UUID, public.WorkspaceID, domain.ExecutionID) (toolcli.Caller, error) {
					return caller, nil
				}}
				h := transport.NewHandler(&fakeService{}, nil)
				h.SetToolAuthorizer(authz)
				client := workspacev1connect.NewToolServiceClient(customerClient(t, h, authenticatedAuth(tc.ac)))
				resp, err := client.Run(t.Context(), tc.req)
				rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
				if resp != nil || authz.calls != 0 {
					t.Fatalf("denied request reached authorizer or returned output: resp=%v calls=%d", resp, authz.calls)
				}
			})
		}
	})

	t.Run("revoked on delivery recheck returns permission denied", func(t *testing.T) {
		authz := &stubToolAuth{}
		authz.fn = func(context.Context, uuid.UUID, public.WorkspaceID, domain.ExecutionID) (toolcli.Caller, error) {
			if authz.calls == 2 {
				return toolcli.Caller{}, apperr.New(apperr.KindPermissionDenied, authctx.CodeForbidden, "revoked")
			}
			return caller, nil
		}
		h := transport.NewHandler(&fakeService{}, nil)
		h.SetToolAuthorizer(authz)
		client := workspacev1connect.NewToolServiceClient(customerClient(t, h, authenticatedAuth(toolAC)))
		resp, err := client.Run(t.Context(), validReq())
		rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
		if resp != nil || authz.calls != 2 {
			t.Fatalf("expected delivery denial with 2 calls, got resp=%v calls=%d", resp, authz.calls)
		}
	})

	t.Run("transient backend failure returns unavailable", func(t *testing.T) {
		authz := &stubToolAuth{fn: func(context.Context, uuid.UUID, public.WorkspaceID, domain.ExecutionID) (toolcli.Caller, error) {
			return toolcli.Caller{}, apperr.Wrap(errors.New("redis down"), apperr.KindDependency, public.CodeDaemonFailed, "unavailable")
		}}
		h := transport.NewHandler(&fakeService{}, nil)
		h.SetToolAuthorizer(authz)
		client := workspacev1connect.NewToolServiceClient(customerClient(t, h, authenticatedAuth(toolAC)))
		_, err := client.Run(t.Context(), validReq())
		rpckittest.RequireCode(t, err, connect.CodeUnavailable, "")
	})

	t.Run("rejects unknown fields and enforces arg and stdin limits", func(t *testing.T) {
		authz := &stubToolAuth{fn: func(context.Context, uuid.UUID, public.WorkspaceID, domain.ExecutionID) (toolcli.Caller, error) {
			return caller, nil
		}}
		h := transport.NewHandler(&fakeService{}, nil)
		h.SetToolAuthorizer(authz)
		client := workspacev1connect.NewToolServiceClient(customerClient(t, h, authenticatedAuth(toolAC)))
		unknown := validReq()
		unknown.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 99, protowire.VarintType), 1))
		_, err := client.Run(t.Context(), unknown)
		rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, "")

		tooManyArgs := validReq()
		tooManyArgs.Args = make([]string, toolipc.MaxArgs+1)
		resp, err := client.Run(t.Context(), tooManyArgs)
		if err != nil || resp.GetExitCode() != 64 || authz.calls != 0 {
			t.Fatalf("oversized args = (%v, %v), calls=%d", resp, err, authz.calls)
		}

		largeStdin := validReq()
		largeStdin.Args = []string{"help", "--stdin"}
		largeStdin.Stdin = bytes.Repeat([]byte("a"), toolipc.MaxStream+1)
		resp, err = client.Run(t.Context(), largeStdin)
		if err != nil || resp.GetExitCode() != 65 || authz.calls != 0 {
			t.Fatalf("oversized stdin = (%v, %v), calls=%d", resp, err, authz.calls)
		}
	})
}
