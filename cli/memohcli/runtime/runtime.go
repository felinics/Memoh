// Package runtime provides immutable configuration and stateless execution
// helpers shared across customer CLI domain packages and host extensions.
package runtime

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/cli/memohcli/ownercontract"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const (
	// DefaultServerURL is the default customer-plane endpoint.
	DefaultServerURL = "http://127.0.0.1:18080"
	// AppName is the unified customer CLI binary name.
	AppName = "memoh"
	// Existing logins stay in the XDG memoh directory.
	configDir = "memoh"

	// FlagServer is the global flag name selecting the server base URL.
	FlagServer = "server"
	// FlagToken is the global flag name supplying a bearer access token.
	FlagToken = "token"
	// FlagTeam is the global flag name selecting the active team identifier.
	FlagTeam = "team"
	// FlagProfile is the global flag name selecting a named configuration profile.
	FlagProfile = "profile"

	// EnvServer is the environment variable overriding the server base URL.
	EnvServer = "MEMOH_SERVER"
	// EnvToken is the environment variable supplying a bearer access token.
	EnvToken = "MEMOH_TOKEN"
	// EnvTeam is the environment variable selecting the active team identifier.
	EnvTeam = "MEMOH_TEAM"
	// EnvProfile is the environment variable selecting a named configuration profile.
	EnvProfile = "MEMOH_PROFILE"
	// EnvNoProfile disables access to personal profiles in managed processes.
	EnvNoProfile = "MEMOH_NO_PROFILE"
	// EnvOutput is the environment variable selecting the default output format.
	EnvOutput = "MEMOH_OUTPUT"
	// EnvNoInput is the environment variable disabling interactive terminal prompts.
	EnvNoInput = "MEMOH_NO_INPUT"

	defaultVersion = "dev"

	// AuthSourceManaged indicates a managed terminal invocation isolated from personal auth.
	AuthSourceManaged AuthSource = "managed"
	// AuthSourceExplicitToken indicates an explicit --token or MEMOH_TOKEN override.
	AuthSourceExplicitToken AuthSource = "explicit_token"
	// AuthSourceExplicitProfile indicates an explicit --profile or MEMOH_PROFILE override.
	AuthSourceExplicitProfile AuthSource = "explicit_profile"
	// AuthSourceOwnerDaemon indicates native local owner-daemon short-lived ticket auth.
	AuthSourceOwnerDaemon AuthSource = "owner_daemon"
	// AuthSourceLegacyProfile indicates an unmigrated installation using legacy profiles.
	AuthSourceLegacyProfile AuthSource = "legacy_profile"
)

// AuthSource identifies which authentication source won resolution for an invocation.
type AuthSource string

// OwnerProvider accesses the local daemon owner-auth IPC control endpoints.
type OwnerProvider interface {
	Login(ctx context.Context, req ownercontract.LoginRequest) (ownercontract.LoginResponse, error)
	Access(ctx context.Context, req ownercontract.AccessRequest) (ownercontract.AccessResponse, error)
	Team(ctx context.Context, req ownercontract.TeamRequest) (ownercontract.TeamResponse, error)
	Status(ctx context.Context, req ownercontract.StatusRequest) (ownercontract.StatusResponse, error)
	WorkspaceStatus(ctx context.Context) (ownercontract.WorkspaceStatusResponse, error)
	Logout(ctx context.Context, req ownercontract.LogoutRequest) (ownercontract.LogoutResponse, error)
	BindLink(ctx context.Context, req ownercontract.LinkBindingRequest) (ownercontract.LinkBindingResponse, error)
}

// ConfirmPrompt describes a sanitized yes/no confirmation prompt rendered via
// the injected controlling-terminal confirmer.
type ConfirmPrompt struct {
	Body       string
	Question   string
	DefaultYes bool
}

// ConfirmFunc prompts the user on a hardened controlling terminal and returns
// true when accepted, false when explicitly declined, or an error on EOF,
// cancellation, invalid input exhaustion, or missing controlling terminal.
type ConfirmFunc func(ctx context.Context, prompt ConfirmPrompt) (bool, error)

// ResolvedContext is the immutable per-invocation authentication and endpoint snapshot
// resolved once per command execution.
type ResolvedContext struct {
	Source            AuthSource
	APIBase           string
	ConnectorBase     string
	UserID            string
	TeamID            string
	SessionID         string
	Revision          uint64
	AccessProvider    OwnerProvider
	ContextGeneration uint64
	ProfileName       string
	StaticToken       string
	RequestedTeamID   string
	ExplicitServer    string
	ManagedMarker     string
	OwnerMode         ownercontract.Mode
	OwnerExpiresAt    *time.Time
	OwnerLinkBound    bool
	LocalWorkspace    *ownercontract.LocalWorkspaceInfo
	OwnerUnavailable  bool
	OwnerErr          error
}

