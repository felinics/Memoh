// Package workspace provides the Workspace domain: tenant-owned execution
// environments that offer processes and files.
package workspace

import (
	"cmp"
	"context"
	"log/slog"
	"time"

	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	wsjobs "github.com/felinics/memoh/v2/server/domains/workspace/internal/jobs"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/linkhub"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	linktransport "github.com/felinics/memoh/v2/server/domains/workspace/internal/transport/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	wsspi "github.com/felinics/memoh/v2/server/domains/workspace/spi"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/crypto"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/events"
	"github.com/felinics/memoh/v2/server/kernel/flags"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/pagination"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

var (
	_ app.PublicMounter             = (*Module)(nil)
	_ app.FeatureProvider           = (*Module)(nil)
	_ app.RolePermissionContributor = (*Module)(nil)
	_ app.FlagRegistrar             = (*Module)(nil)
	_ app.WorkerRegistrar           = (*Module)(nil)
	_ transport.Service             = api{}
)

// CredentialAuthenticator matches and authenticates daemon bearer credentials.
type CredentialAuthenticator interface {
	// Matches reports whether token has the structured workspace daemon credential shape.
	Matches(token string) bool
	// Authenticate resolves a daemon credential token into a PlaneMachine AuthContext.
	Authenticate(ctx context.Context, token string) (authctx.AuthContext, error)
}

// Dependencies contains the shared infrastructure required by user machines.
type Dependencies struct {
	Pool     *db.Pool
	TenantTx db.TenantTransactor
	// SystemReader finds old process results for bounded retention cleanup.
	SystemReader db.SystemReadRunner
	// Tenants reports membership guards and authoritative tenant lifecycle state.
	Tenants wsspi.TenantReader
	// CredentialEnvironment is stamped into issued Workspace credentials; credentials of other environments are rejected.
	CredentialEnvironment string
	Events                events.Publisher
	// Keyring protects opaque process references.
	Keyring *crypto.Keyring
	// CursorSealer scopes registration list cursors to the requesting tenant.
	CursorSealer *pagination.Sealer
	Flags        flags.Evaluator
	Logger       *slog.Logger
	Now          func() time.Time
}

// Module wires workspace registration, process access, and daemon connections.
type Module struct {
	memberRemoval wsspi.MemberRemovalHook
	execution     public.API
	credentials   CredentialAuthenticator
	handler       *transport.Handler
	link          *linktransport.Service
	processes     *process.Service
	retention     bool
}

type (
	registryService   = registry.Service
	processService    = process.Service
	credentialService = credential.Service
)

type machineAuthenticator struct {
	svc *credential.Service
}

// Limit the execution entry point to opening a workspace. No concrete
// service or resource management methods escape through a type assertion.
type executionAPI struct {
	open func(context.Context, public.WorkspaceID) (public.Workspace, error)
}

// api serves the resource protocol of user-owned machines.
type api struct {
	*registryService
	*processService
	*credentialService
}

func (a machineAuthenticator) Matches(token string) bool {
	return IsCredentialToken(token)
}

func (a machineAuthenticator) Authenticate(ctx context.Context, token string) (authctx.AuthContext, error) {
	return a.svc.AuthenticateCredential(ctx, token)
}

func (a executionAPI) Open(ctx context.Context, id public.WorkspaceID) (public.Workspace, error) {
	return a.open(ctx, id)
}

// IsCredentialToken selects the daemon authentication path before verification.
func IsCredentialToken(token string) bool { _, ok := credential.TokenEnvironment(token); return ok }

// New constructs a module with one shared in-memory connection registry.
func New(cfg Config, deps Dependencies) *Module {
	tenantTx, globalRead := resolveDatabasePorts(deps)
	base := shared.New(shared.Deps{
		Members:  deps.Tenants,
		TenantTx: tenantTx,
		Store:    store.New(),
		Flags:    resolveFlagEvaluator(cfg, deps.Flags),
		Logger:   deps.Logger,
		Now:      deps.Now,
	})
	routes := linkhub.NewRegistry()
	output := linkhub.NewMemoryOutput()
	daemon := linkhub.NewDaemon(routes, output)
	processes := process.New(process.Dependencies{
		Base:    base,
		Daemon:  daemon,
		Viewers: daemon,
		Events:  deps.Events,
		System:  deps.SystemReader,
		Keyring: deps.Keyring,
	})
	credentials := credential.New(credential.Dependencies{
		Base:        base,
		GlobalRead:  globalRead,
		Tenants:     deps.Tenants,
		Connections: routes,
		Events:      deps.Events,
		Environment: cmp.Or(deps.CredentialEnvironment, iampub.EnvLive),
	})
	resources := registry.New(registry.Dependencies{
		Base:         base,
		Credentials:  credentials,
		Machines:     daemon,
		CursorSealer: deps.CursorSealer,
	})
	composed := api{registryService: resources, processService: processes, credentialService: credentials}
	connections := connection.New(base, deps.Events)

	var memberRemoval wsspi.MemberRemovalHook
	if deps.Tenants != nil && deps.Events != nil {
		memberRemoval = credentials.RemoveMemberTx
	}

	return &Module{
		memberRemoval: memberRemoval,
		execution:     executionAPI{open: processes.Open},
		credentials:   machineAuthenticator{svc: credentials},
		handler:       transport.NewHandler(composed),
		link:          linktransport.NewService(connections, composed, routes, output, linktransport.Timing{}),
		processes:     processes,
		retention:     deps.SystemReader != nil,
	}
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

func resolveFlagEvaluator(cfg Config, eval flags.Evaluator) flags.Evaluator {
	if eval != nil {
		return eval
	}
	if releases, err := cfg.StandaloneReleases(); err == nil && len(releases) > 0 {
		return flags.NewStore(nil, releases)
	}
	return nil
}

// API returns the provider-neutral execution interface.
func (m *Module) API() public.API { return m.execution }

// MemberRemovalHook returns the same-transaction cleanup hook for IAM member removal,
// or nil when the module lacks the collaborators needed to revoke access and publish events.
func (m *Module) MemberRemovalHook() wsspi.MemberRemovalHook { return m.memberRemoval }

// CredentialAuthenticator matches and resolves the bearer tokens daemons connect with.
func (m *Module) CredentialAuthenticator() CredentialAuthenticator { return m.credentials }

// RegisterPublic mounts the management, process, and daemon endpoints.
func (m *Module) RegisterPublic(reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	m.handler.RegisterPublic(reg, router)
	m.link.RegisterPublic(reg, router)
}

// RegisterWorkers registers only result retention.
func (m *Module) RegisterWorkers(reg *jobs.Registry) {
	if m.retention {
		wsjobs.RegisterRetention(reg, m.processes)
	}
}

// SiteFeatures reports the available workspace feature.
func (m *Module) SiteFeatures() []string { return []string{"workspace"} }

// RegisterFlags declares the tenant rollout flag with a disabled fallback.
func (m *Module) RegisterFlags(reg *flags.Registry) error {
	return reg.RegisterReleases(flags.ReleaseDefinition{
		Key: shared.FlagEnabled, Scope: flags.ScopeTenant, DefaultEnabled: false,
		DefaultRolloutPt: flags.MaxRolloutBasisPoints, ClientVisible: true,
		Description:         "Enables workspace access for a tenant.",
		DefaultExpiresAfter: 24 * time.Hour,
	})
}

// RolePermissions grants action scopes to members, never team access by membership alone.
func (m *Module) RolePermissions() app.RolePermissionSet {
	return app.RolePermissionSet{
		TenantRoles: map[string][]authctx.Permission{
			"OWNER":  public.DefaultOwnerPermissions(),
			"ADMIN":  public.DefaultOwnerPermissions(),
			"MEMBER": {public.PermRead, public.PermWrite, public.PermExecute, public.PermManage},
		},
	}
}
