package filesystem

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"syscall"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/domains/workspace/public/fileops"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

// The daemon root may contain several projects. Use the original binding only
// to verify identity; all patch paths are relative to the pinned child root.
type patchFiles struct {
	owner  *Files
	dir    string
	target Files
}

func (r Request) patchDirectory() (string, error) {
	if len(r.Data) == 0 || r.Path != "" || r.Destination != "" || r.Mode != 0 || r.Offset != 0 || r.Limit != 0 || r.Cursor != "" {
		return "", fs.ErrInvalid
	}
	if len(r.Directories) == 0 {
		return ".", nil
	}
	name, err := Resolve(r.Directories, "")
	if err != nil {
		return "", err
	}
	for _, dir := range r.Directories {
		if !utf8.ValidString(dir) {
			return "", fs.ErrInvalid
		}
	}
	return name, nil
}

func (f *Files) openProject(dir string) (*os.Root, error) {
	if err := f.checkBase(); err != nil {
		// Open already pinned the base and workdir, not the requested project.
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil, fileops.ErrRevisionConflict
		}
		return nil, err
	}
	name, err := f.local(nil, dir)
	if err != nil {
		return nil, err
	}
	return editParent(f.root, name, false, 0)
}

func (f *Files) applyPatch(ctx context.Context, r Request) (Result, error) {
	dir, err := r.patchDirectory()
	if err != nil {
		return Result{}, err
	}
	// Pin before waiting so a queued patch cannot switch to a replacement.
	root, err := f.openProject(dir)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = root.Close() }()
	if err = f.acquire(ctx); err != nil {
		return Result{}, err
	}
	defer func() { <-f.gate }()
	project := &patchFiles{owner: f, dir: dir, target: Files{root: root}}
	input := string(r.Data)
	result, err := patch.Apply(ctx, project, input)
	if result == nil && err == nil || result != nil && !result.Matches(input) {
		return Result{}, ErrUnknown
	}
	return Result{Patch: result}, err
}

func (*patchFiles) FileCapabilities() fileops.FileCapabilities {
	return fileops.FileCapabilities{
		CreateExclusive: true, ReplacePreservingMode: true,
		RenameExclusive: true, RemoveNonRecursive: true,
	}
}

func (p *patchFiles) Stat(ctx context.Context, path string) (fileops.FileInfo, error) {
	v, err := p.do(ctx, Request{Action: Stat, Path: path})
	return fileops.FileInfo(v.Info), err
}

func (p *patchFiles) ReadFile(ctx context.Context, path string) ([]byte, error) {
	v, err := p.do(ctx, Request{Action: Read, Path: path})
	return v.Data, err
}

func (p *patchFiles) CreateExclusive(ctx context.Context, path string, data []byte, mode fs.FileMode) error {
	_, err := p.do(ctx, Request{Action: Create, Path: path, Data: data, Mode: mode})
	return err
}

func (p *patchFiles) WriteFile(ctx context.Context, path string, data []byte, mode fs.FileMode) error {
	_, err := p.do(ctx, Request{Action: Write, Path: path, Data: data, Mode: mode})
	return err
}

func (p *patchFiles) RenameExclusive(ctx context.Context, src, dst string) error {
	_, err := p.do(ctx, Request{Action: Move, Path: src, Destination: dst})
	return err
}

func (p *patchFiles) Remove(ctx context.Context, path string) error {
	_, err := p.do(ctx, Request{Action: Remove, Path: path})
	return err
}

func (*patchFiles) ReadDir(context.Context, string) ([]fileops.FileInfo, error) {
	return nil, fileops.ErrUnsupported
}

func (*patchFiles) MkdirAll(context.Context, string, fs.FileMode) error {
	return fileops.ErrUnsupported
}

func (*patchFiles) Rename(context.Context, string, string) error {
	return fileops.ErrUnsupported
}

func (*patchFiles) RemoveAll(context.Context, string) error {
	return fileops.ErrUnsupported
}

func (p *patchFiles) check(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	current, err := p.owner.openProject(p.dir)
	// A missing binding must not look like an available add destination.
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrConflict) {
		return fileops.ErrRevisionConflict
	}
	if err != nil {
		return err
	}
	defer func() { _ = current.Close() }()
	original, err := p.target.root.Stat(".")
	if err != nil {
		return err
	}
	now, err := current.Stat(".")
	if err != nil {
		return err
	}
	if !os.SameFile(original, now) {
		return fileops.ErrRevisionConflict
	}
	return ctx.Err()
}

// The outer request holds the file gate throughout preflight and execution.
func (p *patchFiles) do(ctx context.Context, r Request) (Result, error) {
	if len(r.Data) > MaxBytes {
		return Result{}, fileops.ErrFileLimit
	}
	name, err := p.target.local(nil, r.Path)
	if err != nil {
		return Result{}, err
	}
	if err = p.check(ctx); err != nil {
		return Result{}, err
	}
	v, err := p.target.execute(ctx, name, r)
	switch {
	case errors.Is(err, ErrUnknown):
		return Result{}, fileops.ErrOutcomeUnknown
	case errors.Is(err, ErrConflict):
		return Result{}, fileops.ErrRevisionConflict
	case errors.Is(err, ErrLimit):
		return Result{}, fileops.ErrFileLimit
	default:
		return v, err
	}
}
