// Command memohd runs terminals on the user's machine for one Workspace of a
// server.
//
// It exits with status 0 after a termination signal. When the server revokes
// its credential, it terminates every terminal and exits with status 77; when
// a newer memohd has taken over the Workspace, it does the same and exits with
// status 65. Configuration problems exit with status 78.
package main

import (
	"os"

	"github.com/felinics/memoh/v2/daemon/memohd/internal/cliapp"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
)

func main() {
	// A held process re-executes memohd with the hidden launch subcommand;
	// it must reach RunLaunch before anything else runs.
	if len(os.Args) > 1 && os.Args[1] == proc.LaunchCommand {
		os.Exit(proc.RunLaunch(os.Args[2:]))
	}
	os.Exit(cliapp.Run(os.Args[1:], os.Stdout, os.Stderr))
}
