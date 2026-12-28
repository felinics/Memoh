package cliapp

import (
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/release"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/service"
)

// Restart only after draining, closing the store and releasing the state lock.
func restart(launcher string, pinned *service.Executable, minimum uint64, args []string, cfg config, stderr io.Writer) int {
	if minimum <= release.Number() || pinned == nil || installedLauncher() != launcher || !service.OutsideProject(launcher, cfg.workdir, cfg.fileRoot) {
		return refuseLauncher(stderr)
	}
	path, err := pinned.ExecutionPath()
	if err != nil {
		return refuseLauncher(stderr)
	}
	argv := []string{launcher, "--minimum-release", strconv.FormatUint(minimum, 10), daemonCmd, daemonRunCmd}
	stdin, err := restartPipe(cfg.token)
	if err == nil {
		defer func() { _ = stdin.Close() }()
		_ = replaceDaemon(path, append(argv, args...), stdin)
	}
	_, _ = fmt.Fprintln(stderr, "memoh-client: cannot restart; run memoh-client update manually")
	return clikit.ExitUnavailable
}

// readCredential has already checked the token and closed the original pipe.
// Its size limit fits in an empty pipe, so no writer must survive exec.
func restartPipe(token string) (*os.File, error) {
	if len(token) == 0 || len(token) > maxCredentialBytes {
		return nil, os.ErrInvalid
	}
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	_, err = w.WriteString(token)
	if closeErr := w.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		_ = r.Close()
		return nil, err
	}
	return r, nil
}
