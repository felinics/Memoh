// Package memohcli implements the unified memoh customer CLI command tree,
// aligned with Kodex's top-level command hierarchy.
package memohcli

import (
	"net/http"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/acp"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/agent"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/ask"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/auth"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/credential"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/event"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/inbox"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/mcp"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/provider"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/schedule"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/script"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/session"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/site"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/team"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/workspace"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

// Option customizes a customer CLI application constructed by NewApp.
type Option func(*options)

type options struct {
	version            string
	extensions         []func(root *clikit.Command, rt *runtime.Runtime)
	localCommands      []*clikit.Command
	discover           clikit.CatalogDiscoverer
	browserOpen        clikit.BrowserOpener
	transport          http.RoundTripper
	pollInterval       time.Duration
	ownerProvider      runtime.OwnerProvider
	ownerServiceDir    string
	statusWatchTimeout time.Duration
	confirm            runtime.ConfirmFunc
}

// WithVersion sets the version string reported by --version and the version command.
func WithVersion(version string) Option {
	return func(o *options) { o.version = version }
}

// WithExtension registers a callback that mounts additional commands onto the root command.
func WithExtension(fn func(root *clikit.Command, rt *runtime.Runtime)) Option {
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

// WithPollInterval overrides the minimum polling delay during device authorization (tests).
func WithPollInterval(d time.Duration) Option {
	return func(o *options) { o.pollInterval = d }
}

// WithTransport overrides the HTTP round tripper used for RPC calls.
func WithTransport(transport http.RoundTripper) Option {
	return func(o *options) { o.transport = transport }
}

// WithCatalogDiscoverer overrides the remote command catalog discoverer (primarily for tests).
func WithCatalogDiscoverer(discover clikit.CatalogDiscoverer) Option {
	return func(o *options) { o.discover = discover }
}

// WithOwnerProvider overrides the local owner IPC client used for native auth (primarily for tests).
func WithOwnerProvider(provider runtime.OwnerProvider) Option {
	return func(o *options) { o.ownerProvider = provider }
}

// WithOwnerServiceDir overrides the daemon service directory used for owner IPC discovery.
func WithOwnerServiceDir(dir string) Option {
	return func(o *options) { o.ownerServiceDir = dir }
}

// WithStatusWatchTimeout overrides the long-poll wait interval for background auth revision watching.
func WithStatusWatchTimeout(d time.Duration) Option {
	return func(o *options) { o.statusWatchTimeout = d }
}

// WithConfirm injects a hardened controlling-terminal confirmation prompt implementation.
func WithConfirm(fn runtime.ConfirmFunc) Option {
	return func(o *options) { o.confirm = fn }
}

// WithLocalCommands mounts additional local-only commands onto the root command
// (for example launcher-dispatched commands when invoked through the unified binary).
func WithLocalCommands(cmds ...*clikit.Command) Option {
	return func(o *options) {
		for _, cmd := range cmds {
			if cmd == nil {
				continue
			}
			cp := *cmd
			cp.LocalOnly = true
			o.localCommands = append(o.localCommands, &cp)
		}
	}
}

// NewApp constructs a customer-plane clikit.App with all open-source commands and any extensions.
func NewApp(opts ...Option) *clikit.App {
	cfg := &options{}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	rt := runtime.New(runtime.Config{
		Version:            cfg.version,
		BrowserOpen:        cfg.browserOpen,
		Transport:          cfg.transport,
		PollInterval:       cfg.pollInterval,
		OwnerProvider:      cfg.ownerProvider,
		OwnerServiceDir:    cfg.ownerServiceDir,
		StatusWatchTimeout: cfg.statusWatchTimeout,
		Confirm:            cfg.confirm,
	})
	app := clikit.NewApp(runtime.AppName, "Unified Memoh CLI and Workspace Daemon")
	app.Root.Long = "Teams map to API tenants (tnt_...)."
	app.Version = rt.Version()
	app.GlobalFlags = rt.GlobalFlags()
	app.OutputEnv = runtime.EnvOutput
	app.NoInputEnv = runtime.EnvNoInput
	if cfg.discover != nil {
		app.Discover = cfg.discover
	} else {
		app.Discover = newCatalogDiscoverer(rt)
	}
	app.Root.Add(
		// Kodex-aligned remote/business command domains
		agent.NewCommand(rt),
		session.NewCommand(rt),
		ask.NewCommand(rt),
		event.NewCommand(rt),
		schedule.NewCommand(rt),
		provider.NewCommand(rt),
		acp.NewCommand(rt),
		mcp.NewCommand(rt),
		workspace.NewCommand(rt),
		script.NewCommand(rt),
		mcp.NewToolCommand(app, rt),
		// Local authentication, profile, and version commands
		auth.NewCommand(rt),
		clikit.NewProfileCommand(clikit.ProfileCommandOptions{
			Store:       rt.Store,
			ProfileName: rt.ProfileName,
		}),
		// Remote team, credential, inbox, and site domains
		team.NewCommand(rt),
		credential.NewTokenCommand(rt),
		credential.NewTeamKeyCommand(rt),
		inbox.NewCommand(rt),
		site.NewSiteCommand(rt),
		site.NewVersionCommand(rt),
	)
	app.Root.Add(cfg.localCommands...)
	for _, ext := range cfg.extensions {
		ext(app.Root, rt)
	}
	return app
}
