// Package public defines the public contracts and capability metadata types exposed by the site domain.
package public

import "context"

// Supported deployment tenancy topology modes advertised by SiteService.
const (
	// TenancyModeSingle operates the deployment as a single shared default tenant.
	TenancyModeSingle TenancyMode = "single_tenant"
	// TenancyModeMulti allows users to create and belong to multiple isolated tenants.
	TenancyModeMulti TenancyMode = "multi_tenant"

	// CliCommandKindLeaf identifies a standard executable CLI leaf command.
	CliCommandKindLeaf CliCommandKind = "leaf"
	// CliCommandKindMCPServer identifies a dynamically mounted MCP server namespace.
	CliCommandKindMCPServer CliCommandKind = "mcp_server"
	// CliCommandKindMCPTool identifies a dynamically discovered tool on a mounted MCP server.
	CliCommandKindMCPTool CliCommandKind = "mcp_tool"
)

// TenancyMode describes whether the deployment operates as a single shared default tenant or multiple isolated tenants.
type TenancyMode string

// CliCommandKind classifies an entry returned by SiteService.GetCliCatalog.
type CliCommandKind string

// CliCatalogEntry describes one authorized CLI command or dynamic MCP surface entry.
type CliCatalogEntry struct {
	// Path holds the canonical command path tokens relative to the root binary.
	Path []string
	// Group is the display heading used to group commands in root help output.
	Group string
	// Kind classifies the entry as a leaf command, MCP server, or MCP tool.
	Kind CliCommandKind
	// Summary is a concise one-line description of the command or surface.
	Summary string
	// Forms lists complete command invocation synopses for help display.
	Forms []string
	// Detail provides optional extended help text shown for leaf or detailed help.
	Detail string
}

// CliCatalogRequest scopes a CLI catalog query by optional command path prefix and client surfaces.
type CliCatalogRequest struct {
	// Path optionally filters returned entries to a command group or exact leaf path.
	Path []string
	// ClientSurfaces optionally advertises client-side command surfaces supported by the calling binary.
	ClientSurfaces []string
}

// CliCatalogResponse returns authorized CLI catalog entries matching a CliCatalogRequest.
type CliCatalogResponse struct {
	// Entries lists the authorized CLI command catalog entries in deterministic display order.
	Entries []CliCatalogEntry
}

// CliCatalogProvider resolves the caller's authorized CLI command catalog for the active tenant.
type CliCatalogProvider interface {
	// GetCliCatalog returns the authorized CLI command catalog entries matching req.
	GetCliCatalog(ctx context.Context, req CliCatalogRequest) (CliCatalogResponse, error)
}

// LegalDocument advertises a public legal agreement required during account signup.
type LegalDocument struct {
	// Type is the canonical snake_case legal document identifier (for example terms_of_service).
	Type string
	// Version is the immutable document version string required by the deployment.
	Version string
	// URL is the validated relative or HTTPS URL where the user can inspect the document.
	URL string
}

// Capabilities describes edition-level and runtime capabilities advertised to clients for discovery.
type Capabilities struct {
	// OpenSignup reports whether new customer identities may sign up without an invitation or waitlist approval.
	OpenSignup bool
	// WaitlistEnabled reports whether prospective customers may submit waitlist applications.
	WaitlistEnabled bool
	// AllowTenantInviteSignup reports whether a valid pending tenant invitation permits creating a new customer identity.
	AllowTenantInviteSignup bool
	// AuthMethods lists enabled authentication methods advertised to clients (e.g. password, email_otp, passkey, oauth_google).
	AuthMethods []string
	// Features lists deduplicated, sorted runtime capability feature identifiers contributed by active modules.
	Features []string
	// TenancyMode reports whether the deployment runs in single-tenant or multi-tenant topology.
	TenancyMode TenancyMode
	// NeedsInitialSetup reports whether a single-tenant deployment is awaiting initial owner setup.
	NeedsInitialSetup bool
	// RequireSignupConfirmation reports whether new OAuth and email OTP signups pause for explicit confirmation before account creation.
	RequireSignupConfirmation bool
	// RequiredLegalDocuments lists server-required legal agreements that prospective users must explicitly accept during signup.
	RequiredLegalDocuments []LegalDocument
	// OAuthProviderDisplayNames maps normalized OAuth/OIDC provider names (for example "oidc") to optional custom UI labels.
	OAuthProviderDisplayNames map[string]string
	// PrimaryAuthMethod identifies the configured preferred primary customer authentication method (for example "email_otp", "password", or "passkey"), or empty when unspecified.
	PrimaryAuthMethod string
	// WebAuthnRPID advertises the WebAuthn Relying Party identifier when passkeys are enabled, or empty when passkeys are unavailable.
	WebAuthnRPID string
}

