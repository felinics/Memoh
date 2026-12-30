package public

import (
	"context"
	"crypto/sha256"
	"strings"
	"time"
	"uuid"

	workspace "github.com/felinics/memoh/v2/server/domains/workspace/public"
	"github.com/felinics/memoh/v2/server/domains/workspace/public/patch"
)

// MaxClientOutputBytes bounds the stdout range in a single read (128 KiB).
// Kept well below the daemon's 1 MiB output ring buffer so multi-chunk drains
// never suffer premature ring eviction while giving 16x more budget than 8 KiB.
const MaxClientOutputBytes = 128 << 10

// DefaultMaxOutputTokens is the default approximate output-token budget (4 bytes/token ≈ 40KB).
const DefaultMaxOutputTokens int64 = 10_000

// MaxOutputTokensLimit caps explicit max_output_tokens requests at MaxClientOutputBytes / 4.
const MaxOutputTokensLimit int64 = MaxClientOutputBytes / 4

// Input outcomes returned by WriteStdin.
const (
	InputOutcomeOK      = "ok"
	InputOutcomeFailed  = "failed"
	InputOutcomeUnknown = "unknown"
)

// WorkspaceConnectRequest asks the host to build secret-free npm install-and-setup
// instructions for the verified tenant member owning an agent session.
type WorkspaceConnectRequest struct {
	// SessionID, InstanceID and WorkerFence identify the pending call. Across
	// processes only these identifiers and TenantID are sent to the connector.
	SessionID SessionID
	// InstanceID is the committed tool instance, not a provider call ID.
	InstanceID string
	// WorkerFence is the lease digest, never the raw token.
	WorkerFence string
	// TenantID scopes the membership check to the session's owning tenant.
	TenantID uuid.UUID
	// ActorID identifies the verified tenant member owning the session.
	ActorID uuid.UUID
	// Name is the optional display label / tool intent.
	Name string
	// Workdir is the optional initial working directory passed through to memoh setup.
	Workdir string
	// PowerShell selects the Windows PowerShell install command.
	PowerShell bool
}

// WorkspaceConnectCommand carries secret-free npm install-and-setup instructions.
// EnrollmentID and ExpiresAt remain only to reject legacy secret-bearing responses.
type WorkspaceConnectCommand struct {
	// EnrollmentID must be empty; agent connect guidance never creates an enrollment.
	EnrollmentID string
	// Command is the secret-free npm install and memoh setup command.
	Command string
	// ServerOrigin is the normalized http:// or https:// origin embedded in Command.
	ServerOrigin string
	// ExpiresAt must be zero; agent connect guidance carries no token expiration.
	ExpiresAt time.Time
	// Name is the optional validated tool intent label.
	Name string
}

// WorkspaceConnectIssuer returns secret-free device connect instructions for an agent turn.
type WorkspaceConnectIssuer func(context.Context, WorkspaceConnectRequest) (WorkspaceConnectCommand, error)

// BindingRequest identifies the workspace bound to the session under the current worker lease.
// Tool discovery does not require or create a pending invocation.
type BindingRequest struct {
	// IncludeContext asks for project instructions and skill metadata on first use.
	IncludeContext bool
	// TenantID scopes both the session and workspace lookups.
	TenantID uuid.UUID
	// SessionID identifies the session that owns this binding.
	SessionID SessionID
	// WorkspaceID must match the workspace chosen by the authenticated user.
	WorkspaceID workspace.WorkspaceID
	// WorkerFence identifies the current lease by digest, not by token.
	WorkerFence string
}

// BindingIntent is resolved from committed settings, never a worker-supplied path.
type BindingIntent struct {
	// ActorID identifies the member who owns this session.
	ActorID uuid.UUID
	// Directory is the path chosen when the workspace was bound.
	Directory string
}

