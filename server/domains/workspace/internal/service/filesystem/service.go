// Package filesystem binds authorized operations to one user machine.
package filesystem

import (
	"context"
	"io/fs"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/kernel/authctx"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	MaxBytes         = 1 << 20
	MaxPathBytes     = 4096
	MaxRevisionBytes = 128
	MaxCursorBytes   = 96
	MaxEntries       = 4096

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
)

var (
	_ public.VersionedFiles = (*Files)(nil)
	_ public.FileOperations = (*Files)(nil)
)

type Action string

type Request struct {
	Action                              Action
	Directories                         []string
	Path, Destination, Expected, Cursor string
	Mode                                fs.FileMode
	Data                                []byte
	Offset                              int64
	Limit                               int32
}

type Result struct {
	public.FileVersion
	public.DirectoryPage
	Path string
}

type Link interface {
	shared.MachineReader
	FileCall(context.Context, shared.Machine, Request) (Result, error)
}

type Files struct {
	base      *shared.Base
	link      Link
	tenant    uuid.UUID
	workspace public.WorkspaceID
	dirs      []string
	authorize func(context.Context, authctx.Permission) error
	run       *domain.Run
}

func New(base *shared.Base, link Link, tenant uuid.UUID, workspace public.WorkspaceID, dirs []string, run *domain.Run, authorize func(context.Context, authctx.Permission) error) *Files {
	return &Files{run: run, base: base, link: link, tenant: tenant, workspace: workspace, dirs: slices.Clone(dirs), authorize: authorize}
}

func (r Request) Mutates() bool {
	switch r.Action {
	case Stat, StatTarget, Read, List, Readlink, Canonicalize:
		return false
	default:
		return true
	}
}

func validPath(path string) bool {
	return path != "" && len(path) <= MaxPathBytes && utf8.ValidString(path) && !strings.ContainsRune(path, 0)
}

func (r Request) validate() error {
	needsDestination := r.Action == Copy || r.Action == Rename || r.Action == Move
	if !validPath(r.Path) || needsDestination && !validPath(r.Destination) {
		return fs.ErrInvalid
	}
	if r.Offset < 0 || r.Limit < 0 || r.Mode != r.Mode.Perm() {
		return fs.ErrInvalid
	}
	if len(r.Expected) > MaxRevisionBytes || !utf8.ValidString(r.Expected) || !utf8.ValidString(r.Cursor) {
		return fs.ErrInvalid
	}
	if len(r.Data) > MaxBytes || r.Limit > MaxBytes || len(r.Cursor) > MaxCursorBytes {
		return public.ErrFileLimit
	}
	return nil
}

func (f *Files) ReadFile(ctx context.Context, path string) ([]byte, error) {
	v, e := f.ReadVersion(ctx, path)
	return v.Data, e
}

func (f *Files) ReadVersion(ctx context.Context, path string) (public.FileVersion, error) {
	v, e := f.do(ctx, Request{Action: Read, Path: path})
	return v.FileVersion, e
}

func (f *Files) ReadRange(ctx context.Context, path string, offset int64, limit int32) (public.FileVersion, error) {
	if limit <= 0 {
		return public.FileVersion{}, fs.ErrInvalid
	}
	v, e := f.do(ctx, Request{Action: Read, Path: path, Offset: offset, Limit: limit})
	return v.FileVersion, e
}

func (f *Files) Stat(ctx context.Context, path string) (public.FileInfo, error) {
	v, e := f.do(ctx, Request{Action: Stat, Path: path})
	return v.Info, e
}

func (f *Files) StatTarget(ctx context.Context, path string) (public.FileInfo, error) {
	v, e := f.do(ctx, Request{Action: StatTarget, Path: path})
	return v.Info, e
}

func (f *Files) ReadDir(ctx context.Context, path string) ([]public.FileInfo, error) {
	v, e := f.do(ctx, Request{Action: List, Path: path})
	return v.Entries, e
}

func (f *Files) ReadDirPage(ctx context.Context, path, cursor string, limit int32) (public.DirectoryPage, error) {
	if limit <= 0 {
		return public.DirectoryPage{}, fs.ErrInvalid
	}
	v, e := f.do(ctx, Request{Action: List, Path: path, Cursor: cursor, Limit: limit})
	return v.DirectoryPage, e
}

func (f *Files) Readlink(ctx context.Context, path string) (string, error) {
	v, e := f.do(ctx, Request{Action: Readlink, Path: path})
	return v.Path, e
}

func (f *Files) Canonicalize(ctx context.Context, path string) (string, error) {
	v, e := f.do(ctx, Request{Action: Canonicalize, Path: path})
	return v.Path, e
}

