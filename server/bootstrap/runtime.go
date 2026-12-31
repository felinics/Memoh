package bootstrap

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"

	"connectrpc.com/grpcreflect/v2"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/felinics/memoh/v2/server/db/migrations"
	"github.com/felinics/memoh/v2/server/domains/agentsession"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/app"
	"github.com/felinics/memoh/v2/server/kernel/db"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
	"github.com/felinics/memoh/v2/server/kernel/i18n"
	"github.com/felinics/memoh/v2/server/kernel/jobs"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// HTTPServers bundles the public HTTP listener, optional internal ConnectRPC H2C listener, and optional diagnostics listener.
type HTTPServers struct {
	Public      *http.Server
	InternalRPC *http.Server
	Pprof       *http.Server
	asm         *Assembly
	publicCfg   httpkit.ServerConfig
	rpcCfg      httpkit.ServerConfig
	pprofSrv    *httpkit.ManagedServer
}

// NewHTTPServers constructs the public (:18080) listener, optional internal ConnectRPC H2C (:19090) listener
// (only when enabled in cfg), and optional fail-closed diagnostics pprof server with all ServerConfig, EdgeConfig,
// reflection, trusted proxy CIDRs, OTel, and SharedSecret fields wired strictly from explicit configuration.
func NewHTTPServers(cfg APIConfig, asm *Assembly, logger *slog.Logger) HTTPServers {
	return newHTTPServers(cfg, asm, logger, buildPublicAuthenticator(cfg, asm))
}

func newHTTPServers(cfg APIConfig, asm *Assembly, logger *slog.Logger, pubAuth httpkit.Authenticator) HTTPServers {
	if asm == nil {
		asm = &Assembly{}
	}
	if asm.connectorServer == nil {
		mountEnabledReflections(cfg, asm)
	}

	localeMatcher := resolveServerLocaleMatcher(cfg, asm)
	otelOpts := edgeOTelOptions(asm)
	allowPrivatePlain := cfg.Security.IsPrivateNetwork()

	pubEdge := cfg.Edge
	pubEdge.LocaleMatcher = localeMatcher
	pubEdge.AllowPrivateNetworkPlainHTTP = allowPrivatePlain
	publicHandler := httpkit.EdgeMiddleware(routerOrProbes(asm.PublicRouter), pubEdge, pubAuth, logger, otelOpts...)

	var internalSrv *http.Server
	if asm.connectorServer != nil {
		internalSrv = asm.connectorServer.Server
	} else if cfg.InternalRPC.Enabled {
		internalSrv = httpkit.NewHTTPServer(cfg.InternalRPC.HTTP, httpkit.InternalEdgeMiddleware(routerOrProbes(asm.InternalRouter), logger), true)
	}

	var pprofManaged *httpkit.ManagedServer
	var pprofHTTP *http.Server
	if asm.connectorServer == nil {
		pprofManaged, pprofHTTP = optionalPprofServer(cfg.Diagnostics)
	}
	return HTTPServers{
		Public:      httpkit.NewHTTPServer(cfg.PublicHTTP, httpkit.WithExplicitBearer(publicHandler), false),
		InternalRPC: internalSrv,
		Pprof:       pprofHTTP,
		asm:         asm,
		publicCfg:   cfg.PublicHTTP,
		rpcCfg:      cfg.InternalRPC.HTTP,
		pprofSrv:    pprofManaged,
	}
}

// RunMigrations executes Goose SQL migrations (unified primary OLTP schema)
// and River queue schema migrations using default OSS role grants and isolated MigrateConfig credentials.
func RunMigrations(ctx context.Context, mainMig db.MigrateConfig) error {
	return RunMigrationsWithRiverOptions(ctx, mainMig, app.RiverMigrateOptions())
}

// RunMigrationsWithRiverOptions executes Goose SQL migrations (unified primary OLTP schema)
// and River queue schema migrations with explicit River migration options (e.g. isolated worker-only grants).
func RunMigrationsWithRiverOptions(ctx context.Context, mainMig db.MigrateConfig, riverOpts jobs.MigrateOptions) error {
	if err := db.MigrateUp(ctx, mainMig, migrations.FS); err != nil {
		return fmt.Errorf("migrate primary sql: %w", err)
	}
	return RunRiverMigrations(ctx, mainMig, riverOpts)
}

// RiverSchemaTargets returns the canonical OSS River migration targets (shared platform schema and isolated AgentCore wakeup schema).
func RiverSchemaTargets(base jobs.MigrateOptions) []app.RiverSchemaTarget {
	return []app.RiverSchemaTarget{
		{Name: "platform", Options: base},
		{Name: "agentcore_wakeups", Options: agentsession.DefaultWakeupConfig().RiverMigrateOptions(base)},
	}
}

// RiverMigrationFingerprint computes a deterministic fingerprint across all OSS River schema migration targets.
func RiverMigrationFingerprint(base jobs.MigrateOptions) string {
	targets := RiverSchemaTargets(base)
	opts := make([]jobs.MigrateOptions, len(targets))
	for i, target := range targets {
		opts[i] = target.Options
	}
	return app.RiverMigrationFingerprint(opts...)
}

// RunRiverMigrations applies the deployment's role grants across all OSS River schemas
// after the host has migrated its application tables.
func RunRiverMigrations(ctx context.Context, mainMig db.MigrateConfig, riverOpts jobs.MigrateOptions) error {
	return app.MigrateRiverSchemas(ctx, mainMig, RiverSchemaTargets(riverOpts)...)
}

