// Command memoh is the unified memoh-core binary combining customer CLI
// commands, managed PTY tool dispatch, and the workspace daemon.
package main

import (
	"os"

	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/daemon/coreapp"
)

var version = "dev"

func main() {
	if len(os.Args) == 0 {
		os.Exit(64)
	}
	os.Exit(coreapp.Run(os.Args[1:], os.Stdout, os.Stderr, memohcli.WithVersion(version)))
}
