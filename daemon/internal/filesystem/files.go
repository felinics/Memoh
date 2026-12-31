package filesystem

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/daemon/internal/vault"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

const (
	Stat         Action = "stat"
	StatTarget   Action = "stat_target"
	Read         Action = "read"
	List         Action = "list"
	Write        Action = "write"
	Create       Action = "create"
	Mkdir        Action = "mkdir"
	Rename       Action = "rename"
	Move         Action = "move"
	Remove       Action = "remove"
	RemoveAll    Action = "remove_all"
	Copy         Action = "copy"
	Chmod        Action = "chmod"
	Readlink     Action = "readlink"
	Canonicalize Action = "canonicalize"
	ApplyPatch   Action = "apply_patch"
	MaxBytes            = 1 << 20
	maxEntries          = 4096
)

var (
	ErrLimit    = errors.New("filesystem: request limit exceeded")
	ErrConflict = errors.New("filesystem: file or directory changed")
	ErrUnknown  = errors.New("filesystem: outcome unknown")
)

// Action identifies a target-side file operation.
type Action string

type Request struct {
	Action                    Action
	Directories               []string
	Path, Destination, Cursor string
	Mode                      fs.FileMode
	Data                      []byte
	Offset                    int64
	Limit                     int32
}

type Entry struct {
	Name    string
	Mode    fs.FileMode
	Size    int64
	ModTime time.Time
}

type Result struct {
	Data                       []byte
	Info                       Entry
	Entries                    []Entry
	Revision, NextCursor, Path string
	Patch                      *patch.Result
}

// Files pins the authorized directory and serializes daemon operations.
// External writers can still race a replacement.
type Files struct {
	root        *os.Root
	base        string
	alias       string
	cwd         string
	cwdInfo     fs.FileInfo
	state       string
	profile     string
	privateDirs []string
	private     *privateBoundary
	baseRel     []string
	homeDir     func() (string, error)
	gate        chan struct{}
}

// Open keeps private state, profiles, credentials, and configured private
// directories protected from the project. When base is the current user's
// physical home directory, those protected paths may live strictly beneath it
// and remain inaccessible through file operations.
func Open(base, state, workdir, profile string, privateDirs ...string) (*Files, error) {
	path, initial, err := physicalDirectory(base)
	if err != nil {
		return nil, err
	}
	if isSystemRoot(path) {
		return nil, fs.ErrPermission
	}
	var boundary *privateBoundary
	if homePath, rawHome, homeInfo, isHome := matchHomeDir(path, initial, os.UserHomeDir); isHome {
		boundary, err = openHomeBoundary(homePath, rawHome, homeInfo, state, profile, privateDirs)
	} else {
		err = excludeNonHomeBoundary(path, initial, state, profile, privateDirs)
	}
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	pinned, err := root.Stat(".")
	if err != nil || !os.SameFile(pinned, initial) {
		_ = root.Close()
		return nil, fs.ErrPermission
	}
	if err = boundary.checkRoot(pinned); err != nil {
		_ = root.Close()
		return nil, err
	}
	f := &Files{
		root:        root,
		base:        path,
		state:       state,
		profile:     profile,
		privateDirs: slices.Clone(privateDirs),
		private:     boundary,
		homeDir:     os.UserHomeDir,
		gate:        make(chan struct{}, 1),
	}
	// Support absolute paths through an alias only while it names the same root.
	if abs, absErr := filepath.Abs(base); absErr == nil && abs != path && f.checkRoot(abs) == nil {
		f.alias = abs
	}
	cwd, cwdInfo, err := resolveInitialWorkdir(path, workdir, boundary)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	f.cwd, f.cwdInfo = cwd, cwdInfo
	return f, nil
}

func openHomeBoundary(homePath, rawHome string, homeInfo fs.FileInfo, state, profile string, privateDirs []string) (*privateBoundary, error) {
	credDir, credErr := vault.FileDirectory()
	if credErr != nil {
		return nil, credErr
	}
	return newPrivateBoundary(homePath, rawHome, homeInfo, state, profile, privateDirs, credDir)
}

