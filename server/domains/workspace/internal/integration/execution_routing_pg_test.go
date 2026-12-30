package integration_test

import (
	"errors"
	"slices"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func TestLaunchRequiresConnectedMachine(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	registrar := authctxtest.Customer(uuid.NewV7(), srv.TenantID, public.PermUse)
	ctx := authctx.WithContext(t.Context(), registrar)
	if _, err := srv.API.Launch(ctx, srv.Attempt("never")); err == nil {
		t.Fatal("expected offline user machine")
	} else {
		_ = apperrtest.RequireCode(t, err, public.CodeWorkspaceOffline)
	}
}

func TestWorkspaceRoutingAuthorizesBothEntrypoints(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	ctx := t.Context()
	tenant, user, viewer := srv.TenantID, iampub.NewUserID(), uuid.NewV7()
	manager := tenantMember(ctx, tenant)
	offlineWS := srv.NewWorkspace(t)
	ws := srv.linkWorkspace
	id := ws.WorkspaceID
	peer := openLinkPeer(t, srv, ws)
	peer.manual = true
	peer.capabilities = []string{"pty", "exec_v1", "files_v3", "cli_v3"}
	peer.handshake(t, id, "first")
	peer.welcome = peer.next(t).GetWelcome()
	peer.epoch = peer.welcome.GetEpoch()
	peer.sendHello(t, &linkv1.Hello{StartSequence: peer.welcome.GetStartSequence(), LiveExecutionIds: nil})
	peer.barrier(t)

	w, err := srv.API.Open(manager, offlineWS.WorkspaceID)
	if err != nil || w.ID() != offlineWS.WorkspaceID {
		t.Fatalf("offline machine misrouted: %v", err)
	}
	if _, err = w.Command("never").Spawn(manager); !errors.Is(err, public.ErrWorkspaceOffline) {
		t.Fatal("offline machine selected another link", err)
	}
	reader := authctxtest.WithCustomer(ctx, user.UUID(), tenant, public.PermUse)
	removed := uuid.NewV7()
	srv.tenants.removeMember(tenant, removed)
	_, err = srv.API.Open(authctxtest.WithCustomer(ctx, removed, tenant, public.PermUse), id)
	_ = apperrtest.RequireCode(t, err, authctx.CodeForbidden)
	foreign := authctxtest.WithCustomer(ctx, user.UUID(), uuid.NewV7(), public.PermUse)
	_, err = srv.API.Open(foreign, id)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	w, err = srv.API.Open(reader, id)
	if err != nil || w.ID() != id {
		t.Fatal("authorized registration did not open", err)
	}
	old := w.Command("stale")
	executor := srv.tenants.toolSession(tenant, user.UUID())
	f := fixture{db: srv.db, pools: srv.db.OpenRolePools(t), keyring: srv.keyring, store: srv.executions.Store, tenants: srv.tenants, events: srv.Events, redis: srv.Redis, terminals: srv.Terminals, termAdapter: srv.TermAdapter, toolIndex: srv.ToolIndex}
	base := srv.executions.Base
	catalogSvc := registry.New(registry.Dependencies{Base: base, Credentials: srv.API.linkCredentialService, CursorSealer: catalogSealer(t, f), Executions: srv.TermAdapter})
	edge := rpckittest.NewEdgeServer(t, func(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
		handler := transport.NewHandler(linkAPI{linkRegistryService: catalogSvc, linkProcessService: srv.executions, linkCredentialService: srv.API.linkCredentialService}, srv.executions)
		handler.RegisterPublic(reg, router)
	}, withTerminalAuth(map[string]authctx.AuthContext{
		"Bearer executor": executor,
		"Bearer reader":   authctxtest.Customer(viewer, tenant, public.PermUse),
		"Bearer removed":  authctxtest.Customer(removed, tenant, public.PermUse),
		"Bearer unscoped": authctxtest.Customer(viewer, tenant),
	}))
	exec := terminalTestClient(edge, "executor")
	c := workspacev1connect.NewProcessControlServiceClient(exec)
	request := &pb.SpawnProcessRequest{WorkspaceId: id.String(), Script: "run private-argument"}
	_, err = workspacev1connect.NewProcessControlServiceClient(terminalTestClient(edge, "removed")).SpawnProcess(ctx, request)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)

	for _, env := range []map[string]string{
		{"Memohd_Tool_Socket": "x"},
		{"memoh_token": "x"},
		{"MEMOH_CONFIG": "x"},
		{"MEMOH_PROFILE": "x"},
		{"memoh_NO_PROFILE": "0"},
		{"Path": "a", "PATH": "b"},
	} {
		request.Env = env
		_, err = c.SpawnProcess(ctx, request)
		rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	}
	peer.barrier(t)
	request.Env = map[string]string{"MEMOH_SERVER": "https://example.org", "MEMOH_TENANT": "selected", "MEMOH_TEAM": "team"}
	res, command := linkCommand(t, peer, func() (*pb.SpawnProcessResponse, error) { return c.SpawnProcess(ctx, request) })
	wireID := command.GetExecutionId()
	executionID, err := domain.ParseExecutionID(wireID)
	if err != nil || wireID != executionID.String() || command.GetSpawn().GetSpec().GetScript() != request.GetScript() {
		t.Fatal("unexpected command on the link", err)
	}
	if !slices.Equal(command.GetSpawn().GetSpec().GetEnv(), []string{"MEMOH_SERVER=https://example.org", "MEMOH_TEAM=team", "MEMOH_TENANT=selected"}) {
		t.Fatal("explicit customer destination changed on the link")
	}
	stored := f.storedExecution(t, tenant, id, executionID)
	run := cliStart(command)
	run.requireOrigin(t, stored, executor, user.UUID(), user.UUID())
	if stored.CredentialID != ws.CredentialID || stored.WorkspaceID != id || stored.Initiator != user.UUID() || !stored.SpawnMayHaveBeenSent || stored.BootSequence != peer.welcome.GetStartSequence() {
		t.Fatal("the dispatch lost its original binding")
	}
	if res.GetOutcome() != pb.OperationOutcome_OPERATION_OUTCOME_OK || res.GetProcess().GetExecutionId() != wireID || res.GetProcess().GetOutcome() != nil || !res.GetProcess().GetCanInput() {
		t.Fatal("customer start did not identify the committed dispatch", res)
	}
	requirePublicExecution(t, res, stored)

	catalog := workspacev1connect.NewExecutionServiceClient(terminalTestClient(edge, "reader"))
	item := discoverExecution(t, catalog, id)
	want := &pb.Execution{ExecutionId: wireID, WorkspaceId: id.String(), InitiatorId: new(user.String()), CreatedAt: res.GetProcess().GetCreatedAt(), Phase: pb.ExecutionPhase_EXECUTION_PHASE_RUNNING}
	if !proto.Equal(item, want) {
		t.Fatal("unexpected fields in the running summary", item)
	}
	_, err = workspacev1connect.NewExecutionServiceClient(terminalTestClient(edge, "unscoped")).GetExecution(ctx, &pb.GetExecutionRequest{WorkspaceId: id.String(), ExecutionId: wireID})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	requireProcessAccessDenied(t, edge, item)
	observer := workspacev1connect.NewProcessControlServiceClient(terminalTestClient(edge, "reader"))
	_, err = observer.SendInput(ctx, &pb.SendInputRequest{WorkspaceId: id.String(), ExecutionId: wireID, Data: []byte("not mine")})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	peer.barrier(t)
	get := &pb.GetProcessRequest{WorkspaceId: id.String(), ExecutionId: wireID}
	killed, kill := linkCommand(t, peer, func() (*pb.KillProcessResponse, error) {
		return c.KillProcess(ctx, &pb.KillProcessRequest{WorkspaceId: id.String(), ExecutionId: wireID})
	})
	if kill.GetKill() == nil || kill.GetExecutionId() != wireID || killed.GetProcess().GetExecutionId() != wireID || killed.GetProcess().GetOutcome() != nil {
		t.Fatal("stop request changed the target or implied an exit")
	}
	if _, err = srv.API.ChangeWorkspace(manager, id, domain.Disable, ""); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(discoverExecution(t, catalog, id), want) {
		t.Fatal("pause changed the running attempt")
	}
	_, err = c.GetProcess(ctx, get)
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeWorkspaceDisabled)
	read := &pb.ReadOutputRequest{WorkspaceId: id.String(), ExecutionId: wireID, ByteOffset: 2, MaxBytes: 32}
	_, err = c.ReadOutput(ctx, read)
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeWorkspaceDisabled)
	report := exitReport(wireID, 23, 14)
	peer.finishAndWait(t, srv, id, report)
	peer.send(t, exitReport(wireID, 0, 0))
	peer.barrier(t)
	finished := discoverExecution(t, catalog, id)
	want.Phase, want.ExitKind = pb.ExecutionPhase_EXECUTION_PHASE_FINISHED, pb.ExecutionExitKind_EXECUTION_EXIT_KIND_EXIT
	want.FinishedAt, want.ExitCode = finished.GetFinishedAt(), new(int32(23))
	if want.GetFinishedAt() == nil || !proto.Equal(finished, want) {
		t.Fatal("pause or replay lost the original outcome", finished)
	}
	requirePublicExecution(t, finished, stored)
	if _, err = srv.API.ChangeWorkspace(manager, id, domain.Enable, ""); err != nil {
		t.Fatal(err)
	}
	if _, err = old.Spawn(authctxtest.WithCustomer(ctx, user.UUID(), tenant, public.PermUse)); !errors.Is(err, public.ErrWorkspaceRestarted) {
		t.Fatal("a retained command followed the re-enabled registration", err)
	}
	requireProcessAccessDenied(t, edge, finished)
	got, err := c.GetProcess(ctx, get)
	if err != nil || got.GetProcess().GetExecutionId() != wireID || got.GetProcess().GetOutcome().GetKind() != pb.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_EXITED || got.GetProcess().GetOutcome().GetExitCode() != 23 {
		t.Fatal("lost the original exit after enabling", got, err)
	}
	requirePublicExecution(t, got, stored)
	srv.tenants.removeMember(tenant, user.UUID())
	_, err = c.GetProcess(ctx, get)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	peer.barrier(t)
	if _, err = srv.API.ChangeWorkspace(manager, id, domain.Delete, ""); err != nil {
		t.Fatal(err)
	}
	_, err = catalog.ListExecutions(ctx, &pb.ListExecutionsRequest{WorkspaceId: id.String()})
	rpckittest.RequireCode(t, err, connect.CodeNotFound, public.CodeNotFound)
	_, err = catalog.GetExecution(ctx, &pb.GetExecutionRequest{WorkspaceId: id.String(), ExecutionId: wireID})
	rpckittest.RequireCode(t, err, connect.CodeNotFound, public.CodeNotFound)
	_, err = srv.API.Open(manager, id)
	_ = apperrtest.RequireCode(t, err, public.CodeNotFound)
	peer.requireFenced(t, srv, id, executionID)
	if !domain.StoresEvent(f.storedExecution(t, tenant, id, executionID), report.GetEvent().GetEventId(), domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32(23)), StdoutOffset: new(int64(14))}) {
		t.Fatal("deleting a registration destroyed a confirmed outcome")
	}
}
