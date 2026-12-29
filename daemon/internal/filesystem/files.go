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
	root    *os.Root
	base    string
	alias   string
	cwd     string
	cwdInfo fs.FileInfo
	state   string
	profile string
	homeDir func() (string, error)
	gate    chan struct{}
}

// Open keeps both the private state and the configuration file out of the
// project. The command directory is also the origin for relative file paths.
func Open(base, state, workdir, profile string) (*Files, error) {
	path, initial, err := physicalDirectory(base)
	if err != nil {
		return nil, err
	}
	if err = excludePrivate(path, initial, state, profile); err != nil {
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
	f := &Files{
		root:    root,
		base:    path,
		state:   state,
		profile: profile,
		homeDir: os.UserHomeDir,
		gate:    make(chan struct{}, 1),
	}
	// Support absolute paths through an alias only while it names the same root.
	if abs, err := filepath.Abs(base); err == nil && abs != path && f.checkRoot(abs) == nil {
		f.alias = abs
	}
	f.cwd = path
	if workdir != "" {
		resolved, info, dirErr := physicalDirectory(workdir)
		if dirErr != nil || !under(resolved, path) {
			_ = root.Close()
			return nil, fs.ErrPermission
		}
		f.cwd, f.cwdInfo = resolved, info
	}
	return f, nil
}

// WorkingDirectory resolves an explicit initial directory on the target.
func WorkingDirectory(name string) (string, error) {
	dir, _, err := physicalDirectory(name)
	return dir, err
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
	dir, err := vault.FileDirectory()
	if err != nil || dir == "" {
		return err
	}
	path, info, err := physicalDirectory(root)
	if err != nil {
		return err
	}
	return excludeCredentials(dir, path, info)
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

// Win32 normalizes trailing dots and spaces, while handle-relative NT operations
// can address them literally. Use one spelling for preflight, write and rename.
func canonicalComponents(name string) bool {
	if !isWindows {
		return true
	}
	for part := range strings.SplitSeq(name, string(filepath.Separator)) {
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
	switch r.Action {
	case Stat, StatTarget:
		return f.stat(name, r.Action == StatTarget)
	case Read:
		return read(f.root, name, r.Offset, r.Limit)
	case List:
		return f.list(name, int(r.Limit), r.Cursor)
	case Readlink:
		dst, err := f.root.Readlink(name)
		if !utf8.ValidString(dst) {
			return Result{}, fs.ErrInvalid
		}
		return Result{Path: dst}, err
	case Canonicalize:
		dst, err := f.canonical(name)
		return Result{Path: dst}, err
	case Mkdir:
		return Result{}, mkdirAll(f.root, name, r.Mode)
	case Write, Create:
		return Result{}, f.write(ctx, name, r)
	case Rename, Move, Copy:
		return Result{}, f.transfer(ctx, name, r)
	case Remove, RemoveAll:
		return Result{}, f.remove(name, r.Action == RemoveAll)
	case Chmod:
		return Result{}, chmod(f.root, name, r.Mode)
	default:
		return Result{}, errors.ErrUnsupported
	}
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
	return Result{Info: entry(info)}, nil
}

func (f *Files) transfer(ctx context.Context, name string, r Request) error {
	dest, err := f.local(r.Directories, r.Destination)
	if err != nil {
		return err
	}
	if r.Action == Copy {
		parent, leaf, err := parentOf(f.root, name, false)
		if err != nil {
			return err
		}
		defer func() { _ = parent.Close() }()
		src, err := read(parent, leaf, 0, 0)
		if err != nil {
			return err
		}
		return f.write(ctx, dest, Request{Action: Create, Data: src.Data, Mode: src.Info.Mode.Perm()})
	}
	return f.rename(name, dest, r.Action == Move)
}

func (f *Files) remove(name string, recursive bool) error {
	parent, leaf, err := parentOf(f.root, name, false)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
	if !recursive {
		return parent.Remove(leaf)
	}
	if err = parent.RemoveAll(leaf); err != nil {
		return errors.Join(ErrUnknown, err)
	}
	return nil
}

func chmod(root *os.Root, name string, mode fs.FileMode) error {
	parent, leaf, err := parentOf(root, name, false)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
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

func parentOf(root *os.Root, path string, create bool) (*os.Root, string, error) {
	dir, name := filepath.Split(path)
	if name == "" || name == "." || name == ".." {
		return nil, "", fs.ErrInvalid
	}
	parent, err := editParent(root, dir, create, 0o755)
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

func read(root *os.Root, name string, offset int64, limit int32) (Result, error) {
	file, i, err := openRegular(root, name)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = file.Close() }()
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
	parent, name, err := parentOf(f.root, path, true)
	if err != nil {
		return err
	}
	defer func() { _ = parent.Close() }()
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
	from, name, err := parentOf(f.root, src, false)
	if err != nil {
		return err
	}
	defer func() { _ = from.Close() }()
	to, target, err := parentOf(f.root, dst, false)
	if err != nil {
		return err
	}
	defer func() { _ = to.Close() }()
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

func (f *Files) list(name string, limit int, cursor string) (Result, error) {
	info, err := f.root.Stat(name)
	if err != nil {
		return Result{}, err
	}
	if !info.IsDir() {
		return Result{}, fs.ErrInvalid
	}
	dir, err := f.root.OpenFile(name, os.O_RDONLY|nonblock, 0)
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
	entries, version, err := directorySnapshot(name, items)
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
