package bootstrap

import (
	"log/slog"

	"github.com/felinics/memoh/v2/server/domains/iam"
	iampub "github.com/felinics/memoh/v2/server/domains/iam/public"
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
