package transport_test

import (
	"context"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	workspacev1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	credsvc "github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type viewerRead struct {
	TenantID   uuid.UUID
	TerminalID domain.TerminalID
	AfterSeq   uint64
}
type processWrite struct {
	TenantID        uuid.UUID
	TerminalID      domain.TerminalID
	Data            []byte
	InteractiveOnly bool
}
type outputRead struct {
	TerminalID    domain.TerminalID
	Channel       domain.Channel
	Offset, Limit int64
}
type fakeService struct {
	readError           error
	viewer              process.UpdateViewerInput
	readViewer          viewerRead
	write               processWrite
	tenantID            uuid.UUID
	workspace           domain.WorkspaceInfo
	terminal            domain.Terminal
	createWorkspaceName string
	getWorkspaceID      public.WorkspaceID
	createTerminal      process.LaunchInput
	killTerminal        process.GetTerminalInput
	readOutput          outputRead
	credential          domain.WorkspaceCredential
	issueCredential     credsvc.IssueCredentialInput
	getCredential       credsvc.GetCredentialInput
	revokeCredential    credsvc.RevokeCredentialInput
}

func (f *fakeService) CreateWorkspace(_ context.Context, in registry.CreateWorkspaceInput) (domain.WorkspaceInfo, error) {
	f.tenantID, f.createWorkspaceName = in.TenantID, in.Name
	return f.workspace, nil
}

func (f *fakeService) ListWorkspaces(context.Context, int32, string) (pagination.PageResult[domain.WorkspaceInfo], error) {
	return pagination.PageResult[domain.WorkspaceInfo]{Items: []domain.WorkspaceInfo{f.workspace}}, nil
}

func (f *fakeService) GetWorkspace(_ context.Context, in registry.GetWorkspaceInput) (domain.WorkspaceInfo, error) {
	f.tenantID, f.getWorkspaceID = in.TenantID, in.WorkspaceID
	return f.workspace, nil
}

func (f *fakeService) SpawnProcess(ctx context.Context, id public.WorkspaceID, spec public.CommandSpec) (domain.Terminal, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return domain.Terminal{}, err
	}
	f.createTerminal = process.LaunchInput{TenantID: ac.TenantID, WorkspaceID: id, TerminalID: f.terminal.ID, Argv: spec.Args, PTY: domain.PTYSize{Rows: int32(spec.Terminal.Rows), Cols: int32(spec.Terminal.Columns)}}
	f.terminal.Ref = "opaque"
	return f.terminal, nil
}

func (f *fakeService) LookupProcess(ctx context.Context, id public.WorkspaceID, ref public.ProcessRef) (domain.Terminal, error) {
	ac, err := authctx.RequireTenant(ctx)
	if err != nil {
		return domain.Terminal{}, err
	}
	if ref != "opaque" {
		return domain.Terminal{}, public.ErrProcessNotFound
	}
	t := f.terminal
	t.Ref = ref
	t.TenantID = ac.TenantID
	t.WorkspaceID = id
	return t, nil
}

func (f *fakeService) KillProcess(_ context.Context, t domain.Terminal) (domain.Terminal, error) {
	f.killTerminal = process.GetTerminalInput{TenantID: t.TenantID, TerminalID: t.ID}
	return t, nil
}

func (f *fakeService) UpdateProcessViewer(_ context.Context, _ domain.Terminal, in process.UpdateViewerInput) error {
	f.viewer = in
	return nil
}

func (f *fakeService) ReadProcessViewer(_ context.Context, t domain.Terminal, after uint64) (domain.ViewerFrame, error) {
	f.readViewer = viewerRead{TenantID: t.TenantID, TerminalID: t.ID, AfterSeq: after}
	return domain.ViewerFrame{SnapshotRequired: true}, nil
}

func (f *fakeService) ProcessInput(_ context.Context, t domain.Terminal, data []byte, _ bool) (domain.WriteOutcome, error) {
	f.write = processWrite{TenantID: t.TenantID, TerminalID: t.ID, Data: data, InteractiveOnly: t.PTY.Enabled()}
	return domain.WriteOK, nil
}

