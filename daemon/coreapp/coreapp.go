// Package coreapp exposes the unified native memoh entrypoint combining
// customer CLI commands, managed PTY tool dispatch, and the workspace daemon.
package coreapp

import (
	"io"

	"github.com/felinics/memoh/v2/cli/memohcli"
	"github.com/felinics/memoh/v2/daemon/internal/cliapp"
)

// Run executes the unified memoh client for the given command-line arguments and options.
func Run(args []string, stdout, stderr io.Writer, opts ...memohcli.Option) int {
	return cliapp.Run(args, stdout, stderr, opts...)
}
