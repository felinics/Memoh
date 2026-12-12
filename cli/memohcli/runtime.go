// Package memohcli implements the customer-plane Memoh CLI command tree.
package memohcli

import (
	"context"
	"flag"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/server/kernel/httpkit"
)

const (
	// DefaultServerURL is the default customer-plane endpoint.
	DefaultServerURL = "http://127.0.0.1:18080"
	// AppName is the CLI binary and XDG config directory name.
	AppName = "memoh"

	envServer  = "MEMOH_SERVER"
	envToken   = "MEMOH_TOKEN"
	envTeam    = "MEMOH_TEAM"
	envProfile = "MEMOH_PROFILE"

	fieldProfile = "profile"
	fieldServer  = "server"
	fieldSubject = "subject"
	fieldConfig  = "config"
)

// Option customizes a customer CLI application constructed by NewApp or NewRootCmd.
type Option func(*options)

type options struct {
	version      string
	extensions   []func(root *clikit.Command, rt *Runtime)
	browserOpen  clikit.BrowserOpener
	transport    http.RoundTripper
	pollInterval time.Duration
}

// Runtime holds global flag values and RPC/profile helpers shared across all commands.
type Runtime struct {
	serverFlag  string
	tokenFlag   string
	teamFlag    string
	profileFlag string

	version      string
	browserOpen  clikit.BrowserOpener
	transport    http.RoundTripper
	pollInterval time.Duration

	mu      sync.Mutex
	lastRPC *clikit.RPC
}

// WithVersion sets the version string reported by --version and the version command.
func WithVersion(version string) Option {
	return func(o *options) { o.version = version }
}

// WithExtension registers a callback that mounts additional commands onto the root command.
func WithExtension(fn func(root *clikit.Command, rt *Runtime)) Option {
	return func(o *options) {
		if fn != nil {
			o.extensions = append(o.extensions, fn)
		}
	}
}

// WithBrowserOpener overrides the browser launcher used during device sign-in.
func WithBrowserOpener(open clikit.BrowserOpener) Option {
	return func(o *options) { o.browserOpen = open }
}

// WithTransport overrides the HTTP round tripper used for RPC calls (tests).
func WithTransport(tr http.RoundTripper) Option {
	return func(o *options) { o.transport = tr }
}

// WithPollInterval overrides the minimum polling delay during device authorization (tests).
func WithPollInterval(d time.Duration) Option {
	return func(o *options) { o.pollInterval = d }
}