// ManagedServers returns the ManagedServer descriptors for all enabled OSS listeners.
func (s HTTPServers) ManagedServers() []httpkit.ManagedServer {
	managed := []httpkit.ManagedServer{
		{Name: "public_http", Config: s.publicCfg, Server: s.Public},
	}
	if s.asm != nil && s.asm.connectorServer != nil {
		managed = append(managed, *s.asm.connectorServer)
	} else if s.InternalRPC != nil {
		managed = append(managed, httpkit.ManagedServer{Name: "internal_rpc", Config: s.rpcCfg, Server: s.InternalRPC})
	}
	if s.asm != nil && s.asm.workspaceServer != nil {
		managed = append(managed, *s.asm.workspaceServer)
	}
	if s.pprofSrv != nil {
		managed = append(managed, *s.pprofSrv)
	}
	return managed
}

// MarkDraining fails readiness probes and broadcasts graceful drain notifications to registered container modules.
func (s HTTPServers) MarkDraining() {
	if s.asm == nil {
		return
	}
	if s.asm.PublicRouter != nil {
		s.asm.PublicRouter.SetDraining(true)
	}
	if s.asm.InternalRouter != nil {
		s.asm.InternalRouter.SetDraining(true)
	}
	if s.asm.Container != nil {
		s.asm.Container.NotifyDrain()
	}
}

// StartAndServe starts all enabled HTTP servers (including optional pprof diagnostics)
// and drains/shuts them down gracefully via httpkit.RunServers.
func (s HTTPServers) StartAndServe(ctx context.Context, logger *slog.Logger, onDrain func()) error {
	return httpkit.RunServers(
		ctx,
		logger,
		func() {
			s.MarkDraining()
			if onDrain != nil {
				onDrain()
			}
		},
		s.ManagedServers()...,
	)
}

func mountEnabledReflections(cfg APIConfig, asm *Assembly) {
	MountReflectionIfEnabled(cfg.PublicHTTP.GRPCReflectionEnabled, asm.PublicRegistrar, asm.PublicRouter)
	if cfg.InternalRPC.Enabled {
		MountReflectionIfEnabled(cfg.InternalRPC.HTTP.GRPCReflectionEnabled, asm.InternalRegistrar, asm.InternalRouter)
	}
}

func buildPublicAuthenticator(cfg APIConfig, asm *Assembly) httpkit.Authenticator {
	authCfg := iam.PublicAuthConfig{
		SessionCookieName: cfg.IAM.SessionCookieName,
		TenantHeader:      cfg.Edge.TenantHeader,
		SingleTenant:      cfg.IAM.Tenancy.Mode == iampub.TenancyModeSingle,
	}
	var role app.Role
	if asm != nil {
		role = asm.role
	}
	applyNativeTicketAudiences(role, &authCfg)
	if asm == nil || asm.IAM == nil {
		return iam.NewPublicAuthenticator(authCfg, nil)
	}
	authCfg.DefaultTenantID = asm.IAM.DefaultTenantID
	if asm.Workspace != nil {
		if auth := asm.Workspace.CredentialAuthenticator(); auth != nil {
			authCfg.MachineAuths = append(authCfg.MachineAuths, auth)
		}
		if auth := asm.Workspace.NativeLinkCredentialAuthenticator(); auth != nil {
			authCfg.MachineAuths = append(authCfg.MachineAuths, auth)
		}
		if auth := asm.Workspace.ToolCredentialAuthenticator(); auth != nil {
			authCfg.ScopedAuths = append(authCfg.ScopedAuths, auth)
		}
	}
	return iam.NewPublicAuthenticator(authCfg, asm.IAM.CredentialResolver())
}

func resolveServerLocaleMatcher(cfg APIConfig, asm *Assembly) *i18n.Matcher {
	if asm != nil && asm.LocaleMatcher != nil {
		return asm.LocaleMatcher
	}
	return BuildLocaleMatcher(cfg.I18N)
}

// MountReflectionIfEnabled mounts Connect gRPC reflection v1 onto router once when enabled is true.
func MountReflectionIfEnabled(enabled bool, reg *rpckit.ServiceRegistrar, router *httpkit.Router) {
	if !enabled || reg == nil || router == nil {
		return
	}
	if slices.Contains(router.ConnectPrefixes(), "/"+grpcreflect.ReflectV1ServiceName+"/") {
		return
	}
	reg.MountReflection(router)
}

func optionalPprofServer(cfg httpkit.DiagnosticsConfig) (*httpkit.ManagedServer, *http.Server) {
	srv, ok := httpkit.NewPprofManagedServer(cfg)
	if !ok {
		return nil, nil
	}
	return &srv, srv.Server
}

func routerOrProbes(router *httpkit.Router) *httpkit.Router {
	if router == nil {
		router = httpkit.NewRouter()
		router.RegisterProbes()
	}
	return router
}

func edgeOTelOptions(asm *Assembly) []otelhttp.Option {
	if asm == nil {
		return nil
	}
	var opts []otelhttp.Option
	if asm.meterProvider != nil {
		opts = append(opts, otelhttp.WithMeterProvider(asm.meterProvider))
	}
	if asm.tracerProvider != nil {
		opts = append(opts, otelhttp.WithTracerProvider(asm.tracerProvider))
	}
	return opts
}
