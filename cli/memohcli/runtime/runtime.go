// Package runtime provides immutable configuration and stateless execution
// helpers shared across customer CLI domain packages and host extensions.
package runtime

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const (
	// DefaultServerURL is the default customer-plane endpoint.
	DefaultServerURL = "http://127.0.0.1:18080"
	// AppName is the customer management binary name.
	AppName = "memohctl"
	// Existing logins stay in the original XDG directory.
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
)

// Config configures an immutable customer CLI Runtime.
type Config struct {
	// Version is the version string reported by version commands and User-Agent headers.
	Version string
	// BrowserOpen launches URLs during interactive device authorization.
	BrowserOpen clikit.BrowserOpener
	// Transport overrides the HTTP round tripper used for RPC calls (tests).
	Transport http.RoundTripper
	// PollInterval overrides the minimum polling delay during device authorization (tests).
	PollInterval time.Duration
}

// Runtime holds immutable configuration and stateless RPC/profile helpers shared across all commands.
// A single Runtime instance is safe for concurrent use across goroutines.
type Runtime struct {
	version      string
	browserOpen  clikit.BrowserOpener
	transport    http.RoundTripper
	pollInterval time.Duration
	env          clikit.ProfileEnv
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
		version:      version,
		browserOpen:  browserOpen,
		transport:    cfg.Transport,
		pollInterval: cfg.PollInterval,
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

// Store opens the XDG multi-profile credential store for the customer CLI.
func (rt *Runtime) Store(inv *clikit.Invocation) (*clikit.Store, error) {
	if inv.Getenv(EnvNoProfile) == "1" {
		return nil, clikit.Configf("personal profiles are disabled by %s=1", EnvNoProfile)
	}
	return clikit.NewStore(configDir, inv.Getenv)
}

// ProfileName returns the explicitly selected profile name from flags or environment, or "".
func (rt *Runtime) ProfileName(inv *clikit.Invocation) string {
	return rt.env.ProfileName(inv)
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

// RPC constructs a configured ConnectRPC client for the current invocation.
// When requireAuth is true and no token is configured, it returns a configuration error (exit 78).
func (rt *Runtime) RPC(_ context.Context, inv *clikit.Invocation, requireAuth bool) (*clikit.RPC, error) {
	cfg, err := rt.rpcConfig(inv)
	if err != nil {
		return nil, err
	}
	token := rt.Token(inv, cfg)
	if requireAuth && token == "" {
		if inv.Getenv(EnvNoProfile) == "1" {
			return nil, clikit.ConfigWithHint("not signed in", "set "+EnvToken+" or pass --token")
		}
		return nil, clikit.ConfigWithHint(
			"not signed in",
			fmt.Sprintf("run '%s auth login' or set %s", AppName, EnvToken),
		)
	}
	return rt.NewRPCWith(inv, rt.ServerURL(inv, cfg), token, rt.TenantID(inv, cfg))
}

// PublicRPC constructs an unauthenticated ConnectRPC client targeting the resolved server.
func (rt *Runtime) PublicRPC(_ context.Context, inv *clikit.Invocation) (*clikit.RPC, error) {
	cfg, err := rt.rpcConfig(inv)
	if err != nil {
		return nil, err
	}
	return rt.NewRPCWith(inv, rt.ServerURL(inv, cfg), "", rt.TenantID(inv, cfg))
}

// NewRPCWith constructs an RPC client bound to inv so response metadata is captured per invocation.
func (rt *Runtime) NewRPCWith(inv *clikit.Invocation, baseURL, token, tenantID string) (*clikit.RPC, error) {
	headers := map[string]string{}
	if tenantID != "" {
		headers[httpkit.DefaultTenantHeader] = tenantID
	}
	return inv.NewRPC(clikit.ClientConfig{
		BaseURL:    baseURL,
		Token:      token,
		Headers:    headers,
		UserAgent:  AppName + "/" + rt.version,
		HTTPClient: &http.Client{Transport: rt.transport, Timeout: time.Minute},
	})
}

// Managed requests can use explicit connection settings but cannot select a profile.
func (rt *Runtime) rpcConfig(inv *clikit.Invocation) (*clikit.Config, error) {
	if inv.Getenv(EnvNoProfile) == "1" && rt.ProfileName(inv) == "" {
		return &clikit.Config{}, nil
	}
	store, err := rt.Store(inv)
	if err != nil {
		return nil, err
	}
	return store.Load()
}
