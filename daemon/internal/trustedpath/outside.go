package trustedpath

import (
	"errors"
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

// IsUserHome reports whether info identifies the current user's physical home
// directory, excluding filesystem roots and any lookup failure.
func IsUserHome(info os.FileInfo) bool {
	if info == nil || !info.IsDir() {
		return false
	}
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return false
	}
	homeInfo, ok := physicalNonRootDir(home)
	return ok && os.SameFile(homeInfo, info)
}

// ServicePathAllowed reports whether a service file path may coexist with
// workdir and fileRoot. Non-home directories must never contain path; when a
// directory is the current user's physical home directory, path is allowed
// only inside a strict subdirectory of home and every ancestor up to the
// filesystem root must pass Lstat as a directory.
func ServicePathAllowed(path, workdir, fileRoot string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	if workdir == "" && fileRoot == "" {
		workdir = "."
	}
	for _, dir := range []string{workdir, fileRoot} {
		if dir == "" {
			continue
		}
		if !servicePathAllowedForDir(path, dir) {
			return false
		}
	}
	return true
}

func servicePathAllowedForDir(path, dir string) bool {
	root, ok := physicalNonRootDir(dir)
	if !ok {
		return false
	}
	if pathInfo, err := os.Lstat(path); err == nil {
		if os.SameFile(root, pathInfo) {
			return false
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return false
	}
	homeAllowed := IsUserHome(root)
	directParent := filepath.Dir(path)
	for parent := directParent; ; parent = filepath.Dir(parent) {
		info, err := os.Lstat(parent)
		if err != nil || !info.IsDir() {
			return false
		}
		if os.SameFile(root, info) && (!homeAllowed || parent == directParent) {
			return false
		}
		if parent == filepath.Dir(parent) {
			return true
		}
	}
}

func physicalNonRootDir(dir string) (os.FileInfo, bool) {
	root, err := os.Stat(dir)
	if err != nil || !root.IsDir() {
		return nil, false
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, false
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, false
	}
	cleaned := filepath.Clean(resolved)
	if !filepath.IsAbs(cleaned) || cleaned == filepath.Dir(cleaned) {
		return nil, false
	}
	info, err := os.Lstat(cleaned)
	if err != nil || !info.IsDir() || !os.SameFile(root, info) {
		return nil, false
	}
	return info, true
}