func (f *fakeService) ReadProcessOutput(_ context.Context, t domain.Terminal, ch public.Stream, off, limit int64) (public.Output, error) {
	f.readOutput = outputRead{TerminalID: t.ID, Offset: off, Limit: limit, Channel: domain.Channel(ch)}
	return public.Output{Data: []byte("output!!")}, f.readError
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

func TestCustomerRPCTenantScopeAndMappings(t *testing.T) {
	tenantID, actorID := uuid.NewV7(), uuid.NewV7()
	workspaceID, terminalID := public.NewWorkspaceID(), domain.NewTerminalID()
	createdAt := time.Date(2026, 6, 1, 9, 0, 0, 0, time.UTC)
	code, stdout := int32(0), int64(14)
	svc := &fakeService{
		workspace: domain.WorkspaceInfo{
			Registration: domain.Registration{Provider: domain.UserMachine, Lifecycle: domain.Registered, ID: workspaceID, TenantID: tenantID, Name: "builder", CreatedAt: createdAt},
			Environment:  public.EnvironmentInfo{Availability: public.Online},
		},
		terminal: domain.Terminal{ID: terminalID, TenantID: tenantID, WorkspaceID: workspaceID, BootSequence: 4, SpawnMayHaveBeenSent: true, CreatedAt: createdAt, Result: &domain.TerminalResult{Result: domain.ResultExit, ExitCode: &code, StdoutOffset: &stdout, FinishedAt: createdAt}},
	}
	h := transport.NewHandler(svc)
	srv := rpckittest.NewEdgeServer(t, func(reg *rpckit.ServiceRegistrar, router *httpkit.Router) { h.RegisterPublic(reg, router) },
		rpckittest.WithPlane(commonv1.Plane_PLANE_CUSTOMER),
		rpckittest.WithHeaderAuth(httpkit.HeaderAuthorization, map[string]authctx.AuthContext{"Bearer customer": authctxtest.Customer(actorID, tenantID, public.DefaultOwnerPermissions()...)}))
	client := workspacev1connect.NewWorkspaceServiceClient(srv.ConnectClient())
	_, err := client.CreateWorkspace(t.Context(), &workspacev1.CreateWorkspaceRequest{Name: "builder"})
	rpckittest.RequireCode(t, err, connect.CodeUnauthenticated, "")
	ctx, info := connect.NewClientContext(t.Context())
	info.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer customer")

	createdWorkspace, err := client.CreateWorkspace(ctx, &workspacev1.CreateWorkspaceRequest{Name: "builder"})
	if err != nil || createdWorkspace.GetWorkspace().GetId() != workspaceID.String() || createdWorkspace.GetWorkspace().GetName() != "builder" ||
		createdWorkspace.GetWorkspace().GetKind() != workspacev1.WorkspaceKind_WORKSPACE_KIND_USER_MACHINE ||
		createdWorkspace.GetWorkspace().GetOwnership() != workspacev1.WorkspaceOwnership_WORKSPACE_OWNERSHIP_TENANT ||
		createdWorkspace.GetWorkspace().GetLifecycle() != workspacev1.WorkspaceLifecycle_WORKSPACE_LIFECYCLE_REGISTERED ||
		createdWorkspace.GetWorkspace().GetEnvironment().GetAvailability() != workspacev1.EnvironmentAvailability_ENVIRONMENT_AVAILABILITY_ONLINE {
		t.Fatalf("CreateWorkspace = (%+v, %v)", createdWorkspace, err)
	}
	if svc.tenantID != tenantID || svc.createWorkspaceName != "builder" {
		t.Fatalf("workspace input was not scoped: %+v", svc)
	}
	gotWorkspace, err := client.GetWorkspace(ctx, &workspacev1.GetWorkspaceRequest{WorkspaceId: workspaceID.String()})
	if err != nil || gotWorkspace.GetWorkspace().GetId() != workspaceID.String() || svc.getWorkspaceID != workspaceID {
		t.Fatalf("GetWorkspace = (%+v, %v), input ID %s", gotWorkspace, err, svc.getWorkspaceID)
	}
	proc := workspacev1connect.NewProcessServiceClient(srv.ConnectClient())
	createdTerminal, err := proc.SpawnProcess(ctx, &workspacev1.SpawnProcessRequest{WorkspaceId: workspaceID.String(), Argv: []string{"go", "test"}})
	if err != nil || createdTerminal.GetProcess().GetRef() != "opaque" || createdTerminal.GetProcess().GetResult() != workspacev1.ProcessResult_PROCESS_RESULT_EXIT {
		t.Fatalf("CreateTerminal = (%+v, %v)", createdTerminal, err)
	}
	if svc.createTerminal.TerminalID != terminalID || svc.createTerminal.WorkspaceID != workspaceID || len(svc.createTerminal.Argv) != 2 || svc.createTerminal.PTY.Enabled() || createdTerminal.GetProcess().GetPtySize() != nil {
		t.Fatalf("unexpected terminal input: %+v", svc.createTerminal)
	}
	output, err := proc.ReadOutput(ctx, &workspacev1.ReadOutputRequest{WorkspaceId: workspaceID.String(), ProcessRef: "opaque", Channel: workspacev1.OutputChannel_OUTPUT_CHANNEL_STDOUT, ByteOffset: 6, MaxBytes: 1024})
	if err != nil || string(output.GetData()) != "output!!" || output.GetNextByteOffset() != 14 {
		t.Fatalf("ReadOutput = (%+v, %v)", output, err)
	}
	if svc.readOutput.TerminalID != terminalID || svc.readOutput.Offset != 6 || svc.readOutput.Limit != 1024 || svc.readOutput.Channel != domain.ChannelStdout {
		t.Fatalf("unexpected output input: %+v", svc.readOutput)
	}
	_, err = proc.ReadOutput(ctx, &workspacev1.ReadOutputRequest{WorkspaceId: workspaceID.String(), ProcessRef: "opaque", Channel: workspacev1.OutputChannel_OUTPUT_CHANNEL_UNSPECIFIED, MaxBytes: 1024})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, public.CodeInvalidInput)
	svc.readError = public.ErrWorkspaceRestarted
	_, err = proc.ReadOutput(ctx, &workspacev1.ReadOutputRequest{WorkspaceId: workspaceID.String(), ProcessRef: "opaque", Channel: workspacev1.OutputChannel_OUTPUT_CHANNEL_STDOUT, MaxBytes: 1024})
	rpckittest.RequireCode(t, err, connect.CodeFailedPrecondition, public.CodeWorkspaceRestarted)
}

