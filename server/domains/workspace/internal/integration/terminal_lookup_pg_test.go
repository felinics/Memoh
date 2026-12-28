package integration_test

import (
	"context"
	"net/http"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"
	"google.golang.org/protobuf/proto"

	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type terminalTestAuth struct {
	http.RoundTripper
	principal string
}

func withTerminalAuth(principals map[string]authctx.AuthContext) rpckittest.Option {
	return rpckittest.WithAuthenticator(rpckittest.HeaderAuth(httpkit.HeaderAuthorization, principals))
}

func (a terminalTestAuth) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set(httpkit.HeaderAuthorization, "Bearer "+a.principal)
	return a.RoundTripper.RoundTrip(req)
}

func terminalTestClient(edge *rpckittest.EdgeServer, principal string) *connect.Client {
	hc := *edge.Client()
	hc.Transport = terminalTestAuth{hc.Transport, principal}
	return rpckit.NewClient(&hc, edge.URL())
}

func TestRetiredProcessServiceCannotRegisterOrDispatch(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.daemon.bootSequence = p.connectRun(t, "first").StartSequence
	member := authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermUse)
	edge := catalogEdge(t, p.fixture, rpckittest.WithStaticAuth(member))
	binary := edge.ConnectClient()
	jsonClient := edge.ConnectClient(connecthttp.WithProtoJSON())
	const old = "/memoh.workspace.v1.ProcessService/SpawnProcess"
	if _, ok := edge.Registrar.RuleForProcedure(old); ok || edge.Router.IsConnectPath(old) {
		t.Fatal("retired process service still registered")
	}
	req := &workspacev1.SpawnProcessRequest{WorkspaceId: p.ID.String(), Script: "once"}
	calls := p.daemon.bootCalls
	for _, client := range []*connect.Client{binary, jsonClient} {
		ctx, _ := connect.NewClientContext(t.Context())
		err := client.CallUnary(ctx, connect.Spec{StreamType: connect.StreamTypeUnary, Procedure: old}, req, &workspacev1.SpawnProcessResponse{})
		rpckittest.RequireCode(t, err, connect.CodeNotFound, httpkit.CodeRouteNotFound)
		if info, ok := connecthttp.ClientInfoForContext(ctx); !ok || info.ResponseStatus() != http.StatusNotFound {
			t.Fatal("retired spawn did not return HTTP 404")
		}
	}
	catalog := workspacev1connect.NewExecutionServiceClient(binary)
	page, err := catalog.ListExecutions(t.Context(), &workspacev1.ListExecutionsRequest{WorkspaceId: p.ID.String()})
	if err != nil || len(page.GetItems()) != 0 || p.daemon.bootCalls != calls || len(p.daemon.spawns) != 0 {
		t.Fatal("retired spawn contacted the daemon or left an execution", page, err)
	}

	client := workspacev1connect.NewProcessControlServiceClient(binary)
	start, err := client.SpawnProcess(t.Context(), req)
	if err != nil || start.GetOutcome() != workspacev1.OperationOutcome_OPERATION_OUTCOME_OK || len(p.daemon.spawns) != 1 {
		t.Fatal("the same caller and command must start once on the new route", start, err)
	}
	item := discoverExecution(t, catalog, p.ID)
	if item.GetExecutionId() != start.GetProcess().GetExecutionId() {
		t.Fatal("the new start did not identify the only execution")
	}
}

