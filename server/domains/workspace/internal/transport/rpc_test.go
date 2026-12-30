package transport_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	credsvc "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

const (
	testExecutionID = "exec_01arz3ndektsv4rrffq69g5fav"

	operationOK      = workspacev1.OperationOutcome_OPERATION_OUTCOME_OK
	operationFailed  = workspacev1.OperationOutcome_OPERATION_OUTCOME_FAILED
	operationUnknown = workspacev1.OperationOutcome_OPERATION_OUTCOME_UNKNOWN
)

type staticAuth struct {
	result httpkit.AuthResult
}

type fakeService struct {
	tenantID         uuid.UUID
	workspace        domain.WorkspaceInfo
	registration     registry.RegisterMachineInput
	getWorkspaceID   public.WorkspaceID
	execution        domain.ExecutionSummary
	executionID      string
	pageSize         int32
	pageToken        string
	credential       domain.WorkspaceCredential
	issueCredential  credsvc.IssueCredentialInput
	getCredential    credsvc.GetCredentialInput
	revokeCredential credsvc.RevokeCredentialInput
	scriptCatalog    registry.ScriptCatalog
	upsertScriptIn   registry.UpsertScriptInput
	upsertScriptOut  domain.WorkspaceScript
	deletedScript    string
	refreshedWS      public.WorkspaceID
}

type processCall struct {
	tenant, principal uuid.UUID
	key               spi.ProcessKey
}

type processStub struct {
	info                               spi.ProcessInfo
	last                               processCall
	startErr, getErr, inputErr         error
	spec                               public.CommandSpec
	data                               []byte
	closed                             bool
	starts, inspections, kills, writes int
}

type withHistory struct {
	processStub
	output        public.Output
	readErr       error
	offset, limit int64
}

func (a staticAuth) Authenticate(*http.Request) (httpkit.AuthResult, error) {
	return a.result, nil
}

func authenticatedAuth(ac authctx.AuthContext) httpkit.Authenticator {
	return staticAuth{result: httpkit.AuthResult{Context: ac}}
}

func (f *fakeService) RegisterMachine(_ context.Context, in registry.RegisterMachineInput) (domain.WorkspaceInfo, error) {
	f.registration = in
	return f.workspace, nil
}

func (f *fakeService) ListWorkspaces(context.Context, int32, string) (pagination.PageResult[domain.WorkspaceInfo], error) {
	return pagination.PageResult[domain.WorkspaceInfo]{Items: []domain.WorkspaceInfo{f.workspace}}, nil
}

func (f *fakeService) GetWorkspace(_ context.Context, in registry.GetWorkspaceInput) (domain.WorkspaceInfo, error) {
	f.tenantID, f.getWorkspaceID = in.TenantID, in.WorkspaceID
	return f.workspace, nil
}

func (f *fakeService) ListExecutions(ctx context.Context, id public.WorkspaceID, size int32, token string) (pagination.PageResult[domain.ExecutionSummary], error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return pagination.PageResult[domain.ExecutionSummary]{}, err
	}
	f.tenantID, f.getWorkspaceID, f.pageSize, f.pageToken = ac.TenantID, id, size, token
	return pagination.PageResult[domain.ExecutionSummary]{Items: []domain.ExecutionSummary{f.execution}, NextPageToken: "next", PrevPageToken: "prev"}, nil
}

func (f *fakeService) GetExecution(_ context.Context, id public.WorkspaceID, executionID string) (domain.ExecutionSummary, error) {
	f.getWorkspaceID, f.executionID = id, executionID
	return f.execution, nil
}

func testProcessKey(t *testing.T, workspace public.WorkspaceID) spi.ProcessKey {
	t.Helper()
	id, err := public.ParseExecutionID(testExecutionID)
	if err != nil {
		t.Fatal(err)
	}
	return spi.ProcessKey{WorkspaceID: workspace, ExecutionID: id}
}

func (f *fakeService) IssueCredential(_ context.Context, in credsvc.IssueCredentialInput) (domain.IssuedWorkspaceCredential, error) {
	f.tenantID, f.issueCredential = in.TenantID, in
	return domain.IssuedWorkspaceCredential{Credential: f.credential, Token: "secret-token"}, nil
}

