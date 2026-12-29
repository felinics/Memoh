// Package filesystem interprets paths in the user's local environment.
package filesystem

import (
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const isWindows = runtime.GOOS == "windows"

// Resolve applies ordered directory bindings and the operation's path using
// the native OS. Do not clean "symlink/.." before the kernel resolves it.
// A working directory does not constrain access to its descendants.
func Resolve(bases []string, path string) (string, error) {
	if len(bases) > 32 {
		return "", fs.ErrInvalid
	}
	var dir string
	for _, base := range bases {
		if base == "" {
			return "", fs.ErrInvalid
		}
		var err error
		dir, err = resolve(dir, base)
		if err != nil {
			return "", err
		}
	}
	return resolve(dir, path)
}

func resolve(base, path string) (string, error) {
	if strings.ContainsRune(path, 0) || len(path) > 4096 {
		return "", fs.ErrInvalid
	}
	if path == "" {
		return base, nil
	}
	if filepath.IsAbs(path) {
		return path, nil
	}
	// Windows drive-relative and root-relative paths depend on hidden drive
	// state and cannot be interpreted relative to an arbitrary binding.
	if isWindows && (filepath.VolumeName(path) != "" || os.IsPathSeparator(path[0])) {
		return "", fs.ErrInvalid
	}
	if base == "" {
		return path, nil
	}
	if os.IsPathSeparator(base[len(base)-1]) {
		return base + path, nil
	}
	return base + string(filepath.Separator) + path, nil
}