func TestGetProcessReadsOnlyTheCallersStoredRecord(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.daemon.bootSequence = p.connectRun(t, "first").StartSequence
	machine := authctxtest.Machine(uuid.NewV7(), p.tenantID, authctx.CredentialTenantAPIKey, public.PermUse)
	machine.CredentialIssuerID = uuid.NewV7()
	edge := rpckittest.NewEdgeServer(t, transport.NewHandler(p.svc, p.svc.processService).RegisterPublic, withTerminalAuth(map[string]authctx.AuthContext{
		"Bearer executor":     authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermUse),
		"Bearer unscoped":     authctxtest.Customer(uuid.NewV7(), p.tenantID),
		"Bearer other":        authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermUse),
		"Bearer machine":      machine,
		"Bearer connect-only": authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermConnect),
	}))
	client := workspacev1connect.NewProcessControlServiceClient(edge.ConnectClient())
	as := func(who string) context.Context {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer "+who)
		return ctx
	}

	req := &workspacev1.SpawnProcessRequest{WorkspaceId: p.ID.String(), Script: "true"}
	created, err := client.SpawnProcess(as("executor"), req)
	if err != nil || created.GetOutcome() != workspacev1.OperationOutcome_OPERATION_OUTCOME_OK || len(p.daemon.spawns) != 1 ||
		created.GetProcess().GetExecutionId() == "" || created.GetProcess().GetWorkspaceId() != p.ID.String() {
		t.Fatal(created, err)
	}
	calls := p.daemon.bootCalls
	get := &workspacev1.GetProcessRequest{WorkspaceId: req.GetWorkspaceId(), ExecutionId: created.GetProcess().GetExecutionId()}
	stored := p.storedExecution(t, p.tenantID, p.daemon.spawns[0].ExecutionID)
	if get.GetExecutionId() != stored.ID.String() {
		t.Fatal("process ID does not identify the stored execution")
	}
	requirePublicExecution(t, created, stored)
	_, err = client.GetProcess(t.Context(), get)
	rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, "")
	_, err = client.SpawnProcess(as("connect-only"), req)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	_, err = client.GetProcess(as("connect-only"), get)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	_, err = client.GetProcess(as("unscoped"), get)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	_, err = client.ReadOutput(as("unscoped"), &workspacev1.ReadOutputRequest{WorkspaceId: get.GetWorkspaceId(), ExecutionId: get.GetExecutionId(), MaxBytes: 1})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	_, err = client.GetProcess(as("executor"), &workspacev1.GetProcessRequest{WorkspaceId: "bad"})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	_, err = client.GetProcess(as("other"), get)
	rpckittest.RequireCode(t, err, connect.CodeNotFound, public.CodeNotFound)
	for _, raw := range []string{get.GetExecutionId() + "x", stored.CredentialID.String(), stored.ID.UUID().String(), stored.WorkspaceID.String()} {
		invalid := &workspacev1.GetProcessRequest{WorkspaceId: req.GetWorkspaceId(), ExecutionId: raw}
		_, err = client.GetProcess(as("executor"), invalid)
		rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	}
	_, err = client.GetProcess(as("executor"), &workspacev1.GetProcessRequest{
		WorkspaceId: p.ID.String(), ExecutionId: domain.NewExecutionID().String(),
	})
	rpckittest.RequireCode(t, err, connect.CodeNotFound, public.CodeNotFound)
	other := p.registerWorkspace(t, p.tenantID)
	_, err = client.GetProcess(as("executor"), &workspacev1.GetProcessRequest{WorkspaceId: other.ID.String(), ExecutionId: get.GetExecutionId()})
	rpckittest.RequireCode(t, err, connect.CodeNotFound, public.CodeNotFound)
	_, err = client.KillProcess(as("executor"), &workspacev1.KillProcessRequest{WorkspaceId: other.ID.String(), ExecutionId: get.GetExecutionId()})
	rpckittest.RequireCode(t, err, connect.CodeNotFound, public.CodeNotFound)
	pending, err := client.GetProcess(as("executor"), get)
	if err != nil || !proto.Equal(pending.GetProcess(), created.GetProcess()) || pending.GetProcess().GetOutcome() != nil {
		t.Fatalf("pending record = %v, %v, want original record without a result", pending, err)
	}
	p.expireAndSweepLost(t, stored.ID)
	lost, err := client.GetProcess(as("machine"), get)
	outcome := lost.GetProcess().GetOutcome()
	if err != nil || outcome.GetKind() != workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_LOST || outcome.ExitCode != nil || outcome.StdoutOffset != nil {
		t.Fatalf("record = %v, %v, want lost without exit code or final offset", lost, err)
	}
	retried, err := client.GetProcess(as("executor"), get)
	if err != nil || !proto.Equal(retried.GetProcess(), lost.GetProcess()) {
		t.Fatalf("retry = %v, %v, want existing lost record", retried, err)
	}
	forceTerminalReapDue(t, p.redis, p.tenantID, p.ID, stored.ID)
	if _, sweepErr := p.terminals.Sweep(t.Context(), terminals.Bucket(p.tenantID, p.ID), 16); sweepErr != nil {
		t.Fatal(sweepErr)
	}
	if rc, rawErr := p.redis.Raw(t.Context()); rawErr != nil {
		t.Fatal(rawErr)
	} else {
		// Simulate Redis key TTL expiry after Sweep removes the recent index entry.
		_ = rc.Do(t.Context(), rc.B().Del().Key(testRecKey(p.redis, p.tenantID, p.ID, stored.ID)).Build()).Error()
	}
	_, err = client.GetProcess(as("executor"), get)
	rpckittest.RequireCode(t, err, connect.CodeNotFound, public.CodeNotFound)
	if p.daemon.bootCalls != calls || len(p.daemon.spawns) != 1 || len(p.daemon.reads) != 0 || len(p.daemon.writes) != 0 || len(p.daemon.kills) != 0 || p.events.Len() != 1 {
		t.Fatal("reading or retrying the stored ID contacted the daemon or repeated the command")
	}
}