// WorkspaceContext contains no tool grants or skill bodies. Paths are on the target.
type WorkspaceContext struct {
	// Cwd is the working directory resolved by the target.
	Cwd string `json:"cwd"`
	// Instructions follow project precedence, from the root to Cwd.
	Instructions []ProjectInstruction `json:"instructions,omitempty"`
	// Skills contains the effective entry for each discovered name.
	Skills []Skill `json:"skills,omitempty"`
	// Incomplete indicates that the scan omitted or truncated context.
	Incomplete bool `json:"incomplete,omitempty"`
}

// ProjectInstruction preserves the source of each applicable instruction.
type ProjectInstruction struct {
	// Path locates the source relative to the working directory.
	Path string `json:"path"`
	// Text is the original content within the shared instruction budget.
	Text string `json:"text"`
}

// Skill describes a document the model can read through an existing terminal.
type Skill struct {
	// Name identifies the skill in this project.
	Name string `json:"name"`
	// Description helps the model decide when to read the document.
	Description string `json:"description"`
	// Path locates the document relative to the working directory.
	Path string `json:"path"`
}

// WorkspaceCatalogEntry summarizes one available workspace for ContextPrefix projection.
// It contains only executor and custom script names, never custom script bodies.
type WorkspaceCatalogEntry struct {
	// ID is the public workspace TypeID (wks_...).
	ID string `json:"id"`
	// Name is the workspace display name.
	Name string `json:"name"`
	// Availability is "online", "offline", or "unknown".
	Availability string `json:"availability"`
	// Current marks the workspace currently bound to this session.
	Current bool `json:"current,omitempty"`
	// Executors lists detected builtin script executor names (default first).
	Executors []string `json:"executors,omitempty"`
	// CustomScripts lists registered custom script names (never script bodies).
	CustomScripts []string `json:"custom_scripts,omitempty"`
}

// WorkspaceCatalog holds the verified member's visible workspaces projected into ContextPrefix.
type WorkspaceCatalog struct {
	// Workspaces lists visible workspaces, current workspace first when present.
	Workspaces []WorkspaceCatalogEntry `json:"workspaces,omitempty"`
}

// WorkspaceCapabilities describes available tools, not permission to dispatch them.
type WorkspaceCapabilities struct {
	// Source identifies the access revision and machine connection, not a grant.
	Source string
	// Directory is the original session binding, distinct from the resolved cwd.
	Directory string
	// Name is the display name of the bound registration.
	Name string
	// Shell is the daemon's script executor, if known.
	Shell string
	// Interpreters is a comma-separated list of auto-detected host interpreters, default first.
	Interpreters string
	// CustomScripts is a comma-separated list of registered custom script names on this workspace.
	CustomScripts string
	// CLI indicates terminal command discovery support. Without it, no managed commands are available.
	CLI bool
	// CanAsk permits conditional guidance, subject to discovery in the actual terminal.
	CanAsk bool
	// CanAgent indicates availability of managed session, agent and schedule commands.
	CanAgent bool
	// CanReadProviders indicates availability of provider and model catalog reads.
	CanReadProviders bool
	// CanWriteProviders indicates availability of write-authorized provider commands.
	CanWriteProviders bool
	// Project is returned only when requested and available.
	Project *WorkspaceContext
	// Catalog is returned only when IncludeContext is requested and available.
	Catalog *WorkspaceCatalog
	// CanStart indicates whether a new command can be requested.
	CanStart bool
	// CanInspect indicates whether the worker can request execution summaries.
	CanInspect bool
	// CanReadOutput indicates whether the worker can request pipe ranges.
	CanReadOutput bool
	// CanStop indicates whether the worker can request a stop.
	CanStop bool
	// CanWriteStdin indicates whether the worker can write input to an active execution.
	CanWriteStdin bool
	// CanPatch indicates whether the workspace supports whole patches.
	CanPatch bool
}

