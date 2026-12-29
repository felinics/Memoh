package domain

import (
	"context"
	"errors"
	"fmt"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

// WakeupReason classifies why a lightweight session wakeup job was enqueued.
// Reason is preserved for observability and intentionally excluded from River deduplication keys.
const (
	// WakeupReasonSteer indicates new user or external steer input was written to the session controls queue.
	WakeupReasonSteer WakeupReason = "steer"
	// WakeupReasonStop settles a cancellation when no worker is listening.
	WakeupReasonStop WakeupReason = "stop"
	// WakeupReasonResume indicates an explicit resume control was enqueued.
	WakeupReasonResume WakeupReason = "resume"
	// WakeupReasonCompact indicates a compaction control was enqueued.
	WakeupReasonCompact WakeupReason = "compact"
	// WakeupReasonSwitchLLM indicates a model/provider switch control was enqueued.
	WakeupReasonSwitchLLM WakeupReason = "switch_llm"
	// WakeupReasonHandoff transfers a live turn released during worker shutdown.
	WakeupReasonHandoff WakeupReason = "handoff"
	// WakeupReasonToolCompleted indicates a tool completion event requires waking the session.
	WakeupReasonToolCompleted WakeupReason = "tool_completed"
	// WakeupReasonEventReady indicates an awaited event became ready and was enqueued as a system control.
	WakeupReasonEventReady WakeupReason = "event_ready"
	// WakeupReasonAwaitTimeout indicates an await deadline expired and was enqueued as a system control.
	WakeupReasonAwaitTimeout WakeupReason = "await_timeout"
	// WakeupReasonRecovery signals a watchdog-detected expired lease, dropped wakeup, or pending cancellation.
	WakeupReasonRecovery WakeupReason = "recovery"
)

// WakeupReason identifies the trigger category of a session wakeup request.
type WakeupReason string

// WakeupRequest describes a lightweight, idempotent signal to wake a session worker.
type WakeupRequest struct {
	// TenantID is the owning tenant UUID of the target session.
	TenantID uuid.UUID
	// SessionID is the typed identifier of the target agent session.
	SessionID public.SessionID
	// Reason records why the wakeup was emitted for observability.
	Reason WakeupReason
	// ExpectedWait is local to the worker, never part of a queued signal.
	ExpectedWait *PendingToolCall `json:"-"`
}

// WakeupHandler executes a single dequeued session wakeup signal (for example acquiring a Redis turn lease).
type WakeupHandler func(ctx context.Context, req WakeupRequest) error

// IsValid reports whether r is a recognized non-empty WakeupReason.
func (r WakeupReason) IsValid() bool {
	switch r {
	case WakeupReasonSteer,
		WakeupReasonStop,
		WakeupReasonResume,
		WakeupReasonCompact,
		WakeupReasonSwitchLLM,
		WakeupReasonHandoff,
		WakeupReasonToolCompleted,
		WakeupReasonEventReady,
		WakeupReasonAwaitTimeout,
		WakeupReasonRecovery:
		return true
	default:
		return false
	}
}

// Validate checks that TenantID, SessionID, and Reason are all valid.
func (r WakeupRequest) Validate() error {
	if r.TenantID == uuid.Nil() {
		return errors.New("agentcore: wakeup tenant_id must not be nil")
	}
	if r.SessionID.IsZero() {
		return errors.New("agentcore: wakeup session_id must not be zero")
	}
	if !r.Reason.IsValid() {
		return fmt.Errorf("agentcore: invalid wakeup reason %q", r.Reason)
	}
	return nil
}