func TestProcessRPCRequiresUseAndPreservesUnconfirmedExecutionID(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.daemon.bootSequence = p.connectRun(t, "first").StartSequence
	edge := catalogEdge(t, p.fixture, withTerminalAuth(map[string]authctx.AuthContext{
		"Bearer unscoped": authctxtest.Customer(uuid.NewV7(), p.tenantID),
		"Bearer executor": authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermUse),
		"Bearer reader":   authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermUse),
	}))
	executor := terminalTestClient(edge, "executor")
	unscoped := terminalTestClient(edge, "unscoped")
	c := workspacev1connect.NewProcessControlServiceClient(executor)
	ctx := t.Context()
	_, err := workspacev1connect.NewWorkspaceServiceClient(unscoped).GetWorkspace(ctx, &workspacev1.GetWorkspaceRequest{WorkspaceId: p.ID.String()})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	_, err = workspacev1connect.NewExecutionServiceClient(unscoped).ListExecutions(ctx, &workspacev1.ListExecutionsRequest{WorkspaceId: p.ID.String()})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	p.daemon.spawnErr = context.DeadlineExceeded
	start, err := c.SpawnProcess(ctx, &workspacev1.SpawnProcessRequest{WorkspaceId: p.ID.String(), Script: "once"})
	if err != nil || start.GetOutcome() != workspacev1.OperationOutcome_OPERATION_OUTCOME_UNKNOWN || start.GetProcess().GetExecutionId() == "" ||
		start.GetProcess().GetWorkspaceId() != p.ID.String() || start.GetProcess().GetOutcome() != nil {
		t.Fatal(start, err)
	}
	calls := p.daemon.bootCalls
	reader := workspacev1connect.NewExecutionServiceClient(terminalTestClient(edge, "reader"))
	item := discoverExecution(t, reader, p.ID)
	executionID := item.GetExecutionId()
	if executionID != start.GetProcess().GetExecutionId() || item.GetPhase() != workspacev1.ExecutionPhase_EXECUTION_PHASE_START_UNCONFIRMED {
		t.Fatal("discovery did not identify the original unconfirmed attempt")
	}
	get := &workspacev1.GetProcessRequest{WorkspaceId: p.ID.String(), ExecutionId: executionID}
	for range 2 {
		got, lookupErr := c.GetProcess(ctx, get)
		if lookupErr != nil || !proto.Equal(got.GetProcess(), start.GetProcess()) {
			t.Fatal(got, lookupErr)
		}
	}
	killed, err := c.KillProcess(ctx, &workspacev1.KillProcessRequest{WorkspaceId: p.ID.String(), ExecutionId: executionID})
	if err != nil || killed.GetProcess().GetExecutionId() != executionID || killed.GetProcess().GetOutcome() != nil || len(p.daemon.spawns) != 1 || len(p.daemon.kills) != 1 {
		t.Fatal(killed, err, len(p.daemon.spawns), len(p.daemon.kills))
	}
	id := p.daemon.spawns[0].ExecutionID
	stored := p.storedExecution(t, p.tenantID, id)
	requirePublicExecution(t, start, stored)
	requirePublicExecution(t, killed, stored)
	if p.daemon.kills[0].ExecutionID != id || p.events.Len() != 0 {
		t.Fatal("termination targeted a different process or published a premature result")
	}
	_, err = p.svc.RecordExit(ctx, process.RecordExitInput{
		TenantID: p.tenantID, WorkspaceID: p.ID, CredentialID: p.credentialID, ExecutionID: id, BootSequence: p.daemon.spawns[0].BootSequence,
		Result: domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32), StdoutOffset: new(int64)},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := &workspacev1.ProcessOutcome{Kind: workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_EXITED, ExitCode: new(int32), StdoutOffset: new(int64)}
	for range 2 {
		got, lookupErr := c.GetProcess(ctx, get)
		if lookupErr != nil || got.GetProcess().GetExecutionId() != executionID || !proto.Equal(got.GetProcess().GetOutcome(), want) {
			t.Fatalf("late exit after uncertain start: %v, %v", got, lookupErr)
		}
	}
	if p.daemon.bootCalls != calls || len(p.daemon.spawns) != 1 || len(p.daemon.kills) != 1 || len(p.daemon.reads) != 0 || p.events.Len() != 1 {
		t.Fatal("observing the original attempt repeated a command, consumed output or changed the result count")
	}
}

