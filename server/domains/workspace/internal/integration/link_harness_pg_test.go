package integration_test

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"connectrpc.com/connect/v2/connecthttp"

	linkv1 "github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1"
	"github.com/felinics/memoh/v2/api/gen/go/memoh/workspace/link/v1/linkv1connect"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/daemon"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/revocation"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/routing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	linktransport "github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/wiring"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/redis/redistest"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

const (
	linkWaitTimeout = 10 * time.Second
	linkVersion     = linkv1.ProtocolVersion_PROTOCOL_VERSION_TERMINAL
)

type (
	linkRegistryService   = registry.Service
	linkProcessService    = process.Service
	linkCredentialService = credential.Service
)

type linkAPI struct {
	*linkRegistryService
	*linkProcessService
	*linkCredentialService
}

type linkBearerTransport struct {
	next  http.RoundTripper
	token string
}

type linkServer struct {
	devices *nativeDevices
	tenants *fakeTenants
	linkWorkspace
	TenantID    uuid.UUID
	API         linkAPI
	Daemon      process.Daemon
	Receiver    linktransport.HolderReceiver
	Events      *eventstest.FakePublisher
	Redis       *redis.Client
	Terminals   *terminals.Store
	TermAdapter *wiring.TerminalStoreAdapter
	ToolIndex   *wiring.RedisToolIndex
	URL         string

	Checked         chan domain.CredentialID
	revocationRedis *redis.Client
	watchReady      <-chan struct{}
	edge            *rpckittest.EdgeServer
	db              *dbtest.TestDatabase
	app             *db.Pool
	keyring         *crypto.Keyring
	executions      *process.Service
	links           *linktransport.Service
	intercepted     *linkInterceptedDaemon
	transport       *http.Transport
	timing          linktransport.Timing

	mu      sync.Mutex
	offline bool
	sends   map[domain.ExecutionID]int
	conns   []*linkStallableConn
}

type linkStallableConn struct {
	net.Conn
	stalled, closed chan struct{}
	stall, close    func()
}

type linkInterceptedDaemon struct {
	server *linkServer
	*daemon.Client
	intercept atomic.Pointer[func(send func() error) error]
}

type linkWorkspace struct {
	device       approvedDevice
	WorkspaceID  public.WorkspaceID
	CredentialID domain.CredentialID

	client *http.Client
}

// linkPeer is a scripted daemon. It answers every command and keeps the other
// messages for the test.
type linkPeer struct {
	manual       bool
	welcome      *linkv1.Welcome
	os           string
	capabilities []string
	epoch        uint64
	fileReply    func(*linkv1.FileSystemRequest) *linkv1.FileSystemReply
	// Set answer before the handshake. Returning nil drops the connection
	// without replying. The peer fills in the command ID.
	answer   func(*linkv1.Command) *linkv1.CommandReply
	stream   linkv1connect.LinkServiceConnectClientStream
	sendMu   sync.Mutex
	received chan *linkv1.ConnectResponse
	ended    chan error
}

func linkStatusReply(status linkv1.ReplyStatus) *linkv1.CommandReply {
	return &linkv1.CommandReply{Result: &linkv1.CommandReply_Status{Status: status}}
}

func linkOutputReply(data []byte, offset int64, eof bool) *linkv1.CommandReply {
	var segments []*linkv1.OutputSegment
	if len(data) > 0 {
		segments = []*linkv1.OutputSegment{{Stream: linkv1.OutputStream_OUTPUT_STREAM_STDOUT, Length: int32(len(data))}}
	}
	return &linkv1.CommandReply{Result: &linkv1.CommandReply_Range{Range: &linkv1.OutputRange{
		Data: data, Offset: offset, Eof: eof, Segments: segments,
	}}}
}

func linkDefaultReply(cmd *linkv1.Command) *linkv1.CommandReply {
	switch {
	case cmd.GetReadOutput() != nil:
		return linkOutputReply(nil, cmd.GetReadOutput().GetOffset(), false)
	case cmd.GetSpawn().GetSpec() != nil, cmd.GetKill() != nil, cmd.GetWriteStdin() != nil:
		return linkStatusReply(linkv1.ReplyStatus_REPLY_STATUS_OK)
	default:
		return linkStatusReply(linkv1.ReplyStatus_REPLY_STATUS_ERROR)
	}
}

