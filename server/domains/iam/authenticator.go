package iam

import (
	"context"
	"net/http"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/iam/internal/transport"
	"github.com/felinics/memoh/v2/server/domains/iam/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

// MachineAuthenticator matches and resolves a domain-owned structured machine bearer token
// on the public plane before falling back to IAM credential resolution.
type MachineAuthenticator interface {
	// Matches reports whether token has the structured format owned by this authenticator.
	Matches(token string) bool
	// Authenticate validates token and returns a PlaneMachine AuthContext with CredentialMachine.
	Authenticate(ctx context.Context, token string) (authctx.AuthContext, error)
}

// RouteScopedMachineAuthenticator restricts a MachineAuthenticator to a single HTTP method and exact path.
type RouteScopedMachineAuthenticator interface {
	MachineAuthenticator
	// AllowedRoute returns the sole HTTP method and canonical URL path permitted for this credential.
	AllowedRoute() (method, path string)
}

// PublicAuthConfig configures the customer and machine public-plane HTTP authenticator.
type PublicAuthConfig struct {
	SessionCookieName            string
	TenantHeader                 string
	SingleTenant                 bool
	DefaultTenantID              func(context.Context) (uuid.UUID, bool, error)
	MachineAuths                 []MachineAuthenticator
	ScopedAuths                  []RouteScopedMachineAuthenticator
	NativeTicketAudiences        []public.NativeTicketAudience
	NativeTicketAudienceResolver func(*http.Request) public.NativeTicketAudience
}

// NewPublicAuthenticator constructs an httpkit.Authenticator restricted to Customer and Machine principals.
func NewPublicAuthenticator(cfg PublicAuthConfig, resolver public.CredentialResolver) httpkit.Authenticator {
	machineAuths := make([]transport.MachineAuthenticator, 0, len(cfg.MachineAuths))
	for _, ma := range cfg.MachineAuths {
		if ma != nil {
			machineAuths = append(machineAuths, ma)
		}
	}
	scopedAuths := make([]transport.RouteScopedMachineAuthenticator, 0, len(cfg.ScopedAuths))
	for _, sa := range cfg.ScopedAuths {
		if sa != nil {
			scopedAuths = append(scopedAuths, sa)
		}
	}
	return transport.NewPublicAuthenticator(transport.PublicAuthenticatorConfig{
		SessionCookieName:            cfg.SessionCookieName,
		TenantHeader:                 cfg.TenantHeader,
		SingleTenant:                 cfg.SingleTenant,
		DefaultTenantID:              cfg.DefaultTenantID,
		MachineAuths:                 machineAuths,
		ScopedAuths:                  scopedAuths,
		NativeTicketAudiences:        cfg.NativeTicketAudiences,
		NativeTicketAudienceResolver: cfg.NativeTicketAudienceResolver,
	}, resolver)
}