func TestKillTerminalRequiresExecutePermissionAndUsesTheCallersTenant(t *testing.T) {
	t.Parallel()
	tenantID, terminalID := uuid.NewV7(), domain.NewTerminalID()
	svc := &fakeService{terminal: domain.Terminal{ID: terminalID, TenantID: tenantID, KillRequested: true}}
	srv := rpckittest.NewEdgeServer(t, transport.NewHandler(svc).RegisterPublic, rpckittest.WithHeaderAuth(httpkit.HeaderAuthorization, map[string]authctx.AuthContext{
		"Bearer reader":   authctxtest.Customer(uuid.NewV7(), tenantID, public.PermRead),
		"Bearer executor": authctxtest.Customer(uuid.NewV7(), tenantID, public.PermExecute),
	}))
	client := workspacev1connect.NewProcessServiceClient(srv.ConnectClient())
	as := func(principal string) context.Context {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer "+principal)
		return ctx
	}
	_, err := client.KillProcess(as("reader"), &workspacev1.KillProcessRequest{WorkspaceId: public.NewWorkspaceID().String(), ProcessRef: "opaque"})
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	_, err = client.KillProcess(as("executor"), &workspacev1.KillProcessRequest{WorkspaceId: "unknown", ProcessRef: "opaque"})
	rpckittest.RequireCode(t, err, connect.CodeInvalidArgument, "")
	got, err := client.KillProcess(as("executor"), &workspacev1.KillProcessRequest{WorkspaceId: public.NewWorkspaceID().String(), ProcessRef: "opaque"})
	if err != nil || !got.GetProcess().GetKillRequested() {
		t.Fatalf("KillTerminal = (%+v, %v)", got, err)
	}
	if want := (process.GetTerminalInput{TenantID: tenantID, TerminalID: terminalID}); svc.killTerminal != want {
		t.Fatalf("kill input = %+v, want %+v", svc.killTerminal, want)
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
	h := transport.NewHandler(svc)
	srv := rpckittest.NewEdgeServer(t, h.RegisterPublic, rpckittest.WithHeaderAuth(httpkit.HeaderAuthorization, map[string]authctx.AuthContext{
		"Bearer owner":   authctxtest.Customer(actorID, tenantID, public.DefaultOwnerPermissions()...),
		"Bearer writer":  authctxtest.Customer(actorID, tenantID, public.PermRead, public.PermWrite),
		"Bearer api-key": authctxtest.Machine(uuid.NewV7(), tenantID, authctx.CredentialTenantAPIKey, public.DefaultOwnerPermissions()...),
	}))
	client := workspacev1connect.NewWorkspaceServiceClient(srv.ConnectClient())
	as := func(principal string) context.Context {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer "+principal)
		return ctx
	}
	for _, principal := range []string{"writer", "api-key"} {
		_, err := client.IssueWorkspaceCredential(as(principal), &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: credential.WorkspaceID.String()})
		rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
		_, err = client.RevokeWorkspaceCredential(as(principal), &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: credential.ID.String()})
		rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	}

	issueCtx, issueInfo := connect.NewClientContext(as("owner"))
	issueInfo.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer owner")
	issued, err := client.IssueWorkspaceCredential(issueCtx, &workspacev1.IssueWorkspaceCredentialRequest{WorkspaceId: credential.WorkspaceID.String()})
	if err != nil || issued.GetToken() != "secret-token" || issued.GetCredential().GetId() != credential.ID.String() {
		t.Fatalf("IssueWorkspaceCredential = (%+v, %v)", issued, err)
	}
	if got := issueInfo.ResponseHeader().Get(httpkit.HeaderCacheControl); got != httpkit.CacheControlNoStore {
		t.Fatalf("Cache-Control of the issued token = %q, want %q", got, httpkit.CacheControlNoStore)
	}
	if want := (credsvc.IssueCredentialInput{TenantID: tenantID, WorkspaceID: credential.WorkspaceID}); svc.issueCredential != want {
		t.Fatalf("issue input = %+v, want %+v", svc.issueCredential, want)
	}
	got, err := client.GetWorkspaceCredential(as("owner"), &workspacev1.GetWorkspaceCredentialRequest{WorkspaceId: credential.WorkspaceID.String()})
	if err != nil || got.GetCredential().GetTokenPrefix() != credential.TokenPrefix || svc.getCredential.WorkspaceID != credential.WorkspaceID {
		t.Fatalf("GetWorkspaceCredential = (%+v, %v)", got, err)
	}
	revoked, err := client.RevokeWorkspaceCredential(as("owner"), &workspacev1.RevokeWorkspaceCredentialRequest{CredentialId: credential.ID.String()})
	if err != nil || !revoked.GetCredential().GetRevokedAt().AsTime().Equal(revokedAt) {
		t.Fatalf("RevokeWorkspaceCredential = (%+v, %v)", revoked, err)
	}
	if want := (credsvc.RevokeCredentialInput{TenantID: tenantID, CredentialID: credential.ID}); svc.revokeCredential != want {
		t.Fatalf("revoke input = %+v, want %+v", svc.revokeCredential, want)
	}
}

