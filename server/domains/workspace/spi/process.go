package spi

import (
	"context"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/workspace/public"
)

const (
	// Exited means the program returned normally, including nonzero codes.
	Exited OutcomeKind = iota + 1
	// StartFailed means the program never started.
	StartFailed
	// Killed means termination was confirmed, not just requested.
	Killed
	// Timeout means the execution limit ended the program.
	Timeout
	// Died means the process was found dead after a restart.
	Died
	// Lost means the outcome is unknown, not that the program stopped.
	Lost
	// Canceled means cancellation before dispatch.
	Canceled
	// Signaled is termination by a signal.
	Signaled
)

// ProcessKey identifies one attempt. It conveys no authority. The service
// must check the caller and the original execution on every operation.
type ProcessKey struct {
	// WorkspaceID identifies the local registration.
	WorkspaceID public.WorkspaceID
	// ExecutionID identifies the attempt even when startup is unconfirmed.
	ExecutionID public.ExecutionID
}

// ProcessInfo is an observation, not a live handle or a dispatch record.
type ProcessInfo struct {
	// ProcessKey identifies the observed execution.
	ProcessKey
	// Initiator is the immutable authenticated actor at dispatch, never the current observer.
	Initiator uuid.UUID
	// CreatedAt is absent (zero) when the creation time is unknown.
	CreatedAt time.Time
	// CanInput is true only when the terminal is active and writable by the original initiator.
	CanInput bool
	// AccessRevokedAt ends observation without implying an exit.
	AccessRevokedAt *time.Time
	// Outcome is absent when no final information is available. Absence does not imply liveness.
	Outcome *ProcessOutcome
}

// OutcomeKind describes the evidence available for one execution.
type OutcomeKind uint8

// ProcessOutcome records the known result independently of output retention.
type ProcessOutcome struct {
	// Kind describes the current evidence. A late result can correct Lost.
	Kind OutcomeKind
	// ExitCode distinguishes an absent status from a successful exit.
	ExitCode *int32
	// Signal is the terminating signal, if known.
	Signal string
	// FailureReason is safe to disclose to the caller.
	FailureReason string
	// StdoutOffset is the optional final byte length of the whole output across streams.
	StdoutOffset *int64
	// OutputMayBeIncomplete reports possible output loss.
	OutputMayBeIncomplete bool
}

// Processes serves independent customer requests without acquiring a live
// reader. Unsupported operations must fail rather than attaching or starting
// another process. Each operation rechecks workspace access in its own context.
type Processes interface {
	// SpawnProcess starts once. For a known but unconfirmed attempt, return its
	// process key with the same execution ID as public.StartUncertainError.
	SpawnProcess(context.Context, public.WorkspaceID, public.CommandSpec) (ProcessInfo, error)
	// GetProcess must not attach, advance output or wait for completion.
	GetProcess(context.Context, ProcessKey) (ProcessInfo, error)
	// RequestKill requests termination of the original execution only.
	RequestKill(context.Context, ProcessKey) (ProcessInfo, error)
	// SendInput writes once, optionally closes standard input after the bytes,
	// and never retries an unconfirmed write.
	SendInput(ctx context.Context, key ProcessKey, data []byte, closeInput bool) error
}

// OutputHistory optionally supplies non-consuming reads of retained output.
type OutputHistory interface {
	// ReadOutput reads one byte range without taking over a live reader.
	// A returned Offset greater than the requested offset explicitly reports a gap.
	ReadOutput(context.Context, ProcessKey, int64, int64) (public.Output, error)
}

// DirectoryEntry describes one child entry returned by DirectoryBrowser.
type DirectoryEntry struct {
	// Name is the base name of the directory entry.
	Name string
	// Path is the joinable target path for navigating into the entry.
	Path string
	// IsDir reports whether the entry is a directory.
	IsDir bool
}

// DirectoryListing is one bounded directory view from an online workspace.
type DirectoryListing struct {
	// ResolvedPath is the canonicalized or normalized path that was listed.
	ResolvedPath string
	// ParentPath is the parent directory path, or empty at a filesystem root.
	ParentPath string
	// Entries lists directory children in deterministic name order.
	Entries []DirectoryEntry
	// Truncated reports whether additional entries exist beyond the page bound.
	Truncated bool
}

// DirectoryBrowser optionally lists directories on an online workspace with file access.
type DirectoryBrowser interface {
	// BrowseDirectory resolves and lists subdirectories under path for the authorized caller.
	BrowseDirectory(context.Context, public.WorkspaceID, string) (DirectoryListing, error)
}