// NewApp constructs a customer-plane clikit.App with all open-source commands and any extensions.
func NewApp(opts ...Option) *clikit.App {
	cfg := &options{
		version:     "dev",
		browserOpen: clikit.OpenBrowser,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	rt := &Runtime{
		version:      cfg.version,
		browserOpen:  cfg.browserOpen,
		transport:    cfg.transport,
		pollInterval: cfg.pollInterval,
	}
	app := clikit.NewApp(AppName, "Memoh command line interface")
	app.Version = cfg.version
	app.Globals = rt.registerGlobals
	app.ResponseMeta = rt.lastResponseMeta
	app.Root.Add(
		rt.authCommand(),
		rt.teamCommand(),
		rt.tokenCommand(),
		rt.teamKeyCommand(),
		rt.inboxCommand(),
		rt.siteCommand(),
		rt.versionCommand(),
	)
	for _, ext := range cfg.extensions {
		ext(app.Root, rt)
	}
	return app
}

// NewRootCmd constructs and returns the root command tree with all configured options applied.
func NewRootCmd(opts ...Option) *clikit.Command {
	return NewApp(opts...).Root
}

// Store opens the XDG multi-profile credential store for the customer CLI.
func (rt *Runtime) Store(inv *clikit.Invocation) (*clikit.Store, error) {
	return clikit.NewStore(AppName, inv.Getenv)
}

// ProfileName returns the explicitly selected profile name from flags or environment, or "".
func (rt *Runtime) ProfileName(inv *clikit.Invocation) string {
	if s := strings.TrimSpace(rt.profileFlag); s != "" {
		return s
	}
	return strings.TrimSpace(inv.Getenv(envProfile))
}

// ServerURL resolves the server base URL from flags, environment, active profile, or default.
func (rt *Runtime) ServerURL(inv *clikit.Invocation, cfg *clikit.Config) string {
	if s := strings.TrimSpace(rt.serverFlag); s != "" {
		return s
	}
	if s := strings.TrimSpace(inv.Getenv(envServer)); s != "" {
		return s
	}
	if cfg != nil {
		if p := cfg.Profiles[cfg.ResolveName(rt.ProfileName(inv))]; p != nil && strings.TrimSpace(p.Server) != "" {
			return strings.TrimSpace(p.Server)
		}
	}
	return DefaultServerURL
}

// Token resolves the bearer credential from flags, environment, or the active profile.
func (rt *Runtime) Token(inv *clikit.Invocation, cfg *clikit.Config) string {
	if s := strings.TrimSpace(rt.tokenFlag); s != "" {
		return s
	}
	if s := strings.TrimSpace(inv.Getenv(envToken)); s != "" {
		return s
	}
	if cfg != nil {
		if p := cfg.Profiles[cfg.ResolveName(rt.ProfileName(inv))]; p != nil {
			return strings.TrimSpace(p.Token)
		}
	}
	return ""
}

// TeamID resolves the active team identifier from flags, environment, or the active profile.
func (rt *Runtime) TeamID(inv *clikit.Invocation, cfg *clikit.Config) string {
	if s := strings.TrimSpace(rt.teamFlag); s != "" {
		return s
	}
	if s := strings.TrimSpace(inv.Getenv(envTeam)); s != "" {
		return s
	}
	if cfg != nil {
		if p := cfg.Profiles[cfg.ResolveName(rt.ProfileName(inv))]; p != nil {
			return strings.TrimSpace(p.Team)
		}
	}
	return ""
}

// RPC constructs a configured ConnectRPC client for the current invocation.
// When requireAuth is true and no token is configured, it returns a configuration error (exit 78).
func (rt *Runtime) RPC(_ context.Context, inv *clikit.Invocation, requireAuth bool) (*clikit.RPC, error) {
	store, err := rt.Store(inv)
	if err != nil {
		return nil, err
	}
	cfg, err := store.Load()
	if err != nil {
		return nil, err
	}
	token := rt.Token(inv, cfg)
	if requireAuth && token == "" {
		return nil, clikit.Configf("not signed in (run '%s auth login' or set %s)", AppName, envToken)
	}
	return rt.newRPCWith(rt.ServerURL(inv, cfg), token, rt.TeamID(inv, cfg))
}

// PublicRPC constructs an unauthenticated ConnectRPC client targeting the resolved server.
func (rt *Runtime) PublicRPC(_ context.Context, inv *clikit.Invocation) (*clikit.RPC, error) {
	store, err := rt.Store(inv)
	if err != nil {
		return nil, err
	}
	cfg, err := store.Load()
	if err != nil {
		return nil, err
	}
	return rt.newRPCWith(rt.ServerURL(inv, cfg), "", rt.TeamID(inv, cfg))
}

func (rt *Runtime) registerGlobals(fs *flag.FlagSet) {
	rt.serverFlag = ""
	rt.tokenFlag = ""
	rt.teamFlag = ""
	rt.profileFlag = ""
	fs.StringVar(&rt.serverFlag, "server", "", "server base URL (env: "+envServer+", default: "+DefaultServerURL+")")
	fs.StringVar(&rt.tokenFlag, "token", "", "bearer access token (env: "+envToken+")")
	fs.StringVar(&rt.teamFlag, "team", "", "active team ID sent via "+httpkit.DefaultTeamHeader+" (env: "+envTeam+")")
	fs.StringVar(&rt.profileFlag, "profile", "", "named configuration profile (env: "+envProfile+")")
}

func (rt *Runtime) lastResponseMeta() clikit.ResponseMeta {
	rt.mu.Lock()
	rpc := rt.lastRPC
	rt.mu.Unlock()
	if rpc == nil {
		return clikit.ResponseMeta{}
	}
	return rpc.LastResponse()
}

func (rt *Runtime) recordRPC(rpc *clikit.RPC) {
	rt.mu.Lock()
	rt.lastRPC = rpc
	rt.mu.Unlock()
}

func (rt *Runtime) newRPCWith(baseURL, token, teamID string) (*clikit.RPC, error) {
	headers := map[string]string{}
	if teamID != "" {
		headers[httpkit.DefaultTeamHeader] = teamID
	}
	rpc, err := clikit.NewRPC(clikit.ClientConfig{
		BaseURL:   baseURL,
		Token:     token,
		Headers:   headers,
		UserAgent: AppName + "/" + rt.version,
		Transport: rt.transport,
	})
	if err != nil {
		return nil, err
	}
	rt.recordRPC(rpc)
	return rpc, nil
}