func TestInteractiveRPCPermissionsAndViewerIdentity(t *testing.T) {
	t.Parallel()
	tenant, actor, viewer := uuid.NewV7(), uuid.NewV7(), uuid.NewV7()
	id := domain.NewTerminalID()
	svc := &fakeService{terminal: domain.Terminal{ID: id, PTY: domain.PTYSize{Rows: 25, Cols: 88}}}
	srv := rpckittest.NewEdgeServer(t, transport.NewHandler(svc).RegisterPublic, rpckittest.WithHeaderAuth(httpkit.HeaderAuthorization, map[string]authctx.AuthContext{
		"Bearer reader":   authctxtest.Customer(uuid.NewV7(), tenant, public.PermRead),
		"Bearer executor": authctxtest.Customer(actor, tenant, public.PermExecute),
	}))
	client := workspacev1connect.NewProcessServiceClient(srv.ConnectClient())
	as := func(who string) context.Context {
		ctx, info := connect.NewClientContext(t.Context())
		info.RequestHeader().Set(httpkit.HeaderAuthorization, "Bearer "+who)
		return ctx
	}
	create := &workspacev1.SpawnProcessRequest{WorkspaceId: public.NewWorkspaceID().String(), Argv: []string{"sh"}}
	for _, size := range []*workspacev1.TerminalSize{{}, {Rows: 25}, {Cols: 88}, {Rows: -1, Cols: 88}, {Rows: 25, Cols: 32768}} {
		create.Mode = &workspacev1.SpawnProcessRequest_PtySize{PtySize: size}
		_, invalidErr := client.SpawnProcess(as("executor"), create)
		rpckittest.RequireCode(t, invalidErr, connect.CodeInvalidArgument, public.CodeInvalidInput)
		if !svc.createTerminal.TerminalID.IsZero() {
			t.Fatal("invalid size reached the service")
		}
	}
	create.Mode = &workspacev1.SpawnProcessRequest_PtySize{PtySize: &workspacev1.TerminalSize{Rows: 25, Cols: 88}}
	_, err := client.SpawnProcess(as("reader"), create)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	res, err := client.SpawnProcess(as("executor"), create)
	if err != nil || svc.createTerminal.TenantID != tenant || svc.createTerminal.PTY != svc.terminal.PTY || res.GetProcess().GetPtySize().GetCols() != 88 {
		t.Fatalf("create: %v %v", res, err)
	}
	update := &workspacev1.UpdatePtyViewerRequest{WorkspaceId: create.GetWorkspaceId(), ProcessRef: "opaque", ViewerId: viewer.String(), Session: 1, Seq: 1, Size: create.GetPtySize()}
	_, err = client.UpdatePtyViewer(as("reader"), update)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	_, err = client.UpdatePtyViewer(as("executor"), update)
	if err != nil || svc.viewer.PrincipalID != actor || svc.viewer.TenantID != tenant || svc.viewer.ViewerID != viewer || svc.viewer.Size != svc.terminal.PTY {
		t.Fatalf("update: %+v %v", svc.viewer, err)
	}
	write := &workspacev1.SendInputRequest{WorkspaceId: create.GetWorkspaceId(), ProcessRef: "opaque", Data: []byte("a")}
	_, err = client.SendInput(as("reader"), write)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	writeResp, err := client.SendInput(as("executor"), write)
	if err != nil || writeResp.GetOutcome() != workspacev1.InputOutcome_INPUT_OUTCOME_OK || !svc.write.InteractiveOnly || svc.write.TenantID != tenant || svc.write.TerminalID != id || string(svc.write.Data) != "a" {
		t.Fatalf("write: %+v %v", svc.write, err)
	}
	read := &workspacev1.ReadPtyViewerRequest{WorkspaceId: create.GetWorkspaceId(), ProcessRef: "opaque", AfterSeq: 4}
	_, err = client.ReadPtyViewer(as("reader"), read)
	rpckittest.RequireCode(t, err, connect.CodePermissionDenied, "")
	frame, err := client.ReadPtyViewer(as("executor"), read)
	if err != nil || !frame.GetSnapshotRequired() || svc.readViewer.AfterSeq != 4 || svc.readViewer.TenantID != tenant || svc.readViewer.TerminalID != id {
		t.Fatalf("read: %+v %v", frame, err)
	}
}