func (f *fakeService) GetCredential(_ context.Context, in credsvc.GetCredentialInput) (domain.WorkspaceCredential, error) {
	f.tenantID, f.getCredential = in.TenantID, in
	return f.credential, nil
}

func (f *fakeService) RevokeCredential(_ context.Context, in credsvc.RevokeCredentialInput) (domain.WorkspaceCredential, error) {
	f.tenantID, f.revokeCredential = in.TenantID, in
	return f.credential, nil
}

func (f *fakeService) TransferWorkspaceScope(context.Context, registry.TransferWorkspaceScopeInput) (domain.WorkspaceInfo, error) {
	return f.workspace, nil
}

func (f *fakeService) ChangeWorkspace(context.Context, public.WorkspaceID, domain.Change, string) (domain.WorkspaceInfo, error) {
	return f.workspace, nil
}

func (f *fakeService) ListWorkspaceScripts(_ context.Context, tenantID uuid.UUID, _ public.WorkspaceID) (registry.ScriptCatalog, error) {
	f.tenantID = tenantID
	return f.scriptCatalog, nil
}

func (f *fakeService) UpsertWorkspaceScript(_ context.Context, in registry.UpsertScriptInput) (domain.WorkspaceScript, error) {
	f.tenantID = in.TenantID
	f.upsertScriptIn = in
	if f.upsertScriptOut.Name != "" {
		return f.upsertScriptOut, nil
	}
	return domain.WorkspaceScript{
		TenantID:     in.TenantID,
		WorkspaceID:  in.WorkspaceID,
		Name:         in.Name,
		BaseExecutor: in.BaseExecutor,
		Script:       in.Script,
		Description:  in.Description,
	}, nil
}

func (f *fakeService) DeleteWorkspaceScript(_ context.Context, tenantID uuid.UUID, _ public.WorkspaceID, name string) error {
	f.tenantID = tenantID
	f.deletedScript = name
	return nil
}

func (f *fakeService) RefreshWorkspaceExecutors(_ context.Context, tenantID uuid.UUID, wsID public.WorkspaceID) (registry.ScriptCatalog, error) {
	f.tenantID = tenantID
	f.refreshedWS = wsID
	return f.scriptCatalog, nil
}

func (p *processStub) SpawnProcess(ctx context.Context, id public.WorkspaceID, spec public.CommandSpec) (spi.ProcessInfo, error) {
	p.starts++
	p.spec = spec
	if err := p.record(ctx, spi.ProcessKey{WorkspaceID: id}); err != nil {
		return spi.ProcessInfo{}, err
	}
	return p.info, p.startErr
}

func (p *processStub) GetProcess(ctx context.Context, key spi.ProcessKey) (spi.ProcessInfo, error) {
	p.inspections++
	if err := p.record(ctx, key); err != nil {
		return spi.ProcessInfo{}, err
	}
	return p.info, p.getErr
}

func (p *processStub) RequestKill(ctx context.Context, key spi.ProcessKey) (spi.ProcessInfo, error) {
	p.kills++
	return p.info, p.record(ctx, key)
}

func (p *processStub) SendInput(ctx context.Context, key spi.ProcessKey, data []byte, closeInput bool) error {
	p.writes++
	p.data, p.closed = data, closeInput
	if err := p.record(ctx, key); err != nil {
		return err
	}
	return p.inputErr
}

func (p *processStub) record(ctx context.Context, key spi.ProcessKey) error {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return err
	}
	p.last = processCall{tenant: ac.TenantID, principal: authctx.ResolveTenantAuditActor(ctx, ac.ActorID).ActorID, key: key}
	return nil
}

func (p *withHistory) ReadOutput(ctx context.Context, key spi.ProcessKey, offset, limit int64) (public.Output, error) {
	p.offset, p.limit = offset, limit
	if err := p.record(ctx, key); err != nil {
		return public.Output{}, err
	}
	return p.output, p.readErr
}

func customerClient(t *testing.T, h *transport.Handler, auth httpkit.Authenticator) *connect.Client {
	t.Helper()
	reg := rpckit.NewRegistrar(commonv1.Plane_PLANE_CUSTOMER)
	router := httpkit.NewRouter()
	h.RegisterPublic(reg, router)
	if err := reg.ValidateAllAnnotated(); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewTestServer(t, httpkit.EdgeMiddleware(router, httpkit.DefaultEdgeConfig(), auth, nil))
	return rpckit.NewClient(srv.Client(), srv.URL)
}

