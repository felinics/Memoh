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
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/link"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/connection"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/credential"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/process"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/registry"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/store"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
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

// CredentialAuthenticator is the bootstrap-only daemon authentication port.
type CredentialAuthenticator interface {
	AuthenticateCredential(context.Context, string) (authctx.AuthContext, error)
}

// TenantReader provides tenant and membership checks for workspace access.
type TenantReader interface {
	LockMembersTx(context.Context, db.Tx, iampub.TenantID, ...iampub.UserID) (bool, error)
	MemberAccessTx(context.Context, db.Reader, iampub.TenantActor) (iampub.MemberAccess, error)
	GetTenantByIDGlobal(context.Context, iampub.TenantID) (iampub.Tenant, error)
}

// Dependencies contains the shared infrastructure required by user machines.
type Dependencies struct {
	Pool     *db.Pool
	TenantTx db.TenantTransactor
	// SystemReader finds old process results for bounded retention cleanup.
	SystemReader db.SystemReadRunner
	// Tenants reports whether the tenant of a credential is active.
	Tenants TenantReader
	// CredentialEnvironment is stamped into issued Workspace credentials; credentials of other environments are rejected.
	CredentialEnvironment string
	Events                events.Publisher
	// Keyring protects process references and transient forwarded commands.
	Keyring *crypto.Keyring
	// CursorSealer scopes registration list cursors to the requesting tenant.
	CursorSealer *pagination.Sealer
	Flags        flags.Evaluator
	Logger       *slog.Logger
	Now          func() time.Time
}

// MemberRemoval revokes personal access inside the membership transaction.
type MemberRemoval func(context.Context, db.Tx, iampub.TenantID, iampub.UserID) error

// Module wires workspace registration, process access and daemon connections.
type Module struct {
	memberRemoval MemberRemoval
	execution     public.API
	credentials   CredentialAuthenticator
	handler       *transport.Handler
	link          *link.Service
	processes     *process.Service
	retention     bool
}

type (
	registryService   = registry.Service
	processService    = process.Service
	credentialService = credential.Service
)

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

func (a executionAPI) Open(ctx context.Context, id public.WorkspaceID) (public.Workspace, error) {
	return a.open(ctx, id)
}

// IsCredentialToken selects the daemon authentication path before verification.
func IsCredentialToken(token string) bool { _, ok := credential.TokenEnvironment(token); return ok }

// New constructs a module with one shared connection registry.
func New(_ Config, deps Dependencies) *Module {
	tenantTx := deps.TenantTx
	if tenantTx == nil && deps.Pool != nil {
		tenantTx = deps.Pool
	}
	var globalRead db.GlobalReadRunner
	if deps.Pool != nil {
		globalRead = deps.Pool
	}
	base := shared.New(shared.Deps{Members: deps.Tenants, TenantTx: tenantTx, Store: store.New(), Flags: deps.Flags, Logger: deps.Logger, Now: deps.Now})
	routes := link.NewRegistry()
	output := link.NewMemoryOutput()
	daemon := link.NewDaemon(routes, output)
	processes := process.New(process.Dependencies{Base: base, Daemon: daemon, Viewers: daemon, Events: deps.Events, System: deps.SystemReader, Keyring: deps.Keyring})
	credentials := credential.New(credential.Dependencies{
		Base: base, GlobalRead: globalRead, Tenants: deps.Tenants, Connections: routes, Events: deps.Events,
		Environment: cmp.Or(deps.CredentialEnvironment, iampub.EnvLive),
	})
	resources := registry.New(base)
	resources.Credentials = credentials
	resources.Machines = daemon
	resources.CursorSealer = deps.CursorSealer
	composed := api{registryService: resources, processService: processes, credentialService: credentials}
	connections := connection.New(base, deps.Events)
	return &Module{
		memberRemoval: credentials.RemoveMemberTx,
		execution:     executionAPI{open: processes.Open},
		credentials:   credentials,
		handler:       transport.NewHandler(composed),
		link:          link.NewService(connections, composed, routes, output, link.Timing{}),
		processes:     processes,
		retention:     deps.SystemReader != nil,
	}
}

// API returns the provider-neutral execution interface.
func (m *Module) API() public.API { return m.execution }

// MemberRemoval returns the cleanup hook for the identity module.
func (m *Module) MemberRemoval() MemberRemoval { return m.memberRemoval }

// CredentialAuthenticator resolves the bearer tokens daemons connect with.
func (m *Module) CredentialAuthenticator() CredentialAuthenticator { return m.credentials }

// RegisterPublic mounts the management, process and daemon endpoints.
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
	return app.RolePermissionSet{TenantRoles: map[string][]authctx.Permission{"OWNER": public.DefaultOwnerPermissions(), "ADMIN": public.DefaultOwnerPermissions(), "MEMBER": {public.PermRead, public.PermWrite, public.PermExecute, public.PermManage}}}
}