func TestMachineViewersUseTheCredentialIdentity(t *testing.T) {
	t.Parallel()
	tenant, owner := uuid.NewV7(), uuid.NewV7()
	viewer := uuid.NewV7().String()
	for range 2 {
		machine := authctxtest.Machine(owner, tenant, authctx.CredentialTenantAPIKey, public.PermExecute)
		key := uuid.NewV7()
		machine.CredentialID = iampub.FormatTenantAPIKeyID(key)
		svc := &fakeService{}
		edge := rpckittest.NewEdgeServer(t, transport.NewHandler(svc).RegisterPublic, rpckittest.WithStaticAuth(machine))
		client := workspacev1connect.NewProcessServiceClient(edge.ConnectClient())
		_, err := client.UpdatePtyViewer(t.Context(), &workspacev1.UpdatePtyViewerRequest{WorkspaceId: public.NewWorkspaceID().String(), ProcessRef: "opaque", ViewerId: viewer, Session: 1, Seq: 1, Detach: true})
		if err != nil || svc.viewer.PrincipalID != key || svc.viewer.ViewerID.String() != viewer {
			t.Fatalf("credential-specific viewer: %+v %v", svc.viewer, err)
		}
	}
}

func (f *fakeService) SetWorkspaceAccess(context.Context, registry.AccessInput) error {
	return public.ErrNotFound()
}

func (f *fakeService) ChangeWorkspace(context.Context, public.WorkspaceID, domain.Change, string) (domain.WorkspaceInfo, error) {
	return f.workspace, nil
}