func rpcAs(t *testing.T, principal string) context.Context {
	t.Helper()
	ctx, info := connect.NewClientContext(t.Context())
	info.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer "+principal)
	return ctx
}

func processClient(t *testing.T, p spi.Processes) *connect.Client {
	t.Helper()
	return executionClient(t, &fakeService{}, p)
}

func executionClient(t *testing.T, svc transport.Service, p spi.Processes) *connect.Client {
	t.Helper()
	ac := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermUse)
	return customerClient(t, transport.NewHandler(svc, p), authenticatedAuth(ac))
}

func TestCustomerRPCTenantScopeAndMappings(t *testing.T) {
	t.Parallel()
	tenantID, actorID := uuid.NewV7(), uuid.NewV7()
	workspaceID := public.NewWorkspaceID()
	createdAt := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	svc := &fakeService{workspace: domain.WorkspaceInfo{
		Registration: domain.Registration{Lifecycle: domain.Registered, ID: workspaceID, TenantID: tenantID, Name: "builder", CreatedAt: createdAt},
		Environment:  public.EnvironmentInfo{Availability: public.Online, Process: true, PTY: true, ProcessInspection: true},
	}}
	key := testProcessKey(t, workspaceID)
	p := &withHistory{output: public.Output{Data: []byte("output!!"), Offset: 6, Segments: []public.OutputSegment{{Stream: public.StreamStdout, Length: 6}, {Stream: public.StreamStderr, Length: 2}}}}
	p.info = spi.ProcessInfo{ProcessKey: key, CanInput: true, CreatedAt: createdAt, Outcome: &spi.ProcessOutcome{Kind: spi.Exited, ExitCode: new(int32(0)), StdoutOffset: new(int64(14))}}
	srv := customerClient(t, transport.NewHandler(svc, p),
		rpckittest.HeaderAuth(httpkit.HeaderAuthorization, map[string]authctx.AuthContext{"Bearer customer": authctxtest.Customer(actorID, tenantID, public.PermUse)}))
	client := workspacev1connect.NewWorkspaceServiceClient(srv)
	_, err := client.RegisterMachine(t.Context(), &workspacev1.RegisterMachineRequest{Name: "builder"})
	rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, "")
	ctx := rpcAs(t, "customer")

	createdWorkspace, err := client.RegisterMachine(ctx, &workspacev1.RegisterMachineRequest{Name: "builder"})
	if err != nil || createdWorkspace.GetWorkspace().GetId() != workspaceID.String() || createdWorkspace.GetWorkspace().GetName() != "builder" ||
		createdWorkspace.GetWorkspace().GetLifecycle() != workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_REGISTERED ||
		createdWorkspace.GetWorkspace().GetEnvironment().GetAvailability() != workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE {
		t.Fatalf("RegisterMachine = (%+v, %v)", createdWorkspace, err)
	}
	if svc.registration != (registry.RegisterMachineInput{OwnerScope: domain.OwnerScopeUser, TenantID: tenantID, Name: "builder"}) {
		t.Fatalf("workspace input was not scoped: %+v", svc)
	}
	gotWorkspace, err := client.GetWorkspace(ctx, &workspacev1.GetWorkspaceRequest{WorkspaceId: workspaceID.String()})
	if err != nil || gotWorkspace.GetWorkspace().GetId() != workspaceID.String() || svc.getWorkspaceID != workspaceID {
		t.Fatalf("GetWorkspace = (%+v, %v), input ID %s", gotWorkspace, err, svc.getWorkspaceID)
	}
	env := gotWorkspace.GetWorkspace().GetEnvironment()
	if !env.GetProcessInspection() || env.GetOutputHistory() || !env.GetPty() {
		t.Fatalf("workspace capabilities = %v", gotWorkspace)
	}
	proc := workspacev1connect.NewProcessControlServiceClient(srv)
	start, err := proc.SpawnProcess(ctx, &workspacev1.SpawnProcessRequest{
		WorkspaceId: workspaceID.String(), Script: "go test", Dir: "src", Env: map[string]string{"MODE": "test"}, TimeoutNanos: int64(time.Minute),
	})
	result := start.GetProcess().GetOutcome()
	if err != nil || start.GetOutcome() != operationOK || start.GetProcess().GetExecutionId() != testExecutionID || !start.GetProcess().GetCanInput() || !start.GetProcess().GetCreatedAt().AsTime().Equal(createdAt) ||
		result.GetKind() != workspacev1.ProcessOutcomeKind_PROCESS_OUTCOME_KIND_EXITED || result.ExitCode == nil || result.GetExitCode() != 0 || result.GetStdoutOffset() != 14 {
		t.Fatalf("SpawnProcess = (%v, %v)", start, err)
	}
	if p.starts != 1 || p.last != (processCall{tenant: tenantID, principal: actorID, key: spi.ProcessKey{WorkspaceID: workspaceID}}) ||
		p.spec.Script != "go test" || p.spec.Dir != "src" || p.spec.Env["MODE"] != "test" || p.spec.Timeout != time.Minute || p.spec.TTY {
		t.Fatalf("unexpected process input: %+v %+v", p.last, p.spec)
	}
	if _, err = proc.SpawnProcess(ctx, &workspacev1.SpawnProcessRequest{WorkspaceId: workspaceID.String(), Script: "top", Tty: true}); err != nil || !p.spec.TTY {
		t.Fatalf("explicit PTY start = %+v, %v", p.spec, err)
	}
	read := &workspacev1.ReadOutputRequest{WorkspaceId: workspaceID.String(), ExecutionId: testExecutionID, ByteOffset: 6, MaxBytes: 1024}
	output, err := proc.ReadOutput(ctx, read)
	if err != nil || string(output.GetData()) != "output!!" || output.GetByteOffset() != 6 || output.GetNextByteOffset() != 14 || output.GetEof() ||
		len(output.GetSegments()) != 2 || output.GetSegments()[0].GetStream() != workspacev1.OutputStream_OUTPUT_STREAM_STDOUT || output.GetSegments()[0].GetLength() != 6 ||
		output.GetSegments()[1].GetStream() != workspacev1.OutputStream_OUTPUT_STREAM_STDERR || output.GetSegments()[1].GetLength() != 2 {
		t.Fatalf("ReadOutput = (%v, %v)", output, err)
	}
	if p.last != (processCall{tenant: tenantID, principal: actorID, key: key}) || p.offset != 6 || p.limit != 1024 || p.inspections != 0 {
		t.Fatalf("unexpected output input: %+v", p)
	}
	p.readErr = public.ErrWorkspaceRestarted
	_, err = proc.ReadOutput(ctx, read)
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeWorkspaceRestarted)
}