type resolvedContextKey struct{}

// Config configures an immutable customer CLI Runtime.
type Config struct {
	// Version is the version string reported by version commands and User-Agent headers.
	Version string
	// BrowserOpen launches URLs during interactive device authorization.
	BrowserOpen clikit.BrowserOpener
	// Transport overrides the HTTP round tripper used for RPC calls (tests).
	Transport http.RoundTripper
	// HTTPClient optionally overrides the HTTP client policy (transport, redirect policy, timeout)
	// used for RPC calls when non-nil.
	HTTPClient *http.Client
	// PollInterval overrides the minimum polling delay during device authorization (tests).
	PollInterval time.Duration
	// OwnerProvider overrides the local owner IPC client (primarily for tests).
	OwnerProvider OwnerProvider
	// OwnerServiceDir overrides the daemon service directory used for owner IPC discovery.
	OwnerServiceDir string
	// StatusWatchTimeout bounds each long-poll wait when watching auth revisions.
	StatusWatchTimeout time.Duration
	// Confirm optionally injects a hardened controlling-terminal confirmer.
	Confirm ConfirmFunc
}

// Runtime holds immutable configuration and stateless RPC/profile helpers shared across all commands.
// A single Runtime instance is safe for concurrent use across goroutines.
type Runtime struct {
	version            string
	browserOpen        clikit.BrowserOpener
	transport          http.RoundTripper
	httpClient         *http.Client
	pollInterval       time.Duration
	ownerProvider      OwnerProvider
	ownerServiceDir    string
	statusWatchTimeout time.Duration
	confirm            ConfirmFunc
	env                clikit.ProfileEnv
}

// New constructs an immutable Runtime from cfg with defaults applied.
func New(cfg Config) *Runtime {
	version := cfg.Version
	if version == "" {
		version = defaultVersion
	}
	browserOpen := cfg.BrowserOpen
	if browserOpen == nil {
		browserOpen = clikit.OpenBrowser
	}
	return &Runtime{
		version:            version,
		browserOpen:        browserOpen,
		transport:          cfg.Transport,
		httpClient:         cfg.HTTPClient,
		pollInterval:       cfg.PollInterval,
		ownerProvider:      cfg.OwnerProvider,
		ownerServiceDir:    strings.TrimSpace(cfg.OwnerServiceDir),
		statusWatchTimeout: cfg.StatusWatchTimeout,
		confirm:            cfg.Confirm,
		env: clikit.ProfileEnv{
			ProfileFlag:   FlagProfile,
			ProfileEnv:    EnvProfile,
			ServerFlag:    FlagServer,
			ServerEnv:     EnvServer,
			DefaultServer: DefaultServerURL,
			TokenFlag:     FlagToken,
			TokenEnv:      EnvToken,
			TenantFlag:    FlagTeam,
			TenantEnv:     EnvTeam,
		},
	}
}

// GlobalFlags returns the declarative global flags for the customer CLI.
func (rt *Runtime) GlobalFlags() []clikit.FlagSpec {
	return []clikit.FlagSpec{
		{
			Name:        FlagServer,
			Type:        clikit.FlagString,
			EnvVar:      EnvServer,
			Description: "Server base URL (default: " + DefaultServerURL + ")",
		},
		{
			Name:        FlagToken,
			Type:        clikit.FlagString,
			EnvVar:      EnvToken,
			Description: "Bearer access token",
		},
		{
			Name:        FlagTeam,
			Type:        clikit.FlagString,
			EnvVar:      EnvTeam,
			Description: "Active team tenant ID (tnt_...) sent via " + httpkit.DefaultTenantHeader,
		},
		{
			Name:        FlagProfile,
			Type:        clikit.FlagString,
			EnvVar:      EnvProfile,
			Description: "Named configuration profile",
		},
	}
}

// Version returns the configured CLI version string.
func (rt *Runtime) Version() string { return rt.version }

// BrowserOpener returns the configured browser launcher for device authorization.
func (rt *Runtime) BrowserOpener() clikit.BrowserOpener { return rt.browserOpen }

// Transport returns the optional custom HTTP round tripper, or nil for the default transport.
func (rt *Runtime) Transport() http.RoundTripper { return rt.transport }

// PollInterval returns the optional device authorization polling interval override.
func (rt *Runtime) PollInterval() time.Duration { return rt.pollInterval }

