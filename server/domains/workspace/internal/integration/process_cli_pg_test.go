package integration_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"sync"
	"testing"
	"time"
	"uuid"

	"google.golang.org/protobuf/proto"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	pb "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/v1/workspacev1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/apperr/apperrtest"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/authctx/authctxtest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type toolCredential struct {
	tenant, member, principal uuid.UUID
	kind                      authctx.CredentialKind
	gate                      *pausedClientCheck
}

func (f *fakeTenants) CheckMemberCredential(ctx context.Context, tenant, member, principal uuid.UUID, kind authctx.CredentialKind, id string, required authctx.Permission) error {
	value, _ := f.toolCredentials.Load(id)
	record, ok := value.(toolCredential)
	if !ok || record.tenant != tenant || record.member != member || record.principal != principal || record.kind != kind {
		return invalidToolCredential()
	}
	active := func() bool {
		current, _ := f.toolCredentials.Load(id)
		return current == record
	}
	if err := record.gate.pause(ctx, active); err != nil {
		return err
	}
	if !active() {
		return invalidToolCredential()
	}
	allowed, err := f.HasMemberPermissionTx(ctx, nil, tenantActor(tenant, member), required)
	if err != nil {
		return err
	}
	if !allowed {
		return invalidToolCredential()
	}
	return ctx.Err()
}

func invalidToolCredential() error {
	return apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid or expired credential")
}

func (f *fakeTenants) toolSession(tenant, user uuid.UUID) authctx.AuthContext {
	ac := authctxtest.Customer(user, tenant, public.PermUse)
	ac.SessionID = iampub.NewSessionID().String()
	ac.CredentialID = ac.SessionID
	f.toolCredentials.Store(ac.CredentialID, toolCredential{tenant: tenant, member: user, principal: user, kind: authctx.CredentialSession})
	return ac
}

func (run cliProcess) requireOrigin(t *testing.T, stored domain.Execution, ac authctx.AuthContext, member, principal uuid.UUID) {
	t.Helper()
	origin := stored.ToolOrigin
	if run.id != stored.ID.String() || len(run.proof) != sha256.Size || !origin.Matches(run.proof) || stored.Initiator != principal ||
		stored.InitiatorType != string(ac.Plane) || origin.MemberID != member || origin.Kind != string(ac.CredentialKind) ||
		origin.CredentialID != ac.CredentialID || origin.AgentSessionID != "" {
		t.Fatal("the command did not retain the original member, principal, credential and process proof")
	}
}

func TestProcessCLIProofIsPrivateAndPerExecution(t *testing.T) {
	t.Parallel()
	srv := newLinkServer(t)
	tenant, w := srv.TenantID, srv.WorkspaceID
	connectManual := func(instance string, live ...string) *linkPeer {
		t.Helper()
		p := openLinkPeer(t, srv, srv.linkWorkspace)
		p.manual = true
		p.capabilities = []string{"pty", "exec_v1", "files_v3", "cli_v3"}
		p.handshake(t, w, instance)
		p.welcome = p.next(t).GetWelcome()
		p.epoch = p.welcome.GetEpoch()
		p.sendHello(t, &linkv1.Hello{StartSequence: p.welcome.GetStartSequence(), LiveExecutionIds: live})
		p.barrier(t, live...)
		return p
	}
	peer := connectManual("original")
	ac := srv.tenants.toolSession(tenant, uuid.NewV7())
	edge := rpckittest.NewEdgeServer(t, func(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
		transport.NewHandler(srv.API, srv.executions).RegisterPublic(reg, router)
	}, rpckittest.WithStaticAuth(ac))
	c := workspacev1connect.NewProcessControlServiceClient(edge.ConnectClient())
	start := func(req *pb.SpawnProcessRequest) cliProcess {
		t.Helper()
		res, cmd := linkCommand(t, peer, func() (*pb.SpawnProcessResponse, error) { return c.SpawnProcess(t.Context(), req) })
		run := cliStart(cmd)
		id, err := domain.ParseExecutionID(run.id)
		if err != nil || res.GetProcess().GetExecutionId() != run.id {
			t.Fatal("the customer start changed execution", err)
		}
		stored := linkGetExecutionRecord(t, srv, w, id)
		run.requireOrigin(t, stored, ac, ac.ActorID, ac.ActorID)
		requirePublicExecution(t, res, stored)
		if wire, err := proto.Marshal(res); err != nil || bytes.Contains(wire, run.proof) {
			t.Fatal("customer response contained the daemon proof", err)
		}
		requireToolAllowed(t, srv.executions, run.proof)
		return run
	}
	first := start(&pb.SpawnProcessRequest{WorkspaceId: w.String(), Script: "sh"})
	second := start(&pb.SpawnProcessRequest{WorkspaceId: w.String(), Script: "sh"})
	if first.id == second.id || bytes.Equal(first.proof, second.proof) {
		t.Fatal("two commands shared an execution or process proof")
	}
	for _, wrong := range [][]byte{nil, first.proof[:31], make([]byte, 32), make([]byte, 33)} {
		requireToolDenied(t, srv.executions, wrong)
	}
	requireToolAllowed(t, srv.executions, first.proof)
	requireToolAllowed(t, srv.executions, second.proof)
	peer.barrier(t)

	srv.RevokeElsewhere(t)
	srv.linkWorkspace = srv.IssueCredential(t, w)
	fresh := connectManual("original", first.id, second.id)
	requireToolDenied(t, srv.executions, first.proof)
	requireToolDenied(t, srv.executions, second.proof)
	fresh.barrier(t)
}