func TestRegistrationUsesTenantScopeAndLifecycleRequiresLogin(t *testing.T) {
	t.Parallel()
	actor, tenant := uuid.NewV7(), uuid.NewV7()
	id := public.NewWorkspaceID()
	pat := authctxtest.Machine(actor, tenant, authctx.CredentialPAT, public.PermUse)
	pat.CredentialID = iampub.NewPersonalAccessTokenID().String()
	keyID := iampub.NewTenantAPIKeyID()
	key := authctxtest.Machine(keyID.UUID(), tenant, authctx.CredentialTenantAPIKey, public.PermUse)
	key.CredentialID, key.CredentialIssuerID = keyID.String(), actor
	for name, tc := range map[string]struct {
		ac               authctx.AuthContext
		register, change bool
	}{
		"session":        {authctxtest.Customer(actor, tenant, public.PermUse), true, true},
		"personal token": {pat, true, false},
		"tenant key":     {key, true, false},
		"no scope":       {authctxtest.Customer(actor, tenant), false, false},
		"daemon":         {authctxtest.Machine(uuid.NewV7(), tenant, authctx.CredentialMachine, public.PermConnect), false, false},
	} {
		t.Run(name, func(t *testing.T) {
			svc := &fakeService{workspace: domain.WorkspaceInfo{Registration: domain.Registration{ID: id, TenantID: tenant, Name: "builder"}}}
			client := workspacev1connect.NewWorkspaceServiceClient(customerClient(t, transport.NewHandler(svc, nil), authenticatedAuth(tc.ac)))
			req := &workspacev1.RegisterMachineRequest{Name: "builder"}
			req.ProtoReflect().SetUnknown(protowire.AppendVarint(protowire.AppendTag(nil, 2, protowire.VarintType), 99))
			created, err := client.RegisterMachine(t.Context(), req)
			if !tc.register {
				rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
				if created != nil || svc.registration != (registry.RegisterMachineInput{}) {
					t.Fatal("registration reached the service without workspace access")
				}
			} else if err != nil || svc.registration != (registry.RegisterMachineInput{OwnerScope: domain.OwnerScopeUser, TenantID: tenant, Name: req.GetName()}) || created.GetWorkspace().GetId() != id.String() {
				t.Fatalf("registration = (%v, %v), input = %+v", created, err, svc.registration)
			}
			changed, err := client.DisableWorkspace(t.Context(), &workspacev1.DisableWorkspaceRequest{WorkspaceId: id.String()})
			if !tc.change {
				rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
			} else if err != nil || changed.GetWorkspace().GetId() != id.String() {
				t.Fatalf("disable = (%v, %v)", changed, err)
			}
		})
	}
}

