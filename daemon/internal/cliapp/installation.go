package cliapp

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/felinics/memoh/v2/cli/clikit"
	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
)

func refuseInstallation(stderr io.Writer) int {
	_, _ = fmt.Fprintln(stderr, "memoh: install globally via npm first: npm install -g --include=optional --ignore-scripts @felinics/memoh@latest")
	return clikit.ExitConfig
}

// directEntry permits standalone development runs via a regular executable
// path without service registration or background updates.
func directEntry() bool {
	exe, err := trustedpath.Executable()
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

// installedExecutable returns the verified absolute path of the running native
// binary when it resides in a trusted location.
func installedExecutable() string {
	exe, err := trustedpath.Executable()
	if err != nil || !filepath.IsAbs(exe) {
		return ""
	}
	if filepath.Base(exe) != "memoh"+exeSuffix || !trustedpath.TrustedFile(exe, true) {
		return ""
	}
	return exe
}
