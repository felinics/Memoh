package filesystem

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"
	"syscall"
	"unicode"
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
	root, _, err := f.openProjectRel(dir)
	return root, err
}

func (f *Files) openProjectRel(dir string) (*os.Root, []string, error) {
	if err := f.checkBase(); err != nil {
		// Open already pinned the base and workdir, not the requested project.
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil, nil, fileops.ErrRevisionConflict
		}
		return nil, nil, err
	}
	name, err := f.local(nil, dir)
	if err != nil {
		return nil, nil, err
	}
	rel, _, err := f.private.checkAccess(f.root, f.baseRel, name, accessDescend)
	if err != nil {
		return nil, nil, err
	}
	root, parentRel, err := editParentChecked(f.root, name, false, 0, f.private, f.baseRel)
	if err != nil {
		return nil, nil, err
	}
	if f.private != nil {
		rel = parentRel
	}
	return root, rel, nil
}

func (f *Files) applyPatch(ctx context.Context, r Request) (Result, error) {
	dir, err := r.patchDirectory()
	if err != nil {
		return Result{}, err
	}
	// Pin before waiting so a queued patch cannot switch to a replacement.
	root, rel, err := f.openProjectRel(dir)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = root.Close() }()
	if err = f.acquire(ctx); err != nil {
		return Result{}, err
	}
	defer func() { <-f.gate }()
	project := &patchFiles{
		owner: f,
		dir:   dir,
		target: Files{
			root:    root,
			private: f.private,
			baseRel: rel,
		},
	}
	input := string(r.Data)
	if f.private != nil {
		if err = checkPatchPrivate(input, project); err != nil {
			return Result{}, err
		}
	}
	result, err := patch.Apply(ctx, project, input)
	if result == nil && err == nil || result != nil && !result.Matches(input) {
		return Result{}, ErrUnknown
	}
	return Result{Patch: result}, err
}

func checkPatchPrivate(input string, project *patchFiles) error {
	if err := patch.Validate(input); err != nil {
		return err
	}
	paths := extractPatchPaths(input)
	for _, p := range paths {
		name, err := project.target.local(nil, p)
		if err != nil {
			return err
		}
		if _, _, err = project.target.private.checkAccess(project.target.root, project.target.baseRel, name, accessMutate); err != nil {
			return err
		}
	}
	return nil
}

func extractPatchPaths(input string) []string {
	normalized := strings.ReplaceAll(input, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	var paths []string
	expectMove := false
	for _, raw := range lines {
		line := strings.TrimRightFunc(raw, unicode.IsSpace)
		switch {
		case strings.HasPrefix(line, "*** Add File: "):
			paths = append(paths, strings.TrimPrefix(line, "*** Add File: "))
			expectMove = false
		case strings.HasPrefix(line, "*** Delete File: "):
			paths = append(paths, strings.TrimPrefix(line, "*** Delete File: "))
			expectMove = false
		case strings.HasPrefix(line, "*** Update File: "):
			paths = append(paths, strings.TrimPrefix(line, "*** Update File: "))
			expectMove = true
		case expectMove && strings.HasPrefix(line, "*** Move to: "):
			paths = append(paths, strings.TrimPrefix(line, "*** Move to: "))
			expectMove = false
		default:
			expectMove = false
		}
	}
	return paths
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
	target := p.target
	if target.private == nil && p.owner != nil && p.owner.private != nil {
		dirName, err := p.owner.local(nil, p.dir)
		if err != nil {
			return Result{}, err
		}
		rel, _, err := p.owner.private.checkAccess(p.owner.root, p.owner.baseRel, dirName, accessDescend)
		if err != nil {
			return Result{}, err
		}
		target.private = p.owner.private
		target.baseRel = rel
	}
	name, err := target.local(nil, r.Path)
	if err != nil {
		return Result{}, err
	}
	if err = p.check(ctx); err != nil {
		return Result{}, err
	}
	if r.Action == Stat {
		if _, _, err = target.private.checkAccess(target.root, target.baseRel, name, accessStatLink); err != nil {
			return Result{}, err
		}
	}
	v, err := target.execute(ctx, name, r)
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