func (f *Files) WriteFile(ctx context.Context, path string, data []byte, mode fs.FileMode) error {
	_, e := f.do(ctx, Request{Action: Write, Path: path, Data: data, Mode: mode})
	return e
}

func (f *Files) CreateFile(ctx context.Context, path string, data []byte, mode fs.FileMode) (string, error) {
	v, e := f.do(ctx, Request{Action: Create, Path: path, Data: data, Mode: mode})
	return v.Revision, e
}

func (f *Files) WriteIf(ctx context.Context, path string, data []byte, mode fs.FileMode, expected string) (string, error) {
	if expected == "" {
		return "", fs.ErrInvalid
	}
	v, e := f.do(ctx, Request{Action: Write, Path: path, Data: data, Mode: mode, Expected: expected})
	return v.Revision, e
}

func (f *Files) MkdirAll(ctx context.Context, path string, mode fs.FileMode) error {
	_, e := f.do(ctx, Request{Action: Mkdir, Path: path, Mode: mode})
	return e
}

func (f *Files) Chmod(ctx context.Context, path string, mode fs.FileMode) error {
	_, e := f.do(ctx, Request{Action: Chmod, Path: path, Mode: mode})
	return e
}

func (f *Files) Remove(ctx context.Context, path string) error {
	_, e := f.do(ctx, Request{Action: Remove, Path: path})
	return e
}

func (f *Files) RemoveAll(ctx context.Context, path string) error {
	_, e := f.do(ctx, Request{Action: RemoveAll, Path: path})
	return e
}

func (f *Files) RemoveIf(ctx context.Context, path, expected string) error {
	if expected == "" {
		return fs.ErrInvalid
	}
	_, e := f.do(ctx, Request{Action: Remove, Path: path, Expected: expected})
	return e
}

func (f *Files) Rename(ctx context.Context, from, to string) error {
	_, e := f.do(ctx, Request{Action: Rename, Path: from, Destination: to})
	return e
}

func (f *Files) MoveFile(ctx context.Context, from, to, expected string) error {
	if expected == "" {
		return fs.ErrInvalid
	}
	_, e := f.do(ctx, Request{Action: Move, Path: from, Destination: to, Expected: expected})
	return e
}

func (f *Files) Copy(ctx context.Context, from, to string) error {
	_, e := f.do(ctx, Request{Action: Copy, Path: from, Destination: to})
	return e
}

func (f *Files) do(ctx context.Context, r Request) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if f.link == nil {
		return Result{}, public.ErrUnsupported
	}
	if err := f.authorize(ctx, public.PermRead); err != nil {
		return Result{}, err
	}
	if r.Mutates() {
		if err := f.authorize(ctx, public.PermWrite); err != nil {
			return Result{}, err
		}
	}
	if err := f.base.Enabled(ctx, f.tenant); err != nil {
		return Result{}, err
	}
	if err := r.validate(); err != nil {
		return Result{}, err
	}
	target, err := f.machine()
	if err != nil {
		return Result{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err = f.checkActive(ctx, target); err != nil {
		return Result{}, err
	}
	r.Directories = f.dirs
	result, err := f.link.FileCall(ctx, target, r)
	if err != nil {
		return Result{}, err
	}
	if !r.Mutates() {
		if err = f.authorize(ctx, public.PermRead); err != nil {
			return Result{}, err
		}
	}
	return result, nil
}

func (f *Files) machine() (shared.Machine, error) {
	target, err := f.link.Machine(f.tenant, f.workspace)
	if err != nil {
		return shared.Machine{}, err
	}
	if target.Workspace != f.workspace || target.Tenant != f.tenant || target.Epoch == 0 {
		return shared.Machine{}, public.ErrWorkspaceOffline
	}
	if !target.Environment.Files {
		return shared.Machine{}, public.ErrUnsupported
	}
	return target, nil
}

// Never carry locks across the network, and never send from a retried transaction.
func (f *Files) checkActive(ctx context.Context, target shared.Machine) error {
	return f.base.WriteTx(ctx, f.tenant, func(txCtx context.Context, tx db.Tx) error {
		bound, err := f.base.Store.LockCredential(txCtx, tx, f.tenant, target.Credential)
		if err != nil {
			return err
		}
		if bound != f.workspace {
			return fs.ErrPermission
		}
		if err = f.base.CheckRegistration(txCtx, tx, f.tenant, f.workspace, f.run); err != nil {
			return err
		}
		active, err := f.base.Store.LockSpawnTarget(txCtx, tx, f.tenant, f.workspace, target.Start, target.Epoch)
		if err != nil {
			return err
		}
		if !active {
			return public.ErrWorkspaceRestarted
		}
		return f.run.Bind(target.Start, target.Credential)
	})
}