// ErrorTrackingConfig advertises optional public client-side error tracking settings.
type ErrorTrackingConfig struct {
	// DSN is the public client-side error tracking ingestion DSN.
	DSN string `json:"dsn,omitzero"`
	// Environment is the deployment environment label reported by clients.
	Environment string `json:"environment,omitzero"`
	// Release is the optional client release identifier.
	Release string `json:"release,omitzero"`
	// SampleRate is the client error sample rate in [0, 1].
	SampleRate float64 `json:"sample_rate,omitzero"`
	// ReplaySessionSampleRate is the client session replay sample rate in [0, 1] (0 disables session replay).
	ReplaySessionSampleRate float64 `json:"replay_session_sample_rate,omitzero"`
	// ReplayOnErrorSampleRate is the client error-triggered replay sample rate in [0, 1] (0 disables replay on error).
	ReplayOnErrorSampleRate float64 `json:"replay_on_error_sample_rate,omitzero"`
	// Tunnel is the optional same-origin path or HTTPS tunnel URL for browser error-tracking envelopes.
	Tunnel string `json:"tunnel,omitzero"`
}

// CaptchaProvider advertises a public client-side captcha provider entry.
type CaptchaProvider struct {
	// Provider identifies the captcha provider implementation.
	Provider string `json:"provider,omitzero"`
	// SiteKey is the public browser widget site key.
	SiteKey string `json:"site_key,omitzero"`
	// ScriptOrigin is the optional HTTPS script origin override for loading the provider SDK.
	ScriptOrigin string `json:"script_origin,omitzero"`
}

// CaptchaConfig advertises enabled captcha providers in priority order and protected RPC procedures mapped to actions.
type CaptchaConfig struct {
	// Providers lists enabled captcha providers in client failover priority order.
	Providers []CaptchaProvider `json:"providers,omitzero"`
	// ProtectedProcedures maps full ConnectRPC procedure paths (for example "/memoh.iam.v1.AuthService/SendEmailOTP")
	// to their declared logical captcha action names.
	ProtectedProcedures map[string]string `json:"protected_procedures,omitzero"`
}

// Meta holds deployment edition, optional cell identifier, capability flags, locale configuration,
// and optional public client-side error tracking and captcha settings served by SiteService.GetSiteMeta.
type Meta struct {
	// Edition identifies the active distribution edition (e.g. "oss" or "cloud").
	Edition string
	// Version is the build version of the running server: a release tag, a commit SHA, or "dev".
	Version string
	// CellID optionally identifies the regional deployment cell (empty in standalone OSS mode).
	CellID string
	// Capabilities holds registration, authentication, and module feature discovery flags.
	Capabilities Capabilities
	// DefaultLocale is the canonical default BCP-47 locale tag.
	DefaultLocale string
	// SupportedLocales lists all supported BCP-47 locale tags.
	SupportedLocales []string
	// ErrorTracking holds optional public client-side error tracking configuration.
	ErrorTracking *ErrorTrackingConfig
	// Captcha holds optional public client-side captcha provider and protected action configuration.
	Captcha *CaptchaConfig
}

// MetaProvider resolves the current public deployment capability metadata.
type MetaProvider interface {
	// GetSiteMeta returns the current public deployment capability metadata snapshot.
	GetSiteMeta(ctx context.Context) (Meta, error)
}

// Valid reports whether m is a supported site tenancy mode.
func (m TenancyMode) Valid() bool {
	return m == TenancyModeSingle || m == TenancyModeMulti
}

// Valid reports whether k is a supported CLI command catalog kind.
func (k CliCommandKind) Valid() bool {
	return k == CliCommandKindLeaf || k == CliCommandKindMCPServer || k == CliCommandKindMCPTool
}
