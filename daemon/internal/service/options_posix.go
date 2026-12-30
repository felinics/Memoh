//go:build linux || darwin

package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/daemon/internal/trustedpath"
)

func validPath(path string) bool {
	return filepath.IsAbs(path) && filepath.Clean(path) == path && utf8.ValidString(path) &&
		strings.IndexFunc(path, unicode.IsControl) < 0 && !credentialWord.MatchString(path)
}

func (r registration) safePaths(launcher string) bool {
	state := r.stateDir
	if state == "" {
		base, err := os.UserConfigDir()
		if err != nil || !filepath.IsAbs(base) {
			return false
		}
		state = filepath.Join(base, "memohd")
	}
	return trustedpath.OutsideProject(launcher, r.workdir, r.fileRoot) && r.outside(filepath.Join(state, "identity"))
}

// The state or service directory may not exist yet. Check its nearest
// existing ancestor before allowing the manager to create anything.
func (r registration) outside(path string) bool {
	for filepath.IsAbs(path) {
		parent := filepath.Dir(path)
		_, err := os.Lstat(parent)
		if !errors.Is(err, os.ErrNotExist) {
			return err == nil && trustedpath.OutsideProject(path, r.workdir, r.fileRoot)
		}
		if parent == path {
			break
		}
		path = parent
	}
	return false
}

func validLauncher(path string) bool {
	return validPath(path) && filepath.Base(path) == "memoh" && trustedpath.TrustedFile(path, true)
}

func trustedDir(dir string) bool { return trustedpath.TrustedDirectory(dir) }
