package integration_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestGetProcessReadsOnlyTheCallersStoredRecord(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.daemon.bootSequence = p.connectRun(t, "first").StartSequence
	machine := authctxtest.Machine(uuid.NewV7(), p.tenantID, authctx.CredentialTenantAPIKey, public.PermRead, public.PermExecute, public.PermTeam)
	machine.CredentialIssuerID = uuid.NewV7()
	edge := rpckittest.NewEdgeServer(t, transport.NewHandler(p.svc).RegisterPublic, rpckittest.WithHeaderAuth(httpkit.HeaderAuthorization, map[string]authctx.AuthContext{
		"Bearer executor": authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermExecute, public.PermTeam),
		"Bearer reader":   authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermRead, public.PermTeam),
		"Bearer other":    authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermRead, public.PermExecute, public.PermTeam),
		"Bearer machine":  machine,
		"Bearer writer":   authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermWrite, public.PermTeam),
	}))
	client := workspacev1connect.NewProcessServiceClient(edge.ConnectClient())
	as := func(who string) context.Context {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer "+who)
		return ctx
	}

	req := &workspacev1.SpawnProcessRequest{WorkspaceId: p.ID.String(), Argv: []string{"true"}}
	created, err := client.SpawnProcess(as("executor"), req)
	if err != nil {
		t.Fatal(err)
	}
	get := &workspacev1.GetProcessRequest{WorkspaceId: req.GetWorkspaceId(), ProcessRef: created.GetProcess().GetRef()}
	_, err = client.GetProcess(t.Context(), get)
	rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, "")
	_, err = client.SpawnProcess(as("writer"), req)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	_, err = client.GetProcess(as("writer"), get)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	_, err = client.GetProcess(as("reader"), get)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	_, err = client.GetProcess(as("executor"), &workspacev1.GetProcessRequest{WorkspaceId: "bad"})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	_, err = client.GetProcess(as("other"), get)
	rpckittest.RequireCode(t, err, connect.CodeNotFound, public.CodeNotFound)
	_, err = client.GetProcess(as("executor"), &workspacev1.GetProcessRequest{WorkspaceId: req.GetWorkspaceId(), ProcessRef: get.GetProcessRef() + "x"})
	rpckittest.RequireCode(t, err, connect.CodeNotFound, public.CodeNotFound)
	calls := p.daemon.bootCalls
	pending, err := client.GetProcess(as("executor"), get)
	if err != nil || !proto.Equal(pending.GetProcess(), created.GetProcess()) || pending.GetProcess().Result != nil {
		t.Fatalf("pending record = %v, %v, want original record without a result", pending, err)
	}
	if _, err = p.connections.Reconcile(t.Context(), p.connectRun(t, "replacement")); err != nil {
		t.Fatal(err)
	}
	lost, err := client.GetProcess(as("machine"), get)
	if err != nil || lost.GetProcess().GetResult() != string(domain.ResultLost) || lost.GetProcess().ExitCode != nil || lost.GetProcess().StdoutOffset != nil || lost.GetProcess().StderrOffset != nil {
		t.Fatalf("record = %v, %v, want lost without exit code or final offsets", lost, err)
	}
	retried, err := client.GetProcess(as("executor"), get)
	if err != nil || !proto.Equal(retried.GetProcess(), lost.GetProcess()) {
		t.Fatalf("retry = %v, %v, want existing lost record", retried, err)
	}
	if n, deleteErr := p.inWorker().DeleteExpired(t.Context(), p.now.Add(31*24*time.Hour), 1); deleteErr != nil || n != 1 {
		t.Fatalf("delete expired = %d, %v", n, deleteErr)
	}
	_, err = client.GetProcess(as("executor"), get)
	rpckittest.RequireCode(t, err, connect.CodeNotFound, public.CodeNotFound)
	p.requireNoJobs(t)
	if p.daemon.bootCalls != calls || len(p.daemon.spawns) != 1 || p.events.Len() != 1 {
		t.Fatal("reading or retrying the stored ID contacted the daemon or repeated the command")
	}
}

func TestProcessRPCUsesExecutePermissionAndPreservesUnconfirmedReferences(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.daemon.bootSequence = p.connectRun(t, "first").StartSequence
	edge := rpckittest.NewEdgeServer(t, transport.NewHandler(p.svc).RegisterPublic, rpckittest.WithStaticAuth(authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermExecute, public.PermTeam)))
	c := workspacev1connect.NewProcessServiceClient(edge.ConnectClient())
	ctx := t.Context()
	_, err := workspacev1connect.NewWorkspaceServiceClient(edge.ConnectClient()).GetWorkspace(ctx, &workspacev1.GetWorkspaceRequest{WorkspaceId: p.ID.String()})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	p.daemon.spawnErr = context.DeadlineExceeded
	start, err := c.SpawnProcess(ctx, &workspacev1.SpawnProcessRequest{WorkspaceId: p.ID.String(), Argv: []string{"once"}})
	if err != nil || !start.GetOutcomeUnknown() || start.GetProcess().GetRef() == "" {
		t.Fatal(start, err)
	}
	ref := start.GetProcess().GetRef()
	for range 2 {
		got, lookupErr := c.GetProcess(ctx, &workspacev1.GetProcessRequest{WorkspaceId: p.ID.String(), ProcessRef: ref})
		if lookupErr != nil || got.GetProcess().GetRef() != ref || got.GetProcess().Result != nil {
			t.Fatal(got, lookupErr)
		}
	}
	killed, err := c.KillProcess(ctx, &workspacev1.KillProcessRequest{WorkspaceId: p.ID.String(), ProcessRef: ref})
	if err != nil || !killed.GetProcess().GetKillRequested() || len(p.daemon.spawns) != 1 || len(p.daemon.kills) != 1 {
		t.Fatal(killed, err, len(p.daemon.spawns), len(p.daemon.kills))
	}
	p.requireNoJobs(t)
}

func TestRevokedProcessRPCSeparatesAccessFromExecution(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.daemon.bootSequence = p.connectRun(t, "first").StartSequence
	edge := rpckittest.NewEdgeServer(t, transport.NewHandler(p.svc).RegisterPublic, rpckittest.WithStaticAuth(authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermExecute, public.PermTeam)))
	c := workspacev1connect.NewProcessServiceClient(edge.ConnectClient())
	ctx := t.Context()
	start, err := c.SpawnProcess(ctx, &workspacev1.SpawnProcessRequest{WorkspaceId: p.ID.String(), Argv: []string{"once"}})
	if err != nil {
		t.Fatal(err)
	}
	ref := start.GetProcess().GetRef()
	p.revoke(t, p.tenantID, p.workspaceFixture)
	res, err := c.GetProcess(ctx, &workspacev1.GetProcessRequest{WorkspaceId: p.ID.String(), ProcessRef: ref})
	if err != nil || res.GetProcess().GetAccessRevokedAt() == nil || res.GetProcess().Result != nil || res.GetProcess().ExitCode != nil || !res.GetProcess().GetKillRequested() {
		t.Fatal(res, err)
	}
	_, err = c.ReadOutput(ctx, &workspacev1.ReadOutputRequest{WorkspaceId: p.ID.String(), ProcessRef: ref, Channel: "stdout", MaxBytes: 1})
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeAccessRevoked)
	_, err = c.KillProcess(ctx, &workspacev1.KillProcessRequest{WorkspaceId: p.ID.String(), ProcessRef: ref})
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeAccessRevoked)

	if len(p.daemon.reads) != 0 || len(p.daemon.kills) != 0 {
		t.Fatal("revoked observation reached a machine")
	}
}
