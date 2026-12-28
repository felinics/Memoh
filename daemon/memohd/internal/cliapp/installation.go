package cliapp

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/release"
)

func refuseLauncher(stderr io.Writer) int {
	_, _ = fmt.Fprintln(stderr, "memoh-client: use the launcher in a trusted installation; run memoh-client update manually")
	return clikit.ExitConfig
}

// Direct invocations can run a standalone daemon, never a service or update.
func directEntry() bool {
	exe, err := release.Executable()
	if err != nil || filepath.Base(os.Args[0]) != filepath.Base(exe) {
		return false
	}
	info, err := os.Lstat(exe)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if os.Args[0] == filepath.Base(exe) {
		return true
	}
	name, err := filepath.Abs(os.Args[0])
	return err == nil && name == exe
}

// The running image determines the only possible installation. argv[0] is
// a consistency check, never the source of the path to execute.
func installedLauncher() string {
	exe, err := release.Executable()
	if err != nil {
		return ""
	}
	return launcherFor(exe, os.Args[0], release.Number())
}

func launcherFor(exe, invoked string, number uint64) string {
	if number == 0 || !filepath.IsAbs(exe) {
		return ""
	}
	version := filepath.Dir(exe)
	versions := filepath.Dir(version)
	root := filepath.Dir(versions)
	bin := filepath.Join(root, "bin")
	launcher := filepath.Join(bin, "memoh-client"+exeSuffix)
	if invoked != launcher || exe != filepath.Join(root, "versions", strconv.FormatUint(number, 10), "memoh-client-core"+exeSuffix) {
		return ""
	}
	if !release.TrustedLauncher(launcher) {
		return ""
	}
	for _, name := range []string{root, versions, version, exe, bin, launcher} {
		info, err := os.Lstat(name)
		if err != nil || !trustedEntry(name, info) {
			return ""
		}
		want := os.ModeDir
		if name == exe || name == launcher {
			want = 0 // regular file
		}
		if info.Mode().Type() != want {
			return ""
		}
	}
	return launcher
}
