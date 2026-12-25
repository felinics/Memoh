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
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/linkhub"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	linktransport "github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

const linkWaitTimeout = 10 * time.Second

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

type linkActiveTenants struct{}

type linkBearerTransport struct {
	next  http.RoundTripper
	token string
}

type linkServer struct {
	linkWorkspace
	TenantID uuid.UUID
	API      linkAPI
	Daemon   process.Daemon
	Events   *eventstest.FakePublisher
	Output   linkhub.OutputCache
	URL      string

	edge        *rpckittest.EdgeServer
	db          *dbtest.TestDatabase
	app         *db.Pool
	keyring     *crypto.Keyring
	terminals   *process.Service
	intercepted *linkInterceptedDaemon
	transport   *http.Transport
	timing      linktransport.Timing

	mu      sync.Mutex
	offline bool
	sends   map[domain.TerminalID]int
	conns   []*linkStallableConn
}

type linkStallableConn struct {
	net.Conn
	stalled, closed chan struct{}
	stall, close    func()
}

type linkInterceptedDaemon struct {
	server *linkServer
	*linkhub.Daemon
	intercept atomic.Pointer[func(send func() error) error]
}

type linkWorkspace struct {
	WorkspaceID  public.WorkspaceID
	CredentialID domain.CredentialID

	client *http.Client
}

// linkPeer is a scripted daemon. It answers every command and keeps the other
// messages for the test.
type linkPeer struct {
	failureMessage string
	supportsPTY    bool
	viewerReply    func(*linkv1.Command) *linkv1.ViewerDelta
	// answer returns the status of a reply, or false to end the connection
	// without one. If nil, every command succeeds. Set it before the handshake.
	answer   func(*linkv1.Command) (linkv1.ReplyStatus, bool)
	stream   linkv1connect.LinkServiceConnectClientStream
	sendMu   sync.Mutex
	received chan *linkv1.ConnectResponse
	ended    chan error
}

