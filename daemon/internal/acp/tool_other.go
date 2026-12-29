//go:build !linux && !darwin

package acp

import (
	"context"
	"os/exec"

	"github.com/felinics/memoh/v2/daemon/internal/proc"
)

func configureSubprocessSession(*exec.Cmd) {}

func lookupSubprocessLeader(*exec.Cmd) (proc.Identity, bool) {
	return proc.Identity{}, false
}

func validToolPeer(context.Context, proc.Identity) bool { return false }
