// Package linktest starts a real WebSocket terminal link backed by the actual
// workspace services and PostgreSQL. It is shared by server and memohd
// integration tests.
package linktest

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

	"github.com/felinics/memoh/v2/server/db/migrations"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/db/dbtest"
	"github.com/felinics/memoh/v2/server/kernel/events/eventstest"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/rpckit/rpckittest"
)

var cluster = dbtest.NewManagedCluster(dbtest.ClusterSpec{
	TemplateKey: dbtest.MigrationFingerprint("oss_full", jobs.MigrateOptionsFingerprint(app.RiverMigrateOptions()), migrations.FS),
	Migrate: func(ctx context.Context, cfg db.MigrateConfig) error {
		if err := db.MigrateUp(ctx, cfg, migrations.FS); err != nil {
			return err
		}
		return jobs.MigrateWithConfig(ctx, cfg, app.RiverMigrateOptions())
	},
})

type (
	registryService   = registry.Service
	terminalService   = process.Service
	credentialService = credential.Service
)

type api struct {
	*registryService
	*terminalService
	*credentialService
}

// ActiveTenants reports every tenant as active.
type ActiveTenants struct{}

// bearerTransport adds a Workspace credential to every request.
type bearerTransport struct {
	next  http.RoundTripper
	token string
}

// Server is one in-process terminal service and daemon link listener.
type Server struct {
	// Workspace is the Workspace created with the server.
	Workspace
	TenantID uuid.UUID
	API      api
	Daemon   process.Daemon
	Receiver link.SpawnReceiver
	Events   *eventstest.FakePublisher
	Output   link.OutputCache
	URL      string

	// Checked reports when a revocation hint was checked against the database.
	Checked         chan domain.CredentialID
	revocationRedis *redis.Client
	watchReady      <-chan struct{}
	outputRedis     *redis.Client
	edge            *rpckittest.EdgeServer
	db              *dbtest.TestDatabase
	app             *db.Pool
	keyring         *crypto.Keyring
	terminals       *process.Service
	// intercepted is Daemon.
	intercepted *interceptedDaemon
	transport   *http.Transport

	// timing is used by the server process started next.
	timing link.Timing

	mu      sync.Mutex
	offline bool
	sends   map[domain.TerminalID]int
	conns   []*stallableConn
}

// stallableConn is a connection whose network can stop delivering anything
// without closing it.
type stallableConn struct {
	net.Conn
	stalled, closed chan struct{}
	stall, close    func()
}

// interceptedDaemon passes spawns through a function set by the test.
type interceptedDaemon struct {
	server *Server
	*link.Daemon
	intercept atomic.Pointer[func(send func() error) error]
}

// Workspace is a Workspace with an issued credential.
type Workspace struct {
	WorkspaceID  public.WorkspaceID
	CredentialID domain.CredentialID

	client *http.Client
}

// RunMain runs the tests in m and then closes the shared database cluster. A
// package that calls New must call it from TestMain.
func RunMain(m *testing.M) int { return cluster.RunMain(m) }

// New starts a link server with workspace.enabled on for its tenant.
func New(t *testing.T) *Server {
	t.Helper()
	return NewWithRedisOutput(t, nil)
}

// NewWithRedisOutput uses an independent client for the output cache only.
// With a nil client each process gets a new in-memory cache.
func NewWithRedisOutput(t *testing.T, client *redis.Client) *Server {
	t.Helper()
	return newServer(t, client, nil, nil)
}

// NewWithRevocations enables credential notifications on an isolated Redis namespace.
func NewWithRevocations(t *testing.T, client *redis.Client) *Server {
	t.Helper()
	return newServer(t, nil, client, nil)
}

