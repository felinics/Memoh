// Package filesystem binds authorized operations to one workspace run.
package filesystem

import (
	"bytes"
	"context"
	"io/fs"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
	"uuid"

	sessionpub "github.com/felinics/memoh/v2/server/domains/agentsession/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/domain"
	"github.com/felinics/memoh/v2/server/domains/workspace/internal/service/shared"
	"github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
	"github.com/felinics/memoh/v2/server/kernel/db"
)

const (
	fileTimeout = 15 * time.Second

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
	ApplyPatch   Action = "apply_patch"
)

var (
	_ public.FileSystem           = (*Files)(nil)
	_ public.FileOperations       = (*Files)(nil)
	_ public.FileCapabilityReader = (*Files)(nil)
)

type Action string

type Request struct {
	// Only the requesting connector sets these. The holder receives them
	// separately in the sealed handoff, never in the daemon file payload.
	ClientPatch               *sessionpub.Invocation `json:"-"`
	ContextRead               bool                   `json:"-"`
	ToolRead                  bool                   `json:"-"`
	ClientAccess              shared.ForwardAccess   `json:"-"`
	AccessRevision            int64                  `json:"-"`
	Action                    Action
	Directories               []string
	Path, Destination, Cursor string
	Mode                      fs.FileMode
	Data                      []byte
	Offset                    int64
	Limit                     int32
}

type Result struct {
	public.FileRange
	public.DirectoryPage
	Path  string
	Patch *patch.Result
	// PatchError preserves the file cause alongside confirmed changes.
	PatchError error
}

type Link interface {
	shared.MachineReader
	FileCall(context.Context, shared.Machine, Request) (Result, error)
}

// ClientLink probes the selected machine using the resolved member's scope.
type ClientLink interface {
	Link
	shared.ClientMachineReader
}

type Files struct {
	base      *shared.Base
	link      Link
	tenant    uuid.UUID
	workspace public.WorkspaceID
	dirs      []string
	authorize func(context.Context) error
	run       *domain.Run
	scan      *contextScan
}

func New(base *shared.Base, link Link, tenant uuid.UUID, workspace public.WorkspaceID, dirs []string, run *domain.Run, authorize func(context.Context) error) *Files {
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

// Validate bounds both the original request and a decoded holder call.
func (r Request) Validate() error {
	if len(r.Data) > MaxBytes {
		return public.ErrFileLimit
	}
	if err := r.validatePaths(); err != nil {
		return err
	}
	if r.Offset < 0 || r.Limit < 0 || r.Mode != r.Mode.Perm() {
		return fs.ErrInvalid
	}
	if !utf8.ValidString(r.Cursor) {
		return fs.ErrInvalid
	}
	if r.Limit > MaxBytes || len(r.Cursor) > MaxCursorBytes {
		return public.ErrFileLimit
	}
	return nil
}

func (r Request) validatePaths() error {
	if len(r.Directories) > 32 {
		return fs.ErrInvalid
	}
	for _, dir := range r.Directories {
		if !validPath(dir) {
			return fs.ErrInvalid
		}
	}
	if r.Action == ApplyPatch {
		return r.validatePatch()
	}
	needsDestination := r.Action == Copy || r.Action == Rename || r.Action == Move
	if !validPath(r.Path) || needsDestination && !validPath(r.Destination) {
		return fs.ErrInvalid
	}
	return nil
}

func (r Request) validatePatch() error {
	if r.Path != "" || r.Destination != "" || r.Cursor != "" || r.Mode != 0 || r.Offset != 0 || r.Limit != 0 ||
		len(r.Data) == 0 || !utf8.Valid(r.Data) || bytes.IndexByte(r.Data, 0) >= 0 {
		return fs.ErrInvalid
	}
	return nil
}

// FileCapabilities describes the machine file protocol, not whether the
// current connection offers a file root or the caller can write to it.
func (*Files) FileCapabilities() public.FileCapabilities {
	return public.FileCapabilities{
		CreateExclusive:       true,
		ReplacePreservingMode: true,
		RenameExclusive:       true,
		RemoveNonRecursive:    true,
	}
}

func (f *Files) ReadFile(ctx context.Context, path string) ([]byte, error) {
	v, e := f.do(ctx, Request{Action: Read, Path: path})
	return v.Data, e
}

func (f *Files) ReadRange(ctx context.Context, path string, offset int64, limit int32) (public.FileRange, error) {
	if limit <= 0 {
		return public.FileRange{}, fs.ErrInvalid
	}
	v, e := f.do(ctx, Request{Action: Read, Path: path, Offset: offset, Limit: limit})
	return v.FileRange, e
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

func (f *Files) CreateExclusive(ctx context.Context, path string, data []byte, mode fs.FileMode) error {
	_, e := f.do(ctx, Request{Action: Create, Path: path, Data: data, Mode: mode})
	return e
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

func (f *Files) Rename(ctx context.Context, from, to string) error {
	_, e := f.do(ctx, Request{Action: Rename, Path: from, Destination: to})
	return e
}

func (f *Files) RenameExclusive(ctx context.Context, from, to string) error {
	_, e := f.do(ctx, Request{Action: Move, Path: from, Destination: to})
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
	r.Directories = f.dirs
	if f.scan != nil {
		return f.scan.read(ctx, f.link, r)
	}
	if err := f.authorize(ctx); err != nil {
		return Result{}, r.accessError(err)
	}
	scope, actor, err := shared.ExecutionActor(ctx, f.tenant)
	if err != nil {
		return Result{}, r.accessError(err)
	}
	if err = f.base.Enabled(ctx, f.tenant); err != nil {
		return Result{}, err
	}
	if err = r.Validate(); err != nil {
		return Result{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, fileTimeout)
	defer cancel()
	target, err := f.link.Machine(ctx, f.tenant, f.workspace)
	if err != nil {
		return Result{}, err
	}
	return f.dispatch(ctx, target, r, scope, actor.ActorID, nil)
}

func (f *Files) dispatch(ctx context.Context, target shared.Machine, r Request, scope domain.Caller, principal uuid.UUID, verify func(context.Context) error) (Result, error) {
	if err := f.checkActive(ctx, target, &r, scope, principal); err != nil {
		return Result{}, r.accessError(err)
	}
	if r.Action == ApplyPatch {
		return f.sendPatch(ctx, target, r, scope, principal, verify)
	}
	result, err := f.link.FileCall(ctx, target, r)
	if err != nil {
		return Result{}, err
	}
	if !r.Mutates() {
		if err = f.authorize(ctx); err != nil {
			return Result{}, err
		}
	}
	return result, nil
}

// Never carry locks across the network, and never send from a retried transaction.
func (f *Files) checkActive(ctx context.Context, target shared.Machine, req *Request, scope domain.Caller, principal uuid.UUID) error {
	return f.base.WithLockedActiveWorkspace(ctx, f.tenant, f.workspace, scope, func(txCtx context.Context, tx db.Tx, record domain.Registration) error {
		if target.Environment.Availability != public.Online {
			return public.ErrWorkspaceOffline
		}
		if !target.Environment.Files {
			return public.ErrUnsupported
		}
		if err := f.run.BindRegistration(record.AccessRevision); err != nil {
			return err
		}
		access := shared.ForwardAccess{Tenant: f.tenant, Principal: principal, Scope: scope, Revision: record.AccessRevision}
		active, err := f.base.LockMachineTarget(txCtx, tx, record, target, access)
		if err != nil {
			return err
		}
		if !active {
			return public.ErrWorkspaceRestarted
		}
		req.AccessRevision = record.AccessRevision
		return f.run.Bind(target.Start, target.Credential)
	})
}
