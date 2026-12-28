package integration_test

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/proto"

	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

func catalogSealer(t *testing.T, f fixture) *pagination.Sealer {
	t.Helper()
	sealer, err := pagination.NewSealer(f.keyring)
	if err != nil {
		t.Fatal(err)
	}
	return sealer
}

func catalogEdge(t *testing.T, f fixture, auth rpckittest.Option) *rpckittest.EdgeServer {
	t.Helper()
	f.svc.registryService = registry.New(registry.Dependencies{
		Base: f.svc.registryService.Base, Credentials: f.svc.credentialService,
		CursorSealer: catalogSealer(t, f), Executions: f.termAdapter,
	})
	return rpckittest.NewEdgeServer(t, transport.NewHandler(f.svc, f.svc.processService).RegisterPublic, auth)
}

func requirePublicExecution(t *testing.T, msg proto.Message, stored domain.Execution) {
	t.Helper()
	wire, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if stored.ID.IsZero() || !bytes.Contains(wire, []byte(stored.ID.String())) || !bytes.Contains(wire, []byte(stored.WorkspaceID.String())) {
		t.Fatalf("%T did not identify the original execution", msg)
	}
	if stored.ToolOrigin != (domain.ToolOrigin{}) && bytes.Contains(wire, stored.ToolOrigin.ProofHash[:]) {
		t.Fatalf("%T exposed the process proof digest", msg)
	}
	for _, private := range []string{
		stored.TenantID.String(), stored.CredentialID.String(), stored.CredentialID.UUID().String(),
		stored.ToolOrigin.CredentialID, stored.ToolOrigin.AgentSessionID, "private-",
	} {
		if private != "" && bytes.Contains(wire, []byte(private)) {
			t.Fatalf("%T exposed private execution data", msg)
		}
	}
}

func discoverExecution(t *testing.T, client workspacev1connect.ExecutionServiceClient, id public.WorkspaceID) *pb.Execution {
	t.Helper()
	page, err := client.ListExecutions(t.Context(), &pb.ListExecutionsRequest{WorkspaceId: id.String()})
	if err != nil || len(page.GetItems()) != 1 || page.GetNextPageToken() != "" || page.GetPrevPageToken() != "" {
		t.Fatalf("expected one execution, got %d: %v", len(page.GetItems()), err)
	}
	item := page.GetItems()[0]
	if _, err = domain.ParseExecutionID(item.GetExecutionId()); err != nil || item.GetWorkspaceId() != id.String() || item.GetCreatedAt() == nil {
		t.Fatalf("missing or invalid execution identity: %v", err)
	}
	got, err := client.GetExecution(t.Context(), &pb.GetExecutionRequest{WorkspaceId: id.String(), ExecutionId: item.GetExecutionId()})
	if err != nil || !proto.Equal(got.GetExecution(), item) {
		t.Fatalf("execution %s differs between list and detail: %v", item.GetExecutionId(), err)
	}
	return item
}

func requireProcessAccessDenied(t *testing.T, edge *rpckittest.EdgeServer, item *pb.Execution) {
	t.Helper()
	ctx := t.Context()
	for _, who := range []string{"unscoped", "removed"} {
		c := workspacev1connect.NewProcessControlServiceClient(terminalTestClient(edge, who))
		_, err := c.GetProcess(ctx, &pb.GetProcessRequest{WorkspaceId: item.GetWorkspaceId(), ExecutionId: item.GetExecutionId()})
		rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
		_, err = c.SendInput(ctx, &pb.SendInputRequest{WorkspaceId: item.GetWorkspaceId(), ExecutionId: item.GetExecutionId(), Data: []byte("x")})
		rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
		_, err = c.KillProcess(ctx, &pb.KillProcessRequest{WorkspaceId: item.GetWorkspaceId(), ExecutionId: item.GetExecutionId()})
		rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
		_, err = c.ReadOutput(ctx, &pb.ReadOutputRequest{
			WorkspaceId: item.GetWorkspaceId(), ExecutionId: item.GetExecutionId(), MaxBytes: 1,
		})
		rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	}
}