func newServer(t *testing.T, output, revocations *redis.Client, ready <-chan struct{}) *Server {
	t.Helper()
	dbtest.RequirePostgres(t)
	keyring, err := crypto.NewKeyringFromSecret("test", rand.Text()+rand.Text(), nil)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	srv := &Server{sends: make(map[domain.TerminalID]int), outputRedis: output, revocationRedis: revocations, watchReady: ready, TenantID: uuid.NewV7(), Events: &eventstest.FakePublisher{}, db: cluster.NewDatabase(t), keyring: keyring}
	srv.app = srv.db.OpenRolePools(t).App
	srv.transport = &http.Transport{DialContext: srv.dial}
	t.Cleanup(srv.transport.CloseIdleConnections)
	srv.serve(t, nil)
	srv.URL = srv.edge.URL()
	srv.Workspace = srv.NewWorkspace(t)
	return srv
}

// Restart drops every connection and replaces the server process, keeping only the database. Clients keep using URL.
func (s *Server) Restart(t *testing.T) {
	t.Helper()
	s.SetOffline(true)
	s.serve(t, nil)
	s.SetOffline(false)
}

// StartAnotherHolder directs new dials to a second API listener sharing the
// database and keyring. Existing sockets stay on the first listener.
func (s *Server) StartAnotherHolder(t *testing.T) {
	t.Helper()
	s.serve(t, nil)
}

// StartRevocationHolder accepts new connections on another listener with a separate Redis client.
func (s *Server) StartRevocationHolder(t *testing.T, client *redis.Client) {
	t.Helper()
	s.revocationRedis, s.watchReady = client, nil
	s.StartAnotherHolder(t)
}

// StartRoutedHolder directs new connections to a listener that owns shared routes.
func (s *Server) StartRoutedHolder(t *testing.T, directory link.RouteDirectory) {
	t.Helper()
	s.serve(t, directory)
}

// SetOffline drops every connection and refuses new ones while offline is true.
func (s *Server) SetOffline(offline bool) {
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

// SetSilenceLimit restarts the server with another limit for the time without a message from a daemon.
func (s *Server) SetSilenceLimit(t *testing.T, limit time.Duration) {
	t.Helper()
	s.timing.SilenceLimit = limit
	s.Restart(t)
}

// SetRevocationInterval sets how often the link checks for a missed notification.
func (s *Server) SetRevocationInterval(t *testing.T, interval time.Duration) {
	t.Helper()
	s.timing.RevocationInterval = interval
	s.Restart(t)
}

// StallConnections makes the open connections stop delivering data in both directions without closing them, like a
// network that vanished. New connections work.
func (s *Server) StallConnections() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, conn := range s.conns {
		conn.stall()
	}
}

// InterceptSpawn makes fn decide, for every spawn until the next Restart, whether to call send and what the server
// sees as its outcome.
func (s *Server) InterceptSpawn(fn func(send func() error) error) {
	s.intercepted.intercept.Store(&fn)
}

// RevokeElsewhere commits a revocation without notifying this process.
func (s *Server) RevokeElsewhere(t *testing.T) {
	t.Helper()
	other := credential.New(credential.Dependencies{Base: s.terminals.Base, Events: s.Events})
	if _, err := other.RevokeCredential(s.Manager(t.Context()), domain.RevokeCredentialInput{TenantID: s.TenantID, CredentialID: s.CredentialID}); err != nil {
		t.Fatal(err)
	}
}

// SetSpawnSent simulates a pending spawn before or after its first send.
func (s *Server) SetSpawnSent(t *testing.T, id domain.TerminalID, sent bool) {
	t.Helper()
	s.exec(t, `UPDATE public.ws_terminals SET spawn_may_have_been_sent = $2 WHERE id = $1`, id.UUID(), sent)
}

// MarkUnresolved records that a daemon holds an undelivered result of a terminal.
func (s *Server) MarkUnresolved(t *testing.T, id domain.TerminalID) {
	t.Helper()
	s.exec(t, `UPDATE public.ws_terminals SET unresolved_reported_at = now() WHERE id = $1`, id.UUID())
}