func TestExecutionDiscoveryDoesNotAccessProcessesOrBypassScope(t *testing.T) {
	t.Parallel()
	tenant, workspace := uuid.NewV7(), public.NewWorkspaceID()
	start := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	item := domain.ExecutionSummary{
		ID: domain.NewExecutionID().String(), WorkspaceID: workspace, DisplayName: "Setup",
		InitiatorID: iampub.NewTenantAPIKeyID().String(), CreatedAt: start, Phase: public.ExecutionPhaseFinished,
		AccessRevoked: true, FinishedAt: new(start.Add(time.Minute)), ExitKind: "exit", ExitCode: new(int32(0)),
	}
	svc := &fakeService{execution: item}
	p := &withHistory{}
	reader := authctxtest.Customer(uuid.NewV7(), tenant, public.PermUse)
	edge := customerClient(t, transport.NewHandler(svc, p), authenticatedAuth(reader))
	client := workspacev1connect.NewExecutionServiceClient(edge)
	page, err := client.ListExecutions(t.Context(), &workspacev1.ListExecutionsRequest{WorkspaceId: workspace.String(), PageSize: 7, PageToken: "cursor"})
	if err != nil || len(page.GetItems()) != 1 || page.GetNextPageToken() != "next" || page.GetPrevPageToken() != "prev" {
		t.Fatalf("ListExecutions = (%v, %v)", page, err)
	}
	got := page.GetItems()[0]
	want := &workspacev1.Execution{
		ExecutionId: item.ID, WorkspaceId: workspace.String(), InitiatorId: new(item.InitiatorID),
		DisplayName: new(item.DisplayName),
		CreatedAt:   timestamppb.New(start), FinishedAt: timestamppb.New(*item.FinishedAt),
		Phase: workspacev1.ExecutionPhase_EXECUTION_PHASE_FINISHED, AccessRevoked: true,
		ExitKind: workspacev1.ExecutionExitKind_EXECUTION_EXIT_KIND_EXIT, ExitCode: new(int32(0)),
		TerminationReason: workspacev1.ExecutionTerminationReason_EXECUTION_TERMINATION_REASON_UNSPECIFIED,
	}
	if !proto.Equal(got, want) {
		t.Fatalf("execution evidence = %v, want %v", got, want)
	}
	detail, err := client.GetExecution(t.Context(), &workspacev1.GetExecutionRequest{WorkspaceId: workspace.String(), ExecutionId: got.GetExecutionId()})
	if err != nil || !proto.Equal(detail.GetExecution(), got) {
		t.Fatalf("GetExecution = (%v, %v)", detail, err)
	}
	reader.Permissions = nil
	denied := customerClient(t, transport.NewHandler(svc, p), authenticatedAuth(reader))
	proc := workspacev1connect.NewProcessControlServiceClient(denied)
	_, err = proc.ReadOutput(t.Context(), &workspacev1.ReadOutputRequest{WorkspaceId: workspace.String(), ExecutionId: got.GetExecutionId(), MaxBytes: 1})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	_, err = proc.KillProcess(t.Context(), &workspacev1.KillProcessRequest{WorkspaceId: workspace.String(), ExecutionId: got.GetExecutionId()})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	if p.starts != 0 || p.inspections != 0 || p.kills != 0 || p.limit != 0 {
		t.Fatal("summary discovery accessed the process")
	}
}