func excludeNonHomeBoundary(path string, initial fs.FileInfo, state, profile string, privateDirs []string) error {
	if err := excludePrivate(path, initial, state, profile); err != nil {
		return err
	}
	return excludeAdditionalPaths(path, initial, privateDirs)
}

func resolveInitialWorkdir(base, workdir string, boundary *privateBoundary) (string, fs.FileInfo, error) {
	if workdir == "" {
		return base, nil, nil
	}
	resolved, info, err := physicalDirectory(workdir)
	if err != nil || isSystemRoot(resolved) || !under(resolved, base) {
		return "", nil, fs.ErrPermission
	}
	if boundary != nil {
		rel, ok := relativeParts(resolved, base)
		if !ok || boundary.relationParts(rel) == relationProtected || boundary.matchesInfo(info) {
			return "", nil, fs.ErrPermission
		}
	}
	return resolved, info, nil
}

// WorkingDirectory resolves an explicit initial directory on the target.
func WorkingDirectory(name string) (string, error) {
	dir, _, err := physicalDirectory(name)
	if err != nil {
		return "", err
	}
	if isSystemRoot(dir) {
		return "", fs.ErrPermission
	}
	return dir, nil
}

func physicalDirectory(name string) (string, fs.FileInfo, error) {
	initial, err := os.Stat(name)
	if err != nil {
		return "", nil, err
	}
	if !initial.IsDir() {
		return "", nil, fs.ErrInvalid
	}
	// Do not let Abs clean a symlink followed by a parent component.
	resolved, err := filepath.EvalSymlinks(name)
	if err != nil {
		return "", nil, err
	}
	path, err := filepath.Abs(resolved)
	if err != nil {
		return "", nil, err
	}
	// EvalSymlinks can leave a Windows junction in the path. Walking its
	// textual parents would then miss the target's state directory.
	if isWindows {
		for dir := path; ; dir = filepath.Dir(dir) {
			info, statErr := os.Lstat(dir)
			if statErr != nil {
				return "", nil, statErr
			}
			if info.Mode().Type() != fs.ModeDir {
				return "", nil, fs.ErrPermission
			}
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	current, err := os.Stat(path)
	if err != nil || !os.SameFile(initial, current) {
		return "", nil, fs.ErrPermission
	}
	return path, initial, nil
}

// CheckCredentialBoundary rejects unsafe roots before spending an enrollment
// token or registering a service. Open checks again against the actual root.
func CheckCredentialBoundary(root string) error {
	if root == "" {
		return nil
	}
	path, info, err := physicalDirectory(root)
	if err != nil {
		return err
	}
	if isSystemRoot(path) {
		return fs.ErrPermission
	}
	dir, err := vault.FileDirectory()
	if err != nil || dir == "" {
		return err
	}
	if homePath, _, _, isHome := matchHomeDir(path, info, os.UserHomeDir); isHome {
		resolved, resolveErr := resolveProtectedTargets(dir, true, false)
		if resolveErr != nil {
			return resolveErr
		}
		for _, rp := range resolved {
			if rejectErr := rejectIfContainsHome(rp, homePath); rejectErr != nil {
				return rejectErr
			}
		}
		return nil
	}
	return excludeCredentials(dir, path, info)
}

// CheckPrivateDirBoundary rejects roots that overlap configured private
// directories before spending an enrollment token or registering a service.
// When root is the current user's physical home directory, privateDirs may
// live strictly beneath it. Open checks again against the actual root.
func CheckPrivateDirBoundary(root string, privateDirs ...string) error {
	if root == "" {
		return nil
	}
	path, initial, err := physicalDirectory(root)
	if err != nil {
		return err
	}
	if isSystemRoot(path) {
		return fs.ErrPermission
	}
	if homePath, rawHome, homeInfo, isHome := matchHomeDir(path, initial, os.UserHomeDir); isHome {
		_, err = newPrivateBoundary(homePath, rawHome, homeInfo, "", "", privateDirs, "")
		return err
	}
	return excludeAdditionalPaths(path, initial, privateDirs)
}

func excludePrivate(base string, project fs.FileInfo, state, profile string) error {
	if err := excludeState(state, base, project); err != nil {
		return err
	}
	if err := excludeProfile(profile, project); err != nil {
		return err
	}
	dir, err := vault.FileDirectory()
	if err != nil || dir == "" {
		return err
	}
	return excludeCredentials(dir, base, project)
}

func excludeCredentials(dir, base string, project fs.FileInfo) error {
	err := excludeState(dir, base, project)
	if errors.Is(err, fs.ErrNotExist) {
		// Setup checks the project before creating the credential directory.
		return excludeParent(dir, project)
	}
	return err
}

func excludeState(state, base string, project fs.FileInfo) error {
	if state == "" {
		return nil
	}
	private, info, err := physicalDirectory(state)
	if err != nil {
		return err
	}
	if err = outside(base, info); err != nil {
		return err
	}
	return outside(private, project)
}

// Also protect a future path whose parent directories do not yet exist.
func excludeParent(name string, project fs.FileInfo) error {
	for dir := filepath.Dir(name); ; dir = filepath.Dir(dir) {
		resolved, _, err := physicalDirectory(dir)
		if errors.Is(err, fs.ErrNotExist) && filepath.Dir(dir) != dir {
			continue
		}
		if err != nil {
			return err
		}
		return outside(resolved, project)
	}
}

// Protect the configured name (including a future profile) and the actual
// file when the profile is a symlink. Neither has to live in the state dir.
func excludeProfile(name string, project fs.FileInfo) error {
	if name == "" {
		return nil
	}
	if err := excludeParent(name, project); err != nil {
		return err
	}
	info, err := os.Lstat(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || info.Mode()&fs.ModeSymlink == 0 {
		return err
	}
	resolved, err := filepath.EvalSymlinks(name)
	if err != nil {
		return err
	}
	path, _, err := physicalDirectory(filepath.Dir(resolved))
	if err != nil {
		return err
	}
	return outside(path, project)
}

// Compare directory identities, including on case-insensitive volumes.
func outside(path string, excluded fs.FileInfo) error {
	for {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		if os.SameFile(info, excluded) {
			return fs.ErrPermission
		}
		parent := filepath.Dir(path)
		if parent == path {
			return nil
		}
		path = parent
	}
}

// Base refuses a replaced project before resolving a command or file path.
func (f *Files) Base() (string, error) {
	if err := f.checkBase(); err != nil {
		return "", fs.ErrPermission
	}
	return f.cwd, nil
}

func (f *Files) Close() error { return f.root.Close() }

// Do executes one bounded request. A canceled waiter cannot later start a write.
func (f *Files) Do(ctx context.Context, r Request) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if len(r.Data) > MaxBytes || r.Limit > MaxBytes || len(r.Cursor) > 96 {
		return Result{}, ErrLimit
	}
	if r.Offset < 0 || r.Limit < 0 || r.Mode != r.Mode.Perm() {
		return Result{}, fs.ErrInvalid
	}
	if r.Action == ApplyPatch {
		return f.applyPatch(ctx, r)
	}
	if strings.HasPrefix(r.Path, "~/") {
		return f.doUserContext(ctx, r)
	}
	if err := f.acquire(ctx); err != nil {
		return Result{}, err
	}
	defer func() { <-f.gate }()
	if _, err := f.Base(); err != nil {
		return Result{}, err
	}
	name, err := f.local(r.Directories, r.Path)
	if err != nil {
		return Result{}, err
	}
	return f.execute(ctx, name, r)
}

// Keep identity changes distinct from access failures when rechecking a queued patch.
func (f *Files) checkBase() error {
	if err := f.checkRoot(f.base); err != nil {
		return err
	}
	if f.cwdInfo == nil {
		return nil
	}
	now, info, err := physicalDirectory(f.cwd)
	if errors.Is(err, fs.ErrInvalid) {
		return ErrConflict
	}
	if err != nil {
		return err
	}
	if now != f.cwd || !os.SameFile(info, f.cwdInfo) {
		return ErrConflict
	}
	return nil
}

func (f *Files) acquire(ctx context.Context) error {
	select {
	case f.gate <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-f.gate
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *Files) checkRoot(name string) error {
	pinned, err := f.root.Stat(".")
	if err != nil {
		return err
	}
	if err = f.private.checkRoot(pinned); err != nil {
		return ErrConflict
	}
	actual, err := os.Stat(name)
	if err != nil {
		return err
	}
	if !os.SameFile(pinned, actual) {
		return ErrConflict
	}
	return nil
}

func under(path, base string) bool {
	if base == "" || len(path) < len(base) {
		return false
	}
	prefix := path[:len(base)]
	if prefix != base && (!isWindows || !strings.EqualFold(prefix, base)) {
		return false
	}
	return len(path) == len(base) || os.IsPathSeparator(path[len(base)]) || os.IsPathSeparator(base[len(base)-1])
}

// Resolve bindings on the target. Preserve component order for os.Root, in
// particular when a symbolic link is followed by a parent component.
func (f *Files) local(dirs []string, path string) (string, error) {
	if path == "" || !utf8.ValidString(path) {
		return "", fs.ErrInvalid
	}
	name, err := Resolve(dirs, path)
	if err != nil || len(name) > 4096 {
		return "", fs.ErrInvalid
	}
	if !filepath.IsAbs(name) && f.cwd != f.base {
		name, err = resolve(f.cwd, name)
		if err != nil {
			return "", err
		}
	}
	name = filepath.FromSlash(name)
	if filepath.IsAbs(name) {
		base := f.base
		if !under(name, base) {
			if !under(name, f.alias) || f.checkRoot(f.alias) != nil {
				return "", fs.ErrPermission
			}
			base = f.alias
		}
		rest := name[len(base):]
		name = strings.TrimLeft(rest, string(filepath.Separator))
		if name == "" {
			name = "."
		}
	}
	if !filepath.IsLocal(name) {
		return "", fs.ErrPermission
	}
	if !canonicalComponents(name) {
		return "", fs.ErrInvalid
	}
	return name, nil
}

// Win32 normalizes trailing dots and spaces and interprets colons as alternate
// data streams, while handle-relative NT operations can address them literally.
// Use one spelling for preflight, write and rename.
func canonicalComponents(name string) bool {
	if !isWindows {
		return true
	}
	for part := range strings.SplitSeq(name, string(filepath.Separator)) {
		if strings.ContainsRune(part, ':') {
			return false
		}
		if part != "." && part != ".." && strings.TrimRight(part, ". ") != part {
			return false
		}
	}
	return true
}

func entry(i fs.FileInfo) Entry {
	return Entry{Name: i.Name(), Size: i.Size(), Mode: i.Mode(), ModTime: i.ModTime()}
}

func (f *Files) execute(ctx context.Context, name string, r Request) (Result, error) {
	mode, ok := actionAccessMode(r.Action)
	if !ok {
		return Result{}, errors.ErrUnsupported
	}
	rel, checkedInfo, err := f.private.checkAccess(f.root, f.baseRel, name, mode)
	if err != nil {
		return Result{}, err
	}
	if mode == accessMutate {
		return Result{}, f.executeMutate(ctx, name, r)
	}
	return f.executeRead(ctx, name, rel, checkedInfo, r)
}

func (f *Files) executeRead(ctx context.Context, name string, rel []string, checkedInfo fs.FileInfo, r Request) (Result, error) {
	switch r.Action {
	case Stat, StatTarget:
		return f.stat(name, r.Action == StatTarget)
	case Read:
		return f.readChecked(name, r.Offset, r.Limit)
	case List:
		return f.list(name, rel, checkedInfo, int(r.Limit), r.Cursor)
	case Readlink:
		return f.readlink(name)
	case Canonicalize:
		return f.canonicalize(name)
	case Copy:
		return Result{}, f.transfer(ctx, name, r)
	default:
		return Result{}, errors.ErrUnsupported
	}
}

func (f *Files) executeMutate(ctx context.Context, name string, r Request) error {
	switch r.Action {
	case Mkdir:
		return f.mkdirAll(name, r.Mode)
	case Write, Create:
		return f.write(ctx, name, r)
	case Rename, Move:
		return f.transfer(ctx, name, r)
	case Remove, RemoveAll:
		return f.remove(name, r.Action == RemoveAll)
	case Chmod:
		return f.chmodFile(name, r.Mode)
	default:
		return errors.ErrUnsupported
	}
}

func (f *Files) readlink(name string) (Result, error) {
	dst, err := f.root.Readlink(name)
	if !utf8.ValidString(dst) {
		return Result{}, fs.ErrInvalid
	}
	return Result{Path: dst}, err
}

func (f *Files) canonicalize(name string) (Result, error) {
	dst, err := f.canonical(name)
	if err != nil {
		return Result{}, err
	}
	if err = f.private.checkCanonical(dst); err != nil {
		return Result{}, err
	}
	return Result{Path: dst}, nil
}

func actionAccessMode(action Action) (accessMode, bool) {
	switch action {
	case Stat:
		return accessStat, true
	case StatTarget:
		return accessStatLink, true
	case Read, Copy:
		return accessRead, true
	case List:
		return accessList, true
	case Readlink:
		return accessReadlink, true
	case Canonicalize:
		return accessCanon, true
	case Mkdir, Write, Create, Rename, Move, Remove, RemoveAll, Chmod:
		return accessMutate, true
	default:
		return 0, false
	}
}

func (f *Files) readChecked(name string, offset int64, limit int32) (Result, error) {
	return readWithBoundary(f.root, name, offset, limit, f.private)
}

func (f *Files) stat(name string, follow bool) (Result, error) {
	stat := f.root.Lstat
	if follow {
		stat = f.root.Stat
	}
	info, err := stat(name)
	if err != nil {
		return Result{}, err
	}
	if f.private.matchesInfo(info) {
		return Result{}, fs.ErrPermission
	}
	return Result{Info: entry(info)}, nil
}

func (f *Files) transfer(ctx context.Context, name string, r Request) error {
	dest, err := f.local(r.Directories, r.Destination)
	if err != nil {
		return err
	}
	if _, _, err = f.private.checkAccess(f.root, f.baseRel, dest, accessMutate); err != nil {
		return err
	}
	if r.Action == Copy {
		parent, leaf, parentRel, pErr := f.parentOf(name, false)
		if pErr != nil {
			return pErr
		}
		defer func() { _ = parent.Close() }()
		if err = f.checkParentAndLeaf(parent, parentRel, leaf, accessRead); err != nil {
			return err
		}
		src, readErr := readWithBoundary(parent, leaf, 0, 0, f.private)
		if readErr != nil {
			return readErr
		}
		return f.write(ctx, dest, Request{Action: Create, Data: src.Data, Mode: src.Info.Mode.Perm()})
	}
	return f.rename(name, dest, r.Action == Move)
}

func (f *Files) remove(name string, recursive bool) error {
	parent, leaf, parentRel, err := f.parentOf(name, false)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	if err = f.checkParentAndLeaf(parent, parentRel, leaf, accessMutate); err != nil {
		return err
	}
	if !recursive {
		return parent.Remove(leaf)
	}
	if err = parent.RemoveAll(leaf); err != nil {
		return errors.Join(ErrUnknown, err)
	}
	return nil
}

func (f *Files) chmodFile(name string, mode fs.FileMode) error {
	parent, leaf, parentRel, err := f.parentOf(name, false)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	if err = f.checkParentAndLeaf(parent, parentRel, leaf, accessMutate); err != nil {
		return err
	}
	return chmodAt(parent, leaf, mode)
}

func chmod(root *os.Root, name string, mode fs.FileMode) error {
	parent, leaf, err := parentOf(root, name, false)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	return chmodAt(parent, leaf, mode)
}

func chmodAt(parent *os.Root, leaf string, mode fs.FileMode) error {
	file, _, err := openRegular(parent, leaf)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if isWindows {
		return errors.ErrUnsupported
	}
	return file.Chmod(mode)
}

func (f *Files) parentOf(path string, create bool) (*os.Root, string, []string, error) {
	dir, name := filepath.Split(path)
	if name == "" || name == "." || name == ".." {
		return nil, "", nil, fs.ErrInvalid
	}
	parent, parentRel, err := editParentChecked(f.root, dir, create, 0o755, f.private, f.baseRel)
	return parent, name, parentRel, err
}

func (f *Files) checkParentAndLeaf(parent *os.Root, parentRel []string, leaf string, mode accessMode) error {
	if f.private == nil {
		return nil
	}
	parentInfo, err := parent.Stat(".")
	if err != nil {
		return err
	}
	if err = f.private.checkDir(parentRel, parentInfo); err != nil {
		return err
	}
	leafRel := append(slices.Clone(parentRel), leaf)
	relation := f.private.relationParts(leafRel)
	if relation == relationProtected || (mode == accessMutate && relation == relationAncestor) {
		return fs.ErrPermission
	}
	leafInfo, statErr := parent.Lstat(leaf)
	if statErr != nil {
		if errors.Is(statErr, fs.ErrNotExist) {
			return nil
		}
		return statErr
	}
	if f.private.matchesInfo(leafInfo) {
		return fs.ErrPermission
	}
	if isLinkType(leafInfo.Mode()) {
		_, _, err = f.private.checkAccess(f.root, f.baseRel, joinFromDepth(leafRel, len(f.baseRel)), mode)
		return err
	}
	return nil
}

func parentOf(root *os.Root, path string, create bool) (*os.Root, string, error) {
	dir, name := filepath.Split(path)
	if name == "" || name == "." || name == ".." {
		return nil, "", fs.ErrInvalid
	}
	parent, _, err := editParentChecked(root, dir, create, 0o755, nil, nil)
	return parent, name, err
}

func openRegular(root *os.Root, name string) (*os.File, fs.FileInfo, error) {
	i, err := root.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !i.Mode().IsRegular() {
		return nil, nil, errors.ErrUnsupported
	}
	file, err := root.OpenFile(name, os.O_RDONLY|nonblock, 0)
	if err != nil {
		return nil, nil, err
	}
	current, err := file.Stat()
	if err != nil || !current.Mode().IsRegular() || !os.SameFile(i, current) {
		_ = file.Close()
		return nil, nil, ErrConflict
	}
	if _, ok := fileIdentity(file, current); !ok {
		_ = file.Close()
		return nil, nil, fs.ErrPermission
	}
	return file, current, nil
}

// Every range identifies the entire file, not just the returned bytes.
func rangeRevision(id string, info fs.FileInfo, data []byte) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%s:%o:", id, info.Mode().Perm())
	_, _ = h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

func readWithBoundary(root *os.Root, name string, offset int64, limit int32, private *privateBoundary) (Result, error) {
	file, i, err := openRegular(root, name)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = file.Close() }()
	if private.matchesInfo(i) {
		return Result{}, fs.ErrPermission
	}
	if i.Size() > MaxBytes {
		return Result{}, ErrLimit
	}
	data, err := io.ReadAll(io.LimitReader(file, MaxBytes+1))
	if err != nil {
		return Result{}, err
	}
	if len(data) > MaxBytes {
		return Result{}, ErrLimit
	}
	after, err := file.Stat()
	if err != nil || int64(len(data)) != i.Size() || after.Size() != i.Size() || after.Mode() != i.Mode() || !after.ModTime().Equal(i.ModTime()) {
		return Result{}, ErrConflict
	}
	if private.matchesInfo(after) {
		return Result{}, fs.ErrPermission
	}
	if offset > int64(len(data)) {
		return Result{}, fs.ErrInvalid
	}
	id, ok := fileIdentity(file, after)
	if !ok {
		return Result{}, ErrConflict
	}
	result := Result{Info: entry(i), Data: data[offset:]}
	if limit > 0 {
		result.Revision = rangeRevision(id, after, data)
		result.Data = result.Data[:min(len(result.Data), int(limit))]
	}
	return result, nil
}

// Replacement data remains private until the identity and permissions have
// been rechecked. For a new file the OS applies its umask to the requested mode.
func (r Request) writeMode(old fs.FileInfo, statErr error) (fs.FileMode, error) {
	switch {
	case errors.Is(statErr, fs.ErrNotExist):
		return r.Mode.Perm(), nil
	case statErr != nil:
		return 0, statErr
	case r.Action == Create:
		return 0, fs.ErrExist
	case !old.Mode().IsRegular():
		return 0, errors.ErrUnsupported
	default:
		return 0o600, nil
	}
}

func (f *Files) write(ctx context.Context, path string, r Request) error {
	parent, name, parentRel, err := f.parentOf(path, true)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	if err = f.checkParentAndLeaf(parent, parentRel, name, accessMutate); err != nil {
		return err
	}
	old, statErr := parent.Lstat(name)
	mode, err := r.writeMode(old, statErr)
	if err != nil {
		return err
	}
	tmp := ".memoh-" + rand.Text()
	file, err := parent.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Remove(tmp) }()
	err = r.stage(ctx, file, parent, name, old)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err = f.checkParentAndLeaf(parent, parentRel, name, accessMutate); err != nil {
		return err
	}
	if r.Action == Create {
		return parent.Link(tmp, name)
	}
	return parent.Rename(tmp, name)
}

func (r Request) stage(ctx context.Context, file *os.File, parent *os.Root, name string, old fs.FileInfo) error {
	if _, err := file.Write(r.Data); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if old != nil {
		now, err := parent.Lstat(name)
		if err != nil || !os.SameFile(old, now) || now.Mode() != old.Mode() {
			return ErrConflict
		}
		if !isWindows {
			if err = file.Chmod(old.Mode().Perm()); err != nil {
				return err
			}
		}
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if _, ok := fileIdentity(file, info); !ok {
		return ErrConflict
	}
	return nil
}

func (f *Files) rename(src, dst string, exclusive bool) error {
	from, name, fromRel, err := f.parentOf(src, false)
	if err != nil {
		return err
	}
	defer func() { _ = from.Close() }()
	to, target, toRel, err := f.parentOf(dst, false)
	if err != nil {
		return err
	}
	defer func() { _ = to.Close() }()
	if err = f.checkParentAndLeaf(from, fromRel, name, accessMutate); err != nil {
		return err
	}
	if err = f.checkParentAndLeaf(to, toRel, target, accessMutate); err != nil {
		return err
	}
	a, err := from.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = a.Close() }()
	b, err := to.Open(".")
	if err != nil {
		return err
	}
	defer func() { _ = b.Close() }()
	return renamePinned(a, name, b, target, exclusive)
}

func (f *Files) list(name string, dirRel []string, checkedInfo fs.FileInfo, limit int, cursor string) (Result, error) {
	dir, err := f.openCheckedDir(name, dirRel, checkedInfo)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = dir.Close() }()
	items, err := dir.ReadDir(maxEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return Result{}, err
	}
	if len(items) > maxEntries || limit > maxEntries {
		return Result{}, ErrLimit
	}
	entries, version, err := directorySnapshot(name, f.filterEntries(dirRel, items))
	if err != nil {
		return Result{}, err
	}
	start, err := pageStart(cursor, version, len(entries))
	if err != nil {
		return Result{}, err
	}
	end := len(entries)
	if limit > 0 {
		end = min(end, start+limit)
	}
	result := Result{Entries: entries[start:end]}
	if end < len(entries) {
		result.NextCursor = version + ":" + strconv.Itoa(end)
	}
	return result, nil
}