// ConfirmFunc returns the injected controlling-terminal confirmer, or nil if none was configured.
func (rt *Runtime) ConfirmFunc() ConfirmFunc { return rt.confirm }

// Store opens the XDG multi-profile credential store for the customer CLI.
func (rt *Runtime) Store(inv *clikit.Invocation) (*clikit.Store, error) {
	if err := rt.checkManagedProfileAccess(inv); err != nil {
		return nil, err
	}
	return clikit.NewStore(configDir, invocationGetenv(inv))
}

// ProfileName returns the explicitly selected profile name from flags or environment, or "".
func (rt *Runtime) ProfileName(inv *clikit.Invocation) string {
	return rt.env.ProfileName(inv)
}

// ExplicitServerURL returns the explicitly configured --server or MEMOH_SERVER value, or "".
func (rt *Runtime) ExplicitServerURL(inv *clikit.Invocation) string {
	if inv == nil {
		return ""
	}
	if inv.FlagSet(FlagServer) {
		return strings.TrimSpace(inv.String(FlagServer))
	}
	return strings.TrimSpace(inv.Getenv(EnvServer))
}

// ExplicitToken returns the explicitly configured --token or MEMOH_TOKEN value, or "".
func (rt *Runtime) ExplicitToken(inv *clikit.Invocation) string {
	if inv == nil {
		return ""
	}
	if inv.FlagSet(FlagToken) {
		return strings.TrimSpace(inv.String(FlagToken))
	}
	return strings.TrimSpace(inv.Getenv(EnvToken))
}

// ExplicitTeamID returns the explicitly configured --team or MEMOH_TEAM value, or "".
func (rt *Runtime) ExplicitTeamID(inv *clikit.Invocation) string {
	if inv == nil {
		return ""
	}
	if inv.FlagSet(FlagTeam) {
		return strings.TrimSpace(inv.String(FlagTeam))
	}
	return strings.TrimSpace(inv.Getenv(EnvTeam))
}

// ManagedMarker returns the active managed environment marker name when present, or "".
func (rt *Runtime) ManagedMarker(inv *clikit.Invocation) string {
	if hasEnvMarker(inv, toolipc.SocketEnv) {
		return toolipc.SocketEnv
	}
	if hasEnvMarker(inv, toolipc.ExecutionIDEnv) {
		return toolipc.ExecutionIDEnv
	}
	if inv != nil && inv.Getenv(EnvNoProfile) == "1" {
		return EnvNoProfile
	}
	return ""
}

// ServerURL resolves the server base URL using flag > env > profile > DefaultServerURL precedence.
func (rt *Runtime) ServerURL(inv *clikit.Invocation, cfg *clikit.Config) string {
	return rt.env.ServerURL(inv, cfg)
}

// Token resolves the bearer credential using flag > env > profile precedence.
func (rt *Runtime) Token(inv *clikit.Invocation, cfg *clikit.Config) string {
	return rt.env.Token(inv, cfg)
}

// TenantID resolves the active tenant identifier using flag > env > profile precedence.
func (rt *Runtime) TenantID(inv *clikit.Invocation, cfg *clikit.Config) string {
	return rt.env.TenantID(inv, cfg)
}

// RPC constructs a configured ConnectRPC client targeting the customer API plane
// for the current invocation.
func (rt *Runtime) RPC(ctx context.Context, inv *clikit.Invocation, requireAuth bool) (*clikit.RPC, error) {
	return rt.planeRPC(ctx, inv, ownercontract.AudienceAPI, requireAuth)
}

// ConnectorRPC constructs an authenticated ConnectRPC client targeting the connector
// plane (for example ProcessControlService, McpService, and streaming RPCs).
// In native owner mode it requests an AudienceConnector ticket and routes to ConnectorBase
// when split from APIBase.
func (rt *Runtime) ConnectorRPC(ctx context.Context, inv *clikit.Invocation) (*clikit.RPC, error) {
	return rt.planeRPC(ctx, inv, ownercontract.AudienceConnector, true)
}

// PublicRPC constructs an unauthenticated ConnectRPC client targeting the resolved server.
func (rt *Runtime) PublicRPC(ctx context.Context, inv *clikit.Invocation) (*clikit.RPC, error) {
	rc, err := rt.Resolve(ctx, inv)
	if err != nil {
		return nil, err
	}
	if rc.Source == AuthSourceManaged && isManagedTerminalMarker(rc.ManagedMarker) {
		return nil, managedTerminalError(rc.ManagedMarker)
	}
	baseURL := rc.APIBase
	if rc.Source == AuthSourceOwnerDaemon && rc.ExplicitServer != "" {
		baseURL = rc.ExplicitServer
	}
	if baseURL == "" {
		baseURL = DefaultServerURL
	}
	tenantID := rc.TeamID
	if rc.Source == AuthSourceOwnerDaemon {
		tenantID = rc.RequestedTeamID
		if tenantID == "" {
			tenantID = rc.TeamID
		}
	}
	return rt.NewRPCWith(inv, baseURL, "", tenantID)
}

