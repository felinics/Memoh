package cliapp

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/cli/toolclient"
	"github.com/felinics/memoh/v2/daemon/internal/release"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/service"
)

const (
	daemonCmd    = "daemon"
	daemonRunCmd = "run"
)

// Run dispatches the client core without giving the temporary tool entry
// access to user profiles, service operations, daemon configuration or machine credentials.
func Run(args []string, stdout, stderr io.Writer) int {
	command := ""
	if len(args) != 0 {
		command = args[0]
	}
	if _, restricted := os.LookupEnv(toolipc.SocketEnv); restricted || toolAlias() || command == "tool" || command == "ask" {
		return toolclient.RunRoot(context.Background(), args, os.Stdin, stdout, stderr)
	}
	// Held processes must reach the release gate before normal startup.
	if command == proc.LaunchCommand {
		return proc.RunLaunch(args[1:])
	}
	switch command {
	case daemonCmd:
		return daemonCommand(args[1:], stdout, stderr)
	case "version", "--version":
		return version(args[1:], stdout, stderr)
	default:
		return runDaemon(args, os.Stdin, stderr, os.LookupEnv)
	}
}

func version(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		return clikit.ExitUsage
	}
	if !directEntry() && installedLauncher() == "" {
		return refuseLauncher(stderr)
	}
	_, _ = fmt.Fprintln(stdout, "memoh-client-core", release.Number())
	return clikit.ExitOK
}

func daemonCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 {
		switch args[0] {
		case daemonRunCmd:
			return runDaemon(args[1:], os.Stdin, stderr, os.LookupEnv)
		case "connect", "enroll":
			return runConnect(args[1:], os.Stdin, stdout, stderr, os.LookupEnv)
		case "register", "unregister", "status", "__service-run":
			launcher := installedLauncher()
			if launcher == "" {
				return refuseLauncher(stderr)
			}
			ctx, stop := daemonContext()
			defer stop()
			return service.Run(ctx, launcher, args[0], args[1:], stdout, stderr)
		}
	}
	_, _ = fmt.Fprintln(stderr, "Usage: memoh-client daemon run|connect|enroll|register|unregister|status")
	return clikit.ExitUsage
}

func toolAlias() bool {
	name := filepath.Base(os.Args[0])
	return strings.EqualFold(name, "memoh") || strings.EqualFold(name, "memoh.exe")
}

// RunTool handles the temporary memoh entry independently of personal clients.
func RunTool(args []string) int {
	return toolclient.RunRoot(context.Background(), args, os.Stdin, os.Stdout, os.Stderr)
}
