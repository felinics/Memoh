package release

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

var errUnsafe = errors.New("unsafe or changed client installation")

type store struct {
	root   *os.Root
	dir    *os.Root
	parent os.FileInfo
}

// Local never writes or contacts the publisher. Only an absent installation
// reports os.ErrNotExist; a broken highest release must not expose an older one.
func Local(ctx context.Context, cache string) (Installed, error) {
	return selection(OpenLocal(ctx, cache))
}

func selection(core *os.File, number uint64, err error) (Installed, error) {
	if err != nil {
		return Installed{}, err
	}
	defer func() { _ = core.Close() }()
	return Installed{Path: core.Name(), Number: number}, nil
}

// OpenLocal leaves the verified image open for the launcher. Installed.Path
// describes a selection; it is not an authority to reopen it for execution.
func OpenLocal(ctx context.Context, cache string) (*os.File, uint64, error) {
	s, err := openStore(cache, false)
	if err != nil {
		return nil, 0, err
	}
	defer s.close()
	n, err := s.localHighest(ctx)
	if err != nil {
		return nil, 0, err
	}
	if n == 0 {
		return nil, 0, os.ErrNotExist
	}
	_, core, err := s.openChecked(strconv.FormatUint(n, 10), n)
	return core, n, err
}

// TrustedLauncher checks the private installation and every component that
// could be renamed by another account. The caller checks the allowed name.
func TrustedLauncher(path string) bool {
	bin := filepath.Dir(path)
	if filepath.Base(bin) != "bin" || path != filepath.Clean(path) {
		return false
	}
	if _, err := privateRoot(filepath.Dir(bin), false); err != nil {
		return false
	}
	info, err := os.Lstat(bin)
	if err != nil || !info.IsDir() || !safeMode(bin, info, false) {
		return false
	}
	dir, err := os.OpenRoot(bin)
	if err != nil {
		return false
	}
	defer func() { _ = dir.Close() }()
	f, err := openRegular(dir, filepath.Base(path))
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	file, err := f.Stat()
	return err == nil && matches(dir, ".", info) && safeFile(f, file, true)
}

func openStore(cache string, create bool) (*store, error) {
	info, err := privateRoot(cache, create)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(cache)
	if err != nil {
		return nil, err
	}
	dir, err := openVersions(root, info, create)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	return &store{root: root, dir: dir, parent: info}, nil
}

func openVersions(root *os.Root, info os.FileInfo, create bool) (*os.Root, error) {
	if !matches(root, ".", info) {
		return nil, errUnsafe
	}
	if create {
		if mkdirErr := root.Mkdir(versions, 0o700); mkdirErr != nil && !errors.Is(mkdirErr, os.ErrExist) {
			return nil, mkdirErr
		}
	}
	dir, err := openDir(root, versions)
	if errors.Is(err, os.ErrNotExist) {
		if floor, readErr := installedFloor(root); readErr != nil || floor != 0 {
			return nil, errUnsafe
		}
	}
	return dir, err
}

func privateRoot(cache string, create bool) (os.FileInfo, error) {
	if !filepath.IsAbs(cache) || cache != filepath.Clean(cache) || strings.HasPrefix(filepath.ToSlash(cache), "//") {
		return nil, errUnsafe
	}
	parent := filepath.Dir(cache)
	if !trustedParents(parent) {
		return nil, errUnsafe
	}
	if resolved, err := filepath.EvalSymlinks(parent); err != nil || resolved != parent {
		return nil, errUnsafe
	}
	if create {
		if mkdirErr := os.Mkdir(cache, 0o700); mkdirErr != nil && !errors.Is(mkdirErr, os.ErrExist) {
			return nil, mkdirErr
		}
	}
	info, err := os.Lstat(cache)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || !safeMode(cache, info, true) {
		return nil, errUnsafe
	}
	return info, nil
}

func openDir(parent *os.Root, name string) (*os.Root, error) {
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || !safeMode(filepath.Join(parent.Name(), name), info, false) {
		return nil, errUnsafe
	}
	dir, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	if !matches(dir, ".", info) {
		_ = dir.Close()
		return nil, errUnsafe
	}
	return dir, nil
}