// Invocation identifies an exact persisted dispatch, never a provider call ID.
// The actor and arguments are resolved at the connector, not supplied by the worker.
type Invocation struct {
	// TenantID scopes both the session and workspace lookups.
	TenantID uuid.UUID
	// SessionID identifies the session that owns this binding.
	SessionID SessionID
	// WorkspaceID must match the workspace chosen by the authenticated user.
	WorkspaceID workspace.WorkspaceID
	// InstanceID distinguishes pending calls even when a provider reuses a call ID.
	InstanceID string
	// DispatchID identifies the dispatch committed for this instance.
	DispatchID string
	// WorkerFence is the lease digest, never the token. Preserve it across forwarding.
	WorkerFence string
}

// ExecutionRequest binds a pending call to one command attempt.
type ExecutionRequest struct {
	Invocation
	// ExecutionID identifies the attempt reserved by the original start.
	ExecutionID workspace.ExecutionID
}

// ExecutionResult reports evidence only for the requested attempt.
type ExecutionResult struct {
	// ExecutionID identifies the attempt reserved by the original start.
	ExecutionID workspace.ExecutionID
	// Phase describes the strongest confirmed evidence, not an inferred exit.
	Phase workspace.ExecutionPhase
	// A missing exit code is distinct from zero.
	ExitCode *int32
	// Signal is the reported termination signal, if known.
	Signal string
}

// InputResult reports the outcome of one stdin write attempt.
type InputResult struct {
	// ExecutionID identifies the attempt targeted by the write.
	ExecutionID workspace.ExecutionID
	// Outcome is ok, failed, or unknown.
	Outcome string
}

// OutputResult pairs the authorized summary with the stdout range.
type OutputResult struct {
	// Execution is the summary of the same attempt as the returned range.
	Execution ExecutionResult
	// Output contains the bounded stdout range.
	Output ClientOutput
}

// ClientOutput contains one output range from an execution.
type ClientOutput struct {
	// Stdout is the returned byte range. Its segments separate stdout, stderr and
	// merged PTY output, which all share one offset.
	Stdout ClientOutputRange
}

// ClientOutputRange describes one output read. A gap before the range is
// independent of whether the returned bytes reached EOF or a read limit.
type ClientOutputRange struct {
	// Data holds untrusted bytes, not necessarily UTF-8.
	Data []byte
	// Segments split Data by source, with lengths that sum to len(Data).
	Segments []workspace.OutputSegment
	// Offset is the starting byte position resolved from the pending call.
	Offset int64
	// NextOffset advances by exactly the number of bytes returned.
	NextOffset int64
	// EOF means the output stream ended, not that the process exited.
	EOF bool
	// Truncated indicates that the read was cut short by a limit.
	Truncated bool
	// Lost indicates missing output, not an unknown process outcome.
	Lost bool
	// Unavailable means the range could not be read and the cursor did not advance.
	Unavailable bool
}

// WorkspaceOperations checks tenant membership and the session binding on every call.
// A non-nil error invalidates all evidence. Never repeat an uncertain mutation.
type WorkspaceOperations interface {
	// StartExecution sends the original command once under the dispatch lease.
	StartExecution(context.Context, ExecutionRequest) (ExecutionResult, error)
	// InspectExecution is the only recovery after a lost start or stop response.
	InspectExecution(context.Context, ExecutionRequest) (ExecutionResult, error)
	// StopExecution requests a stop once, without waiting for exit or reading output.
	StopExecution(context.Context, ExecutionRequest) (ExecutionResult, error)
	// WriteStdin sends the bound input once to the original active execution.
	WriteStdin(context.Context, ExecutionRequest) (InputResult, error)
	// ReadOutput reads stdout from the persisted offset without attaching.
	ReadOutput(context.Context, ExecutionRequest) (OutputResult, error)
	// ApplyPatch sends the bound patch once. Verified partial changes have a nil error.
	// Never inspect or replay a patch.
	ApplyPatch(context.Context, Invocation) (*patch.Result, error)
	// WorkspaceCapabilities checks the current binding without claiming a dispatch.
	WorkspaceCapabilities(context.Context, BindingRequest) (WorkspaceCapabilities, error)
}

