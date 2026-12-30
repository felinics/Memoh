package integration_test

import (
	"context"
	"crypto/rand"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2/connecthttp"

	commonv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/common/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/forwarding/v1/forwardingv1connect"
	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/daemon"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/routing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

type afterAccessTx struct {
	db.TenantTransactor
	onAccess func()
}

type spawnPeer struct {
	daemon.Forwarder
	p      *workspaceCase
	holder uuid.UUID
}

type terminalForwarder struct {
	link.Forwarder
	probes int
}

type terminalHolder struct {
	*process.Service
	links *link.Service
	edge  *rpckittest.EdgeServer
	hub   *connections.Registry
	ws    workspaceFixture
}

func (a afterAccessTx) WithinTenantTx(ctx context.Context, tenantID uuid.UUID, opts *db.TxOptions, fn func(context.Context, db.Tx) error) error {
	err := a.TenantTransactor.WithinTenantTx(ctx, tenantID, opts, fn)
	if err == nil && opts != nil && opts.IsoLevel == db.IsoRepeatableRead && a.onAccess != nil {
		a.onAccess()
	}
	return err
}

func (f spawnPeer) Lookup(ctx context.Context, tenant uuid.UUID, workspace public.WorkspaceID) (shared.Route, bool, error) {
	boot, err := f.p.daemon.CurrentBoot(ctx, tenant, workspace)
	boot.Holder = f.holder
	return boot.Route(), err == nil, err
}

func (f spawnPeer) HasPeer(id uuid.UUID) bool { return id == f.holder }

func (f spawnPeer) Machine(_ context.Context, target shared.Route, tenant uuid.UUID, workspace public.WorkspaceID) (shared.Machine, error) {
	return spawnMachine(target, tenant, workspace, f.p.daemon.pty), nil
}

func spawnMachine(target shared.Route, tenant uuid.UUID, workspace public.WorkspaceID, pty bool) shared.Machine {
	return shared.Machine{
		Tenant: tenant, Workspace: workspace, Holder: target.Holder,
		Credential: target.Credential, Start: target.Start, Epoch: target.Epoch,
		Environment: public.EnvironmentInfo{Availability: public.Online, Process: pty, ProcessInspection: true, PTY: pty},
	}
}

func (f spawnPeer) ForwardSpawn(ctx context.Context, target shared.Route, workspace public.WorkspaceID, job shared.ForwardedSpawn) (bool, error) {
	req, err := f.p.svc.PrepareForwardedSpawn(ctx, job, workspace, target, process.Boot{SupportsExec: f.p.daemon.pty, SupportsPTY: f.p.daemon.pty})
	if err != nil {
		return false, err
	}
	return true, f.p.daemon.Spawn(ctx, req)
}

func (f *terminalForwarder) Machine(ctx context.Context, route shared.Route, tenant uuid.UUID, id public.WorkspaceID) (shared.Machine, error) {
	f.probes++
	return f.Forwarder.Machine(ctx, route, tenant, id)
}

func terminalRouteTable(t *testing.T) routing.Table {
	t.Helper()
	return routing.Table{Client: redistest.Connect(t).NewClient(t)}
}

func (f fixture) terminalForwarder(routes routing.Table) *terminalForwarder {
	forward := link.Forwarder{
		Base: f.svc.processService.Base, Keyring: f.keyring, RouteCurrent: routes.Current,
		Peers: make(map[uuid.UUID]forwardingv1connect.HolderServiceClient),
	}
	return &terminalForwarder{Forwarder: forward}
}

func startTerminalHolder(t *testing.T, f fixture, ws workspaceFixture, routes routing.Table, forward *terminalForwarder) (terminalHolder, *callPeer, func()) {
	t.Helper()
	base := f.svc.processService.Base
	hub := connections.NewRegistry()
	local := daemon.NewClient(hub)
	holder := process.New(process.Dependencies{
		Base: base, Daemon: local, Events: f.events,
		Terminals: f.termAdapter, ToolIndex: f.toolIndex, Routes: local.LookupRoute,
	})
	connSvc := connection.New(base, f.events)
	creds := credential.New(credential.Dependencies{
		Base: base, GlobalRead: f.pools.App, Tenants: f.tenants, Connections: hub, Events: f.events, Environment: iampub.EnvTest,
	})
	holderRoutes := routes
	holderRoutes.MachineCurrent = connSvc.MachineRouteCurrent
	links := link.NewService(connSvc, holder, hub, link.Timing{})
	links.TerminalsEnabled = true
	links.Holder, links.Routes = uuid.NewV7(), holderRoutes
	rpc := link.HolderRPC{
		Nodes: &link.Nodes{}, Routes: holderRoutes,
		Receiver: link.HolderReceiver{Holder: links.Holder, Daemon: local, Executions: holder, Keyring: f.keyring},
	}
	n := spawnNetwork{secret: config.NewSecret(rand.Text() + rand.Text())}
	n.edge = rpckittest.NewEdgeServer(t, rpc.RegisterInternal,
		rpckittest.WithPlane(commonv1.Plane_PLANE_INTERNAL), rpckittest.WithTLS(),
		rpckittest.WithInterceptors(rpckit.NewInternalServerInterceptor(n.secret)))
	peer := &callPeer{HolderServiceClient: n.client(n.secret)}
	forward.Peers[links.Holder] = peer

	auth := httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
		token := strings.TrimPrefix(r.Header.Get(httpkit.HeaderAuthorization), httpkit.AuthSchemeBearerPrefix)
		return creds.AuthenticateCredential(r.Context(), token)
	})
	edge := rpckittest.NewEdgeServer(t, links.RegisterPublic, rpckittest.WithAuthenticator(auth))
	var closeOnce sync.Once
	closeHolder := func() {
		closeOnce.Do(func() {
			hub.CloseCredential(ws.credentialID)
		})
	}
	t.Cleanup(closeHolder)
	return terminalHolder{Service: holder, links: links, edge: edge, hub: hub, ws: ws}, peer, closeHolder
}