func TestKillProcessRequiresWorkspaceScopeAndUsesTheCallersTenant(t *testing.T) {
	t.Parallel()
	tenantID, actor := uuid.NewV7(), uuid.NewV7()
	key := testProcessKey(t, public.NewWorkspaceID())
	p := &processStub{info: spi.ProcessInfo{ProcessKey: key}, getErr: public.ErrUnsupported}
	svc := &fakeService{}
	srv := customerClient(t, transport.NewHandler(svc, p), rpckittest.HeaderAuth(httpkit.HeaderAuthorization, map[string]authctx.AuthContext{
		"Bearer unscoped": authctxtest.Customer(uuid.NewV7(), tenantID),
		"Bearer member":   authctxtest.Customer(actor, tenantID, public.PermUse),
	}))
	client := workspacev1connect.NewProcessControlServiceClient(srv)
	_, err := client.KillProcess(rpcAs(t, "unscoped"), &workspacev1.KillProcessRequest{WorkspaceId: key.WorkspaceID.String(), ExecutionId: testExecutionID})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	_, err = client.KillProcess(rpcAs(t, "member"), &workspacev1.KillProcessRequest{WorkspaceId: "unknown", ExecutionId: testExecutionID})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, "")
	_, err = client.KillProcess(rpcAs(t, "member"), &workspacev1.KillProcessRequest{WorkspaceId: key.WorkspaceID.String()})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	got, err := client.KillProcess(rpcAs(t, "member"), &workspacev1.KillProcessRequest{WorkspaceId: key.WorkspaceID.String(), ExecutionId: testExecutionID})
	if err != nil || got.GetProcess().GetExecutionId() != testExecutionID || got.GetProcess().GetOutcome() != nil {
		t.Fatalf("KillProcess = (%v, %v)", got, err)
	}
	if want := (processCall{tenant: tenantID, principal: actor, key: key}); p.last != want || p.kills != 1 || p.inspections != 0 {
		t.Fatalf("kill input = %+v, want %+v", p, want)
	}
}

func TestCredentialRPCsAreInteractiveAndScopedToTheCaller(t *testing.T) {
	t.Parallel()
	tenantID, actorID := uuid.NewV7(), uuid.NewV7()
	revokedAt := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	credential := domain.WorkspaceCredential{
		ID: domain.NewCredentialID(), TenantID: tenantID, WorkspaceID: public.NewWorkspaceID(),
		TokenPrefix: "mc_wk_live_AB", CreatedAt: revokedAt.Add(-time.Hour), RevokedAt: &revokedAt,
	}
	svc := &fakeService{credential: credential}
	srv := customerClient(t, transport.NewHandler(svc, nil), rpckittest.HeaderAuth(httpkit.HeaderAuthorization, map[string]authctx.AuthContext{
		"Bearer member":   authctxtest.Customer(actorID, tenantID, public.PermUse),
		"Bearer unscoped": authctxtest.Customer(actorID, tenantID),
		"Bearer api-key":  authctxtest.Machine(uuid.NewV7(), tenantID, authctx.CredentialTenantAPIKey, public.PermUse),
		"Bearer pat":      authctxtest.Machine(actorID, tenantID, authctx.CredentialPAT, public.PermUse),
		"Bearer daemon":   authctxtest.Machine(uuid.NewV7(), tenantID, authctx.CredentialMachine, public.PermConnect),
	}))
	client := workspacev1connect.NewMachineCredentialServiceClient(srv)
	for _, principal := range []string{"unscoped", "api-key", "pat", "daemon"} {
		_, err := client.IssueWorkspaceCredential(rpcAs(t, principal), &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: credential.WorkspaceID.String()})
		rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
		_, err = client.GetWorkspaceCredential(rpcAs(t, principal), &workspacev1.GetWorkspaceCredentialRequest{WorkspaceId: credential.WorkspaceID.String()})
		rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
		_, err = client.RevokeWorkspaceCredential(rpcAs(t, principal), &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: credential.ID.String()})
		rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	}
	issueCtx, issueInfo := connect.NewClientContext(t.Context())
	issueInfo.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer member")
	issued, err := client.IssueWorkspaceCredential(issueCtx, &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: credential.WorkspaceID.String()})
	if err != nil || issued.GetToken() != "secret-token" || issueInfo.ResponseHeader().Get(httpkit.HeaderCacheControl) != httpkit.CacheControlNoStore {
		t.Fatalf("IssueWorkspaceCredential = (%+v, %v)", issued, err)
	}
	if want := (credsvc.IssueCredentialInput{TenantID: tenantID, WorkspaceID: credential.WorkspaceID}); svc.issueCredential != want {
		t.Fatalf("issue input = %+v, want %+v", svc.issueCredential, want)
	}
}

