// Package workspace provides the Workspace domain: private and shared execution
// environments that offer processes and files.
package workspace

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/connections"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/daemon"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	wsjobs "github.com/felinics/memoh/v2/server/domains/workspace/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/revocation"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/routing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/clientops"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/filesystem"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/pairing"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/terminals"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	linktransport "github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/wiring"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	wsspi "github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/apperr"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/config"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/redis"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

var (
	_ app.PublicMounter             = (*Module)(nil)
	_ app.FeatureProvider           = (*Module)(nil)
	_ app.RolePermissionContributor = (*Module)(nil)
	_ app.BackgroundRunner          = (*Module)(nil)
	_ app.DrainHook                 = (*Module)(nil)
	_ app.Closer                    = (*Module)(nil)
	_ transport.Service             = api{}
)

// CredentialAuthenticator matches and authenticates daemon or restricted tool bearer credentials.
type CredentialAuthenticator interface {
	// Matches reports whether token has the structured bearer credential shape owned by this authenticator.
	Matches(token string) bool
	// Authenticate resolves a credential token into a PlaneMachine AuthContext.
	Authenticate(ctx context.Context, token string) (authctx.AuthContext, error)
}

// ScopedCredentialAuthenticator restricts a CredentialAuthenticator to a single HTTP method and path.
type ScopedCredentialAuthenticator interface {
	CredentialAuthenticator
	// AllowedRoute returns the sole HTTP method and canonical URL path permitted for this credential.
	AllowedRoute() (method, path string)
}

// Dependencies supplies the shared registration store, Redis terminal store, and daemon connections.
type Dependencies struct {
	// By default the same process serves unary operations and connections.
	Role app.Role
	// Forwarding pins the trusted holders and, on connection hosts, callers.
	Forwarding *wsspi.Forwarding
	Redis      *redis.Client
	Workload   config.Secret
	Pool       *db.Pool
	TenantTx   db.TenantTransactor
	// Tenants reports membership guards and authoritative tenant lifecycle state.
	Tenants wsspi.TenantReader
	// Credentials rechecks previously authenticated customer credentials during managed tool execution.
	Credentials iampub.MemberCredentialChecker
	// NativeSessions optionally supplies the parent IAM native session verifier at construction time;
	// callers wiring IAM and Workspace mutually may instead call Module.SetNativeSessionVerifier after New.
	NativeSessions wsspi.NativeSessionVerifier
	// CredentialEnvironment is stamped into issued Workspace credentials; credentials of other environments are rejected.
	CredentialEnvironment string
	// PublicBaseURL is the default server origin embedded in one-line connect commands when no override is supplied.
	PublicBaseURL string
	Events        events.Publisher
	// Keyring seals requests and replies only when forwarding between nodes.
	Keyring *crypto.Keyring
	// CursorSealer scopes registration and execution list cursors to the requesting tenant.
	CursorSealer *pagination.Sealer
	Logger       *slog.Logger
	Now          func() time.Time
}

// Module wires workspace registration, Redis-backed terminals, and daemon connections.
type Module struct {
	business         bool
	terminalsEnabled bool
	hasEvents        bool
	logger           *slog.Logger
	base             *shared.Base
	nodes            *linktransport.Nodes
	holder           *linktransport.HolderRPC
	registry         *registry.Service
	credentialSvc    *credential.Service
	execution        public.API
	credentials      CredentialAuthenticator
	toolAuth         ScopedCredentialAuthenticator
	nativeLinkAuth   CredentialAuthenticator
	nativeLinkEnv    string
	nativeLinkRes    atomic.Pointer[nativeLinkResolverBox]
	handler          *transport.Handler
	pairing          *transport.PairingHandler
	nativeBinding    *transport.NativeBindingHandler
	pairingSvc       *pairing.Service
	link             *linktransport.Service
	processes        *process.Service
	watchdogStore    *wiring.TerminalStoreAdapter
	files            filesystem.ClientLink
	operations       atomic.Pointer[clientops.Handler]
}

type (
	registryService   = registry.Service
	credentialService = credential.Service
)

type machineAuthenticator struct {
	svc *credential.Service
}

type nativeLinkResolverBox struct {
	resolver iampub.NativeLinkTicketResolver
}

type nativeLinkAuthenticator struct {
	base     *shared.Base
	tenants  wsspi.TenantReader
	resolver *atomic.Pointer[nativeLinkResolverBox]
	env      string
}