func TestExecutionCatalogSharesSummariesUntilMembershipEnds(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := t.Context()
	starter, member := iampub.NewUserID(), uuid.NewV7()
	removed := uuid.NewV7()
	p.tenants.removeMember(p.tenantID, removed)
	edge := catalogEdge(t, p.fixture, withTerminalAuth(map[string]authctx.AuthContext{
		"Bearer starter":  authctxtest.Customer(starter.UUID(), p.tenantID, public.PermUse),
		"Bearer reader":   authctxtest.Customer(member, p.tenantID, public.PermUse),
		"Bearer removed":  authctxtest.Customer(removed, p.tenantID, public.PermUse),
		"Bearer unscoped": authctxtest.Customer(member, p.tenantID),
	}))
	start := workspacev1connect.NewProcessControlServiceClient(terminalTestClient(edge, "starter"))
	created, err := start.SpawnProcess(ctx, &pb.SpawnProcessRequest{
		WorkspaceId: p.ID.String(), Script: "cat", DisplayName: new("  Review output  "),
	})
	if err != nil || created.GetOutcome() != pb.OperationOutcome_OPERATION_OUTCOME_OK || len(p.daemon.spawns) != 1 {
		t.Fatalf("start: %v", err)
	}
	boots := p.daemon.bootCalls
	reader := workspacev1connect.NewExecutionServiceClient(terminalTestClient(edge, "reader"))
	unscoped := workspacev1connect.NewExecutionServiceClient(terminalTestClient(edge, "unscoped"))
	_, err = unscoped.ListExecutions(ctx, &pb.ListExecutionsRequest{WorkspaceId: p.ID.String()})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	manager := tenantMember(ctx, p.tenantID)
	item := discoverExecution(t, reader, p.ID)
	stored := p.storedExecution(t, p.tenantID, p.daemon.spawns[0].ExecutionID)
	requirePublicExecution(t, created, stored)
	requirePublicExecution(t, item, stored)
	want := &pb.Execution{
		ExecutionId: stored.ID.String(), WorkspaceId: p.ID.String(),
		DisplayName: new("Review output"),
		InitiatorId: new(starter.String()), CreatedAt: created.GetProcess().GetCreatedAt(), Phase: pb.ExecutionPhase_EXECUTION_PHASE_RUNNING,
	}
	if stored.Initiator != starter.UUID() || !proto.Equal(item, want) || stored.DisplayName != want.GetDisplayName() || item.GetExecutionId() != created.GetProcess().GetExecutionId() {
		t.Fatal("discovery changed the initiator, execution ID or startup facts")
	}
	requireProcessAccessDenied(t, edge, item)
	if _, err = p.svc.ChangeWorkspace(manager, p.ID, domain.Disable, ""); err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(discoverExecution(t, reader, p.ID), item) {
		t.Fatal("disabling the workspace changed the retained execution")
	}
	_, err = start.GetProcess(ctx, &pb.GetProcessRequest{WorkspaceId: p.ID.String(), ExecutionId: item.GetExecutionId()})
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeWorkspaceDisabled)
	p.tenants.removeMember(p.tenantID, member)
	_, err = reader.ListExecutions(ctx, &pb.ListExecutionsRequest{WorkspaceId: p.ID.String()})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	_, err = reader.GetExecution(ctx, &pb.GetExecutionRequest{WorkspaceId: p.ID.String(), ExecutionId: item.GetExecutionId()})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, authctx.CodeForbidden)
	if p.daemon.bootCalls != boots || len(p.daemon.spawns) != 1 || len(p.daemon.reads)+len(p.daemon.writes)+len(p.daemon.kills) != 0 {
		t.Fatal("discovery or rejected control reached the daemon")
	}
}

