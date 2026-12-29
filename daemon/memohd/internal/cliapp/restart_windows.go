package cliapp

import (
	"io"
	"os"

	"github.com/felinics/memoh/v2/daemon/internal/release"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/service"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/statelock"
)

const exeSuffix = ".exe"

func trustedEntry(path string, info os.FileInfo) bool {
	return info.Mode()&os.ModeSymlink == 0 && statelock.PrivateToUser(path, info)
}

// Reuse the waiting launcher rather than accumulating a process and a
// version lock for every upgrade. Only the initial pairing spawns a launcher.
func restartPlatform(_ string, pinned *service.Executable, minimum uint64, _ []string, token string, stderr io.Writer) int {
	if !pinned.Valid() || release.RequestRestart(minimum, token) != nil {
		return restartFailed(stderr)
	}
	return release.RestartExit
}

func handoff(pinned *service.Executable, argv []string, stdin *os.File, env []string, stderr io.Writer) int {
	child, err := pinned.StartLauncher(argv, env, stdin)
	if err != nil {
		return refuseLauncher(stderr)
	}
	_ = stdin.Close()
	pinned.Close()
	state, err := child.Wait()
	if err != nil {
		return refuseLauncher(stderr)
	}
	return state.ExitCode()
}