type toolFileReader struct {
	base      *shared.Base
	link      filesystem.ClientLink
	processes *process.Service
}

// Limit the execution entry point to opening a workspace. No concrete
// service or resource management methods escape through a type assertion.
type executionAPI struct {
	open func(context.Context, public.WorkspaceID) (public.Workspace, error)
}

// api exposes resource and credential management, not process dispatch.
type api struct {
	*registryService
	*credentialService
}

func (a machineAuthenticator) Matches(token string) bool {
	return IsCredentialToken(token)
}

func (a machineAuthenticator) Authenticate(ctx context.Context, token string) (authctx.AuthContext, error) {
	return a.svc.AuthenticateCredential(ctx, token)
}

func (a nativeLinkAuthenticator) Matches(token string) bool {
	if a.resolver == nil {
		return false
	}
	box := a.resolver.Load()
	return box != nil && box.resolver != nil && box.resolver.MatchesNativeLinkTicket(token)
}

func (a nativeLinkAuthenticator) Authenticate(ctx context.Context, token string) (authctx.AuthContext, error) {
	resolved, err := a.resolveTicket(ctx, token)
	if err != nil {
		return authctx.AuthContext{}, err
	}
	cred, err := a.loadVerifiedBinding(ctx, resolved)
	if err != nil {
		return authctx.AuthContext{}, err
	}
	if err := a.verifyActiveTenant(ctx, resolved.TenantID); err != nil {
		return authctx.AuthContext{}, err
	}
	return authctx.AuthContext{
		Plane:          authctx.PlaneMachine,
		CredentialKind: authctx.CredentialMachine,
		CredentialID:   cred.ID.String(),
		SessionID:      resolved.SessionID.String(),
		ActorID:        cred.ID.UUID(),
		TenantID:       cred.TenantID,
		Permissions:    []authctx.Permission{public.PermConnect},
	}, nil
}

func (a nativeLinkAuthenticator) resolveTicket(ctx context.Context, token string) (iampub.ResolvedNativeLinkTicket, error) {
	if a.resolver == nil || a.base == nil || a.tenants == nil {
		return iampub.ResolvedNativeLinkTicket{}, invalidNativeLinkError()
	}
	box := a.resolver.Load()
	if box == nil || box.resolver == nil {
		return iampub.ResolvedNativeLinkTicket{}, invalidNativeLinkError()
	}
	resolved, err := box.resolver.ResolveNativeLinkTicket(ctx, token, uuid.Nil())
	if err != nil {
		return iampub.ResolvedNativeLinkTicket{}, err
	}
	if resolved.TenantID.IsZero() || resolved.SessionID.IsZero() || resolved.UserID.IsZero() || resolved.WorkspaceCredentialID == uuid.Nil() {
		return iampub.ResolvedNativeLinkTicket{}, invalidNativeLinkError()
	}
	return resolved, nil
}

func (a nativeLinkAuthenticator) loadVerifiedBinding(ctx context.Context, resolved iampub.ResolvedNativeLinkTicket) (domain.WorkspaceCredential, error) {
	credID := domain.CredentialIDFromUUID(resolved.WorkspaceCredentialID)
	var cred domain.WorkspaceCredential
	readErr := a.base.ReadTx(ctx, resolved.TenantID.UUID(), func(readCtx context.Context, r db.Reader) error {
		var getErr error
		cred, getErr = a.base.Store.GetCredential(readCtx, r, resolved.TenantID.UUID(), credID)
		return getErr
	})
	if readErr != nil {
		return domain.WorkspaceCredential{}, normalizeNativeLinkLookupErr(readErr)
	}
	if cred.RevokedAt != nil {
		return domain.WorkspaceCredential{}, public.ErrCredentialRevoked()
	}
	if !cred.IsNativeBinding() || *cred.NativeSessionID != resolved.SessionID.UUID() || cred.Environment != a.env {
		return domain.WorkspaceCredential{}, invalidNativeLinkError()
	}
	return cred, nil
}

func (a nativeLinkAuthenticator) verifyActiveTenant(ctx context.Context, tenantID iampub.TenantID) error {
	tenant, tenantErr := a.tenants.GetTenantByIDGlobal(ctx, tenantID)
	if tenantErr != nil {
		return normalizeNativeLinkLookupErr(tenantErr)
	}
	if tenant.Status != iampub.TenantActive || tenant.IsSuspended() {
		return invalidNativeLinkError()
	}
	return nil
}

