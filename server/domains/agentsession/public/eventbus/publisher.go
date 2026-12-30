package eventbus

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"uuid"
)

var (
	// ErrInvalidRequest reports a missing tenant identifier or invalid publishing request structure.
	ErrInvalidRequest = errors.New("eventbus: invalid publish request")
	// ErrInvalidPayload reports an invalid, multi-value, or JSON-null occurrence payload.
	ErrInvalidPayload = errors.New("eventbus: invalid occurrence payload")
	// ErrUnsupportedEventKind reports an external publish attempt targeting an internal-only event kind
	// such as KindSessionCompleted, which is driven strictly by primary session lifecycle intents.
	ErrUnsupportedEventKind = errors.New("eventbus: event kind cannot be published externally")
	// ErrDisabled reports that the dedicated dynamic event bus is not enabled on this process.
	ErrDisabled = errors.New("eventbus: dynamic event publishing is disabled")
	// ErrUnavailable reports a retryable storage or transport failure while persisting an event occurrence.
	ErrUnavailable = errors.New("eventbus: dynamic event storage temporarily unavailable")
)

// Publisher is the minimal cross-domain producer contract for publishing external one-shot
// dynamic event occurrences (such as TerminalExited or AskAnswered).
//
// A nil error from Occur guarantees that the occurrence fact and listener notification duty have
// been durably persisted in the dedicated events database; it does not imply downstream Redis
// admission or model execution has already completed. External callers must not forge internal
// session completion events or invoke lifecycle resets through this interface.
type Publisher interface {
	// Occur durably records one external dynamic event occurrence idempotently.
	Occur(ctx context.Context, req OccurRequest) (OccurResult, error)
}

// OccurRequest carries one external dynamic event occurrence to persist.
type OccurRequest struct {
	// TenantID identifies the owning tenant for row-level security isolation.
	TenantID uuid.UUID
	// EventID is the strongly typed canonical external dynamic event identifier.
	EventID DynamicEventID
	// Payload is an optional single non-null JSON value describing the occurrence (empty defaults to "{}").
	Payload jsontext.Value
}

// OccurResult summarizes the persistence outcome of Publisher.Occur.
type OccurResult struct {
	// AlreadyOccurred reports whether the event had already been persisted prior to this call.
	AlreadyOccurred bool
}

// Validate checks that req targets a non-nil tenant, carries a valid external DynamicEventID
// excluding session completions and turn stops, and supplies a single valid non-null JSON payload.
func (r OccurRequest) Validate() error {
	if r.TenantID == uuid.Nil() {
		return fmt.Errorf("%w: tenant_id must not be nil", ErrInvalidRequest)
	}
	if err := r.EventID.Validate(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidRequest, err)
	}
	if r.EventID.IsCompletion() || r.EventID.Kind() == KindTurnStopped {
		return fmt.Errorf("%w: %s is managed by internal session lifecycle relay", ErrUnsupportedEventKind, r.EventID.Kind())
	}
	return validateJSONPayload(r.Payload)
}

func validateJSONPayload(raw jsontext.Value) error {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	dec := jsontext.NewDecoder(bytes.NewReader(trimmed))
	val, err := dec.ReadValue()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidPayload, err)
	}
	if val.Kind() == 'n' {
		return fmt.Errorf("%w: payload must not be JSON null", ErrInvalidPayload)
	}
	if _, eofErr := dec.ReadToken(); !errors.Is(eofErr, io.EOF) {
		return fmt.Errorf("%w: trailing tokens after JSON value", ErrInvalidPayload)
	}
	return nil
}
