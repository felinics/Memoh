package public

import (
	"context"
	"errors"
	"io/fs"
	"time"
)

// File errors never carry file contents or platform-specific diagnostic text.
var (
	// ErrFileLimit reports a file, directory or request exceeding a resource bound.
	ErrFileLimit = errors.New("workspace: file operation limit exceeded")
	// ErrRevisionConflict reports a failed file or listing precondition.
	ErrRevisionConflict = errors.New("workspace: file or directory changed")
	// ErrFileIO reports a target error without native diagnostic text.
	ErrFileIO = errors.New("workspace: file operation failed")
)

// FileInfo describes one entry. Stat describes the final link itself.
type FileInfo struct {
	// Name is the last component of the path.
	Name string
	// Mode includes the file type and permissions.
	Mode fs.FileMode
	// Size is the length of a regular file in bytes.
	Size int64
	// ModTime is the last modification time when known.
	ModTime time.Time
}

// FileReader is the read-only capability needed to discover project context.
type FileReader interface {
	// ReadFile reads the complete contents as bytes.
	ReadFile(context.Context, string) ([]byte, error)
	// Stat describes a path without following its final symbolic link.
	Stat(context.Context, string) (FileInfo, error)
	// ReadDir lists one directory.
	ReadDir(context.Context, string) ([]FileInfo, error)
}

// FileWriter applies changes on the target. An ambiguous mutation returns
// ErrOutcomeUnknown. Never automatically repeat an ambiguous operation.
type FileWriter interface {
	// WriteFile creates missing parents and atomically replaces a file using
	// the requested creation mode or existing permission bits. It does not promise crash
	// durability or preserve the previous inode, owner or extended attributes.
	WriteFile(context.Context, string, []byte, fs.FileMode) error
	// MkdirAll creates any missing directory components.
	MkdirAll(context.Context, string, fs.FileMode) error
	// Rename allows replacement of an existing file at the destination.
	Rename(context.Context, string, string) error
	// Remove deletes one file or empty directory. Recursive deletion needs
	// a separate explicit operation and cannot be substituted for this one.
	Remove(context.Context, string) error
	// RemoveAll explicitly authorizes recursive removal of the selected tree.
	// Never follow a final symlink into another tree.
	RemoveAll(context.Context, string) error
}

// FileSystem is shared by file tools and patch application.
type FileSystem interface {
	FileReader
	FileWriter
}

// FileVersion ties a file's identity, bytes and permission bits to one opaque revision.
type FileVersion struct {
	// Data holds the requested bytes, possibly only a range.
	Data []byte
	// Info describes the complete file.
	Info FileInfo
	// Revision changes if another file replaces this one, even with identical contents.
	Revision string
}

// DirectoryPage contains entries in name order. The next cursor is empty at EOF.
type DirectoryPage struct {
	// Entries lists up to the requested number of items.
	Entries []FileInfo
	// NextCursor continues this listing. A changed listing invalidates the cursor.
	NextCursor string
}

// VersionedFiles adds the preconditions needed for safe project edits.
// Revisions order cooperating writers, not unrelated editors on the host.
// Mutations reject symbolic links in parent components. CreateFile and
// MoveFile must never replace an existing destination. A successful move
// preserves the source revision, including its permissions, at the new path.
type VersionedFiles interface {
	FileSystem
	// ReadVersion reads one regular file and its revision together.
	ReadVersion(context.Context, string) (FileVersion, error)
	// CreateFile creates a new regular file and missing parents.
	CreateFile(context.Context, string, []byte, fs.FileMode) (string, error)
	// WriteIf replaces only a regular file at the supplied nonempty revision.
	WriteIf(context.Context, string, []byte, fs.FileMode, string) (string, error)
	// RemoveIf deletes only a regular file at the supplied nonempty revision.
	RemoveIf(context.Context, string, string) error
	// MoveFile moves a matching regular file to an unused name in an existing directory.
	MoveFile(context.Context, string, string, string) error
}

// FileOperations are optional target-side operations. Copy creates one new
// regular file. ReadRange returns the revision of the full file.
type FileOperations interface {
	// ReadRange reads from a byte offset up to a positive byte limit.
	ReadRange(context.Context, string, int64, int32) (FileVersion, error)
	// ReadDirPage starts with an empty cursor and requires a positive page size.
	ReadDirPage(context.Context, string, string, int32) (DirectoryPage, error)
	// StatTarget follows the final link within the authorized tree.
	StatTarget(context.Context, string) (FileInfo, error)
	// Readlink returns the stored link text without resolving it.
	Readlink(context.Context, string) (string, error)
	// Canonicalize resolves an existing path in the target namespace.
	Canonicalize(context.Context, string) (string, error)
	// Chmod changes permission bits on a regular file when supported.
	Chmod(context.Context, string, fs.FileMode) error
	// Copy copies one regular file to an unused name on the same target.
	Copy(context.Context, string, string) error
}

// RevisionConflictError identifies an observed conflicting revision when available.
type RevisionConflictError struct {
	// Current is empty if the previous object is no longer readable.
	Current string
}

// Error omits file contents and revision identifiers.
func (e *RevisionConflictError) Error() string { return ErrRevisionConflict.Error() }

// Unwrap classifies this failure as ErrRevisionConflict.
func (e *RevisionConflictError) Unwrap() error { return ErrRevisionConflict }
