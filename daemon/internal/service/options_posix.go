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
	return filepath.IsAbs(path) && filepath.Clean(path) == path && path != filepath.Dir(path) &&
		utf8.ValidString(path) && strings.IndexFunc(path, unicode.IsControl) < 0 && !credentialWord.MatchString(path)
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
	return trustedpath.ServicePathAllowed(launcher, r.workdir, r.fileRoot) && r.outside(filepath.Join(state, "identity"))
}

// The state or service directory may not exist yet. Check its nearest
// existing ancestor before allowing the manager to create anything.
func (r registration) outside(target string) bool {
	if !filepath.IsAbs(target) || filepath.Clean(target) != target {
		return false
	}
	ancestor := target
	ascended := false
	for {
		parent := filepath.Dir(ancestor)
		info, err := os.Lstat(parent)
		if !errors.Is(err, os.ErrNotExist) {
			if err != nil || !info.IsDir() {
				return false
			}
			return r.outsideExisting(ancestor, parent, info, ascended)
		}
		if parent == ancestor {
			return false
		}
		ancestor = parent
		ascended = true
	}
}

func (r registration) outsideExisting(ancestor, parent string, parentInfo os.FileInfo, ascended bool) bool {
	workdir := r.workdir
	if workdir == "" && r.fileRoot == "" {
		workdir = "."
	}
	for _, dir := range []string{workdir, r.fileRoot} {
		if dir == "" {
			continue
		}
		if !outsideDir(ancestor, parent, parentInfo, ascended, dir) {
			return false
		}
	}
	return true
}

func outsideDir(ancestor, parent string, parentInfo os.FileInfo, ascended bool, dir string) bool {
	root, err := os.Stat(dir)
	if err != nil || !root.IsDir() {
		return false
	}
	if !trustedpath.IsUserHome(root) {
		return trustedpath.OutsideProject(ancestor, dir, "")
	}
	if os.SameFile(root, parentInfo) {
		return ascended && existingAncestorsAreDirs(parent)
	}
	return trustedpath.ServicePathAllowed(ancestor, dir, "")
}

func existingAncestorsAreDirs(path string) bool {
	for current := path; ; current = filepath.Dir(current) {
		info, err := os.Lstat(current)
		if err != nil || !info.IsDir() {
			return false
		}
		if current == filepath.Dir(current) {
			return true
		}
	}
}

func validLauncher(path string) bool {
	return validPath(path) && filepath.Base(path) == "memoh" && trustedpath.TrustedFile(path, true)
}

func trustedDir(dir string) bool { return trustedpath.TrustedDirectory(dir) }
