package domain

import (
	"bytes"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
)

const (
	// MaxEventIDLength bounds dynamic event identifiers to keep index keys compact.
	MaxEventIDLength = eventbuspub.MaxDynamicEventIDBytes
	// MaxWaitInstanceIDLength bounds wait tool instance identifiers persisted in listener ledgers.
	MaxWaitInstanceIDLength = 256

	// CompletionOpReset resets the visible state of a stable session completion address for future waiters.
	CompletionOpReset CompletionOperation = "reset"
	// CompletionOpComplete records one immutable session completion occurrence for a stable completion address.
	CompletionOpComplete CompletionOperation = "complete"

	managedAwaitInstancePrefix = "cli_await_"
)

var (
	// ErrInvalidEventID reports a blank, oversized, or control-character-bearing event identifier.
	ErrInvalidEventID = errors.New("agentcore: invalid event_id")
	// ErrInvalidWaitInstanceID reports a blank, oversized, or control-character-bearing wait instance_id.
	ErrInvalidWaitInstanceID = errors.New("agentcore: invalid wait instance_id")
	// ErrInvalidEventPayload reports an invalid or null JSON payload for an occurred dynamic event.
	ErrInvalidEventPayload = errors.New("agentcore: invalid event payload")
)

// CompletionOperation identifies the lifecycle operation carried by a primary completion intent.
type CompletionOperation string

// EventWaitKey uniquely identifies one active wait instance within a tenant session.
type EventWaitKey struct {
	TenantID   uuid.UUID
	SessionID  public.SessionID
	InstanceID string
}