func (f *Files) openCheckedDir(name string, dirRel []string, checkedInfo fs.FileInfo) (*os.File, error) {
	info, err := f.root.Stat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fs.ErrInvalid
	}
	if err = f.checkListedDir(dirRel, info, checkedInfo); err != nil {
		return nil, err
	}
	dir, err := f.root.OpenFile(name, os.O_RDONLY|nonblock, 0)
	if err != nil {
		return nil, err
	}
	if f.private == nil {
		return dir, nil
	}
	opened, statErr := dir.Stat()
	if statErr != nil || !os.SameFile(info, opened) {
		_ = dir.Close()
		return nil, ErrConflict
	}
	if err = f.private.checkDir(dirRel, opened); err != nil {
		_ = dir.Close()
		return nil, err
	}
	return dir, nil
}

func (f *Files) checkListedDir(dirRel []string, info, checkedInfo fs.FileInfo) error {
	if f.private == nil {
		return nil
	}
	if checkedInfo != nil && !os.SameFile(info, checkedInfo) {
		return ErrConflict
	}
	return f.private.checkDir(dirRel, info)
}

func (f *Files) filterEntries(dirRel []string, items []fs.DirEntry) []fs.DirEntry {
	if f.private == nil {
		return items
	}
	filtered := make([]fs.DirEntry, 0, len(items))
	for _, item := range items {
		if !f.private.shouldHide(f.root, len(f.baseRel), dirRel, item) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func pageStart(cursor, version string, count int) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	v, index, ok := strings.Cut(cursor, ":")
	start, err := strconv.Atoi(index)
	if !ok || err != nil || start < 0 || len(v) != len(version) {
		return 0, fs.ErrInvalid
	}
	if v != version {
		return 0, ErrConflict
	}
	if start > count {
		return 0, fs.ErrInvalid
	}
	return start, nil
}

// A cursor belongs to the exact ordered listing, including metadata, even
// when the requested page contains only a fraction of the entries.
func directorySnapshot(name string, items []fs.DirEntry) ([]Entry, string, error) {
	slices.SortFunc(items, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	hash := sha256.New()
	_, _ = fmt.Fprintf(hash, "%s\x00", name)
	all := make([]Entry, 0, len(items))
	size := 0
	for _, item := range items {
		if !utf8.ValidString(item.Name()) {
			return nil, "", fs.ErrInvalid
		}
		info, err := item.Info()
		if err != nil {
			return nil, "", err
		}
		size += len(item.Name()) + 48
		if size > MaxBytes {
			return nil, "", ErrLimit
		}
		all = append(all, entry(info))
		_, _ = fmt.Fprintf(hash, "%s\x00%d:%d:%d\x00", info.Name(), info.Mode(), info.Size(), info.ModTime().UnixNano())
	}
	return all, hex.EncodeToString(hash.Sum(nil)), nil
}

// Resolve symlink components in the target namespace. The returned path is
// descriptive only. Every subsequent operation must still go through os.Root.
func (f *Files) canonical(name string) (string, error) {
	if _, err := f.root.Stat(name); err != nil {
		return "", err
	}
	todo := strings.Split(name, string(filepath.Separator))
	var parts []string
	for links := 0; len(todo) > 0; {
		part := todo[0]
		todo = todo[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			if len(parts) == 0 {
				return "", fs.ErrPermission
			}
			parts = parts[:len(parts)-1]
			continue
		}
		next := filepath.Join(append(parts, part)...)
		info, err := f.root.Lstat(next)
		if err != nil {
			return "", err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			parts = append(parts, part)
			continue
		}
		links++
		target, err := f.linkComponents(next, links)
		if err != nil {
			return "", err
		}
		todo = append(target, todo...)
	}
	return filepath.Join(f.base, filepath.Join(parts...)), nil
}

func (f *Files) linkComponents(name string, depth int) ([]string, error) {
	if depth > 40 {
		return nil, fs.ErrInvalid
	}
	target, err := f.root.Readlink(name)
	if err != nil {
		return nil, err
	}
	if filepath.IsAbs(target) {
		return nil, fs.ErrPermission
	}
	return strings.Split(filepath.FromSlash(target), string(filepath.Separator)), nil
}
