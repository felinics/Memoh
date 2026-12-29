package cliapp

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/cli/toolclient"
	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
	"github.com/felinics/memoh/v2/daemon/internal/proc"
	"github.com/felinics/memoh/v2/daemon/internal/release"
	"github.com/felinics/memoh/v2/daemon/internal/service"
)

const (
	registerCommand = "register"
	daemonCmd       = "daemon"
	daemonRunCmd    = "run"
	launcherCmd     = "launcher"
	daemonUsage     = "Usage: memoh daemon status | start | stop | restart | register | unregister | run"
	launcherHint    = "Use the installed memoh launcher to manage cached executables (memoh launcher --help)."
)

// Run dispatches the unified memoh-core binary across managed PTY tools,
// daemon lifecycle operations, and the full customer CLI.
func Run(args []string, stdout, stderr io.Writer, opts ...memohcli.Option) int {
	command := ""
	if len(args) != 0 {
		command = args[0]
	}
	// Inside a managed PTY with a tool socket, strictly isolate to toolclient.
	if clientcmd.InTerminal(os.LookupEnv) {
		return toolclient.RunRoot(context.Background(), args, os.Stdin, stdout, stderr)
	}
	// Held processes must reach the release gate before normal startup.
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
	app := memohcli.NewApp(opts...)
	app.Stdin = os.Stdin
	app.Stdout = stdout
	app.Stderr = stderr
	return app.Run(ctx, args)
}

func runCoreBuiltin(command string, args []string, noProfile bool, stdout, stderr io.Writer) (int, bool) {
	switch command {
	case setupCommand, unpairCommand:
		if noProfile || installedLauncher() == "" {
			return refuseLauncher(stderr), true
		}
		return runPairing(command, args[1:], os.Stdin, stdout, stderr), true
	case daemonCmd:
		if noProfile {
			_, _ = fmt.Fprintln(stderr, "memoh: daemon commands cannot run inside a managed terminal session")
			return clikit.ExitConfig, true
		}
		return daemonCommand(args[1:], stdout, stderr), true
	case launcherCmd:
		if noProfile {
			_, _ = fmt.Fprintln(stderr, "memoh: launcher commands cannot run inside a managed terminal session")
			return clikit.ExitConfig, true
		}
		_, _ = fmt.Fprintln(stdout, launcherHint)
		return clikit.ExitOK, true
	case "version", "--version":
		if len(args) == 1 && (release.Number() != 0 || installedLauncher() != "") {
			return version(args[1:], stdout, stderr), true
		}
	}
	return 0, false
}

func version(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		return clikit.ExitUsage
	}
	if !directEntry() && installedLauncher() == "" {
		return refuseLauncher(stderr)
	}
	_, _ = fmt.Fprintln(stdout, "memoh-core", release.Number())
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
	launcher := installedLauncher()
	if launcher == "" {
		return refuseLauncher(stderr)
	}
	if !clientcmd.PersonalAccount() {
		_, _ = fmt.Fprintln(stderr, "memoh: manage startup from your unelevated user account")
		return clikit.ExitConfig
	}
	ctx, stop := daemonContext()
	defer stop()
	local, err := localInstallation(launcher)
	if err != nil {
		return daemonFailure(stderr, err)
	}
	defer local.close()
	if args[0] == registerCommand || args[0] == "start" || args[0] == "restart" {
		return local.resumeInstallation(ctx, args, stdout, stderr)
	}
	cmd, err := service.Parse(args[0], args[1:])
	if err != nil {
		return daemonFailure(stderr, err)
	}
	if args[0] == "status" {
		local.describe(stdout)
	}
	if err = local.manage(cmd, ctx, launcher, stdout); err != nil {
		return daemonFailure(stderr, err)
	}
	return clikit.ExitOK
}
