// Command memohd provides the Workspace tool client and process supervisor.
// User machines connect outwards.
//
// It exits with status 0 after a termination signal. When the server revokes
// its credential, it terminates every managed process and exits with status 77; when
// a newer memohd has taken over the Workspace, it does the same and exits with
// status 65. Configuration problems exit with status 78.
package main

import (
	"os"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/cliapp"
)

func main() {
	if len(os.Args) == 0 {
		os.Exit(clikit.ExitUsage)
	}
	os.Exit(cliapp.Run(os.Args[1:], os.Stdout, os.Stderr))
}