func matches(dir *os.Root, name string, info os.FileInfo) bool {
	now, err := dir.Lstat(name)
	return err == nil && os.SameFile(info, now) && now.Mode() == info.Mode() && safeMode(filepath.Join(dir.Name(), name), now, false)
}

func (s *store) close() {
	_ = s.dir.Close()
	_ = s.root.Close()
}

func (s *store) current() bool {
	parent, err := privateRoot(filepath.Dir(s.dir.Name()), false)
	if err != nil || !os.SameFile(parent, s.parent) {
		return false
	}
	dir, err := os.Lstat(s.dir.Name())
	return err == nil && dir.IsDir() && matches(s.dir, ".", dir)
}

func (s *store) installed(m manifest) Installed {
	return Installed{Path: filepath.Join(s.dir.Name(), strconv.FormatUint(m.Release, 10), binaryName()), Number: m.Release}
}

// Readers only need a stable view of the directory and floor. Once selected,
// a published release is never replaced, and verification pins the image.
func (s *store) localHighest(ctx context.Context) (uint64, error) {
	lock, err := acquire(ctx, s.root, true)
	if err != nil {
		return 0, err
	}
	defer func() { _ = lock.Close() }()
	return s.highest()
}

func (s *store) highest() (uint64, error) {
	highest, err := installedFloor(s.root)
	if err != nil {
		return 0, err
	}
	f, err := s.dir.Open(".")
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(-1)
	if err != nil {
		return 0, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".install-") {
			continue
		}
		digits, hidden := strings.CutPrefix(name, ".")
		if hidden && entry.Type().IsRegular() && strings.Trim(digits, "0123456789") != "" {
			continue
		}
		// A hidden numeric entry is evidence of a release, never a fallback.
		n, parseErr := releaseNumber(digits)
		if parseErr != nil {
			return 0, errUnsafe
		}
		highest = max(highest, n)
	}
	if !s.current() {
		return 0, errUnsafe
	}
	return highest, nil
}

func (s *store) check(name string, number uint64) (manifest, error) {
	m, f, err := s.openChecked(name, number)
	if err == nil {
		_ = f.Close()
	}
	return m, err
}

func (s *store) openChecked(name string, number uint64) (manifest, *os.File, error) {
	dir, err := openDir(s.dir, name)
	if err != nil {
		return manifest{}, nil, errUnsafe
	}
	defer func() { _ = dir.Close() }()
	signed, err := openRegular(dir, manifestFile)
	if err != nil {
		return manifest{}, nil, err
	}
	defer func() { _ = signed.Close() }()
	m, err := installedManifest(signed, number)
	if err != nil {
		return manifest{}, nil, err
	}
	core, err := openRegular(dir, binaryName())
	if err != nil {
		return manifest{}, nil, err
	}
	if err = m.verify(core, io.Discard); err != nil {
		_ = core.Close()
		return manifest{}, nil, err
	}
	info, err := dir.Stat(".")
	if err != nil || !matches(s.dir, name, info) || !s.current() ||
		!unchanged(dir, manifestFile, signed) || !unchanged(dir, binaryName(), core) {
		_ = core.Close()
		return manifest{}, nil, errUnsafe
	}
	return m, core, nil
}

func installedManifest(signed *os.File, number uint64) (manifest, error) {
	key, err := trustKey()
	if err != nil {
		return manifest{}, err
	}
	data, err := io.ReadAll(io.LimitReader(signed, maxManifest+1))
	if err != nil {
		return manifest{}, err
	}
	m, err := verifyManifest(data, key)
	if err != nil || m.Release != number {
		return manifest{}, errors.New("invalid installed client manifest")
	}
	return m, nil
}

func openRegular(dir *os.Root, name string) (*os.File, error) {
	info, err := dir.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || !safeMode(filepath.Join(dir.Name(), name), info, false) {
		return nil, errUnsafe
	}
	f, err := openRead(dir, name)
	if err != nil {
		return nil, errUnsafe
	}
	actual, err := f.Stat()
	if err != nil || !os.SameFile(info, actual) || !safeFile(f, actual, name == binaryName()) {
		_ = f.Close()
		return nil, errUnsafe
	}
	return f, nil
}

func unchanged(dir *os.Root, name string, f *os.File) bool {
	info, err := f.Stat()
	return err == nil && matches(dir, name, info) && safeFile(f, info, name == binaryName())
}
