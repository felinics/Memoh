package trustedpath

import (
	"os"
	"path/filepath"
)

// OutsideProject compares physical directory identities to ensure path is not
// inside workdir or fileRoot, including across aliases and case differences.
func OutsideProject(path, workdir, fileRoot string) bool {
	if workdir == "" && fileRoot == "" {
		workdir = "."
	}
	for _, dir := range []string{workdir, fileRoot} {
		if dir == "" {
			continue
		}
		root, err := os.Stat(dir)
		if err != nil || !root.IsDir() || !filepath.IsAbs(path) {
			return false
		}
		for parent := filepath.Dir(path); ; parent = filepath.Dir(parent) {
			info, err := os.Lstat(parent)
			if err != nil || !info.IsDir() || os.SameFile(root, info) {
				return false
			}
			if parent == filepath.Dir(parent) {
				break
			}
		}
	}
	return true
}