func TestProcessValidationAndRetiredFields(t *testing.T) {
	t.Parallel()
	ctx := authctxtest.WithCustomer(t.Context(), uuid.NewV7(), uuid.NewV7(), public.PermUse)
	key := testProcessKey(t, public.NewWorkspaceID())
	p := &processStub{info: spi.ProcessInfo{ProcessKey: key}}
	h := transport.NewHandler(&fakeService{}, p)
	_, err := h.SpawnProcess(ctx, &workspacev1.SpawnProcessRequest{WorkspaceId: key.WorkspaceID.String(), Script: "  "})
	apperrtest.RequireViolation(t, err, "script", apperr.ViolationRequired)
	_, err = h.SpawnProcess(ctx, &workspacev1.SpawnProcessRequest{WorkspaceId: key.WorkspaceID.String(), Script: "sh", TimeoutNanos: -1})
	apperrtest.RequireViolation(t, err, "timeout_nanos", apperr.ViolationMinValue)
	_, err = h.SendInput(ctx, &workspacev1.SendInputRequest{WorkspaceId: key.WorkspaceID.String(), ExecutionId: testExecutionID})
	apperrtest.RequireViolation(t, err, "data", apperr.ViolationInvalidFormat)
	_, err = h.SpawnProcess(ctx, &workspacev1.SpawnProcessRequest{WorkspaceId: key.WorkspaceID.String(), Script: "sh", DisplayName: new(strings.Repeat("x", 121))})
	apperrtest.RequireViolation(t, err, "display_name", apperr.ViolationMaxLength)
	if p.starts != 0 || p.writes != 0 {
		t.Fatal("invalid request reached process service")
	}

	// Retired CloseStdin route must not be mounted.
	client := executionClient(t, &fakeService{}, &withHistory{})
	err = client.CallUnary(t.Context(), connect.Spec{StreamType: connect.StreamTypeUnary, Procedure: "/memoh.workspace.v1.ProcessControlService/CloseStdin"}, &emptypb.Empty{}, &emptypb.Empty{})
	rpckittest.RequireCode(t, err, connect.CodeNotFound, "rpc.procedure_not_found")
}

func TestInputRPCReportsOnlyConfirmedEffects(t *testing.T) {
	t.Parallel()
	key := testProcessKey(t, public.NewWorkspaceID())
	p := &processStub{}
	client := workspacev1connect.NewProcessControlServiceClient(processClient(t, p))
	send := &workspacev1.SendInputRequest{WorkspaceId: key.WorkspaceID.String(), ExecutionId: testExecutionID, Data: []byte("payload")}
	for i, tc := range []struct {
		err     error
		outcome workspacev1.OperationOutcome
		code    string
	}{
		{nil, operationOK, ""},
		{io.ErrClosedPipe, operationFailed, ""},
		{public.ErrOutcomeUnknown, operationUnknown, ""},
		{errors.Join(public.ErrOutcomeUnknown, public.ErrWorkspaceRestarted), operationUnknown, ""},
		{public.ErrAccessRevoked, 0, public.CodeAccessRevoked},
		{public.ErrUnsupported, 0, public.CodeProtocolUnsupported},
	} {
		p.inputErr = tc.err
		sent, sendErr := client.SendInput(t.Context(), send)
		if p.last.key != key || string(p.data) != "payload" || p.writes != i+1 {
			t.Fatalf("unexpected write: %+v", p)
		}
		if tc.code != "" {
			rpckittest.RequireCode(t, sendErr, connect.CodeFailedPrecondition, tc.code)
			if sent != nil {
				t.Fatal("rejected operation returned an outcome")
			}
		} else if sendErr != nil || sent.GetOutcome() != tc.outcome {
			t.Fatalf("input error %v: send = (%v, %v)", tc.err, sent, sendErr)
		}
	}
}

