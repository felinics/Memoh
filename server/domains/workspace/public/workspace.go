// Package public exposes the execution contracts of a workspace.
package public

import (
	"context"
	"strings"
)

const (
	// Online identifies a usable local connection after the handshake.
	Online Availability = "online"
	// Offline means no usable connection was found on the current server.
	Offline Availability = "offline"
	// UnknownAvailability means there is no authoritative local observation.
	UnknownAvailability Availability = "unknown"
)

// API opens a tenant-scoped execution environment using the caller's identity.
type API interface {
	// Open binds a connected run, or the first live operation if offline.
	// Derived views never follow a replacement. Reopen explicitly to switch.
	Open(context.Context, WorkspaceID) (Workspace, error)
}

// Workspace is an opened access handle, not a registration or a grant.
// Derived views share its caller and run binding. Operations recheck access;
// resource management and connection credentials stay outside this interface.
type Workspace interface {
	// ID identifies the selected environment.
	ID() WorkspaceID
	// WithDir derives an independent working directory for commands and files.
	// Paths are interpreted by the target when used. This is not a sandbox.
	WithDir(context.Context, string) (Workspace, error)
	// Files returns operations on the target machine, never the caller's disk.
	Files() FileSystem
	// Command prepares a single-use command. It has no effect until started.
	Command(script string) *Command
	// Attach resumes observation at byte offset without executing a new command.
	// A failed attachment does not mean it is safe to repeat the command.
	Attach(context.Context, ExecutionID, int64) (Process, error)
}

// ProcessResultReader is an optional Workspace capability for resuming callers.
// An absent result does not prove that the process is running or never started.
type ProcessResultReader interface {
	// ProcessResult checks one execution without attaching or waiting. A nil
	// state and nil error mean no outcome has been recorded yet.
	ProcessResult(context.Context, ExecutionID) (*ProcessState, error)
}

// Availability describes the observed route, independent of the caller's grants.
type Availability string

// EnvironmentInfo describes the execution target. Capabilities describe what
// the daemon offers. Every operation must still independently authorize use.
type EnvironmentInfo struct {
	// Availability is a point-in-time observation, never a lease.
	Availability Availability
	// OS reports the target operating system when advertised.
	OS string
	// Arch reports the target architecture when advertised.
	Arch string
	// Files means the machine explicitly offers a file root.
	Files bool
	// Process means the target runs commands with separate standard streams.
	Process bool
	// PTY means the target also runs commands inside a PTY on request.
	PTY bool
	// ProcessInspection permits independent outcome queries without acquiring a reader.
	ProcessInspection bool
	// OutputHistory supports byte-range reads without moving a live cursor.
	OutputHistory bool
	// Interpreters is a comma-separated list of auto-detected host interpreters,
	// default first (kept as a comparable string for value-type snapshots).
	Interpreters string
}

// EnvironmentReader inspects an opened workspace without probing it with a command.
type EnvironmentReader interface {
	// Environment rejects a replaced run. An offline result does not invalidate historical outcomes.
	Environment(context.Context) (EnvironmentInfo, error)
}

// InterpreterList returns the ordered, non-empty interpreter names advertised by the host.
func (e EnvironmentInfo) InterpreterList() []string {
	if e.Interpreters == "" {
		return nil
	}
	parts := strings.Split(e.Interpreters, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