func newLinkServer(t *testing.T) *linkServer {
	t.Helper()
	dbtest.RequirePostgres(t)
	keyring, err := crypto.NewKeyringFromSecret("test", rand.Text()+rand.Text(), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	srv := &linkServer{
		sends:    make(map[domain.TerminalID]int),
		TenantID: uuid.NewV7(),
		Events:   &eventstest.FakePublisher{},
		db:       workspaceCluster.NewDatabase(t),
		keyring:  keyring,
	}
	srv.app = srv.db.OpenRolePools(t).App
	srv.transport = &http.Transport{DialContext: srv.dial}
	t.Cleanup(srv.transport.CloseIdleConnections)
	srv.serve(t)
	srv.URL = srv.edge.URL()
	srv.linkWorkspace = srv.NewWorkspace(t)
	return srv
}

func (s *linkServer) Restart(t *testing.T) {
	t.Helper()
	s.SetOffline(true)
	s.serve(t)
	s.SetOffline(false)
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
	other := credential.New(credential.Dependencies{Base: s.terminals.Base, Events: s.Events})
	if _, err := other.RevokeCredential(s.Manager(t.Context()), credential.RevokeCredentialInput{TenantID: s.TenantID, CredentialID: s.CredentialID}); err != nil {
		t.Fatal(err)
	}
}

func (s *linkServer) SetSpawnSent(t *testing.T, id domain.TerminalID, sent bool) {
	t.Helper()
	s.exec(t, `UPDATE public.ws_terminals SET spawn_may_have_been_sent = $2 WHERE id = $1`, id.UUID(), sent)
}

func (s *linkServer) MarkUnresolved(t *testing.T, id domain.TerminalID) {
	t.Helper()
	s.exec(t, `UPDATE public.ws_terminals SET unresolved_reported_at = now() WHERE id = $1`, id.UUID())
}

func (s *linkServer) Finish(t *testing.T, id domain.TerminalID, result domain.Result) {
	t.Helper()
	s.exec(t, `UPDATE public.ws_terminals SET result = $2, finished_at = now() WHERE id = $1`, id.UUID(), string(result))
}

func (s *linkServer) Manager(ctx context.Context) context.Context {
	return authctx.WithContext(ctx, authctx.AuthContext{
		TenantID: s.TenantID, ActorID: uuid.NewV7(), Plane: authctx.PlaneCustomer,
		CredentialKind: authctx.CredentialSession, Permissions: public.DefaultOwnerPermissions(),
	})
}

func (s *linkServer) NewWorkspace(t *testing.T) linkWorkspace {
	t.Helper()
	workspace, err := s.API.CreateWorkspace(s.Manager(t.Context()), registry.CreateWorkspaceInput{
		Ownership: domain.Team, TenantID: s.TenantID, Name: "builder",
	})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	return s.IssueCredential(t, workspace.ID)
}

func (s *linkServer) IssueCredential(t *testing.T, workspaceID public.WorkspaceID) linkWorkspace {
	t.Helper()
	issued, err := s.API.IssueCredential(s.Manager(t.Context()), credential.IssueCredentialInput{
		TenantID: s.TenantID, WorkspaceID: workspaceID,
	})
	if err != nil {
		t.Fatalf("IssueCredential: %v", err)
	}
	client := &http.Client{Transport: linkBearerTransport{next: s.transport, token: issued.Token}}
	return linkWorkspace{WorkspaceID: workspaceID, CredentialID: issued.Credential.ID, client: client}
}

func (w linkWorkspace) HTTPClient() *http.Client { return w.client }

func (d *linkInterceptedDaemon) Spawn(ctx context.Context, req process.SpawnRequest) error {
	send := func() error {
		d.server.mu.Lock()
		d.server.sends[req.TerminalID]++
		d.server.mu.Unlock()
		return d.Daemon.Spawn(ctx, req)
	}
	if fn := d.intercept.Load(); fn != nil {
		return (*fn)(send)
	}
	return send()
}

func (s *linkServer) SpawnCount(id domain.TerminalID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sends[id]
}

func (s *linkServer) Revoke(ctx context.Context) error {
	_, err := s.API.RevokeCredential(s.Manager(ctx), credential.RevokeCredentialInput{TenantID: s.TenantID, CredentialID: s.CredentialID})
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

func (s *linkServer) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := s.db.OpenSuperuser(t).Exec(t.Context(), query, args...); err != nil {
		t.Fatalf("change terminal: %v", err)
	}
}

func (s *linkServer) serve(t *testing.T) {
	t.Helper()
	routes := linkhub.NewRegistry()
	s.Output = linkhub.NewMemoryOutput()
	s.intercepted = &linkInterceptedDaemon{server: s, Daemon: linkhub.NewDaemon(routes, s.Output)}
	s.Daemon = s.intercepted
	flagStore := flags.NewStore(nil, []flags.ReleaseRule{{Key: shared.FlagEnabled, Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints}})
	base := shared.New(shared.Deps{Members: linkActiveTenants{}, TenantTx: s.app, Store: store.New(), Flags: flagStore})
	credentials := credential.New(credential.Dependencies{
		Base: base, GlobalRead: s.app, Tenants: linkActiveTenants{}, Connections: routes, Events: s.Events, Environment: iampub.EnvTest,
	})
	s.terminals = process.New(process.Dependencies{
		Base: base, Daemon: s.Daemon, Viewers: s.intercepted, Events: s.Events, Keyring: s.keyring,
	})
	resources := registry.New(registry.Dependencies{
		Base: base, Credentials: credentials, Machines: s.intercepted,
	})
	svc := linkAPI{linkRegistryService: resources, linkProcessService: s.terminals, linkCredentialService: credentials}
	s.API = svc
	linkService := linktransport.NewService(connection.New(base, s.Events), svc, routes, s.Output, s.timing)
	authenticate := httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
		token := strings.TrimPrefix(r.Header.Get(httpkit.HeaderAuthorization), httpkit.AuthSchemeBearerPrefix)
		return credentials.AuthenticateCredential(r.Context(), token)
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

func (linkActiveTenants) MemberAccessTx(_ context.Context, _ db.Reader, actor iampub.TenantActor) (iampub.MemberAccess, error) {
	return iampub.MemberAccess{Active: !actor.ActorID.IsZero(), Permissions: public.DefaultOwnerPermissions()}, nil
}

func (linkActiveTenants) LockMembersTx(_ context.Context, _ db.Tx, _ iampub.TenantID, users ...iampub.UserID) (bool, error) {
	return len(users) > 0, nil
}

func (linkActiveTenants) GetTenantByIDGlobal(_ context.Context, id iampub.TenantID) (iampub.Tenant, error) {
	return iampub.Tenant{ID: id, Status: iampub.TenantActive}, nil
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
		WorkspaceId: workspaceID.String(), InstanceId: instanceID, SupportsPty: p.supportsPTY,
		ProtocolVersion: linkv1.ProtocolVersion_PROTOCOL_VERSION_EXECUTION_TIMEOUT,
	}}})
	go func() {
		for {
			msg, err := p.stream.Receive()
			if err != nil {
				p.ended <- err
				close(p.received)
				return
			}
			if command := msg.GetCommand(); command != nil {
				status, reply := linkv1.ReplyStatus_REPLY_STATUS_OK, true
				if p.answer != nil {
					status, reply = p.answer(command)
				}
				if !reply {
					_ = p.stream.Close()
					continue
				}
				var delta *linkv1.ViewerDelta
				if p.viewerReply != nil && command.GetKind() == linkv1.CommandKind_COMMAND_KIND_READ_VIEWER {
					delta = p.viewerReply(command)
				}
				_ = p.trySend(&linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Reply{Reply: &linkv1.CommandReply{
					CommandId: command.GetId(), Status: status, ViewerDelta: delta, Output: []byte(p.failureMessage),
				}}})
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
	p.handshake(t, w.WorkspaceID, "instance")
	p.hello(t, p.next(t).GetWelcome().GetStartSequence())
	waitForLinkRoute(t, srv, w.WorkspaceID)
	return p
}

func connectLinkAnswering(t *testing.T, srv *linkServer, instanceID string, answer func(*linkv1.Command) (linkv1.ReplyStatus, bool)) {
	t.Helper()
	p := openLinkPeer(t, srv, srv.linkWorkspace)
	p.supportsPTY = true
	p.answer = answer
	p.handshake(t, srv.WorkspaceID, instanceID)
	p.hello(t, p.next(t).GetWelcome().GetStartSequence())
	waitForLinkRoute(t, srv, srv.WorkspaceID)
}

func waitForLinkRoute(t *testing.T, srv *linkServer, workspaceID public.WorkspaceID) {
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

func (p *linkPeer) hello(t *testing.T, startSequence uint64) {
	t.Helper()
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: &linkv1.Hello{StartSequence: startSequence}}})
}

