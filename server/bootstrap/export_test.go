package bootstrap

import (
	"context"
	"log/slog"

	mcppub "github.com/felinics/memoh/v2/server/domains/agentsession/public/mcp"
	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
	sitepub "github.com/felinics/memoh/v2/server/domains/site/public"
	"github.com/felinics/memoh/v2/server/kernel/rpckit"
)

// BuildOfflineRoutersAndWorkers constructs routers, ConnectRPC registrars, and worker registry with zero database or network I/O.
func BuildOfflineRoutersAndWorkers(cfg APIConfig) (*Assembly, error) {
	return Assemble(cfg, InfraDeps{})
}

// NewHTTPServersWithCredentialResolver builds the same listeners as NewHTTPServers, except that the public
// authenticator resolves well-formed credentials through resolver instead of the database-backed IAM module.
func NewHTTPServersWithCredentialResolver(
	cfg APIConfig,
	asm *Assembly,
	logger *slog.Logger,
	resolver iampub.CredentialResolver,
) HTTPServers {
	auth := iam.NewPublicAuthenticator(iam.PublicAuthConfig{
		SessionCookieName: cfg.IAM.SessionCookieName,
		TenantHeader:      cfg.Edge.TenantHeader,
		SingleTenant:      cfg.IAM.Tenancy.Mode == iampub.TenancyModeSingle,
	}, resolver)
	return newHTTPServers(cfg, asm, logger, auth)
}

// NewCliCatalogResolverForTest builds the production CLI catalog resolver with explicit registrar,
// site feature flags, and optional read-only MCP service for unit testing without PostgreSQL.
func NewCliCatalogResolverForTest(
	publicReg *rpckit.ServiceRegistrar,
	features []string,
	mcpSvc mcppub.Service,
) func(context.Context, sitepub.CliCatalogRequest) (sitepub.CliCatalogResponse, error) {
	return buildSiteCliCatalogResolver(publicReg, features, mcpSvc)
}
