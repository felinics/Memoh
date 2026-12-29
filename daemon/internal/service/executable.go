package service

import (
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"

	"github.com/felinics/memoh/v2/daemon/internal/release"
)

// Executable holds the original file across a wait for credentials or a drain.
// Identity catches renames, while the digest catches edits to the same inode.
type Executable struct {
	file   *os.File
	digest string
}

func (e *Executable) Close() {
	_ = e.file.Close()
}

// ExecutionPath is valid only until Close. Never exec the display name.
func (e *Executable) ExecutionPath() (string, error) {
	if e == nil {
		return "", os.ErrInvalid
	}
	info, err := e.file.Stat()
	if err != nil || !info.Mode().IsRegular() || digest(e.file, info) != e.digest {
		return "", os.ErrInvalid
	}
	return release.ExecutionPath(e.file)
}

func digest(f *os.File, info os.FileInfo) string {
	if info.Size() == 0 {
		return ""
	}
	h := sha256.New()
	if _, err := io.CopyN(h, io.NewSectionReader(f, 0, info.Size()), info.Size()); err != nil {
		return ""
	}
	current, err := os.Lstat(f.Name())
	if err != nil || !os.SameFile(info, current) || info.Size() != current.Size() || !info.ModTime().Equal(current.ModTime()) {
		return ""
	}
	return string(h.Sum(nil))
}

// OutsideProject compares the physical directory identities, including when
// an alias or a different spelling of a case-insensitive name is used.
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
