//go:build linux || darwin

package execution

import (
	"context"

	"golang.org/x/sys/unix"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/proc"
)

// Each command leads its own OS session. Accept its scripts and pipelines,
// not another command running under the same account with a copied path.
func validToolPeer(ctx context.Context, leader proc.Identity) bool {
	pid := toolipc.PeerPID(ctx)
	if pid <= 0 || leader.PID <= 1 {
		return false
	}
	sid, err := unix.Getsid(pid)
	if err != nil || sid != leader.PID {
		return false
	}
	live, err := proc.Lookup(leader.PID)
	return err == nil && live == leader
}
