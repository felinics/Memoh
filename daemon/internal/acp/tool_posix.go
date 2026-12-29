//go:build linux || darwin

package acp

import (
	"context"
	"os/exec"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/felinics/memoh/v2/cli/clikit/toolipc"
	"github.com/felinics/memoh/v2/daemon/internal/proc"
)

func configureSubprocessSession(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

func lookupSubprocessLeader(cmd *exec.Cmd) (proc.Identity, bool) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 1 {
		return proc.Identity{}, false
	}
	id, err := proc.Lookup(cmd.Process.Pid)
	if err != nil {
		return proc.Identity{}, false
	}
	return id, true
}

// Each ACP subprocess leads its own OS session. Accept its child shells and
// pipelines, not an unrelated process running under the same account.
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