func invalidNativeLinkError() error {
	return apperr.New(apperr.KindUnauthenticated, authctx.CodeInvalidToken, "invalid or expired credential")
}

func normalizeNativeLinkLookupErr(err error) error {
	if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Kind == apperr.KindNotFound {
		return invalidNativeLinkError()
	}
	return err
}

func (a executionAPI) Open(ctx context.Context, id public.WorkspaceID) (public.Workspace, error) {
	return a.open(ctx, id)
}

// IsCredentialToken selects the daemon authentication path before verification.
func IsCredentialToken(token string) bool { _, ok := credential.TokenEnvironment(token); return ok }

func (d Dependencies) forwardingNodes() (*linktransport.Nodes, error) {
	if d.Pool == nil || d.Keyring == nil || !d.Redis.Enabled() || d.Tenants == nil || d.Events == nil {
		return nil, errors.New("workspace: incomplete forwarding dependencies")
	}
	if d.Role == app.RoleBusinessAPI {
		return linktransport.NewClientNodes(*d.Forwarding, d.Workload)
	}
	return linktransport.NewNodes(*d.Forwarding, d.Workload)
}

// New constructs the selected endpoints and their local or remote dispatch path.
func New(cfg Config, deps Dependencies) (*Module, error) {
	if !deps.Role.Valid() {
		return nil, errors.New("workspace: invalid host role")
	}
	tenantTx, globalRead := resolveDatabasePorts(deps)
	globalTx := resolveGlobalTx(deps)
	base := shared.New(shared.Deps{
		Events:         deps.Events,
		Members:        deps.Tenants,
		TenantTx:       tenantTx,
		Store:          store.New(),
		NativeSessions: deps.NativeSessions,
		Logger:         deps.Logger,
		Now:            deps.Now,
	})
	m := &Module{
		business:         deps.Role != app.RoleClientConnector,
		terminalsEnabled: deps.Redis != nil && deps.Redis.Enabled(),
		hasEvents:        deps.Events != nil,
		logger:           deps.Logger,
		base:             base,
	}
	if deps.Forwarding != nil {
		nodes, err := deps.forwardingNodes()
		if err != nil {
			return nil, errors.Join(err, m.Close())
		}
		m.nodes = nodes
	}
	m.assemble(cfg, deps, base, globalTx, globalRead)
	m.SetMinimumClientRelease(cfg.MinimumClientRelease)
	return m, nil
}

func resolveDatabasePorts(deps Dependencies) (db.TenantTransactor, db.GlobalReadRunner) {
	tenantTx := deps.TenantTx
	if tenantTx == nil && deps.Pool != nil {
		tenantTx = deps.Pool
	}
	var globalRead db.GlobalReadRunner
	if deps.Pool != nil {
		globalRead = deps.Pool
	}
	return tenantTx, globalRead
}

func resolveGlobalTx(deps Dependencies) db.GlobalTransactor {
	if deps.Pool != nil {
		return deps.Pool
	}
	if gt, ok := deps.TenantTx.(db.GlobalTransactor); ok {
		return gt
	}
	return nil
}

// SetNativeSessionVerifier installs the parent IAM native session verifier used by explicit
// native binding, Link v8 handshakes, periodic liveness checks, and managed tool rechecks.
func (m *Module) SetNativeSessionVerifier(verifier wsspi.NativeSessionVerifier) {
	if m == nil || m.base == nil {
		return
	}
	m.base.SetNativeSessionVerifier(verifier)
}

// SetNativeLinkTicketResolver installs the IAM LINK-audience ticket resolver used on connection
// hosts to authenticate Link v8 GetIdentity and Connect handshakes backed by a native session binding.
func (m *Module) SetNativeLinkTicketResolver(resolver iampub.NativeLinkTicketResolver) {
	if m == nil {
		return
	}
	if resolver == nil {
		m.nativeLinkRes.Store(nil)
		return
	}
	m.nativeLinkRes.Store(&nativeLinkResolverBox{resolver: resolver})
}

// NativeLinkCredentialAuthenticator resolves short-lived LINK-audience native tickets into
// PlaneMachine workspace:connect AuthContexts on connection hosts only.
func (m *Module) NativeLinkCredentialAuthenticator() CredentialAuthenticator {
	if m == nil {
		return nil
	}
	return m.nativeLinkAuth
}