func TestHandleBindsCLIToTheOriginalSession(t *testing.T) {
	for _, missingSession := range []bool{false, true} {
		name := "session"
		if missingSession {
			name = "without session ID"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := newLinkServer(t)
			tenant, id, starter := srv.TenantID, srv.WorkspaceID, iampub.NewUserID()
			ac := authctxtest.Customer(starter.UUID(), tenant, public.PermUse)
			if !missingSession {
				ac = srv.tenants.toolSession(tenant, starter.UUID())
			}
			ctx := authctx.WithContext(t.Context(), ac)
			peer := openLinkPeer(t, srv, srv.linkWorkspace)
			peer.manual = true
			peer.capabilities = []string{"pty", "exec_v1", "files_v3", "cli_v3"}
			peer.handshake(t, id, "shared")
			peer.welcome = peer.next(t).GetWelcome()
			peer.epoch = peer.welcome.GetEpoch()
			peer.sendHello(t, &linkv1.Hello{StartSequence: peer.welcome.GetStartSequence()})
			peer.barrier(t)

			w, err := srv.API.Open(ctx, id)
			exec, ok := w.(public.Executor)
			if err != nil || !ok {
				t.Fatal("missing executor", err)
			}
			spec := public.CommandSpec{Script: "sh"}
			f := fixture{db: srv.db, pools: srv.db.OpenRolePools(t), keyring: srv.keyring, store: srv.executions.Store, tenants: srv.tenants, events: srv.Events, redis: srv.Redis, terminals: srv.Terminals, termAdapter: srv.TermAdapter, toolIndex: srv.ToolIndex}
			catalogSvc := registry.New(registry.Dependencies{Base: srv.executions.Base, Credentials: srv.API.linkCredentialService, CursorSealer: catalogSealer(t, f), Executions: srv.TermAdapter})
			edge := rpckittest.NewEdgeServer(t, func(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
				transport.NewHandler(linkAPI{linkRegistryService: catalogSvc, linkProcessService: srv.executions, linkCredentialService: srv.API.linkCredentialService}, srv.executions).RegisterPublic(reg, router)
			}, withTerminalAuth(map[string]authctx.AuthContext{
				"Bearer starter": ac,
				"Bearer member":  authctxtest.Customer(uuid.NewV7(), tenant, public.PermUse),
			}))
			catalog := workspacev1connect.NewExecutionServiceClient(terminalTestClient(edge, "starter"))
			page, err := catalog.ListExecutions(ctx, &pb.ListExecutionsRequest{WorkspaceId: id.String()})
			if err != nil || len(page.GetItems()) != 0 {
				t.Fatal("opening the workspace created an execution", page, err)
			}
			proc, cmd := linkCommand(t, peer, func() (public.Process, error) { return exec.Spawn(ctx, spec) })
			proc.Detach()
			executionID, err := domain.ParseExecutionID(cmd.GetExecutionId())
			if err != nil {
				t.Fatal(err)
			}
			stored := linkGetExecutionRecord(t, srv, id, executionID)
			run := cliStart(cmd)
			if missingSession {
				if len(run.proof) != 0 || stored.ToolOrigin != (domain.ToolOrigin{}) {
					t.Fatal("an incomplete session acquired tool access")
				}
			} else {
				run.requireOrigin(t, stored, ac, starter.UUID(), starter.UUID())
				requireToolAllowed(t, srv.executions, run.proof)
				srv.tenants.toolCredentials.Delete(ac.CredentialID)
				srv.tenants.toolSession(tenant, starter.UUID())
				requireToolDenied(t, srv.executions, run.proof)
			}
			running := discoverExecution(t, catalog, id)
			requirePublicExecution(t, running, stored)
			if proc.ExecutionID() != stored.ID || stored.Initiator != starter.UUID() || stored.BootSequence != peer.welcome.GetStartSequence() || stored.CredentialID != srv.CredentialID ||
				running.GetExecutionId() != executionID.String() || running.GetInitiatorId() != starter.String() || !running.GetCreatedAt().AsTime().Equal(stored.CreatedAt) ||
				running.GetPhase() != pb.ExecutionPhase_EXECUTION_PHASE_RUNNING || running.GetFinishedAt() != nil || running.ExitCode != nil {
				t.Fatal("detaching changed the original execution or its initiator")
			}
			member := workspacev1connect.NewExecutionServiceClient(terminalTestClient(edge, "member"))
			if seen := discoverExecution(t, member, id); !proto.Equal(seen, running) {
				t.Fatal("a different member saw a different execution")
			}
			peer.finishAndWait(t, srv, id, exitReport(cmd.GetExecutionId(), 23, 0))
			finished := discoverExecution(t, catalog, id)
			requirePublicExecution(t, finished, stored)
			if finished.GetExecutionId() != running.GetExecutionId() || finished.GetInitiatorId() != starter.String() ||
				finished.GetPhase() != pb.ExecutionPhase_EXECUTION_PHASE_FINISHED || finished.GetFinishedAt() == nil ||
				finished.GetExitKind() != pb.ExecutionExitKind_EXECUTION_EXIT_KIND_EXIT || finished.GetExitCode() != 23 {
				t.Fatal("independent discovery lost the committed exit")
			}
			peer.barrier(t)
		})
	}
}

