package public

import (
	"context"
	"io/fs"

	"github.com/felinics/memoh/v2/server/domains/workspace/public/fileops"
)

// File errors never carry file contents or platform-specific diagnostic text.
var (
	// ErrFileLimit reports a file, directory or request exceeding a resource bound.
	ErrFileLimit = fileops.ErrFileLimit
	// ErrRevisionConflict reports an observed change to a file or directory.
	ErrRevisionConflict = fileops.ErrRevisionConflict
	// ErrFileIO reports a target error without native diagnostic text.
	ErrFileIO = fileops.ErrFileIO
)

// FileInfo describes one entry. Stat describes the final link itself.
type FileInfo = fileops.FileInfo

// FileReader is the read-only capability needed to discover project context.
type FileReader = fileops.FileReader

// FileWriter applies changes on the target without following symbolic links
// in parent components. An ambiguous mutation returns ErrOutcomeUnknown.
// Never automatically repeat an ambiguous operation.
type FileWriter = fileops.FileWriter

// FileSystem is shared by file tools and patch application.
type FileSystem = fileops.FileSystem

// FileCapabilities describes the mutation guarantees a backend can provide
// when file access is available. It says nothing about the caller's grants.
type FileCapabilities = fileops.FileCapabilities

// FileCapabilityReader is an optional declaration on a FileSystem. A false
// field means unsupported. Without a declaration, support is unknown.
type FileCapabilityReader = fileops.FileCapabilityReader

// FileRange contains one segment returned by ReadRange.
type FileRange struct {
	// Data holds the requested bytes.
	Data []byte
	// Info describes the complete file.
	Info FileInfo
	// Revision is a nonempty token for the file's identity, contents and
	// permissions. Only combine ranges with matching revisions.
	Revision string
}

// DirectoryPage contains entries in name order. The next cursor is empty at EOF.
type DirectoryPage struct {
	// Entries lists up to the requested number of items.
	Entries []FileInfo
	// NextCursor continues this listing. A changed listing invalidates the cursor.
	NextCursor string
}

// FileOperations are optional target-side operations.
type FileOperations interface {
	// ReadRange reads from a byte offset up to a positive byte limit.
	ReadRange(context.Context, string, int64, int32) (FileRange, error)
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