func (p *linkPeer) sendHello(t *testing.T, hello *linkv1.Hello) {
	t.Helper()
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Hello{Hello: hello}})
}

func (p *linkPeer) sendExit(t *testing.T, id domain.TerminalID) {
	t.Helper()
	p.sendEvent(t, linkExitEvent(id))
}

func (p *linkPeer) sendEvent(t *testing.T, event *linkv1.FinalEvent) {
	t.Helper()
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Event{Event: event}})
}

func linkExitEvent(id domain.TerminalID) *linkv1.FinalEvent {
	return &linkv1.FinalEvent{
		EventId: "event-" + id.String(), TerminalId: id.String(), Result: linkv1.ResultKind_RESULT_KIND_EXIT, ExitCode: new(int32),
	}
}

func (p *linkPeer) sendOutput(t *testing.T, id domain.TerminalID, data string) {
	t.Helper()
	p.send(t, &linkv1.ConnectRequest{Body: &linkv1.ConnectRequest_Output{Output: &linkv1.OutputChunk{
		TerminalId: id.String(), Channel: linkv1.Channel_CHANNEL_STDOUT, Data: []byte(data), RequestId: 41,
	}}})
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

func (p *linkPeer) requireEventAck(t *testing.T, id domain.TerminalID) {
	t.Helper()
	msg := p.next(t)
	if ack := msg.GetEventAck(); ack.GetEventId() != linkExitEvent(id).GetEventId() || ack.GetTerminalId() != id.String() {
		t.Fatalf("answer = %+v, want the acknowledgement of %s", msg, id)
	}
}

func (p *linkPeer) requireEventReject(t *testing.T, id domain.TerminalID, want linkv1.EventRejectReason) {
	t.Helper()
	msg := p.next(t)
	if reject := msg.GetEventReject(); reject.GetEventId() != linkExitEvent(id).GetEventId() || reject.GetReason() != want {
		t.Fatalf("answer = %+v, want event of %s rejected with %s", msg, id, want)
	}
}

func (p *linkPeer) requireOutputReject(t *testing.T, want linkv1.OutputRejectReason) {
	t.Helper()
	msg := p.next(t)
	if reject := msg.GetOutputReject(); reject.GetRequestId() != 41 || reject.GetReason() != want {
		t.Fatalf("answer = %+v, want output rejected with %s", msg, want)
	}
}

func linkCreateTerminal(t *testing.T, srv *linkServer, workspaceID public.WorkspaceID) domain.Terminal {
	t.Helper()
	terminal, err := srv.API.Launch(srv.Manager(t.Context()), process.LaunchInput{
		TenantID: srv.TenantID, TerminalID: domain.NewTerminalID(), WorkspaceID: workspaceID, Argv: []string{"true"},
	})
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	return terminal
}

func linkGetTerminal(t *testing.T, srv *linkServer, id domain.TerminalID) domain.Terminal {
	t.Helper()
	terminal, err := srv.API.GetTerminal(t.Context(), process.GetTerminalInput{TenantID: srv.TenantID, TerminalID: id})
	if err != nil {
		t.Fatalf("GetTerminal: %v", err)
	}
	return terminal
}

func linkRevoke(t *testing.T, srv *linkServer, w linkWorkspace) {
	t.Helper()
	if _, err := srv.API.RevokeCredential(srv.Manager(t.Context()), credential.RevokeCredentialInput{TenantID: srv.TenantID, CredentialID: w.CredentialID}); err != nil {
		t.Fatalf("RevokeCredential: %v", err)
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