// Finish stores a result that no daemon reported.
func (s *Server) Finish(t *testing.T, id domain.TerminalID, result domain.Result) {
	t.Helper()
	s.exec(t, `UPDATE public.ws_terminals SET result = $2, finished_at = now() WHERE id = $1`, id.UUID(), string(result))
}

// Manager returns the authenticated team manager for this fixture.
func (s *Server) Manager(ctx context.Context) context.Context {
	return authctx.WithContext(ctx, authctx.AuthContext{TenantID: s.TenantID, ActorID: uuid.NewV7(), Plane: authctx.PlaneCustomer, CredentialKind: authctx.CredentialSession, Permissions: public.DefaultOwnerPermissions()})
}

// NewWorkspace creates a team registration and issues its credential.
func (s *Server) NewWorkspace(t *testing.T) Workspace {
	t.Helper()
	workspace, err := s.API.CreateWorkspace(s.Manager(t.Context()), domain.CreateWorkspaceInput{Ownership: domain.Team, TenantID: s.TenantID, Name: "builder"})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	return s.IssueCredential(t, workspace.ID)
}

// IssueCredential issues the credential of a Workspace that has no active one.
func (s *Server) IssueCredential(t *testing.T, workspaceID public.WorkspaceID) Workspace {
	t.Helper()
	issued, err := s.API.IssueCredential(s.Manager(t.Context()), domain.IssueCredentialInput{TenantID: s.TenantID, WorkspaceID: workspaceID})
	if err != nil {
		t.Fatalf("IssueCredential: %v", err)
	}
	client := &http.Client{Transport: bearerTransport{next: s.transport, token: issued.Token}}
	return Workspace{WorkspaceID: workspaceID, CredentialID: issued.Credential.ID, client: client}
}

// HTTPClient returns a client that authenticates with the Workspace credential.
func (w Workspace) HTTPClient() *http.Client { return w.client }

// Spawn implements process.Daemon.
func (d *interceptedDaemon) Spawn(ctx context.Context, req process.SpawnRequest) error {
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

// SpawnCount counts calls to the daemon link across listener restarts.
func (s *Server) SpawnCount(id domain.TerminalID) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sends[id]
}

// RemoteCaller has no local connection. It shares the tenant store and
// forwarding keys with the server holding the WebSocket.
func (s *Server) RemoteCaller(forwarder process.Forwarder) *process.Service {
	return process.New(process.Dependencies{Base: s.terminals.Base, Daemon: link.NewDaemon(link.NewRegistry(), nil), Forwarder: forwarder, Events: s.Events, Keyring: s.keyring})
}

func (s *Server) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := s.db.OpenSuperuser(t).Exec(t.Context(), query, args...); err != nil {
		t.Fatalf("change terminal: %v", err)
	}
}

