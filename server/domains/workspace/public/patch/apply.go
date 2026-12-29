// Package patch applies ordered text edits to a workspace.
// It never starts a shell or retries a change.
package patch

import (
	"bytes"
	"context"
	"errors"
	"io/fs"

	"github.com/felinics/memoh/v2/server/domains/workspace/public/fileops"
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
	Operation string `json:"operation"`
	// Status records the last step reached.
	Status Status `json:"status"`
	// Moved confirms that the source was moved without replacing the destination.
	Moved bool `json:"moved"`
	// Added counts lines inserted by a confirmed edit.
	Added int `json:"added"`
	// Removed counts lines removed by a confirmed edit.
	Removed int `json:"removed"`
}

// Result preserves input order. A syntax error has no executable changes.
type Result struct {
	// Changes includes operations skipped after an earlier failure.
	Changes []Change `json:"changes"`
}

type nativeApplier interface {
	ApplyPatch(context.Context, string) (*Result, error)
}

// Apply accepts a Begin Patch / End Patch block with Add File, Delete File
// and Update File directives. Updates may start with Move to and may omit @@
// on the first chunk. Chunks match sequentially in the original file,
// optionally after an @@ context anchor or at *** End of File, trying exact
// equality before trailing whitespace, surrounding whitespace and Unicode
// punctuation or spacing normalization. Untouched context lines and line
// endings are preserved.
// Declared capabilities are checked for the entire patch before reading files.
// A file system implementing ApplyPatch receives the entire patch once.
// There is no fallback to individual writes after a native call.
// All files are prepared before the first write. Execution stops on failure,
// retaining earlier edits and reporting their status even on error.
// Apply rechecks contents and permissions before each change, including edits
// after a move. It cannot detect identical replacements or prevent changes
// after the last read.
func Apply(ctx context.Context, files fileops.FileSystem, input string) (*Result, error) {
	if files == nil {
		return nil, fileops.ErrUnsupported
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
	if reader, ok := files.(fileops.FileCapabilityReader); ok {
		caps := reader.FileCapabilities()
		for i := range edits {
			if !edits[i].supported(caps) {
				return res, res.Changes[i].fail(fileops.ErrUnsupported)
			}
		}
	}
	if native, ok := files.(nativeApplier); ok {
		result, err := native.ApplyPatch(ctx, input)
		return res.nativeResult(edits, result, err)
	}
	return res.applyLocal(ctx, files, edits)
}

func (r *Result) nativeResult(edits []edit, result *Result, err error) (*Result, error) {
	if result == nil && err != nil {
		// Only a definite refusal before dispatch identifies a rejected first step.
		if !errors.Is(err, fileops.ErrOutcomeUnknown) && (errors.Is(err, fs.ErrPermission) || errors.Is(err, fileops.ErrUnsupported)) {
			return r, r.Changes[0].fail(err)
		}
		return nil, err
	}
	if !result.matches(edits) {
		return nil, fileops.ErrOutcomeUnknown
	}
	if err != nil {
		return result, err
	}
	for _, change := range result.Changes {
		switch change.Status {
		case Applied, Unattempted:
			continue
		case Conflict:
			return result, ErrConflict
		case Unknown:
			return result, fileops.ErrOutcomeUnknown
		case Rejected:
			return result, fileops.ErrFileIO
		}
	}
	return result, nil
}

func (r *Result) applyLocal(ctx context.Context, files fileops.FileSystem, edits []edit) (*Result, error) {
	budget := maxTotal
	dirs := make(map[string]bool)
	for i := range edits {
		if err := edits[i].prepare(ctx, files, dirs, &budget); err != nil {
			return r, r.Changes[i].fail(err)
		}
	}
	for i := range edits {
		if err := ctx.Err(); err != nil {
			return r, r.Changes[i].fail(err)
		}
		e, c := &edits[i], &r.Changes[i]
		if err := e.execute(ctx, files, c); err != nil {
			return r, c.fail(err)
		}
		c.Status, c.Added, c.Removed = Applied, e.added, e.removed
	}
	return r, nil
}

func (c *Change) fail(err error) error {
	switch {
	case errors.Is(err, fileops.ErrOutcomeUnknown):
		c.Status = Unknown
	case errors.Is(err, ErrConflict), errors.Is(err, fileops.ErrRevisionConflict), errors.Is(err, fs.ErrExist), errors.Is(err, fs.ErrNotExist):
		c.Status = Conflict
		if !errors.Is(err, ErrConflict) {
			return errors.Join(ErrConflict, err)
		}
	default:
		c.Status = Rejected
	}
	return err
}

func (e *edit) supported(caps fileops.FileCapabilities) bool {
	switch e.op {
	case opAdd:
		return caps.CreateExclusive
	case opUpdate:
		return caps.ReplacePreservingMode
	case opMove:
		return caps.RenameExclusive && (len(e.hunks) == 0 || caps.ReplacePreservingMode)
	case opDelete:
		return caps.RemoveNonRecursive
	default:
		return false
	}
}

// Check parents from the project root down, caching only during preflight.
// Only additions may create missing parents.
func parents(ctx context.Context, f fileops.FileReader, seen map[string]bool, name string, create bool) error {
	for i, ch := range name {
		if ch != '/' {
			continue
		}
		dir := name[:i]
		exists, known := seen[dir]
		if !known {
			info, err := f.Stat(ctx, dir)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			if err == nil && info.Mode.Type() != fs.ModeDir {
				return ErrConflict
			}
			exists = err == nil
			if seen != nil {
				seen[dir] = exists
			}
		}
		if !exists && !create {
			return ErrConflict
		}
	}
	return ctx.Err()
}

// Additions and moves require an unused destination. Only additions may
// create missing parents during execution.
func (e *edit) checkDestination(ctx context.Context, f fileops.FileReader, dirs map[string]bool) error {
	name := e.to
	if e.op == opAdd {
		name = e.path
	}
	if name == "" {
		return nil
	}
	if err := parents(ctx, f, dirs, name, e.op == opAdd); err != nil {
		return err
	}
	_, err := f.Stat(ctx, name)
	switch {
	case err == nil:
		return fs.ErrExist
	case errors.Is(err, fs.ErrNotExist):
		return ctx.Err()
	default:
		return err
	}
}

func (e *edit) prepare(ctx context.Context, f fileops.FileReader, dirs map[string]bool, budget *int) error {
	if err := e.checkDestination(ctx, f, dirs); err != nil || e.op == opAdd {
		return err
	}
	if err := parents(ctx, f, dirs, e.path, false); err != nil {
		return err
	}
	if err := e.readSource(ctx, f, min(maxBytes, *budget)); err != nil {
		return err
	}
	*budget -= len(e.before)
	if e.op == opDelete {
		e.removed = bytes.Count(e.before, []byte{'\n'})
		if len(e.before) > 0 && e.before[len(e.before)-1] != '\n' {
			e.removed++
		}
	}
	if len(e.hunks) > 0 {
		data, err := rewrite(e.before, e.hunks)
		if err != nil {
			return err
		}
		e.data = data
	}
	return nil
}

func (e *edit) readSource(ctx context.Context, f fileops.FileReader, limit int) error {
	info, err := f.Stat(ctx, e.path)
	if err != nil {
		return err
	}
	if !info.Mode.IsRegular() {
		return ErrInvalid
	}
	if info.Size > int64(limit) {
		return fileops.ErrFileLimit
	}
	data, err := f.ReadFile(ctx, e.path)
	if err != nil {
		return err
	}
	if len(data) > limit {
		return fileops.ErrFileLimit
	}
	if int64(len(data)) != info.Size {
		return ErrConflict
	}
	if !text(string(data)) {
		return ErrInvalid
	}
	e.mode = info.Mode.Perm()
	e.before = bytes.Clone(data)
	return nil
}

func (e *edit) checkSource(ctx context.Context, f fileops.FileReader, name string) error {
	if err := parents(ctx, f, nil, name, false); err != nil {
		return err
	}
	info, err := f.Stat(ctx, name)
	if err != nil {
		return err
	}
	if !info.Mode.IsRegular() || info.Mode.Perm() != e.mode || info.Size != int64(len(e.before)) {
		return ErrConflict
	}
	data, err := f.ReadFile(ctx, name)
	if err != nil {
		return err
	}
	if !bytes.Equal(data, e.before) {
		return ErrConflict
	}
	return ctx.Err()
}

func (e *edit) execute(ctx context.Context, f fileops.FileSystem, c *Change) error {
	if err := e.checkDestination(ctx, f, nil); err != nil {
		return err
	}
	if e.op == opAdd {
		return f.CreateExclusive(ctx, e.path, e.data, e.mode)
	}
	name := e.path
	if err := e.checkSource(ctx, f, name); err != nil {
		return err
	}
	if e.op == opDelete {
		return f.Remove(ctx, name)
	}
	if e.op == opMove {
		if err := f.RenameExclusive(ctx, name, e.to); err != nil {
			return err
		}
		c.Moved = true
		if len(e.hunks) == 0 {
			return nil
		}
		name = e.to
		if err := e.checkSource(ctx, f, name); err != nil {
			return err
		}
	}
	return f.WriteFile(ctx, name, e.data, e.mode)
}