// DynamicEvent represents one persisted record in public.pending_events.
//
// Ordinary dynamic events follow a one-shot lifecycle (pending -> occurred -> expired).
// Session completion addresses ("session:<session_id>:complete") carry a monotonic
// CompletionSeq watermark and single-occurrence CompletionSourceID, supporting dedicated
// completion resets without mutating already-frozen listener deliveries.
type DynamicEvent struct {
	TenantID           uuid.UUID
	EventID            string
	Payload            jsontext.Value
	OccurredAt         *time.Time
	Deadline           *time.Time
	CompletionSeq      *int64
	CompletionSourceID string
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// EventListener is a delivery candidate, never a copy of the event payload.
// Only tenant-scoped access can supply the completion source.
type EventListener struct {
	TenantID           uuid.UUID
	EventID            string
	ListenerSessionID  public.SessionID
	InstanceID         string
	EventCreatedAt     time.Time
	TimeoutAt          time.Time
	Completion         bool
	OccurredAt         *time.Time
	CompletionSourceID string
}

// EventResolution captures the locked current-state verdict across a watched set of dynamic events.
// Existing listener facts take precedence; ties follow the caller's event order.
// Unconfirmed is true in partial mode when at least one deferred or lagging target prevents proving absence.
type EventResolution struct {
	Occurred    bool
	Event       *DynamicEvent
	Unconfirmed bool
}

// CompletionIntent represents one ordered primary-DB lifecycle publication intent awaiting
// sequential relay to the dedicated events database.
type CompletionIntent struct {
	TenantID        uuid.UUID
	SessionID       public.SessionID
	Seq             int64
	Operation       CompletionOperation
	SourceEventID   string
	ImmutableResult jsontext.Value
	CreatedAt       time.Time
}

// DynamicEventIntent represents one durable primary-DB dynamic event occurrence intent
// unifying external EventBus publication (for explicit await_event listeners) and
// owner-session notification routing (for notify_on_exit / owner-steerable events).
type DynamicEventIntent struct {
	TenantID       uuid.UUID
	EventID        string
	EventKind      eventbuspub.Kind
	OwnerSessionID *public.SessionID
	NotifyOwner    bool
	EventPublished bool
	WorkspaceID    string
	ExecutionID    string
	Payload        jsontext.Value
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// CompletionImmutableResult is the minimal immutable JSON payload captured at primary commit time
// for session completion notifications so subsequent history reverts cannot lose the fact.
type CompletionImmutableResult struct {
	Outcome     CompletionOutcome `json:"outcome"`
	Kind        FailureKind       `json:"kind,omitzero"`
	AbortReason AbortReason       `json:"abort_reason,omitzero"`
	Message     string            `json:"message,omitzero"`
	RevertClock int64             `json:"revert_clock"`
	CommitIndex int64             `json:"commit_index"`
}

// IsValid reports whether op is CompletionOpReset or CompletionOpComplete.
func (op CompletionOperation) IsValid() bool {
	return op == CompletionOpReset || op == CompletionOpComplete
}

// Normalized validates and canonicalizes k by trimming surrounding whitespace on InstanceID.
func (k EventWaitKey) Normalized() (EventWaitKey, error) {
	if k.TenantID == uuid.Nil() {
		return EventWaitKey{}, errors.New("agentcore: wait tenant_id must not be nil")
	}
	if k.SessionID.IsZero() {
		return EventWaitKey{}, errors.New("agentcore: wait session_id must not be zero")
	}
	inst, err := NormalizeWaitInstanceID(k.InstanceID)
	if err != nil {
		return EventWaitKey{}, err
	}
	return EventWaitKey{
		TenantID:   k.TenantID,
		SessionID:  k.SessionID,
		InstanceID: inst,
	}, nil
}

// Validate checks that TenantID, SessionID, and InstanceID are valid.
func (k EventWaitKey) Validate() error {
	_, err := k.Normalized()
	return err
}

// Occurred reports whether this dynamic event currently carries a non-null occurred payload.
func (e DynamicEvent) Occurred() bool {
	return e.OccurredAt != nil && len(bytes.TrimSpace(e.Payload)) > 0
}

// WaitKey returns the wait that owns this listener.
func (l EventListener) WaitKey() EventWaitKey {
	return EventWaitKey{
		TenantID:   l.TenantID,
		SessionID:  l.ListenerSessionID,
		InstanceID: l.InstanceID,
	}
}

// Occurred reports whether this listener has transitioned to an occurred state.
func (l EventListener) Occurred() bool {
	return l.OccurredAt != nil
}

// IsCompletionEventID reports whether raw is a canonical session completion event identifier.
func IsCompletionEventID(raw string) bool {
	parsed, err := eventbuspub.ParseDynamicEventID(raw)
	return err == nil && parsed.IsCompletion()
}

// NewManagedAwaitInstanceID returns a unique listener instance ID for a polling CLI wait.
func NewManagedAwaitInstanceID() string {
	return managedAwaitInstancePrefix + uuid.NewV7().String()
}

// IsManagedAwaitInstanceID reports whether id belongs to a polling CLI wait
// rather than a durable primary-database tool call.
func IsManagedAwaitInstanceID(id string) bool {
	raw, ok := strings.CutPrefix(id, managedAwaitInstancePrefix)
	if !ok {
		return false
	}
	parsed, err := uuid.Parse(raw)
	return err == nil && parsed != uuid.Nil() && parsed.String() == raw
}

// NormalizeEventID trims outer whitespace and enforces non-empty, bounded length, and no control characters.
func NormalizeEventID(raw string) (string, error) {
	return normalizeEventToken(raw, MaxEventIDLength, ErrInvalidEventID)
}

// NormalizeEventIDs validates and deduplicates identifiers in first-occurrence order.
func NormalizeEventIDs(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for i, item := range raw {
		norm, err := NormalizeEventID(item)
		if err != nil {
			return nil, fmt.Errorf("events[%d]: %w", i, err)
		}
		if _, ok := seen[norm]; !ok {
			seen[norm] = struct{}{}
			out = append(out, norm)
		}
	}
	return out, nil
}

// NormalizeWaitInstanceID trims outer whitespace and validates a listener instance_id token.
func NormalizeWaitInstanceID(raw string) (string, error) {
	return normalizeEventToken(raw, MaxWaitInstanceIDLength, ErrInvalidWaitInstanceID)
}

// NormalizeEventPayload validates a single non-null JSON payload for an occurred dynamic event
// and sanitizes U+0000 bytes for PostgreSQL JSONB compatibility. Empty input defaults to "{}".
func NormalizeEventPayload(raw jsontext.Value) (jsontext.Value, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return jsontext.Value(`{}`), nil
	}
	dec := jsontext.NewDecoder(bytes.NewReader(trimmed))
	val, err := dec.ReadValue()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidEventPayload, err)
	}
	if val.Kind() == 'n' {
		return nil, fmt.Errorf("%w: payload must not be JSON null", ErrInvalidEventPayload)
	}
	if _, eofErr := dec.ReadToken(); !errors.Is(eofErr, io.EOF) {
		return nil, fmt.Errorf("%w: trailing tokens after JSON value", ErrInvalidEventPayload)
	}
	sanitized, err := SanitizeJSONForPostgres(trimmed)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidEventPayload, err)
	}
	return jsontext.Value(sanitized), nil
}

func normalizeEventToken(raw string, maxLen int, sentinel error) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", fmt.Errorf("%w: must not be empty", sentinel)
	}
	if len(trimmed) > maxLen {
		return "", fmt.Errorf("%w: length %d exceeds maximum %d", sentinel, len(trimmed), maxLen)
	}
	if strings.IndexFunc(trimmed, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("%w: must not contain control characters", sentinel)
	}
	return trimmed, nil
}