func TestProcessCLIRequiresTheOriginalMachinePrincipal(t *testing.T) {
	for _, kind := range []authctx.CredentialKind{authctx.CredentialPAT, authctx.CredentialTenantAPIKey} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			srv := newLinkServer(t)
			peer, _ := connectOperationPeer(t, srv, srv.linkWorkspace, "machine", linkDefaultReply, "pty", "exec_v1", "cli_v3")
			member, principal := uuid.NewV7(), uuid.NewV7()
			ac := authctxtest.Machine(member, srv.TenantID, kind, public.PermUse)
			ac.CredentialID = iampub.FormatPersonalAccessTokenID(principal)
			if kind == authctx.CredentialTenantAPIKey {
				ac.ActorID, ac.CredentialIssuerID = principal, member
				ac.CredentialID = iampub.FormatTenantAPIKeyID(principal)
			}
			srv.tenants.toolCredentials.Store(ac.CredentialID, toolCredential{tenant: srv.TenantID, member: member, principal: principal, kind: kind})
			ctx := authctx.WithContext(t.Context(), ac)
			w, err := srv.API.Open(ctx, srv.WorkspaceID)
			if err != nil {
				t.Fatal(err)
			}
			proc, err := w.Command("cat").Spawn(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer proc.Detach()
			cmd := peer.next(t).GetCommand()
			stored := linkGetExecutionRecord(t, srv, srv.WorkspaceID, proc.ExecutionID())
			run := cliStart(cmd)
			run.requireOrigin(t, stored, ac, member, principal)
			requireToolAllowed(t, srv.executions, run.proof)
			login := authctxtest.WithCustomer(t.Context(), member, srv.TenantID, public.PermUse)
			observer := attachProcess(login, t, srv.executions, stored, 0)
			defer observer.Detach()
			_ = apperrtest.RequireCode(t, observer.SendInput(login, []byte("other")), authctx.CodeForbidden)
			if err := proc.SendInput(ctx, []byte("owner")); err != nil || string(peer.next(t).GetCommand().GetWriteStdin().GetData()) != "owner" {
				t.Fatal("only the original credential may write input", err)
			}
			srv.tenants.removeMember(srv.TenantID, member)
			requireToolDenied(t, srv.executions, run.proof)
			srv.tenants.restoreMember(srv.TenantID, member)
			requireToolAllowed(t, srv.executions, run.proof)
			srv.tenants.toolCredentials.Delete(ac.CredentialID)
			requireToolDenied(t, srv.executions, run.proof)
			if srv.SpawnCount(stored.ID) != 1 {
				t.Fatal("process repeated the original execution")
			}
		})
	}
}

