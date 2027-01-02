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

type ruleOverrideLookup struct {
	base      *rpckit.ServiceRegistrar
	overrides map[string]*rpckit.MethodRule
}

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

func (l ruleOverrideLookup) RuleForProcedure(procedure string) (rpckit.MethodRule, bool) {
	if override, ok := l.overrides[procedure]; ok {
		if override == nil {
			return rpckit.MethodRule{}, false
		}
		return *override, true
	}
	if l.base == nil {
		return rpckit.MethodRule{}, false
	}
	return l.base.RuleForProcedure(procedure)
}

// NewCliCatalogResolverWithRuleOverridesForTest builds the production CLI catalog resolver while
// overriding selected procedure rules (nil removes a procedure) to verify per-procedure gating.
func NewCliCatalogResolverWithRuleOverridesForTest(
	publicReg *rpckit.ServiceRegistrar,
	overrides map[string]*rpckit.MethodRule,
	features []string,
	mcpSvc mcppub.Service,
) func(context.Context, sitepub.CliCatalogRequest) (sitepub.CliCatalogResponse, error) {
	return buildSiteCliCatalogResolver(ruleOverrideLookup{base: publicReg, overrides: overrides}, features, mcpSvc)
}

// NewSplitCliCatalogResolverForTest builds the production CLI catalog resolver using the exact
// split RoleBusinessAPI connector rule lookup logic for offline unit testing without PostgreSQL/Redis.
func NewSplitCliCatalogResolverForTest(
	publicReg *rpckit.ServiceRegistrar,
	ext Extension,
	hasWorkspace bool,
	hasAgentSession bool,
	features []string,
	mcpSvc mcppub.Service,
) (func(context.Context, sitepub.CliCatalogRequest) (sitepub.CliCatalogResponse, error), error) {
	rules, err := buildConnectorCatalogRuleLookup(publicReg, ext, hasWorkspace, hasAgentSession)
	if err != nil {
		return nil, err
	}
	return buildSiteCliCatalogResolver(rules, features, mcpSvc), nil
}