// StartIntent contains the authenticated actor and the original script.
type StartIntent struct {
	// ActorID identifies the authenticated session owner.
	ActorID uuid.UUID
	// Script is the original pending script, never supplied by the transport.
	Script string
	// Interpreter optionally selects a host interpreter or a registered custom script.
	Interpreter string
	// TTY requests a PTY instead of separate standard streams.
	TTY bool
	// Env holds optional environment overrides from the pending start call.
	Env map[string]string
	// Directory is the directory bound by the user for this session.
	Directory string
	// DisplayName is the optional public label on the start call.
	DisplayName string
}

// InputIntent contains the authenticated actor and the original input bytes.
type InputIntent struct {
	// ActorID identifies the authenticated session owner.
	ActorID uuid.UUID
	// Data holds the verbatim UTF-8 input bytes from the pending write call.
	Data []byte
	// CloseStdin sends end of file after Data. A PTY rejects the request.
	CloseStdin bool
}

// OutputIntent contains the authenticated actor and committed byte offset.
type OutputIntent struct {
	// ActorID identifies the authenticated session owner.
	ActorID uuid.UUID
	// Offset is the recorded starting byte position in the output.
	Offset int64
}

// PatchIntent contains the authenticated actor, pending patch and bound directory.
type PatchIntent struct {
	// ActorID identifies the authenticated session owner.
	ActorID uuid.UUID
	// Patch is the original pending patch text, not a command.
	Patch string
	// Directory is the directory bound by the user for this session.
	Directory string
}

// ClientAuthority resolves the original binding and, for tool calls, the exact
// pending dispatch. Recheck the same session revision, owner and live lease
// before delivery. These checks do not grant workspace access.
type ClientAuthority interface {
	// ResolveStart checks the original start dispatch before releasing its command.
	ResolveStart(context.Context, ExecutionRequest) (StartIntent, func(context.Context) error, error)
	// ResolveInspect verifies the original attempt and returns only the actor, including after handoff.
	ResolveInspect(context.Context, ExecutionRequest) (uuid.UUID, func(context.Context) error, error)
	// ResolveStop also requires the lease that first bound this stop dispatch.
	ResolveStop(context.Context, ExecutionRequest) (uuid.UUID, func(context.Context) error, error)
	// ResolveInput verifies the original write dispatch and returns the original input.
	ResolveInput(context.Context, ExecutionRequest) (InputIntent, func(context.Context) error, error)
	// ResolveOutput retrieves the authorized offset from the persisted call.
	ResolveOutput(context.Context, ExecutionRequest) (OutputIntent, func(context.Context) error, error)
	// ResolvePatch verifies the original dispatch and returns the patch without consuming it.
	ResolvePatch(context.Context, Invocation) (PatchIntent, func(context.Context) error, error)
	// ResolveBinding verifies the user binding and current lease without requiring a pending call.
	ResolveBinding(context.Context, BindingRequest) (BindingIntent, func(context.Context) error, error)
	// ClaimDispatch consumes a claimable pending action once on the connection holder.
	ClaimDispatch(context.Context, Invocation) error
}

