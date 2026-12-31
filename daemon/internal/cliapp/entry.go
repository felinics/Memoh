package cliapp

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/cli/toolclient"
	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
	"github.com/felinics/memoh/v2/daemon/internal/clientversion"
	"github.com/felinics/memoh/v2/daemon/internal/proc"
	"github.com/felinics/memoh/v2/daemon/internal/service"
	"github.com/felinics/memoh/v2/daemon/owneripc"
)

const (
	registerCommand = "register"
	restartCommand  = "restart"
	statusCommand   = "status"
	daemonCmd       = "daemon"
	daemonRunCmd    = "run"
	daemonUsage     = "Usage: memoh daemon status | start | stop | restart | register | unregister | run"
)

type cliVersionJSON struct {
	Name          string `json:"name"`
	Version       string `json:"version"`
	ClientRelease string `json:"client_release"`
}

// Run dispatches the unified native memoh binary across managed PTY tools,
// one-shot updater execution, daemon lifecycle operations, and the customer CLI.
func Run(args []string, stdout, stderr io.Writer, opts ...memohcli.Option) int {
	command := ""
	if len(args) != 0 {
		command = args[0]
	}
	// Inside a managed PTY with a tool socket, strictly isolate to toolclient.
	if clientcmd.InTerminal(os.LookupEnv) {
		return toolclient.RunRoot(context.Background(), args, os.Stdin, stdout, stderr)
	}
	if command == proc.LaunchCommand {
		return proc.RunLaunch(args[1:])
	}
	noProfile := os.Getenv(noProfileEnv) == "1"
	if noProfile && slices.Contains(toolipc.ManagedRoots(), command) {
		return toolclient.RunRoot(context.Background(), args, os.Stdin, stdout, stderr)
	}
	if code, handled := runCoreBuiltin(command, args, noProfile, stdout, stderr); handled {
		return code
	}
	ctx, stop := daemonContext()
	defer stop()
	appOpts := make([]memohcli.Option, 0, len(opts)+2)
	appOpts = append(appOpts,
		memohcli.WithLocalCommands(launcherLocalCommands()...),
		memohcli.WithOwnerProvider(owneripc.NewClient(owneripc.ClientConfig{ServiceDir: defaultOwnerServiceDir()})),
	)
	appOpts = append(appOpts, opts...)
	app := memohcli.NewApp(appOpts...)
	app.Stdin = os.Stdin
	app.Stdout = stdout
	app.Stderr = stderr
	return app.Run(ctx, args)
}

func defaultOwnerServiceDir() string {
	dir, err := defaultServiceDir()
	if err != nil {
		return ""
	}
	return dir
}

func launcherLocalCommands() []*clikit.Command {
	return []*clikit.Command{
		{
			Name:      daemonCmd,
			Short:     "Manage the local background service",
			Usage:     "status | start | stop | restart | register | unregister | run",
			Long:      daemonUsage + "\n\nRun `memoh daemon run </dev/null` with no flags to reuse the saved registration and credential in the foreground under an external supervisor. Handled directly by memoh.",
			LocalOnly: true,
			Run: func(_ context.Context, _ *clikit.Invocation) error {
				return clikit.Usagef("specify a daemon subcommand: status | start | stop | restart | register | unregister | run")
			},
		},
		{
			Name:      setupCommand,
			Short:     "Register this machine and start its background service",
			Usage:     "--server URL [--scope user|tenant] [--name NAME] [--connector URL] [--workdir DIR] [--foreground] | --resume-replacement WORKSPACE_ID",
			Long:      "Paste one enrollment code at the hidden terminal prompt or pipe it on stdin.\nUse --name unless preset at issuance (default: system hostname).\nWhen a local registration or saved credential already exists, setup requires interactive terminal confirmation before replacing it and never revokes the old credential on the server.\nUse --resume-replacement <workspace-id> to resume an interrupted replacement whose new credential is already saved.\nOn Linux, --foreground runs in the current process without registering a background service; when systemd user services are unavailable, setup uses detached mode (no reboot auto-start, automatic updates enabled unless MEMOH_NO_AUTO_UPDATE=1).\nAfter a personal workspace activates in an interactive terminal, setup offers an optional confirmation prompt to sign in and bind the workspace to your native device session (skipped for --scope tenant, --foreground, --resume-replacement, CI, or MEMOH_NO_INPUT=1).",
			LocalOnly: true,
		},
		{
			Name:      unpairCommand,
			Short:     "Remove a saved machine credential locally",
			Usage:     "--server URL (--workspace ID | --pending)",
			Long:      "Removes the local registration and credential. Revoke it on the server separately.",
			LocalOnly: true,
		},
	}
}

func runCoreBuiltin(command string, args []string, noProfile bool, stdout, stderr io.Writer) (int, bool) {
	switch command {
	case updateCommand:
		if noProfile {
			_, _ = fmt.Fprintln(stderr, "memoh: updater cannot run inside a managed terminal session")
			return clikit.ExitConfig, true
		}
		return runUpdateCommand(args[1:], stderr), true
	case detachedRunCommand:
		if noProfile {
			return refuseInstallation(stderr), true
		}
		return runDetachedChild(args[1:], stderr), true
	case setupCommand, unpairCommand:
		if noProfile {
			return refuseInstallation(stderr), true
		}
		return runPairing(command, args[1:], os.Stdin, stdout, stderr), true
	case daemonCmd:
		if noProfile {
			_, _ = fmt.Fprintln(stderr, "memoh: daemon commands cannot run inside a managed terminal session")
			return clikit.ExitConfig, true
		}
		return daemonCommand(args[1:], stdout, stderr), true
	case "version", "--version":
		if len(args) == 1 || (command == "version" && len(args) == 2 && args[1] == jsonFlag) {
			return printVersion(args[1:], stdout, stderr), true
		}
	}
	return 0, false
}