func (h terminalHolder) connect(t *testing.T, instance string, caps []string, live ...string) *linkPeer {
	t.Helper()
	client := &http.Client{Transport: linkBearerTransport{token: h.ws.token}}
	linkClient := linkv1connect.NewLinkServiceClient(rpckit.NewClient(client, h.edge.URL(), connecthttp.WithWebSocket()))
	stream, err := linkClient.Connect(t.Context())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	p := &linkPeer{
		manual:       true,
		os:           "linux",
		capabilities: caps,
		stream:       stream,
		received:     make(chan *linkv1.ConnectResponse, 16),
		ended:        make(chan error, 1),
	}
	p.handshake(t, h.ws.ID, instance)
	p.welcome = p.next(t).GetWelcome()
	p.epoch = p.welcome.GetEpoch()
	p.sendHello(t, &linkv1.Hello{StartSequence: p.welcome.GetStartSequence(), LiveExecutionIds: live})
	p.barrier(t, live...)
	return p
}

func linkNewRun(t *testing.T, srv *linkServer, instanceID string) (*linkPeer, uint64) {
	t.Helper()
	return linkNewRunAnswering(t, srv, instanceID, nil)
}

func linkNewRunAnswering(t *testing.T, srv *linkServer, instanceID string, answer func(*linkv1.Command) *linkv1.CommandReply) (*linkPeer, uint64) {
	t.Helper()
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.capabilities = []string{"pty", "exec_v1", "files_v3", "cli_v3"}
	p.answer = answer
	p.handshake(t, srv.WorkspaceID, instanceID)
	welcome := p.next(t).GetWelcome()
	p.welcome = welcome
	return p, welcome.GetStartSequence()
}

func linkResultOf(t *testing.T, srv *linkServer, ws public.WorkspaceID, id domain.ExecutionID) domain.Result {
	t.Helper()
	rec, found, err := srv.Terminals.Get(t.Context(), srv.TenantID, ws, id)
	if err != nil {
		t.Fatalf("Get terminal %s: %v", id, err)
	}
	if !found || rec.Result == nil {
		return ""
	}
	return rec.Result.Result
}

func replaceAttempt(ctx context.Context, t *testing.T, client *redis.Client, next domain.Execution, epoch uint64) {
	t.Helper()
	rc, err := client.Raw(ctx)
	if err != nil {
		t.Fatal(err)
	}
	recKey := testRecKey(client, next.TenantID, next.WorkspaceID, next.ID)
	if err = rc.Do(ctx, rc.B().Del().Key(recKey).Build()).Error(); err != nil {
		t.Fatal(err)
	}
	dedKey := testBucketPrefix(client, next.TenantID, next.WorkspaceID) + next.TenantID.String() + ":" + next.WorkspaceID.String() + ":ded:" + next.ID.String()
	_ = rc.Do(ctx, rc.B().Del().Key(dedKey).Build()).Error()
	wasSent := next.SpawnMayHaveBeenSent
	next.SpawnMayHaveBeenSent = false
	s := terminals.New(client)
	if _, err = s.Register(ctx, terminals.RegisterRequest{
		Execution: next, ConnectionEpoch: epoch, ExpiresAt: time.Now().Add(time.Minute),
	}); err != nil {
		t.Fatalf("replaceAttempt Register: %v", err)
	}
	if wasSent {
		if _, err = s.Claim(ctx, terminals.ClaimRequest{
			TenantID: next.TenantID, WorkspaceID: next.WorkspaceID, ExecutionID: next.ID,
			CredentialID: next.CredentialID, BootSequence: next.BootSequence,
			ConnectionEpoch: epoch,
		}); err != nil {
			t.Fatalf("replaceAttempt Claim: %v", err)
		}
	}
}
