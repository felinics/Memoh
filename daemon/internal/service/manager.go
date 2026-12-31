package service

import (
	"context"
	"io"

	"github.com/felinics/memoh/v2/daemon/internal/clientcmd"
)

// Run checks the account again at the system manager boundary. A service
// operation never runs with elevation or within a managed execution.
func (cmd Command) Run(ctx context.Context, launcher string, out io.Writer) error {
	if !clientcmd.CleanEnvironment() || !clientcmd.PersonalAccount() {
		return errInvalid
	}
	return cmd.run(ctx, launcher, out)
}

// Inspect reads the current user's service definition and live manager status
// strictly read-only, reusing the platform service parsers.
func Inspect(ctx context.Context, launcher string) (Snapshot, error) {
	if !clientcmd.CleanEnvironment() || !clientcmd.PersonalAccount() {
		return Snapshot{State: SnapshotUnknown, Err: errInvalid}, errInvalid
	}
	return inspectService(ctx, launcher)
}
