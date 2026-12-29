//go:build !linux

package service

import (
	"context"
	"fmt"
	"io"
)

// Run never installs a system service on unsupported hosts.
func Run(_ context.Context, _, _ string, _ []string, _, stderr io.Writer) int {
	_, _ = fmt.Fprintln(stderr, "daemon service management requires Linux with a systemd user manager")
	return 69
}
