// Package fileops defines the file contracts shared by Workspace and memohd.
package fileops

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
	// ErrRevisionConflict reports an observed change to a file or directory.
	ErrRevisionConflict = errors.New("workspace: file or directory changed")
	// ErrFileIO reports a target error without native diagnostic text.
	ErrFileIO = errors.New("workspace: file operation failed")
	// ErrOutcomeUnknown means an effect may have occurred. Never retry blindly.
	ErrOutcomeUnknown = errors.New("workspace: outcome unknown")
	// ErrUnsupported is returned before attempting an unsupported operation.
	ErrUnsupported = errors.New("workspace: unsupported operation")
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

// FileWriter applies changes on the target without following symbolic links
// in parent components. An ambiguous mutation returns ErrOutcomeUnknown.
// Never automatically repeat an ambiguous operation.
type FileWriter interface {
	// WriteFile creates missing parents and atomically replaces a file using
	// the requested creation mode or existing permission bits. It does not promise crash
	// durability or preserve the previous inode, owner or extended attributes.
	WriteFile(context.Context, string, []byte, fs.FileMode) error
	// CreateExclusive creates a regular file and any missing parents. The
	// target must reject an existing entry with fs.ErrExist, never replace it.
	CreateExclusive(context.Context, string, []byte, fs.FileMode) error
	// MkdirAll creates any missing directory components.
	MkdirAll(context.Context, string, fs.FileMode) error
	// Rename allows replacement of an existing file at the destination.
	Rename(context.Context, string, string) error
	// RenameExclusive moves an entry into an existing directory. The target
	// must reject an occupied name with fs.ErrExist as part of the rename.
	RenameExclusive(context.Context, string, string) error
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

// FileCapabilities describes the mutation guarantees a backend can provide
// when file access is available. It says nothing about the caller's grants.
type FileCapabilities struct {
	// CreateExclusive creates a new file without replacing an existing entry.
	CreateExclusive bool
	// ReplacePreservingMode atomically replaces a file and keeps its permission bits.
	ReplacePreservingMode bool
	// RenameExclusive moves an entry without replacing an occupied destination.
	RenameExclusive bool
	// RemoveNonRecursive deletes one file or empty directory, never a tree.
	RemoveNonRecursive bool
}

// FileCapabilityReader is an optional declaration on a FileSystem. A false
// field means unsupported. Without a declaration, support is unknown.
type FileCapabilityReader interface {
	// FileCapabilities reports backend semantics without probing the target.
	FileCapabilities() FileCapabilities
}