func printVersion(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 && args[0] == jsonFlag {
		payload := cliVersionJSON{
			Name:          "memoh",
			Version:       clientversion.SemVer(),
			ClientRelease: strconv.FormatUint(clientversion.Number(), 10),
		}
		data, err := json.Marshal(payload)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "memoh: %v\n", err)
			return clikit.ExitFailure
		}
		_, _ = fmt.Fprintln(stdout, string(data))
		return clikit.ExitOK
	}
	if len(args) != 0 {
		return clikit.ExitUsage
	}
	_, _ = fmt.Fprintln(stdout, "memoh", clientversion.SemVer())
	return clikit.ExitOK
}

func daemonCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		switch args[0] {
		case "--help", "-h":
			_, _ = fmt.Fprintln(stdout, daemonUsage)
			return clikit.ExitOK
		case daemonRunCmd:
			return runDaemon(args[1:], os.Stdin, stderr, os.LookupEnv)
		}
		if clientcmd.ServiceAction(args[0]) {
			return manageStartup(args, stdout, stderr)
		}
	}
	_, _ = fmt.Fprintln(stderr, daemonUsage)
	return clikit.ExitUsage
}

func manageStartup(args []string, stdout, stderr io.Writer) int {
	native := installedExecutable()
	if native == "" {
		return refuseInstallation(stderr)
	}
	if !clientcmd.PersonalAccount() {
		_, _ = fmt.Fprintln(stderr, "memoh: manage startup from your unelevated user account")
		return clikit.ExitConfig
	}
	if err := checkMachineHome(); err != nil {
		return daemonFailure(stderr, err)
	}
	ctx, stop := daemonContext()
	defer stop()
	if args[0] == statusCommand && defaultHostingOps().nonSystemd {
		return manageLinuxStatus(ctx, args, native, stdout, stderr)
	}
	local, err := localInstallation(native)
	if err != nil {
		return daemonFailure(stderr, err)
	}
	defer local.close()
	if local.hosting.nonSystemd {
		return local.manageLinuxStartup(ctx, args, native, stdout, stderr)
	}
	return local.dispatchNonLinuxStartup(ctx, args, native, stdout, stderr)
}

func (i *installation) dispatchNonLinuxStartup(ctx context.Context, args []string, native string, stdout, stderr io.Writer) int {
	if args[0] == registerCommand || args[0] == "start" || args[0] == restartCommand {
		return i.resumeInstallation(ctx, args, stdout, stderr)
	}
	if args[0] == statusCommand && len(args) == 2 && args[1] == jsonFlag {
		return i.statusJSON(ctx, native, stdout, stderr)
	}
	cmd, err := service.Parse(args[0], args[1:])
	if err != nil {
		return daemonFailure(stderr, err)
	}
	if args[0] == statusCommand {
		i.describe(stdout)
		i.describeUpdateState(stdout)
	}
	if err = i.manage(cmd, ctx, native, stdout); err != nil {
		return daemonFailure(stderr, err)
	}
	return clikit.ExitOK
}

func (i *installation) manageLinuxStartup(ctx context.Context, args []string, native string, stdout, stderr io.Writer) int {
	if !clientcmd.CleanEnvironment() {
		return daemonFailure(stderr, clikit.Configf("service management requires a clean user environment"))
	}
	switch args[0] {
	case registerCommand, "start", restartCommand:
		return i.linuxResumeInstallation(ctx, args, stdout, stderr)
	case statusCommand:
		if len(args) == 2 && args[1] == jsonFlag {
			return i.statusJSON(ctx, native, stdout, stderr)
		}
		if len(args) != 1 {
			return daemonFailure(stderr, clikit.Usagef("unexpected argument for daemon status"))
		}
		if err := i.printLinuxStatus(ctx, stdout, os.LookupEnv); err != nil {
			return daemonFailure(stderr, err)
		}
		return clikit.ExitOK
	case "stop":
		if len(args) != 1 {
			return daemonFailure(stderr, clikit.Usagef("unexpected argument for daemon stop"))
		}
		if err := i.linuxStop(ctx, stdout); err != nil {
			return daemonFailure(stderr, err)
		}
		return clikit.ExitOK
	case "unregister":
		if len(args) != 1 {
			return daemonFailure(stderr, clikit.Usagef("unexpected argument for daemon unregister"))
		}
		if err := i.linuxUnregister(ctx, stdout); err != nil {
			return daemonFailure(stderr, err)
		}
		return clikit.ExitOK
	default:
		return daemonFailure(stderr, clikit.Usagef("unsupported daemon command"))
	}
}

func manageLinuxStatus(ctx context.Context, args []string, native string, stdout, stderr io.Writer) int {
	if !clientcmd.CleanEnvironment() {
		return daemonFailure(stderr, clikit.Configf("service management requires a clean user environment"))
	}
	local, err := openLinuxStatusInstallation(native)
	if err != nil {
		return daemonFailure(stderr, err)
	}
	defer local.close()
	if len(args) == 2 && args[1] == jsonFlag {
		return local.statusJSON(ctx, native, stdout, stderr)
	}
	if len(args) != 1 {
		return daemonFailure(stderr, clikit.Usagef("unexpected argument for daemon status"))
	}
	if err = local.printLinuxStatus(ctx, stdout, os.LookupEnv); err != nil {
		return daemonFailure(stderr, err)
	}
	return clikit.ExitOK
}