func TestRevokedProcessRPCSeparatesAccessFromExecution(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.daemon.bootSequence = p.connectRun(t, "first").StartSequence
	edge := rpckittest.NewEdgeServer(t, transport.NewHandler(p.svc, p.svc.processService).RegisterPublic, rpckittest.WithStaticAuth(authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermUse)))
	c := workspacev1connect.NewProcessControlServiceClient(edge.ConnectClient())
	ctx := t.Context()
	start, err := c.SpawnProcess(ctx, &workspacev1.SpawnProcessRequest{
		WorkspaceId: p.ID.String(), Script: "once",
	})
	if err != nil || start.GetOutcome() != workspacev1.OperationOutcome_OPERATION_OUTCOME_OK || start.GetProcess().GetExecutionId() == "" {
		t.Fatal(start, err)
	}
	executionID := start.GetProcess().GetExecutionId()
	p.revoke(t, p.tenantID, p.workspaceFixture)
	calls := p.daemon.bootCalls
	get := &workspacev1.GetProcessRequest{WorkspaceId: p.ID.String(), ExecutionId: executionID}
	res, err := c.GetProcess(ctx, get)
	if err != nil || res.GetProcess().GetExecutionId() != executionID || res.GetProcess().GetOutcome() != nil {
		t.Fatal(res, err)
	}
	_, err = c.ReadOutput(ctx, &workspacev1.ReadOutputRequest{WorkspaceId: p.ID.String(), ExecutionId: executionID, MaxBytes: 1})
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeAccessRevoked)
	if len(p.resultNotices()) != 0 {
		t.Fatal("revocation fabricated an outcome")
	}
	if p.daemon.bootCalls != calls || len(p.daemon.spawns) != 1 || len(p.daemon.reads) != 0 || len(p.daemon.writes) != 0 {
		t.Fatal("revoked observation reached a machine")
	}
}