// VerifyNativeLinkCredential reports whether credentialID in tenantID is an active, unrevoked
// workspace native-session binding owned by sessionID in this module's active credential environment.
func (m *Module) VerifyNativeLinkCredential(
	ctx context.Context,
	tenantID iampub.TenantID,
	sessionID iampub.SessionID,
	credentialID uuid.UUID,
) (bool, error) {
	if m == nil || m.base == nil || m.base.Store == nil || tenantID.IsZero() || sessionID.IsZero() || credentialID == uuid.Nil() {
		return false, nil
	}
	var cred domain.WorkspaceCredential
	err := m.base.ReadTx(ctx, tenantID.UUID(), func(readCtx context.Context, r db.Reader) error {
		var getErr error
		cred, getErr = m.base.Store.GetCredential(readCtx, r, tenantID.UUID(), domain.CredentialIDFromUUID(credentialID))
		return getErr
	})
	if err != nil {
		if ae, ok := errors.AsType[*apperr.Error](err); ok && ae.Kind == apperr.KindNotFound {
			return false, nil
		}
		return false, err
	}
	return cred.RevokedAt == nil && cred.IsNativeBinding() && *cred.NativeSessionID == sessionID.UUID() && cred.Environment == m.nativeLinkEnv, nil
}

// NativeBindingHandler returns the public mounter for WorkspaceNativeBindingService on business
// and combined hosts, or nil on connector-only hosts.
func (m *Module) NativeBindingHandler() app.PublicMounter {
	if m == nil || m.nativeBinding == nil {
		return nil
	}
	return m.nativeBinding
}

// NativeBindingRevoker returns the same-transaction native binding revoker invoked by IAM
// lifecycle revocation hooks.
func (m *Module) NativeBindingRevoker() wsspi.NativeBindingRevoker {
	if m == nil || m.credentialSvc == nil {
		return nil
	}
	return m.credentialSvc
}

// SetManagedAsks wires the execution's ask and optional command ports before serving ToolService.
// Only hosts that authenticate terminal tools can expose it.
func (m *Module) SetManagedAsks(asks op.ManagedAsks) {
	if m.ToolCredentialAuthenticator() != nil {
		m.handler.SetManagedAsks(asks)
	}
}

// SetMinimumClientRelease updates the user machine policy for new links and
// the next heartbeat of existing links. Zero disables upgrade requests.
func (m *Module) SetMinimumClientRelease(minimum uint64) {
	if m.link != nil {
		m.link.SetMinimumClientRelease(minimum)
	}
}

// Close stops the internal listener and releases idle peer connections. It does
// not stop remote environments or their processes.
func (m *Module) Close() error {
	m.OnDrain()
	var err error
	if m.holder != nil {
		err = m.holder.Nodes.Listener.Close()
		if errors.Is(err, net.ErrClosed) {
			err = nil
		}
	}
	if m.nodes != nil {
		m.nodes.CloseIdleConnections()
	}
	return err
}

// API opens workspaces for command and file operations.
func (m *Module) API() public.API { return m.execution }

// CheckWorkspaceBinding validates the caller's selection without opening a workspace.
func (m *Module) CheckWorkspaceBinding(ctx context.Context, id public.WorkspaceID) error {
	return m.registry.CheckWorkspaceBinding(ctx, id)
}

// CheckMemberWorkspaceBinding validates an active workspace selection for an explicit tenant member.
func (m *Module) CheckMemberWorkspaceBinding(ctx context.Context, tenantID, memberID uuid.UUID, id public.WorkspaceID) error {
	return m.registry.CheckMemberWorkspaceBinding(ctx, tenantID, memberID, id)
}

// CanIssueConnect reports whether this host can build secret-free device connect guidance.
func (m *Module) CanIssueConnect() bool {
	return m != nil && m.pairingSvc != nil
}

// IssueAgentConnectCommand verifies tenant membership and workspace:use permission and
// returns secret-free native installer and setup guidance without creating an enrollment token.
func (m *Module) IssueAgentConnectCommand(ctx context.Context, req sessionpub.WorkspaceConnectRequest) (sessionpub.WorkspaceConnectCommand, error) {
	if m == nil || m.pairingSvc == nil {
		return sessionpub.WorkspaceConnectCommand{}, errors.New("workspace connect issuer is not configured")
	}
	guide, err := m.pairingSvc.BuildAgentConnectGuide(ctx, req.TenantID, req.ActorID, req.Name, req.Workdir)
	if err != nil {
		return sessionpub.WorkspaceConnectCommand{}, err
	}
	command := guide.Command
	if req.PowerShell {
		command = guide.PowerShellCommand
	}
	return sessionpub.WorkspaceConnectCommand{
		Command:      command,
		ServerOrigin: guide.ServerOrigin,
		Name:         guide.Name,
	}, nil
}