func TestExecutionCatalogOnlyPersistsExplicitPublicLabels(t *testing.T) {
	for _, label := range []string{"", "  \u2003", "  Release checks  "} {
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			p := newWorkspaceCase(t)
			ctx := tenantMember(t.Context(), p.tenantID)
			w, err := p.svc.Open(ctx, p.ID)
			if err != nil {
				t.Fatal(err)
			}
			cmd := w.Command("private-script")
			cmd.DisplayName, cmd.Dir, cmd.Env = label, "private-directory", map[string]string{"INPUT": "private-environment"}
			proc, err := cmd.Spawn(ctx)
			if err != nil || len(p.daemon.spawns) != 1 {
				t.Fatal("expected one command", err)
			}
			defer proc.Detach()
			stored := p.storedExecution(t, p.tenantID, p.daemon.spawns[0].ExecutionID)
			want := strings.TrimSpace(label)
			reader := authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermUse)
			edge := catalogEdge(t, p.fixture, rpckittest.WithStaticAuth(reader))
			item := discoverExecution(t, workspacev1connect.NewExecutionServiceClient(edge.ConnectClient()), p.ID)
			if proc.ExecutionID() != stored.ID || stored.DisplayName != want || item.GetDisplayName() != want || (item.DisplayName == nil) != (want == "") {
				t.Fatal("history did not preserve the optional public label")
			}
			requirePublicExecution(t, item, stored)
		})
	}
}

func catalogAfterLostReply(t *testing.T, p *workspaceCase) workspacev1connect.ExecutionServiceClient {
	t.Helper()
	p.daemon.spawnErr = process.ErrNotConnected
	_, err := p.svc.SpawnProcess(tenantMember(t.Context(), p.tenantID), p.ID, public.CommandSpec{Script: "once"})
	if !errors.Is(err, public.ErrOutcomeUnknown) {
		t.Fatalf("expected a lost start reply: %v", err)
	}
	t.Cleanup(func() {
		if len(p.daemon.spawns) != 1 || len(p.daemon.reads) != 0 {
			t.Error("discovery replayed an uncertain command or read output")
		}
	})
	reader := authctxtest.Customer(uuid.NewV7(), p.tenantID, public.PermUse)
	edge := catalogEdge(t, p.fixture, rpckittest.WithStaticAuth(reader))
	return workspacev1connect.NewExecutionServiceClient(edge.ConnectClient())
}