// InterpreterList returns the ordered, non-empty interpreter names advertised by the workspace.
func (w WorkspaceCapabilities) InterpreterList() []string {
	if w.Interpreters == "" {
		if w.Shell != "" {
			return []string{w.Shell}
		}
		return nil
	}
	parts := strings.Split(w.Interpreters, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// CustomScriptList returns the ordered, non-empty custom script names registered on the workspace.
func (w WorkspaceCapabilities) CustomScriptList() []string {
	if w.CustomScripts == "" {
		return nil
	}
	parts := strings.Split(w.CustomScripts, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ValidTarget checks the unbound enrollment identity, not its authority.
func (r WorkspaceConnectRequest) ValidTarget() bool {
	return r.TenantID != uuid.Nil() && !r.SessionID.IsZero() && validDispatchID(r.InstanceID) && validWorkerFence(r.WorkerFence)
}

// Valid checks the binding identity and digest format, not ownership.
func (b BindingRequest) Valid() bool {
	return b.TenantID != uuid.Nil() && !b.SessionID.IsZero() && !b.WorkspaceID.IsZero() && validWorkerFence(b.WorkerFence)
}

// Valid requires canonical UUIDv7 tool instance and dispatch identifiers.
func (i Invocation) Valid() bool {
	return i.TenantID != uuid.Nil() && !i.SessionID.IsZero() && !i.WorkspaceID.IsZero() &&
		i.HasWellFormedWorkerFence() && validDispatchID(i.InstanceID) && validDispatchID(i.DispatchID)
}

func validDispatchID(raw string) bool {
	id, err := uuid.Parse(raw)
	return err == nil && id.String() == raw && id[6]>>4 == 7 && id[8]>>6 == 2
}

// Valid requires an exact invocation and a nonzero execution identity.
func (r ExecutionRequest) Valid() bool {
	return r.Invocation.Valid() && !r.ExecutionID.IsZero()
}

// HasValidExitEvidence checks the phase, exit code and signal together.
// A confirmed non-start may have no exit status. Signal numbers vary by
// platform; never infer a code or forward the daemon's free-form text.
func (r ExecutionResult) HasValidExitEvidence() bool {
	switch r.Phase {
	case workspace.ExecutionPhaseRegistered, workspace.ExecutionPhaseStartUnconfirmed,
		workspace.ExecutionPhaseRunning, workspace.ExecutionPhaseOutcomeUnknown:
		return r.ExitCode == nil && r.Signal == ""
	case workspace.ExecutionPhaseFinished:
		if r.Signal == "" {
			return true
		}
	default:
		return false
	}
	switch r.Signal {
	case "SIGHUP", "SIGINT", "SIGQUIT", "SIGILL", "SIGTRAP", "SIGABRT", "SIGBUS", "SIGFPE",
		"SIGKILL", "SIGUSR1", "SIGSEGV", "SIGUSR2", "SIGPIPE", "SIGALRM", "SIGTERM", "SIGSTKFLT",
		"SIGCHLD", "SIGCONT", "SIGSTOP", "SIGTSTP", "SIGTTIN", "SIGTTOU", "SIGURG", "SIGXCPU",
		"SIGXFSZ", "SIGVTALRM", "SIGPROF", "SIGWINCH", "SIGIO", "SIGPWR", "SIGSYS", "SIGEMT", "SIGINFO":
		return r.ExitCode == nil || (*r.ExitCode > 128 && *r.ExitCode <= 255)
	default:
		return false
	}
}

// HasWellFormedWorkerFence checks the digest format, not lease ownership.
func (i Invocation) HasWellFormedWorkerFence() bool {
	return validWorkerFence(i.WorkerFence)
}

func validWorkerFence(fence string) bool {
	if len(fence) != sha256.Size*2 {
		return false
	}
	for _, c := range fence {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Valid checks that the input result matches id and reports a supported outcome.
func (r InputResult) Valid(id workspace.ExecutionID) bool {
	if id.IsZero() || r.ExecutionID != id {
		return false
	}
	return ValidInputOutcome(r.Outcome)
}

// ValidInputOutcome reports whether outcome is one of ok, failed, or unknown.
func ValidInputOutcome(outcome string) bool {
	switch outcome {
	case InputOutcomeOK, InputOutcomeFailed, InputOutcomeUnknown:
		return true
	default:
		return false
	}
}

// Valid checks the stdout range. An empty read need not indicate EOF.
func (o ClientOutput) Valid() bool {
	return o.Stdout.valid()
}

func (r ClientOutputRange) valid() bool {
	if len(r.Data) > MaxClientOutputBytes || r.Offset < 0 || r.NextOffset < r.Offset || r.NextOffset-r.Offset != int64(len(r.Data)) ||
		!workspace.ValidSegments(r.Segments, len(r.Data)) {
		return false
	}
	if r.Unavailable {
		return len(r.Data) == 0 && !r.EOF && !r.Truncated && !r.Lost
	}
	return !r.EOF || !r.Truncated
}