func TestInputRPCClosesStdinWithOrWithoutData(t *testing.T) {
	t.Parallel()
	key := testProcessKey(t, public.NewWorkspaceID())
	p := &processStub{}
	client := workspacev1connect.NewProcessControlServiceClient(processClient(t, p))
	for _, data := range []string{"", "last"} {
		res, err := client.SendInput(t.Context(), &workspacev1.SendInputRequest{
			WorkspaceId: key.WorkspaceID.String(), ExecutionId: testExecutionID, Data: []byte(data), CloseStdin: true,
		})
		if err != nil || res.GetOutcome() != operationOK || !p.closed || string(p.data) != data {
			t.Fatalf("close after %q: %v, %v, %+v", data, res, err, p)
		}
	}
}

func stdoutSegment(n int) []public.OutputSegment {
	return []public.OutputSegment{{Stream: public.StreamStdout, Length: n}}
}

func TestReadOutputReportsExplicitGapAndTailLoss(t *testing.T) {
	t.Parallel()
	key := testProcessKey(t, public.NewWorkspaceID())
	p := &withHistory{
		output:  public.Output{Offset: 9, Data: []byte("tail"), Segments: stdoutSegment(4), EOF: true},
		readErr: public.ErrOutputLost,
	}
	client := workspacev1connect.NewProcessControlServiceClient(processClient(t, p))
	read := &workspacev1.ReadOutputRequest{WorkspaceId: key.WorkspaceID.String(), ExecutionId: testExecutionID, ByteOffset: 4, MaxBytes: 8}
	tail, err := client.ReadOutput(t.Context(), read)
	if err != nil || string(tail.GetData()) != "tail" || tail.GetByteOffset() != 9 || tail.GetNextByteOffset() != 13 || tail.GetEof() || p.last.key != key {
		t.Fatalf("retained tail with gap = (%v, %v), call = %+v", tail, err, p.last)
	}
	read.ByteOffset = tail.GetNextByteOffset()
	p.output = public.Output{}
	_, err = client.ReadOutput(t.Context(), read)
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeOutputLost)

	// Reject backward offsets, oversized chunks, and unreported loss at the requested offset.
	for _, bad := range []public.Output{
		{Offset: 3, Data: []byte("bad"), Segments: stdoutSegment(3)},
		{Offset: 13, Data: []byte("123456789"), Segments: stdoutSegment(9)},
		{Offset: 13, Lost: 2, Data: []byte("tail"), Segments: stdoutSegment(4)},
		{Offset: 13, Data: []byte("tail")},
		{Offset: 13, Data: []byte("tail"), Segments: stdoutSegment(3)},
	} {
		p.output = bad
		p.readErr = nil
		got, readErr := client.ReadOutput(t.Context(), read)
		rpckittest.RequireCode(t, readErr, connect.CodeFailedPrecondition, public.CodeOutputLost)
		if got != nil {
			t.Fatalf("delivered invalid range: %v", bad)
		}
	}
}

func TestSpawnProcessPreservesAnUncertainAttempt(t *testing.T) {
	t.Parallel()
	key := testProcessKey(t, public.NewWorkspaceID())
	p := &processStub{}
	actor := authctxtest.Customer(uuid.NewV7(), uuid.NewV7(), public.PermUse)
	client := workspacev1connect.NewProcessControlServiceClient(customerClient(t, transport.NewHandler(&fakeService{}, p), authenticatedAuth(actor)))
	req := &workspacev1.SpawnProcessRequest{WorkspaceId: key.WorkspaceID.String(), Script: "once"}
	p.info = spi.ProcessInfo{ProcessKey: key}
	p.startErr = &public.StartUncertainError{ExecutionID: key.ExecutionID}
	got, err := client.SpawnProcess(t.Context(), req)
	if err != nil || got.GetOutcome() != operationUnknown || got.GetProcess().GetExecutionId() != testExecutionID {
		t.Fatalf("unconfirmed start = (%v, %v)", got, err)
	}
	p.startErr = public.ErrStartFailed
	_, err = client.SpawnProcess(t.Context(), req)
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeStartFailed)
}