// NewRPCWith constructs an RPC client bound to inv so response metadata is captured per invocation.
func (rt *Runtime) NewRPCWith(inv *clikit.Invocation, baseURL, token, tenantID string) (*clikit.RPC, error) {
	headers := map[string]string{}
	if tenantID != "" {
		headers[httpkit.DefaultTenantHeader] = tenantID
	}
	cfg := clikit.ClientConfig{
		BaseURL:    baseURL,
		Token:      token,
		Headers:    headers,
		UserAgent:  AppName + "/" + rt.version,
		HTTPClient: rt.newHTTPClient(),
	}
	if inv == nil {
		return clikit.NewRPC(cfg)
	}
	return inv.NewRPC(cfg)
}

func (rt *Runtime) newHTTPClient() *http.Client {
	if rt.httpClient != nil {
		cp := *rt.httpClient
		if cp.Transport == nil && rt.transport != nil {
			cp.Transport = rt.transport
		}
		return &cp
	}
	return &http.Client{Transport: rt.transport, Timeout: time.Minute}
}

func (rt *Runtime) planeRPC(ctx context.Context, inv *clikit.Invocation, audience ownercontract.Audience, requireAuth bool) (*clikit.RPC, error) {
	rc, err := rt.Resolve(ctx, inv)
	if err != nil {
		return nil, err
	}
	switch rc.Source {
	case AuthSourceManaged:
		return rt.managedRPC(inv, rc, requireAuth)
	case AuthSourceOwnerDaemon:
		return rt.ownerRPC(ctx, inv, rc, audience, requireAuth)
	default:
		return rt.staticRPC(inv, rc, requireAuth)
	}
}

func (rt *Runtime) managedRPC(inv *clikit.Invocation, rc *ResolvedContext, requireAuth bool) (*clikit.RPC, error) {
	if isManagedTerminalMarker(rc.ManagedMarker) {
		return nil, managedTerminalError(rc.ManagedMarker)
	}
	if requireAuth && rc.StaticToken == "" {
		return nil, clikit.ConfigWithHint("not signed in", "set "+EnvToken+" or pass --token")
	}
	return rt.NewRPCWith(inv, rc.APIBase, rc.StaticToken, rc.TeamID)
}

func (rt *Runtime) staticRPC(inv *clikit.Invocation, rc *ResolvedContext, requireAuth bool) (*clikit.RPC, error) {
	if requireAuth && rc.StaticToken == "" {
		return nil, clikit.ConfigWithHint(
			"not signed in",
			fmt.Sprintf("run '%s config login' or set %s", AppName, EnvToken),
		)
	}
	return rt.NewRPCWith(inv, rc.APIBase, rc.StaticToken, rc.TeamID)
}

func (rt *Runtime) checkManagedProfileAccess(inv *clikit.Invocation) error {
	marker := rt.ManagedMarker(inv)
	if marker == "" {
		return nil
	}
	if isManagedTerminalMarker(marker) {
		return managedTerminalError(marker)
	}
	return clikit.Configf("personal profiles are disabled by %s=1", EnvNoProfile)
}

func hasEnvMarker(inv *clikit.Invocation, key string) bool {
	if inv == nil || inv.App == nil || inv.App.Getenv == nil {
		_, ok := os.LookupEnv(key)
		return ok
	}
	return inv.Getenv(key) != ""
}

func isManagedTerminalMarker(marker string) bool {
	return marker == toolipc.SocketEnv || marker == toolipc.ExecutionIDEnv
}

func managedTerminalError(marker string) error {
	return clikit.ConfigWithHint(
		fmt.Sprintf("managed terminal environment (%s) cannot access owner daemon or personal profiles", marker),
		"invoke managed commands through the terminal tool delegation",
	)
}

func invocationGetenv(inv *clikit.Invocation) func(string) string {
	if inv == nil {
		return os.Getenv
	}
	return inv.Getenv
}

func isOwnerAuthModeError(err error) bool {
	return errors.Is(err, ownercontract.ErrSignedOut) ||
		errors.Is(err, ownercontract.ErrExpired) ||
		errors.Is(err, ownercontract.ErrRevoked) ||
		errors.Is(err, ownercontract.ErrPeerRejected)
}