// serve starts the services of one server process.
func (s *Server) serve(t *testing.T, directory link.RouteDirectory) {
	t.Helper()
	routes := link.NewRegistry()
	if s.outputRedis != nil {
		s.Output = link.NewRedisOutput(s.outputRedis)
	} else {
		s.Output = link.NewMemoryOutput()
	}
	s.intercepted = &interceptedDaemon{server: s, Daemon: link.NewDaemon(routes, s.Output)}
	s.Daemon = s.intercepted
	flagStore := flags.NewStore(nil, []flags.ReleaseRule{{Key: shared.FlagEnabled, Scope: flags.ScopeTenant, Enabled: true, RolloutBasisPt: flags.MaxRolloutBasisPoints}})
	base := shared.New(shared.Deps{Members: ActiveTenants{}, TenantTx: s.app, Store: store.New(), Flags: flagStore})
	deps := credential.Dependencies{
		Base: base, GlobalRead: s.app, Tenants: ActiveTenants{}, Connections: routes, Events: s.Events, Environment: iampub.EnvTest,
	}
	if s.revocationRedis != nil {
		deps.Revocations = link.RedisRoutes{Client: s.revocationRedis}
	}
	credentials := credential.New(deps)
	s.terminals = process.New(process.Dependencies{
		Base: base, Daemon: s.Daemon, Viewers: s.intercepted, Events: s.Events, Keyring: s.keyring,
	})
	resources := registry.New(base)
	resources.Credentials = credentials
	resources.Machines = s.intercepted
	svc := api{registryService: resources, terminalService: s.terminals, credentialService: credentials}
	s.API = svc
	linkService := link.NewService(connection.New(base, s.Events), svc, routes, s.Output, s.timing)
	if s.revocationRedis != nil {
		s.Checked = make(chan domain.CredentialID, 32)
		source := link.RedisRoutes{Client: s.revocationRedis}
		linkService.Revocations = checkedRevocations{RedisRoutes: source, checked: s.Checked, ready: s.watchReady}
	}
	authenticate := httpkit.AuthenticatorFunc(func(r *http.Request) (authctx.AuthContext, error) {
		token := strings.TrimPrefix(r.Header.Get(httpkit.HeaderAuthorization), httpkit.AuthSchemeBearerPrefix)
		return credentials.AuthenticateCredential(r.Context(), token)
	})
	s.Receiver = link.SpawnReceiver{Holder: uuid.NewV7(), Daemon: s.intercepted.Daemon, Terminals: s.terminals}
	linkService.Holder, linkService.Routes = s.Receiver.Holder, directory
	s.edge = rpckittest.NewEdgeServer(t, linkService.RegisterPublic, rpckittest.WithAuthenticator(authenticate))
}

// dial connects to the running server process, whatever address the client asks for.
func (s *Server) dial(ctx context.Context, network, _ string) (net.Conn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.offline {
		return nil, errors.New("linktest: the server is offline")
	}
	var dialer net.Dialer
	raw, err := dialer.DialContext(ctx, network, strings.TrimPrefix(s.edge.URL(), "http://"))
	if err != nil {
		return nil, err
	}
	conn := &stallableConn{Conn: raw, stalled: make(chan struct{}), closed: make(chan struct{})}
	conn.stall = sync.OnceFunc(func() { close(conn.stalled) })
	conn.close = sync.OnceFunc(func() { close(conn.closed) })
	s.conns = append(s.conns, conn)
	return conn, nil
}

func (c *stallableConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	select {
	case <-c.stalled:
		<-c.closed
		return 0, net.ErrClosed
	default:
		return n, err
	}
}

func (c *stallableConn) Write(p []byte) (int, error) {
	select {
	case <-c.stalled:
		return len(p), nil
	default:
		return c.Conn.Write(p)
	}
}

func (c *stallableConn) Close() error {
	c.close()
	return c.Conn.Close()
}

// MemberAccessTx treats authenticated fixture users as active administrators.
func (ActiveTenants) MemberAccessTx(_ context.Context, _ db.Reader, actor iampub.TenantActor) (iampub.MemberAccess, error) {
	return iampub.MemberAccess{Active: !actor.ActorID.IsZero(), Permissions: public.DefaultOwnerPermissions()}, nil
}

// LockMembersTx accepts the fixture's synthetic membership records.
func (ActiveTenants) LockMembersTx(_ context.Context, _ db.Tx, _ iampub.TenantID, users ...iampub.UserID) (bool, error) {
	return len(users) > 0, nil
}

// GetTenantByIDGlobal returns an active record for the requested tenant.
func (ActiveTenants) GetTenantByIDGlobal(_ context.Context, id iampub.TenantID) (iampub.Tenant, error) {
	return iampub.Tenant{ID: id, Status: iampub.TenantActive}, nil
}

func (t bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	next := t.next
	if next == nil {
		next = http.DefaultTransport
	}
	req = req.Clone(req.Context())
	req.Header.Set(httpkit.HeaderAuthorization, httpkit.AuthSchemeBearerPrefix+t.token)
	return next.RoundTrip(req)
}
