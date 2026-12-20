// Package memohcli implements the customer-plane Memoh CLI command tree.
package memohcli

import (
	"net/http"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/auth"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/credential"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/inbox"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/site"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/team"
	"github.com/felinics/memoh/v2/cli/memohcli/runtime"
)

// Option customizes a customer CLI application constructed by NewApp or NewRootCmd.
type Option func(*options)

type options struct {
	version      string
	extensions   []func(root *clikit.Command, rt *runtime.Runtime)
	browserOpen  clikit.BrowserOpener
	transport    http.RoundTripper
	pollInterval time.Duration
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
	cfg := &options{}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	rt := runtime.New(runtime.Config{
		Version:      cfg.version,
		BrowserOpen:  cfg.browserOpen,
		Transport:    cfg.transport,
		PollInterval: cfg.pollInterval,
	})
	app := clikit.NewApp(runtime.AppName, "Memoh command line interface")
	app.Root.Long = "Teams map to API tenants (tnt_...)."
	app.Version = rt.Version()
	app.GlobalFlags = rt.GlobalFlags()
	app.OutputEnv = runtime.EnvOutput
	app.NoInputEnv = runtime.EnvNoInput
	app.Root.Add(
		auth.NewCommand(rt),
		clikit.NewProfileCommand(clikit.ProfileCommandOptions{
			Store:       rt.Store,
			ProfileName: rt.ProfileName,
		}),
		team.NewCommand(rt),
		credential.NewTokenCommand(rt),
		credential.NewTeamKeyCommand(rt),
		inbox.NewCommand(rt),
		site.NewSiteCommand(rt),
		site.NewVersionCommand(rt),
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