// CredentialAuthenticator resolves daemon tokens on connection hosts only.
func (m *Module) CredentialAuthenticator() CredentialAuthenticator { return m.credentials }

// ToolCredentialAuthenticator resolves restricted terminal tool tokens only on
// connector and combined hosts when Redis terminal storage is enabled.
func (m *Module) ToolCredentialAuthenticator() ScopedCredentialAuthenticator {
	if m == nil || m.link == nil || !m.terminalsEnabled {
		return nil
	}
	return m.toolAuth
}

// RegisterPublic mounts only the endpoints owned by this host.
func (m *Module) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	m.RegisterBusiness(reg, router)
	m.RegisterStreams(reg, router)
}

// RegisterBusiness mounts registrations, credentials, pairing, and execution summaries.
func (m *Module) RegisterBusiness(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if m.business {
		m.handler.RegisterBusiness(reg, router)
		m.pairing.RegisterBusiness(reg, router)
		if m.nativeBinding != nil {
			m.nativeBinding.RegisterBusiness(reg, router)
		}
	}
}

// RegisterStreams mounts process control, ToolService, and daemon endpoints.
func (m *Module) RegisterStreams(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if m.link == nil {
		return
	}
	m.handler.RegisterStreams(reg, router)
	m.link.RegisterPublic(reg, router)
}

// InternalListener returns the host's mutually authenticated internal listener.
func (m *Module) InternalListener() net.Listener {
	if m == nil || m.holder == nil {
		return nil
	}
	return m.holder.Nodes.Listener
}

// ForwardingHandler mounts only the authenticated holder service. The shared
// application container must not expose this router on any other plane.
func (m *Module) ForwardingHandler(reg *rpckit.ServiceRegistrar) http.Handler {
	if m.holder == nil {
		return http.NotFoundHandler()
	}
	router := httpkit.NewRouter()
	m.holder.RegisterInternal(reg, router)
	return m.holder.Nodes.Authenticated(router)
}

// RunBackground runs the Redis terminal watchdog on connector and combined hosts.
func (m *Module) RunBackground(ctx context.Context) error {
	if m == nil || m.link == nil || !m.terminalsEnabled || !m.hasEvents || m.watchdogStore == nil || m.processes == nil {
		return nil
	}
	return wsjobs.RunWatchdog(ctx, m.watchdogStore, m.processes, m.logger, wsjobs.DefaultWatchdogInterval)
}

// SiteFeatures reports the available workspace feature.
func (m *Module) SiteFeatures() []string { return []string{"workspace"} }

// RolePermissions reserves shared workspace management for administrators. Daemons and tools authenticate separately.
func (m *Module) RolePermissions() app.RolePermissionSet {
	return app.RolePermissionSet{
		TenantRoles: map[string][]authctx.Permission{
			"OWNER":  {public.PermUse, public.PermManage},
			"ADMIN":  {public.PermUse, public.PermManage},
			"MEMBER": {public.PermUse},
		},
	}
}

func (m *Module) assemble(cfg Config, deps Dependencies, base *shared.Base, globalTx db.GlobalTransactor, globalRead db.GlobalReadRunner) {
	var sockets *connections.Registry
	var credentialConnections credential.Connections
	if deps.Role != app.RoleBusinessAPI {
		sockets = connections.NewRegistry()
		credentialConnections = sockets
	}
	local := daemon.NewClient(sockets)
	client := local
	var notifications credential.RevocationPublisher
	if m.nodes != nil {
		table := routing.Table{Client: deps.Redis}
		client = local.WithForwarder(table, &linktransport.Forwarder{
			Base: base, Keyring: deps.Keyring, RouteCurrent: table.Current, Peers: m.nodes.Clients,
		})
		notifications = revocation.Notifier{Routes: table}
	}
	termAdapter := wiring.NewTerminalStoreAdapter(terminals.New(deps.Redis), m.terminalsEnabled)
	m.watchdogStore = termAdapter
	m.processes = m.newProcessService(deps, base, client, termAdapter)
	env := cmp.Or(deps.CredentialEnvironment, iampub.EnvLive)
	credentials := credential.New(credential.Dependencies{
		Base:        base,
		GlobalTx:    globalTx,
		Revocations: notifications,
		GlobalRead:  globalRead,
		Tenants:     deps.Tenants,
		Connections: credentialConnections,
		Events:      deps.Events,
		Environment: env,
	})
	m.credentialSvc = credentials
	m.nativeLinkEnv = env
	if m.business {
		m.nativeBinding = transport.NewNativeBindingHandler(credentials)
	}
	m.registry = registry.New(registry.Dependencies{
		Base:         base,
		Credentials:  credentials,
		Machines:     client,
		CursorSealer: deps.CursorSealer,
		Executions:   termAdapter,
	})
	m.execution = executionAPI{open: m.processes.Open}
	m.handler = transport.NewHandler(api{registryService: m.registry, credentialService: credentials}, m.processes)
	m.handler.SetToolAuthorizer(m.processes)
	m.assemblePairing(cfg, deps, base, globalRead, env)
	m.assembleSockets(deps, base, sockets, local, client, credentials, env)
}

