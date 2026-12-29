// Package memohcli implements the unified memoh customer CLI command tree,
// aligned with Kodex's top-level command hierarchy.
package memohcli

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/acp"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/agent"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/ask"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/auth"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/credential"
	"github.com/felinics/memoh/v2/cli/memohcli/internal/inbox"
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
	app := clikit.NewApp(runtime.AppName, "Unified Memoh CLI and Workspace Daemon")
	app.Root.Long = "Teams map to API tenants (tnt_...)."
	app.Version = rt.Version()
	app.GlobalFlags = rt.GlobalFlags()
	app.OutputEnv = runtime.EnvOutput
	app.NoInputEnv = runtime.EnvNoInput
	app.Root.Add(
		// Kodex-aligned remote/business command domains
		agent.NewCommand(rt),
		session.NewCommand(rt),
		ask.NewCommand(rt),
		schedule.NewCommand(rt),
		provider.NewCommand(rt),
		acp.NewCommand(rt),
		workspace.NewCommand(rt),
		script.NewCommand(rt),
		toolCommand(app),
		// Kodex-aligned local config, launcher, and daemon groups
		auth.NewCommand(rt),
		launcherHelpCommand(),
		daemonHelpCommand(),
		// Account, profile, team, credentials, inbox, site, version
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

func toolCommand(app *clikit.App) *clikit.Command {
	cmd := &clikit.Command{
		Name:  "tool",
		Short: "List and inspect available CLI command groups",
	}
	cmd.Add(
		&clikit.Command{
			Name:        "list",
			Short:       "List available top-level command groups",
			Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true},
			Run: func(_ context.Context, inv *clikit.Invocation) error {
				names := make([]string, 0, len(app.Root.Subcommands))
				for _, sub := range app.Root.Subcommands {
					if !sub.Hidden {
						names = append(names, sub.Name)
					}
				}
				slices.Sort(names)
				return inv.Print(clikit.Result{
					Data: names,
					View: clikit.Message(strings.Join(names, "\n")),
				})
			},
		},
		&clikit.Command{
			Name:        "help",
			Short:       "Show usage for a command group",
			Args:        []clikit.ArgSpec{{Name: "command", Description: "Command path"}},
			Annotations: clikit.Annotations{ReadOnly: true, Idempotent: true},
			Run: func(ctx context.Context, inv *clikit.Invocation) error {
				helpArgs := append([]string{"help"}, inv.Args...)
				return app.Execute(ctx, helpArgs)
			},
		},
	)
	return cmd
}

func launcherHelpCommand() *clikit.Command {
	return &clikit.Command{
		Name:  "launcher",
		Short: "Manage cached memoh-core executables (status | update | clean)",
		Long:  "Usage: memoh launcher status | update [--backend-url <url>] | clean\n\nHandled by the installed memoh launcher before dispatching memoh-core.",
		Run: func(_ context.Context, inv *clikit.Invocation) error {
			return inv.Print(clikit.Result{
				View: clikit.Message("Use the installed memoh launcher to manage cached executables (memoh launcher --help)."),
			})
		},
	}
}

func daemonHelpCommand() *clikit.Command {
	return &clikit.Command{
		Name:  "daemon",
		Short: "Connect and run the local workspace daemon (run | connect | enroll | register | unregister | status)",
		Long:  "Usage: memoh daemon run | connect | enroll | register | unregister | status\n\nHandled directly by memoh-core.",
		Run: func(_ context.Context, _ *clikit.Invocation) error {
			return clikit.Usagef("specify a daemon subcommand: run | connect | enroll | register | unregister | status")
		},
	}
}