func newLinkServer(t *testing.T) *linkServer {
	t.Helper()
	return newLinkServerWithRevocations(t, nil, nil)
}

func newLinkServerWithRevocations(t *testing.T, revocations *redis.Client, ready <-chan struct{}) *linkServer {
	t.Helper()
	dbtest.RequirePostgres(t)
	keyring, err := crypto.NewKeyringFromSecret("test", rand.Text()+rand.Text(), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	termRedis := revocations
	if termRedis == nil {
		termRedis = redistest.Connect(t).NewClient(t)
	}
	termStore := terminals.New(termRedis)
	srv := &linkServer{
		revocationRedis: revocations,
		watchReady:      ready,
		Redis:           termRedis,
		Terminals:       termStore,
		TermAdapter:     wiring.NewTerminalStoreAdapter(termStore, true),
		ToolIndex:       wiring.NewRedisToolIndex(termRedis),
		sends:           make(map[domain.ExecutionID]int),
		TenantID:        uuid.NewV7(),
		Events:          &eventstest.FakePublisher{},
		db:              workspaceCluster.NewDatabase(t),
		keyring:         keyring,
	}
	srv.tenants = newActiveTenants()
	srv.app = srv.db.OpenRolePools(t).App
	srv.transport = &http.Transport{DialContext: srv.dial}
	t.Cleanup(srv.transport.CloseIdleConnections)
	srv.serve(t, nil)
	srv.URL = srv.edge.URL()
	srv.linkWorkspace = srv.NewWorkspace(t)
	return srv
}

func (s *linkServer) Restart(t *testing.T) {
	t.Helper()
	s.SetOffline(true)
	s.serve(t, nil)
	s.SetOffline(false)
}

// StartAnotherHolder directs new dials to a second API listener sharing the
// database, Redis terminal store, and keyring. Existing sockets stay on the first listener.
func (s *linkServer) StartAnotherHolder(t *testing.T) {
	t.Helper()
	s.serve(t, nil)
}

// StartRevocationHolder accepts new connections on another listener with a separate Redis client.
func (s *linkServer) StartRevocationHolder(t *testing.T, client *redis.Client) {
	t.Helper()
	s.revocationRedis, s.watchReady = client, nil
	s.StartAnotherHolder(t)
}

// StartRoutedHolder directs new connections to a listener that owns shared routes.
func (s *linkServer) StartRoutedHolder(t *testing.T, table linktransport.RouteTable) {
	t.Helper()
	s.serve(t, table)
}

func (s *linkServer) SetOffline(offline bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.offline = offline
	if offline {
		for _, conn := range s.conns {
			_ = conn.Close()
		}
		s.conns = nil
	}
}

func (s *linkServer) SetSilenceLimit(t *testing.T, limit time.Duration) {
	t.Helper()
	s.timing.SilenceLimit = limit
	s.Restart(t)
}

func (s *linkServer) SetRevocationInterval(t *testing.T, interval time.Duration) {
	t.Helper()
	s.timing.RevocationInterval = interval
	s.Restart(t)
}

func (s *linkServer) InterceptSpawn(fn func(send func() error) error) {
	s.intercepted.intercept.Store(&fn)
}

func (s *linkServer) RevokeElsewhere(t *testing.T) {
	t.Helper()
	other := credential.New(credential.Dependencies{Base: s.executions.Base, Events: s.Events, Environment: iampub.EnvTest})
	if _, err := other.RevokeNativeBinding(s.device.ctx, s.TenantID, s.WorkspaceID, s.CredentialID); err != nil {
		t.Fatal(err)
	}
}

func (s *linkServer) Finish(t *testing.T, ws public.WorkspaceID, id domain.ExecutionID, result domain.Result) {
	t.Helper()
	rec, found, err := s.Terminals.Get(t.Context(), s.TenantID, ws, id)
	if err != nil || !found {
		t.Fatalf("Finish missing terminal %s: found=%t err=%v", id, found, err)
	}
	res := domain.ExecutionResult{Result: result}
	if result == domain.ResultStartFailed {
		res.FailureReason = "failed"
	}
	if _, err = s.Terminals.Finish(t.Context(), terminals.FinishRequest{
		TenantID: s.TenantID, WorkspaceID: ws, ExecutionID: id,
		CredentialID: rec.CredentialID, BootSequence: rec.BootSequence,
		EventID: "finish-" + id.String(), Result: res,
	}); err != nil {
		t.Fatalf("Finish: %v", err)
	}
}

func (s *linkServer) Member(ctx context.Context) context.Context {
	return tenantMember(ctx, s.TenantID)
}

func (s *linkServer) NewWorkspace(t *testing.T) linkWorkspace {
	t.Helper()
	workspace, err := s.API.RegisterMachine(s.Member(t.Context()), registry.RegisterMachineInput{
		OwnerScope: "tenant",
		TenantID:   s.TenantID, Name: "builder",
	})
	if err != nil {
		t.Fatalf("RegisterMachine: %v", err)
	}
	return s.BindDevice(t, workspace.ID)
}

func (s *linkServer) BindDevice(t *testing.T, workspaceID public.WorkspaceID) linkWorkspace {
	t.Helper()
	return s.bindForUser(t, uuid.NewV7(), workspaceID)
}

func (w linkWorkspace) HTTPClient() *http.Client { return w.client }

func (d *linkInterceptedDaemon) Spawn(ctx context.Context, req process.SpawnRequest) error {
	send := func() error {
		d.server.mu.Lock()
		d.server.sends[req.ExecutionID]++
		d.server.mu.Unlock()
		return d.Client.Spawn(ctx, req)
	}
	if fn := d.intercept.Load(); fn != nil {
		return (*fn)(send)
	}
	return send()
}

func (s *linkServer) SpawnCount(id domain.ExecutionID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sends[id]
}

// Attempt allocates a scoped launch request for a daemon wire test.
func (s *linkServer) Attempt(script string) process.LaunchInput {
	return process.LaunchInput{TenantID: s.TenantID, WorkspaceID: s.WorkspaceID, ExecutionID: domain.NewExecutionID(), Script: script}
}

func (s *linkServer) Revoke(ctx context.Context) error {
	_, err := s.API.RevokeNativeBinding(s.device.caller(ctx), s.TenantID, s.WorkspaceID, s.CredentialID)
	return err
}

func (s *linkServer) BlockCredentialReads(t *testing.T) func() {
	t.Helper()
	ctx := t.Context()
	tx, err := s.db.OpenSuperuser(t).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec(ctx, `LOCK TABLE public.ws_workspace_credentials IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := tx.Rollback(ctx); err != nil {
			t.Fatal(err)
		}
	}
}

func (s *linkServer) WaitForBlockedCredentialRead(t *testing.T) {
	t.Helper()
	conn := s.db.OpenSuperuser(t)
	for deadline := time.Now().Add(linkWaitTimeout); ; time.Sleep(5 * time.Millisecond) {
		var waiting bool
		if err := conn.QueryRow(t.Context(), `SELECT EXISTS (
			SELECT 1 FROM pg_catalog.pg_locks AS l
			JOIN pg_catalog.pg_database AS d ON d.oid = l.database
			JOIN pg_catalog.pg_class AS c ON c.oid = l.relation
			WHERE d.datname = current_database() AND c.relname = 'ws_workspace_credentials'
			AND l.mode = 'AccessShareLock' AND NOT l.granted
		)`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no credential read was blocked")
		}
	}
}

// RemoteCaller has no local connection. It shares the tenant store, Redis terminals,
// and forwarding keys with the server holding the WebSocket.
func (s *linkServer) RemoteCaller(routes routing.Table, forwarder linktransport.Forwarder) *process.Service {
	return s.caller(s.remoteClient(routes, forwarder))
}

func registrarID(issuer context.Context, t *testing.T) uuid.UUID {
	t.Helper()
	ac, err := authctx.RequireTenant(issuer)
	if err != nil {
		t.Fatal(err)
	}
	return ac.ActorID
}

func (s *linkServer) bindForUser(t *testing.T, user uuid.UUID, workspaceID public.WorkspaceID) linkWorkspace {
	t.Helper()
	device := s.devices.approve(t, s.TenantID, user)
	bound := s.devices.bind(t, s.API.linkCredentialService, device, workspaceID)
	client := &http.Client{Transport: linkBearerTransport{next: s.transport, token: bound.token}}
	return linkWorkspace{WorkspaceID: workspaceID, CredentialID: bound.credentialID, client: client, device: device}
}

func (s *linkServer) remoteClient(routes routing.Table, forwarder linktransport.Forwarder) *daemon.Client {
	forwarder.Base, forwarder.Keyring, forwarder.RouteCurrent = s.executions.Base, s.keyring, routes.Current
	return remoteDaemon(routes, &forwarder)
}

func (s *linkServer) caller(client *daemon.Client) *process.Service {
	return process.New(process.Dependencies{
		Base: s.executions.Base, Credentials: s.tenants, Daemon: client, Events: s.Events,
		Terminals: s.TermAdapter, ToolIndex: s.ToolIndex, Routes: client.LookupRoute,
	})
}

func remoteDaemon(routes daemon.Routes, forwarder daemon.Forwarder) *daemon.Client {
	return daemon.NewClient(nil).WithForwarder(routes, forwarder)
}

func (s *linkServer) serve(t *testing.T, table linktransport.RouteTable) {
	t.Helper()
	routes := connections.NewRegistry()
	s.intercepted = &linkInterceptedDaemon{server: s, Client: daemon.NewClient(routes)}
	s.Daemon = s.intercepted
	if s.devices == nil {
		s.devices = newDevices(t, s.db, s.app, s.tenants)
	}
	base := shared.New(shared.Deps{Members: s.tenants, TenantTx: s.app, Store: store.New(), NativeSessions: s.devices})
	deps := credential.Dependencies{
		Base: base, GlobalTx: s.app, Connections: routes, Events: s.Events, Environment: iampub.EnvTest,
	}
	source := revocation.Notifier{Routes: routing.Table{Client: s.revocationRedis}}
	if s.revocationRedis != nil {
		deps.Revocations = source
	}
	credentials := credential.New(deps)
	s.executions = process.New(process.Dependencies{
		Base: base, Credentials: s.tenants, Daemon: s.Daemon, Events: s.Events,
		Terminals: s.TermAdapter, ToolIndex: s.ToolIndex, Routes: s.intercepted.LookupRoute,
	})
	resources := registry.New(registry.Dependencies{
		Base: base, Credentials: credentials, Machines: s.intercepted, Executions: s.TermAdapter,
	})
	svc := linkAPI{linkRegistryService: resources, linkProcessService: s.executions, linkCredentialService: credentials}
	s.API = svc
	linkService := linktransport.NewService(connection.New(base, s.Events), svc, routes, s.timing)
	linkService.TerminalsEnabled = true
	s.Receiver = linktransport.HolderReceiver{Holder: uuid.NewV7(), Daemon: s.intercepted.Client, Executions: s.executions, Keyring: s.keyring}
	linkService.Holder, linkService.Routes = s.Receiver.Holder, table
	s.links = linkService
	if s.revocationRedis != nil {
		s.Checked = make(chan domain.CredentialID, 32)
		linkService.RevokeRoute = source.Routes.Revoke
		linkService.Revocations = checkedRevocations{Notifier: source, checked: s.Checked, ready: s.watchReady}
	}
	authenticate := httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
		token := strings.TrimPrefix(r.Header.Get(httpkit.HeaderAuthorization), httpkit.AuthSchemeBearerPrefix)
		return s.devices.Authenticate(r.Context(), token)
	})
	s.edge = rpckittest.NewEdgeServer(t, linkService.RegisterPublic, rpckittest.WithAuthenticator(authenticate))
}

func (s *linkServer) dial(ctx context.Context, network, _ string) (net.Conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.offline {
		return nil, errors.New("link integration: the server is offline")
	}
	var dialer net.Dialer
	raw, err := dialer.DialContext(ctx, network, strings.TrimPrefix(s.edge.URL(), "http://"))
	if err != nil {
		return nil, err
	}
	conn := &linkStallableConn{Conn: raw, stalled: make(chan struct{}), closed: make(chan struct{})}
	conn.stall = sync.OnceFunc(func() { close(conn.stalled) })
	conn.close = sync.OnceFunc(func() { close(conn.closed) })
	s.conns = append(s.conns, conn)
	return conn, nil
}

func (c *linkStallableConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	select {
	case <-c.stalled:
		<-c.closed
		return 0, net.ErrClosed
	default:
		return n, err
	}
}

func (c *linkStallableConn) Write(p []byte) (int, error) {
	select {
	case <-c.stalled:
		return len(p), nil
	default:
		return c.Conn.Write(p)
	}
}

func (c *linkStallableConn) Close() error {
	c.close()
	return c.Conn.Close()
}

func (t linkBearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	req = req.Clone(req.Context())
	req.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+t.token)
	return next.RoundTrip(req)
}

func linkServiceClient(srv *linkServer, w linkWorkspace) linkv1connect.LinkServiceClient {
	return linkv1connect.NewLinkServiceClient(rpckit.NewClient(w.HTTPClient(), srv.URL, connecthttp.WithWebSocket()))
}

func openLinkPeer(t *testing.T, srv *linkServer, w linkWorkspace) *linkPeer {
	t.Helper()
	stream, err := linkServiceClient(srv, w).Connect(t.Context())
	if err != nil {
		t.Fatalf("Connect: %v", err)
	}
	p := &linkPeer{stream: stream, received: make(chan *linkv1.ConnectResponse, 16), ended: make(chan error, 1)}
	t.Cleanup(func() { _ = stream.Close() })
	return p
}

func (p *linkPeer) handshake(t *testing.T, workspaceID public.WorkspaceID, instanceID string) {
	t.Helper()
	if err := p.tryHandshake(workspaceID, instanceID); err != nil {
		t.Fatalf("send handshake: %v", err)
	}
}

func (p *linkPeer) tryHandshake(workspaceID public.WorkspaceID, instanceID string) error {
	sendErr := p.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Handshake{Handshake: &linkv1.Handshake{
		WorkspaceId: workspaceID.String(), InstanceId: instanceID, Os: p.os,
		MinProtocolVersion: uint32(linkVersion), ProtocolVersion: linkVersion, Capabilities: p.capabilities,
	}}})
	answer := p.answer
	if answer == nil {
		answer = linkDefaultReply
	}
	go func() {
		for {
			msg, err := p.stream.Receive()
			if err != nil {
				p.ended <- err
				close(p.received)
				return
			}
			if file := msg.GetFileRequest(); file != nil && !p.manual && p.fileReply != nil {
				_ = p.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_FileReply{FileReply: p.fileReply(file)}})
				continue
			}
			if command := msg.GetCommand(); command != nil && !p.manual {
				reply := answer(command)
				if reply == nil {
					_ = p.stream.Close()
					continue
				}
				reply.CommandId = command.GetId()
				_ = p.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Reply{Reply: reply}})
				continue
			}
			p.received <- msg
		}
	}()
	return sendErr
}

func connectLinkDaemon(t *testing.T, srv *linkServer, w linkWorkspace) *linkPeer {
	t.Helper()
	p := openLinkPeer(t, srv, w)
	p.capabilities = []string{"pty", "exec_v1", "files_v3", "cli_v3"}
	p.handshake(t, w.WorkspaceID, "instance")
	welcome := p.next(t).GetWelcome()
	p.welcome = welcome
	p.hello(t, welcome.GetStartSequence())
	waitForConnectionRoute(t, srv, w.WorkspaceID)
	return p
}

func connectLinkAnswering(t *testing.T, srv *linkServer, instanceID string, answer func(*linkv1.Command) *linkv1.CommandReply) {
	t.Helper()
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.capabilities = []string{"pty", "exec_v1"}
	p.answer = answer
	p.handshake(t, srv.WorkspaceID, instanceID)
	welcome := p.next(t).GetWelcome()
	p.welcome = welcome
	p.hello(t, welcome.GetStartSequence())
	waitForConnectionRoute(t, srv, srv.WorkspaceID)
}

func waitForConnectionRoute(t *testing.T, srv *linkServer, workspaceID public.WorkspaceID) {
	t.Helper()
	deadline := time.Now().Add(linkWaitTimeout)
	for {
		if _, err := srv.Daemon.CurrentBoot(t.Context(), srv.TenantID, workspaceID); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("route was not adopted")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (p *linkPeer) trySend(msg *linkv1.ConnectRequest) error {
	p.sendMu.Lock()
	defer p.sendMu.Unlock()
	return p.stream.Send(msg)
}

func (p *linkPeer) send(t *testing.T, msg *linkv1.ConnectRequest) {
	t.Helper()
	if err := p.trySend(msg); err != nil {
		t.Fatalf("send: %v", err)
	}
}

func (p *linkPeer) hello(t *testing.T, startSequence uint64, liveIDs ...string) {
	t.Helper()
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: &linkv1.Hello{
		StartSequence: startSequence, LiveExecutionIds: liveIDs,
	}}})
}

func (p *linkPeer) sendHello(t *testing.T, hello *linkv1.Hello) {
	t.Helper()
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: hello}})
}

func (p *linkPeer) sendExit(t *testing.T, id domain.ExecutionID) {
	t.Helper()
	p.sendEvent(t, linkExitEvent(id))
}

func (p *linkPeer) sendEvent(t *testing.T, event *linkv1.FinalEvent) {
	t.Helper()
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Event{Event: event}})
}

func linkExitEvent(id domain.ExecutionID) *linkv1.FinalEvent {
	return &linkv1.FinalEvent{
		EventId: "event-" + id.String(), ExecutionId: id.String(), Result: linkv1.ResultKind_RESULT_KIND_EXIT, ExitCode: new(int32),
	}
}

func (p *linkPeer) next(t *testing.T) *linkv1.ConnectResponse {
	t.Helper()
	select {
	case msg, ok := <-p.received:
		if !ok {
			t.Fatalf("connection ended while waiting for a message: %v", <-p.ended)
		}
		return msg
	case <-time.After(linkWaitTimeout):
		t.Fatal("no message received")
	}
	return nil
}

func (p *linkPeer) requireEndedWithout(t *testing.T, forbidden func(*linkv1.ConnectResponse) bool) error {
	t.Helper()
	timeout := time.After(linkWaitTimeout)
	for {
		select {
		case msg, ok := <-p.received:
			if !ok {
				return <-p.ended
			}
			if forbidden(msg) {
				t.Fatalf("unexpected message: %+v", msg)
			}
		case <-timeout:
			t.Fatal("connection was not closed")
		}
	}
}

func (p *linkPeer) requireClosedAs(t *testing.T, want linkv1.CloseReason) {
	t.Helper()
	msg := p.next(t)
	if msg.GetClose() == nil || msg.GetClose().GetReason() != want {
		t.Fatalf("message = %+v, want the connection closed as %s", msg, want)
	}
}

func linkLaunchExecution(t *testing.T, srv *linkServer, workspaceID public.WorkspaceID) domain.Execution {
	t.Helper()
	execution, err := srv.API.Launch(srv.Member(t.Context()), process.LaunchInput{
		TenantID: srv.TenantID, ExecutionID: domain.NewExecutionID(), WorkspaceID: workspaceID, Script: "true",
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	return execution
}

func linkGetExecutionRecord(t *testing.T, srv *linkServer, workspaceID public.WorkspaceID, id domain.ExecutionID) domain.Execution {
	t.Helper()
	execution, err := srv.API.GetExecutionRecord(t.Context(), process.GetExecutionRecordInput{
		TenantID: srv.TenantID, WorkspaceID: workspaceID, ExecutionID: id,
	})
	if err != nil {
		t.Fatalf("GetExecutionRecord: %v", err)
	}
	return execution
}

func linkRevoke(t *testing.T, srv *linkServer, w linkWorkspace) {
	t.Helper()
	if _, err := srv.API.RevokeNativeBinding(w.device.ctx, srv.TenantID, w.WorkspaceID, w.CredentialID); err != nil {
		t.Fatalf("RevokeNativeBinding: %v", err)
	}
}

func linkRequireEventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(linkWaitTimeout)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (p *linkPeer) barrier(t *testing.T, liveIDs ...string) {
	t.Helper()
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Heartbeat{Heartbeat: &linkv1.Heartbeat{
		LiveExecutionIds: liveIDs,
	}}})
	if got := p.next(t); got.GetHeartbeat() == nil {
		t.Fatalf("expected heartbeat, received %T", got.GetBody())
	}
}

func linkCommand[T any](t *testing.T, p *linkPeer, call func() (T, error)) (T, *linkv1.Command) {
	t.Helper()
	var value T
	done := make(chan error, 1)
	go func() {
		var err error
		value, err = call()
		done <- err
	}()
	var cmd *linkv1.Command
	select {
	case err := <-done:
		t.Fatal("operation returned without sending a command", err)
	case msg, ok := <-p.received:
		if !ok {
			t.Fatalf("connection closed waiting for command: %v", <-p.ended)
		}
		cmd = msg.GetCommand()
		if cmd.GetId() == "" || cmd.GetExecutionId() == "" || cmd.GetStartSequence() != p.welcome.GetStartSequence() {
			t.Fatalf("expected command on the original boot, received %T", msg.GetBody())
		}
	case <-time.After(linkWaitTimeout):
		t.Fatal("command never reached the link")
	}
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Reply{Reply: &linkv1.CommandReply{
		CommandId: cmd.GetId(), Result: &linkv1.CommandReply_Status{Status: linkv1.ReplyStatus_REPLY_STATUS_OK},
	}}})
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(linkWaitTimeout):
		t.Fatal("operation did not finish after the reply")
	}
	return value, cmd
}

func exitReport(executionID string, code int32, length int64) *linkv1.ConnectRequest {
	return &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Event{Event: &linkv1.FinalEvent{
		EventId: "exit-" + executionID, ExecutionId: executionID, Result: linkv1.ResultKind_RESULT_KIND_EXIT, ExitCode: &code,
		StdoutOffset: &length,
	}}}
}

func (p *linkPeer) finishAndWait(t *testing.T, srv *linkServer, ws public.WorkspaceID, event *linkv1.ConnectRequest) {
	t.Helper()
	id, err := domain.ParseExecutionID(event.GetEvent().GetExecutionId())
	if err != nil {
		t.Fatal(err)
	}
	p.send(t, event)
	linkRequireEventually(t, "final event stored in Redis", func() bool {
		rec, found, getErr := srv.Terminals.Get(t.Context(), srv.TenantID, ws, id)
		return getErr == nil && found && rec.Result != nil
	})
}

func (p *linkPeer) requireFenced(t *testing.T, srv *linkServer, ws public.WorkspaceID, executionID domain.ExecutionID) {
	t.Helper()
	_ = p.trySend(exitReport(executionID.String(), 99, 0))
	deadline := time.After(linkWaitTimeout)
	for {
		select {
		case msg, ok := <-p.received:
			if !ok {
				return
			}
			if msg.GetClose() == nil {
				t.Fatalf("fenced link sent an unexpected frame: %v", msg)
			}
		case <-deadline:
			rec, found, err := srv.Terminals.Get(t.Context(), srv.TenantID, ws, executionID)
			if err == nil && found && rec.Result != nil && rec.Result.ExitCode != nil && *rec.Result.ExitCode == 99 {
				t.Fatal("fenced link overwrote execution result")
			}
			t.Fatal("fenced link kept its stream open without closing")
		}
	}
}