func (m *Module) assembleSockets(
	deps Dependencies,
	base *shared.Base,
	sockets *connections.Registry,
	local *daemon.Client,
	client *daemon.Client,
	credentials *credential.Service,
	env string,
) {
	if sockets == nil {
		return
	}
	m.files = client
	m.credentials = machineAuthenticator{svc: credentials}
	m.nativeLinkAuth = nativeLinkAuthenticator{base: base, tenants: deps.Tenants, resolver: &m.nativeLinkRes, env: env}
	m.assembleConnector(deps, base, sockets, local)
	if m.terminalsEnabled {
		m.toolAuth = toolAuthenticator{processes: m.processes, tenants: deps.Tenants}
		m.handler.SetToolFileReader(toolFileReader{base: base, link: client, processes: m.processes})
	}
}

func (r toolFileReader) ReadToolFile(ctx context.Context, tenant uuid.UUID, ws public.WorkspaceID, id domain.ExecutionID, filePath string) ([]byte, error) {
	access, dir, err := r.processes.ToolFileScope(ctx, tenant, ws, id)
	if err != nil {
		return nil, err
	}
	return filesystem.ReadToolFile(ctx, r.base, r.link, ws, access, dir, filePath)
}

func (m *Module) assemblePairing(cfg Config, deps Dependencies, base *shared.Base, globalRead db.GlobalReadRunner, env string) {
	m.pairingSvc = pairing.New(pairing.Dependencies{
		Base: base, Tenants: deps.Tenants, Environment: env, Limiter: redis.NewRateLimiter(deps.Redis),
		GlobalRead: globalRead, PublicBaseURL: deps.PublicBaseURL,
		ClientDownloadBaseURL: cfg.ClientDownloadBaseURL,
	})
	// Connection hosts return secret-free agent connect guidance but never serve the public pairing API.
	if m.business {
		m.pairing = transport.NewPairingHandler(m.pairingSvc)
	}
}

func (m *Module) newProcessService(
	deps Dependencies, base *shared.Base,
	client *daemon.Client, termAdapter *wiring.TerminalStoreAdapter,
) *process.Service {
	var toolIndex process.ToolIndex
	if m.terminalsEnabled {
		toolIndex = wiring.NewRedisToolIndex(deps.Redis)
	}
	return process.New(process.Dependencies{
		Base:        base,
		Credentials: deps.Credentials,
		Daemon:      client,
		Events:      deps.Events,
		Terminals:   termAdapter,
		ToolIndex:   toolIndex,
		Routes:      client.LookupRoute,
	})
}

func (m *Module) assembleConnector(
	deps Dependencies, base *shared.Base,
	sockets *connections.Registry, local *daemon.Client,
) {
	connService := connection.New(base, deps.Events)
	m.link = linktransport.NewService(connService, m.processes, sockets, linktransport.Timing{})
	m.link.TerminalsEnabled = m.terminalsEnabled
	if m.nodes == nil {
		return
	}
	table := routing.Table{Client: deps.Redis, MachineCurrent: connService.MachineRouteCurrent}
	m.holder = &linktransport.HolderRPC{
		Nodes:  m.nodes,
		Routes: table,
		Receiver: linktransport.HolderReceiver{
			Keyring:    deps.Keyring,
			Holder:     deps.Forwarding.Node,
			Daemon:     local,
			Executions: m.processes,
		},
	}
	m.link.Holder, m.link.Routes = deps.Forwarding.Node, table
	m.link.Revocations = revocation.Notifier{Routes: table}
	m.link.RevokeRoute = table.Revoke
}