func TestProcessCLIRechecksDeliveryWithoutReplaying(t *testing.T) {
	for _, change := range []string{"revoke session", "stop", "exit", "revoke machine", "disable and enable", "replace attempt"} {
		t.Run(change, func(t *testing.T) {
			t.Parallel()
			srv := newLinkServer(t)
			peer, old := connectOperationPeer(t, srv, srv.linkWorkspace, "original", linkDefaultReply, "pty", "exec_v1", "cli_v3")
			ac := srv.tenants.toolSession(srv.TenantID, uuid.NewV7())
			ctx := authctx.WithContext(t.Context(), ac)
			info, err := srv.executions.SpawnProcess(ctx, srv.WorkspaceID, public.CommandSpec{Script: "sh"})
			if err != nil {
				t.Fatal(err)
			}
			run := cliStart(peer.next(t).GetCommand())
			stored := linkGetExecutionRecord(t, srv, srv.WorkspaceID, info.ExecutionID)
			run.requireOrigin(t, stored, ac, ac.ActorID, ac.ActorID)
			gate := pauseCheck(1)
			resume := sync.OnceFunc(func() { close(gate.resume) })
			defer resume()
			srv.tenants.toolCredentials.Store(ac.CredentialID, toolCredential{
				tenant: srv.TenantID, member: ac.ActorID, principal: ac.ActorID, kind: ac.CredentialKind, gate: gate,
			})
			done := make(chan error, 1)
			go func() {
				_, resolveErr := srv.executions.ResolveToolCredential(t.Context(), run.proof)
				done <- resolveErr
			}()
			select {
			case <-gate.entered:
			case resolveErr := <-done:
				t.Fatalf("ResolveToolCredential finished before pause: %v", resolveErr)
			case <-time.After(linkWaitTimeout):
				t.Fatal("credential check did not run")
			}
			changeDuringToolCheck(t, srv, peer, stored, old.GetEpoch(), change)
			resume()
			if resolveErr := <-done; resolveErr == nil {
				t.Fatalf("change %q allowed tool credential", change)
			}
			requireToolDenied(t, srv.executions, run.proof)
			if srv.SpawnCount(info.ExecutionID) != 1 {
				t.Fatal("tool check replayed spawn")
			}
		})
	}
}

func changeDuringToolCheck(t *testing.T, srv *linkServer, peer *linkPeer, stored domain.Execution, epoch uint64, change string) {
	t.Helper()
	switch change {
	case "revoke session":
		srv.tenants.toolCredentials.Delete(stored.ToolOrigin.CredentialID)
	case "stop":
		if _, err := srv.Terminals.Stop(t.Context(), terminals.StopRequest{TenantID: stored.TenantID, WorkspaceID: stored.WorkspaceID, ExecutionID: stored.ID, StopID: "stop-" + stored.ID.String()}); err != nil {
			t.Fatal(err)
		}
	case "exit":
		peer.finishAndWait(t, srv, stored.WorkspaceID, exitReport(stored.ID.String(), 0, 0))
	case "revoke machine":
		srv.RevokeElsewhere(t)
	case "disable and enable":
		ctx := srv.Member(t.Context())
		for _, step := range []domain.Change{domain.Disable, domain.Enable} {
			if _, err := srv.API.ChangeWorkspace(ctx, stored.WorkspaceID, step, ""); err != nil {
				t.Fatal(err)
			}
		}
	case "replace attempt":
		stored.Initiator = uuid.NewV7()
		stored.ToolOrigin = domain.ToolOrigin{}
		replaceAttempt(t.Context(), t, srv.Redis, stored, epoch)
	default:
		t.Fatalf("unknown tool access change %q", change)
	}
}