func TestExecutionCatalogEarlyExitSurvivesLostReply(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	p.daemon.onSpawn = func(req process.SpawnRequest) {
		_, err := p.svc.RecordExit(t.Context(), process.RecordExitInput{
			TenantID: p.tenantID, WorkspaceID: p.ID, CredentialID: p.credentialID, ExecutionID: req.ExecutionID, BootSequence: req.BootSequence, EventID: "early",
			Result: domain.ExecutionResult{Result: domain.ResultExit, ExitCode: new(int32)},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	item := discoverExecution(t, catalogAfterLostReply(t, p), p.ID)
	if item.GetPhase() != pb.ExecutionPhase_EXECUTION_PHASE_FINISHED || item.GetExitKind() != pb.ExecutionExitKind_EXECUTION_EXIT_KIND_EXIT ||
		item.GetFinishedAt() == nil || item.ExitCode == nil || item.GetExitCode() != 0 {
		t.Fatal("lost reply masked a confirmed zero exit")
	}
}

func TestExecutionCatalogUnconfirmedStartThenLost(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	c := catalogAfterLostReply(t, p)
	item := discoverExecution(t, c, p.ID)
	if item.GetPhase() != pb.ExecutionPhase_EXECUTION_PHASE_START_UNCONFIRMED || item.GetFinishedAt() != nil || item.ExitCode != nil ||
		item.Signal != nil || item.GetExitKind() != pb.ExecutionExitKind_EXECUTION_EXIT_KIND_UNSPECIFIED {
		t.Fatal("dispatch alone was mistaken for startup or exit")
	}
	p.expireAndSweepLost(t, p.daemon.spawns[0].ExecutionID)
	item.Phase = pb.ExecutionPhase_EXECUTION_PHASE_OUTCOME_UNKNOWN
	item.ExitKind = pb.ExecutionExitKind_EXECUTION_EXIT_KIND_UNKNOWN
	if !proto.Equal(discoverExecution(t, c, p.ID), item) {
		t.Fatal("loss changed the attempt or invented an exit")
	}
}

func TestExecutionCatalogPagesAreStableAndScoped(t *testing.T) {
	t.Parallel()
	p := newWorkspaceCase(t)
	ctx := t.Context()
	actor, foreign := uuid.NewV7(), uuid.NewV7()
	other := p.createWorkspace(t, p.tenantID)
	remote := p.createWorkspace(t, foreign)
	p.launchExecution(t, p.tenantID, other.ID, domain.NewExecutionID())
	p.launchExecution(t, foreign, remote.ID, domain.NewExecutionID())
	ids := make([]string, 5)
	for i := range ids {
		id := domain.NewExecutionID()
		p.storeUnsent(t, id)
		ids[i] = id.String()
	}
	slices.Sort(ids)
	slices.Reverse(ids)
	edge := catalogEdge(t, p.fixture, withTerminalAuth(map[string]authctx.AuthContext{
		"Bearer local":   authctxtest.Customer(actor, p.tenantID, public.PermUse),
		"Bearer foreign": authctxtest.Customer(actor, foreign, public.PermUse),
	}))
	local := terminalTestClient(edge, "local")
	c := workspacev1connect.NewExecutionServiceClient(local)
	page := func(token string, from int) *pb.ListExecutionsResponse {
		t.Helper()
		got, err := c.ListExecutions(ctx, &pb.ListExecutionsRequest{WorkspaceId: p.ID.String(), PageSize: 2, PageToken: token})
		end := min(from+2, len(ids))
		if err != nil || len(got.GetItems()) != end-from || (got.GetNextPageToken() != "") != (end < len(ids)) {
			t.Fatalf("incorrect page boundaries at %d: len=%d next=%q err=%v", from, len(got.GetItems()), got.GetNextPageToken(), err)
		}
		for i, item := range got.GetItems() {
			if item.GetExecutionId() != ids[from+i] || item.GetWorkspaceId() != p.ID.String() || !item.GetCreatedAt().AsTime().Equal(createdAt) {
				t.Fatalf("unexpected execution at %d: got %s, want %s", from+i, item.GetExecutionId(), ids[from+i])
			}
		}
		return got
	}
	first := page("", 0)
	middle := page(first.GetNextPageToken(), 2)
	page(middle.GetNextPageToken(), 4)
	foreignClient := workspacev1connect.NewExecutionServiceClient(terminalTestClient(edge, "foreign"))
	_, err := foreignClient.ListExecutions(ctx, &pb.ListExecutionsRequest{WorkspaceId: p.ID.String(), PageToken: first.GetNextPageToken()})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, pagination.CodeInvalidPageToken)
	_, err = foreignClient.ListExecutions(ctx, &pb.ListExecutionsRequest{WorkspaceId: p.ID.String()})
	rpckittest.RequireCode(t, err, connect.CodeNotFound, public.CodeNotFound)
	_, err = foreignClient.GetExecution(ctx, &pb.GetExecutionRequest{WorkspaceId: p.ID.String(), ExecutionId: ids[0]})
	rpckittest.RequireCode(t, err, connect.CodeNotFound, public.CodeNotFound)

	for _, target := range []struct {
		client workspacev1connect.ExecutionServiceClient
		id     public.WorkspaceID
	}{{c, other.ID}, {foreignClient, remote.ID}} {
		discoverExecution(t, target.client, target.id)
		_, err = target.client.ListExecutions(ctx, &pb.ListExecutionsRequest{WorkspaceId: target.id.String(), PageToken: first.GetNextPageToken()})
		rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, pagination.CodeInvalidPageToken)
		_, err = target.client.GetExecution(ctx, &pb.GetExecutionRequest{WorkspaceId: target.id.String(), ExecutionId: ids[0]})
		rpckittest.RequireCode(t, err, connect.CodeNotFound, public.CodeNotFound)
	}
	resources := workspacev1connect.NewWorkspaceServiceClient(local)
	_, err = resources.ListWorkspaces(ctx, &pb.ListWorkspacesRequest{PageToken: first.GetNextPageToken()})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, pagination.CodeInvalidPageToken)
	workspaces, err := resources.ListWorkspaces(ctx, &pb.ListWorkspacesRequest{PageSize: 1})
	if err != nil || workspaces.GetNextPageToken() == "" {
		t.Fatalf("expected a workspace cursor: %v", err)
	}
	_, err = c.ListExecutions(ctx, &pb.ListExecutionsRequest{WorkspaceId: p.ID.String(), PageToken: workspaces.GetNextPageToken()})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, pagination.CodeInvalidPageToken)
}
