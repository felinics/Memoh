//go:build linux || darwin

package cliapp

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/service"
	"github.com/felinics/memoh/v2/daemon/memohd/internal/statelock"
)

const requirePinnedLauncher = true

func resolveDirIdentity(dir string) (string, os.FileInfo, bool) {
	if !filepath.IsAbs(dir) {
		return "", nil, false
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", nil, false
	}
	abs, err := filepath.Abs(resolved)
	if err != nil {
		return "", nil, false
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return "", nil, false
	}
	return abs, info, true
}

func ensurePrivateBaseDir(dir string) error {
	info, err := os.Lstat(dir)
	if err == nil {
		if !trustedAncestorDir(filepath.Dir(dir)) {
			return clikit.Configf("pairing config directory parent is not private or trusted")
		}
		return checkBaseDir(dir, info)
	}
	if !os.IsNotExist(err) {
		return clikit.Configf("cannot inspect the pairing config directory")
	}
	parent := dir
	for {
		_, statErr := os.Lstat(parent)
		if !os.IsNotExist(statErr) {
			break
		}
		next := filepath.Dir(parent)
		if next == parent {
			return clikit.Configf("cannot inspect the pairing config directory")
		}
		parent = next
	}
	if !trustedAncestorDir(parent) {
		return clikit.Configf("pairing config directory parent is not private or trusted")
	}
	if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
		return clikit.Configf("cannot create the pairing config directory")
	}
	info, err = os.Lstat(dir)
	if err != nil {
		return clikit.Configf("cannot verify the pairing config directory")
	}
	return checkBaseDir(dir, info)
}

func checkBaseDir(_ string, info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || int(st.Uid) != os.Geteuid() || info.Mode().Perm()&0o022 != 0 {
		return clikit.Configf("pairing config directory must be owned by the current user and not writable by others")
	}
	return nil
}

func trustedAncestorDir(dir string) bool {
	for filepath.IsAbs(dir) {
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			return false
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || (st.Uid != 0 && int(st.Uid) != os.Geteuid()) {
			return false
		}
		if info.Mode().Perm()&0o022 != 0 && info.Mode()&os.ModeSticky == 0 {
			return false
		}
		next := filepath.Dir(dir)
		if next == dir {
			return true
		}
		dir = next
	}
	return false
}

func verifyExclusivePrivateDir(dir string) bool {
	info, err := os.Lstat(dir)
	return err == nil && info.IsDir() && info.Mode().Perm() == 0o700 && statelock.PrivateToUser(dir, info)
}

func handoffPairedDaemon(launcher string, pinned *service.Executable, canonicalArgs []string, cfg config, stderr io.Writer) int {
	if pinned == nil || installedLauncher() != launcher || !service.OutsideProject(launcher, cfg.workdir, "") {
		return refuseLauncher(stderr)
	}
	path, err := pinned.ExecutionPath()
	if err != nil {
		return refuseLauncher(stderr)
	}
	stdin, err := restartPipe(cfg.token)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "memoh-client: cannot start daemon after pairing; check /settings/workspaces and revoke the credential before re-pairing")
		return clikit.ExitUnavailable
	}
	defer func() { _ = stdin.Close() }()
	argv := append([]string{launcher, daemonCmd, daemonRunCmd}, canonicalArgs...)
	_ = replaceDaemonWithEnv(path, argv, stdin, cleanDaemonEnv(os.Environ()))
	_, _ = fmt.Fprintln(stderr, "memoh-client: cannot start daemon after pairing; check /settings/workspaces and revoke the credential before re-pairing")
	return clikit.ExitUnavailable
}

func cleanDaemonEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, entry := range environ {
		key, _, _ := strings.Cut(entry, "=")
		if strings.HasPrefix(strings.ToUpper(key), "MEMOHD_") {
			continue
		}
		out = append(out, entry)
	}
	return out
}
