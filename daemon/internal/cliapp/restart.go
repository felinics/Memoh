package cliapp

import (
	"fmt"
	"io"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/release"
	"github.com/felinics/memoh/v2/daemon/internal/service"
)

// Restart only after draining, closing the store and releasing the state lock.
func restart(launcher string, pinned *service.Executable, minimum uint64, args []string, cfg config, stderr io.Writer) int {
	if minimum <= release.Number() || pinned == nil || installedLauncher() != launcher || !service.OutsideProject(launcher, cfg.workdir, cfg.fileRoot) {
		return refuseLauncher(stderr)
	}
	return restartPlatform(launcher, pinned, minimum, args, cfg.token, stderr)
}

func restartFailed(stderr io.Writer) int {
	_, _ = fmt.Fprintln(stderr, "memoh: cannot restart; run memoh launcher update manually")
	return clikit.ExitUnavailable
}
