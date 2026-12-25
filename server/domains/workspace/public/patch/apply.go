// Package patch applies ordered, exact-context text edits to a workspace.
// It never starts a shell or retries a change.
package patch

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"path"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	// Unattempted means execution did not reach this operation.
	Unattempted Status = "unattempted"
	// Applied confirms every step of this operation.
	Applied Status = "applied"
	// Rejected indicates a definite failure such as a permission error.
	Rejected Status = "rejected"
	// Conflict indicates missing context, an occupied destination or a stale file.
	Conflict Status = "conflict"
	// Unknown means the last step may have taken effect. Inspect before proceeding.
	Unknown Status = "unknown"
)

// Status describes one input operation, including both steps of a move with edits.
type Status string

// Change is a bounded summary identified by its position in the input. It
// contains no paths or text. Moved can be true even if the later edit failed.
type Change struct {
	// Operation is add, update, move or delete.
	Operation string
	// Status records the last step reached.
	Status Status
	// Moved confirms that the source was moved without replacing the destination.
	Moved bool
	// Revision is the last confirmed revision produced by this operation.
	Revision string
	// Added counts lines inserted by a confirmed edit.
	Added int
	// Removed counts lines removed by a confirmed edit.
	Removed int
}

// Result preserves input order. A syntax error has no executable changes.
type Result struct {
	// Changes includes operations skipped after an earlier failure.
	Changes []Change
}

// Apply accepts a Begin Patch / End Patch block with Add File, Delete File
// and Update File directives. Updates may start with Move to. Each @@ hunk
// matches whole lines exactly once, optionally after an anchor or at EOF.
// All files are prepared before the first write. Execution stops on failure,
// retaining earlier edits and reporting their status even on error.
func Apply(ctx context.Context, files public.FileSystem, input string) (*Result, error) {
	target, ok := files.(public.VersionedFiles)
	if !ok {
		return nil, public.ErrUnsupported
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	edits, err := parse(input)
	if err != nil {
		return nil, err
	}
	res := &Result{Changes: make([]Change, len(edits))}
	for i, e := range edits {
		res.Changes[i] = Change{Operation: e.op, Status: Unattempted}
	}
	budget := maxTotal
	dirs := make(map[string]bool)
	for i := range edits {
		if err = edits[i].prepare(ctx, target, dirs, &budget); err != nil {
			return res, res.Changes[i].fail(err)
		}
	}
	for i := range edits {
		if err = ctx.Err(); err != nil {
			return res, err
		}
		e, c := &edits[i], &res.Changes[i]
		if err = e.execute(ctx, target, c); err != nil {
			return res, c.fail(err)
		}
		c.Status, c.Added, c.Removed = Applied, e.added, e.removed
	}
	return res, nil
}

func (c *Change) fail(err error) error {
	switch {
	case errors.Is(err, public.ErrOutcomeUnknown):
		c.Status = Unknown
	case errors.Is(err, ErrConflict), errors.Is(err, public.ErrRevisionConflict), errors.Is(err, fs.ErrExist), errors.Is(err, fs.ErrNotExist):
		c.Status = Conflict
		if !errors.Is(err, ErrConflict) {
			return errors.Join(ErrConflict, err)
		}
	default:
		c.Status = Rejected
	}
	return err
}

// Verify each distinct parent once. Do not accept symlink aliases for
// project subdirectories. Only additions may create missing parents.
func parents(ctx context.Context, f public.FileReader, seen map[string]bool, name string, create bool) error {
	for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
		exists, known := seen[dir]
		if !known {
			info, err := f.Stat(ctx, dir)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err == nil && !info.Mode.IsDir() {
				return ErrConflict
			}
			exists = err == nil
			seen[dir] = exists
		}
		if !exists && !create {
			return ErrConflict
		}
	}
	return nil
}

// Additions and moves require an unused destination. Only additions may
// create missing parents during execution.
func checkDestination(ctx context.Context, f public.FileReader, dirs map[string]bool, name string, createParents bool) error {
	if err := parents(ctx, f, dirs, name, createParents); err != nil {
		return err
	}
	_, err := f.Stat(ctx, name)
	switch {
	case err == nil:
		return fs.ErrExist
	case errors.Is(err, fs.ErrNotExist):
		return nil
	default:
		return err
	}
}

func (e *edit) prepare(ctx context.Context, f public.VersionedFiles, dirs map[string]bool, budget *int) error {
	if e.op == opAdd {
		return checkDestination(ctx, f, dirs, e.path, true)
	}
	if err := parents(ctx, f, dirs, e.path, false); err != nil {
		return err
	}
	if e.op == opMove {
		if err := checkDestination(ctx, f, dirs, e.to, false); err != nil {
			return err
		}
	}
	v, err := f.ReadVersion(ctx, e.path)
	if err != nil {
		return err
	}
	if len(v.Data) > maxBytes || len(v.Data) > *budget {
		return public.ErrFileLimit
	}
	if !v.Info.Mode.IsRegular() || v.Revision == "" || !text(string(v.Data)) {
		return ErrInvalid
	}
	e.before, e.mode = v.Revision, v.Info.Mode.Perm()
	*budget -= len(v.Data)
	if e.op == opDelete {
		e.removed = bytes.Count(v.Data, []byte{'\n'})
		if len(v.Data) > 0 && v.Data[len(v.Data)-1] != '\n' {
			e.removed++
		}
	}
	if len(e.hunks) > 0 {
		e.data, err = rewrite(v.Data, e.hunks)
	}
	return err
}

func (e *edit) execute(ctx context.Context, f public.VersionedFiles, c *Change) error {
	var err error
	switch e.op {
	case opAdd:
		c.Revision, err = f.CreateFile(ctx, e.path, e.data, e.mode)
	case opDelete:
		err = f.RemoveIf(ctx, e.path, e.before)
	case opMove, opUpdate:
		name := e.path
		if e.to != "" {
			if err = f.MoveFile(ctx, name, e.to, e.before); err != nil {
				return err
			}
			c.Moved, c.Revision = true, e.before
			name = e.to
		}
		if len(e.hunks) > 0 {
			rev, writeErr := f.WriteIf(ctx, name, e.data, e.mode, e.before)
			if writeErr != nil {
				return writeErr
			}
			c.Revision = rev
		}
	}
	return err
}
