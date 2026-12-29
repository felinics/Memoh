package domain

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
)

const (
	// AwaitEventToolName is the canonical built-in tool name for asynchronous waits.
	AwaitEventToolName = "await_event"
	// MinAwaitTimeoutSeconds is the minimum positive timeout duration accepted by await_event.
	MinAwaitTimeoutSeconds int64 = 1
	// MaxAwaitTimeoutSeconds bounds timeout seconds so time.Duration conversion never overflows.
	MaxAwaitTimeoutSeconds int64 = math.MaxInt64 / int64(time.Second)
	// MaxAwaitEventIDs bounds how many event identifiers a single await_event call may watch.
	MaxAwaitEventIDs = 64

	// AwaitErrCodeInvalidArguments and related codes classify await_event validation failures.
	AwaitErrCodeInvalidArguments      = "invalid_arguments"
	AwaitErrCodeUnknownField          = "unknown_field"
	AwaitErrCodeInvalidEvents         = "invalid_events"
	AwaitErrCodeTooManyEvents         = "too_many_events"
	AwaitErrCodeInvalidEventID        = "invalid_event_id"
	AwaitErrCodeInvalidMessage        = "invalid_message"
	AwaitErrCodeInvalidTimeout        = "invalid_timeout"
	AwaitErrCodeEventNotAuthorized    = "event_not_authorized"
	AwaitErrCodeDynamicEventsDisabled = "dynamic_events_disabled"

	awaitFieldEvents  = "events"
	awaitFieldMessage = "message"
	awaitFieldTimeout = "timeout"
)

var (
	// ErrInvalidAwaitArgs reports syntax-invalid arguments on an await_event tool call.
	ErrInvalidAwaitArgs = errors.New("agentcore: invalid await_event arguments")
	// ErrUnauthorizedAwaitEvent reports an await_event call watching an event outside the session's authorization scope.
	ErrUnauthorizedAwaitEvent = errors.New("agentcore: unauthorized await event")
)

// AwaitValidationError carries a deterministic, field-level error classification for await_event tool results
// without exposing internal Go, JSON decoder, or database error details.
type AwaitValidationError struct {
	Code    string
	Field   string
	Message string
	cause   error
}

// AwaitEventArgs holds validated syntax-level arguments parsed from an await_event tool invocation.
type AwaitEventArgs struct {
	// Events keeps the first occurrence of each target in caller order.
	Events []eventbuspub.DynamicEventID
	// RawEvents preserves the parsed DynamicEventID values in the caller's original array order
	// so authorization errors report accurate original events[n] indices.
	RawEvents []eventbuspub.DynamicEventID
	// Message describes the reason for waiting.
	Message string
	// Timeout is the wait duration in positive integer seconds.
	Timeout int64
}

// AwaitMeta stores structured normalized metadata persisted inside PendingToolCall.AwaitMeta.
// The internal JSON key "event_ids" is preserved for persisted history compatibility.
type AwaitMeta struct {
	EventIDs []string `json:"event_ids,omitzero"`
	Message  string   `json:"message,omitzero"`
}

type awaitResult struct {
	Status      string         `json:"status"`
	ExecutionID string         `json:"execution_id,omitzero"`
	Timestamp   time.Time      `json:"timestamp"`
	Events      []string       `json:"events"`
	EventID     string         `json:"event_id,omitzero"`
	OccurredAt  *time.Time     `json:"occurred_at,omitzero"`
	Payload     jsontext.Value `json:"payload,omitzero"`
	Reason      string         `json:"reason,omitzero"`
	Message     string         `json:"message,omitzero"`
}

// Error implements error.
func (e *AwaitValidationError) Error() string {
	if e == nil {
		return ""
	}
	if e.Field != "" {
		return fmt.Sprintf("%s (%s): %s", e.Code, e.Field, e.Message)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap allows errors.Is matching against ErrInvalidAwaitArgs or ErrUnauthorizedAwaitEvent.
func (e *AwaitValidationError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// EventIDs returns the canonical targets in caller order.
func (a AwaitEventArgs) EventIDs() []string {
	if len(a.Events) == 0 {
		return nil
	}
	out := make([]string, len(a.Events))
	for i, ev := range a.Events {
		out[i] = ev.String()
	}
	return out
}

// ParseAwaitEventArgs strictly validates raw await_event JSON arguments using the canonical "events"
// field and public/eventbus.ParseDynamicEventID. Raw array length and original element indices are
// checked prior to deduplication so field-level errors preserve original positions.
func ParseAwaitEventArgs(raw jsontext.Value) (AwaitEventArgs, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return AwaitEventArgs{}, newAwaitArgError(AwaitErrCodeInvalidArguments, "", "Arguments must be a JSON object.")
	}
	var obj map[string]jsontext.Value
	if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
		return AwaitEventArgs{}, newAwaitArgError(AwaitErrCodeInvalidArguments, "", "Arguments must be a valid JSON object.")
	}
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		switch key {
		case awaitFieldEvents, awaitFieldMessage, awaitFieldTimeout:
		case "execution_id", "offset", "yield_time_ms":
			return AwaitEventArgs{}, newAwaitArgError(
				AwaitErrCodeUnknownField,
				key,
				fmt.Sprintf("Cannot mix %q with event-wait arguments: use either {message, timeout, events?} for event/timer waits or {execution_id, offset?, yield_time_ms?} for execution waits.", key),
			)
		case "event_ids":
			return AwaitEventArgs{}, newAwaitArgError(
				AwaitErrCodeUnknownField,
				key,
				`Unknown field "event_ids": use "events" for canonical dynamic event IDs.`,
			)
		default:
			return AwaitEventArgs{}, newAwaitArgError(AwaitErrCodeUnknownField, key, fmt.Sprintf("Unknown field %q.", key))
		}
	}

	events, rawEvents, err := parseAwaitEventsField(obj[awaitFieldEvents])
	if err != nil {
		return AwaitEventArgs{}, err
	}
	message, err := parseAwaitMessageField(obj[awaitFieldMessage])
	if err != nil {
		return AwaitEventArgs{}, err
	}
	timeout, err := parseAwaitTimeoutField(obj[awaitFieldTimeout])
	if err != nil {
		return AwaitEventArgs{}, err
	}
	return AwaitEventArgs{
		Events:    events,
		RawEvents: rawEvents,
		Message:   message,
		Timeout:   timeout,
	}, nil
}

func parseAwaitEventsField(raw jsontext.Value) ([]eventbuspub.DynamicEventID, []eventbuspub.DynamicEventID, error) {
	if len(raw) == 0 {
		return nil, nil, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		return nil, nil, newAwaitArgError(AwaitErrCodeInvalidEvents, "events", "Field events must be an array of strings, not null.")
	}
	var rawItems []jsontext.Value
	if err := json.Unmarshal(trimmed, &rawItems); err != nil || rawItems == nil {
		return nil, nil, newAwaitArgError(AwaitErrCodeInvalidEvents, "events", "Field events must be an array of strings.")
	}
	if len(rawItems) > MaxAwaitEventIDs {
		return nil, nil, newAwaitArgError(AwaitErrCodeTooManyEvents, "events", fmt.Sprintf("Field events must contain at most %d entries.", MaxAwaitEventIDs))
	}
	if len(rawItems) == 0 {
		return nil, nil, nil
	}
	rawEvents := make([]eventbuspub.DynamicEventID, 0, len(rawItems))
	events := make([]eventbuspub.DynamicEventID, 0, len(rawItems))
	seen := make(map[eventbuspub.DynamicEventID]bool, len(rawItems))
	for i, itemRaw := range rawItems {
		field := "events[" + strconv.Itoa(i) + "]"
		var s string
		if err := json.Unmarshal(itemRaw, &s); err != nil {
			return nil, nil, newAwaitArgError(AwaitErrCodeInvalidEventID, field, "Expected a canonical dynamic event identifier string.")
		}
		ev, err := eventbuspub.ParseDynamicEventID(s)
		if err != nil {
			return nil, nil, newAwaitArgError(AwaitErrCodeInvalidEventID, field, "Expected a canonical dynamic event identifier.")
		}
		rawEvents = append(rawEvents, ev)
		if !seen[ev] {
			seen[ev] = true
			events = append(events, ev)
		}
	}
	return events, rawEvents, nil
}

func parseAwaitMessageField(raw jsontext.Value) (string, error) {
	if len(raw) == 0 {
		return "", newAwaitArgError(AwaitErrCodeInvalidMessage, awaitFieldMessage, "Field message must be a nonempty string.")
	}
	var msg string
	if err := json.Unmarshal(raw, &msg); err != nil {
		return "", newAwaitArgError(AwaitErrCodeInvalidMessage, awaitFieldMessage, "Field message must be a nonempty string.")
	}
	trimmed, err := ValidateToolTitle(msg)
	if err != nil {
		return "", newAwaitArgError(AwaitErrCodeInvalidMessage, awaitFieldMessage, "Field message must be nonblank single-line text.")
	}
	return trimmed, nil
}

func parseAwaitTimeoutField(raw jsontext.Value) (int64, error) {
	if len(raw) == 0 {
		return 0, newAwaitArgError(AwaitErrCodeInvalidTimeout, "timeout", "Field timeout is required.")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] == '"' || bytes.ContainsAny(trimmed, ".eE") {
		return 0, newAwaitArgError(AwaitErrCodeInvalidTimeout, "timeout", "Field timeout must be a positive integer number of seconds.")
	}
	var sec int64
	if err := json.Unmarshal(trimmed, &sec); err != nil {
		return 0, newAwaitArgError(AwaitErrCodeInvalidTimeout, "timeout", "Field timeout must be a positive integer number of seconds.")
	}
	if sec < MinAwaitTimeoutSeconds || sec > MaxAwaitTimeoutSeconds {
		return 0, newAwaitArgError(
			AwaitErrCodeInvalidTimeout,
			"timeout",
			fmt.Sprintf("Field timeout must be between %d and %d seconds.", MinAwaitTimeoutSeconds, MaxAwaitTimeoutSeconds),
		)
	}
	return sec, nil
}

// EncodeAwaitMeta marshals structured await metadata into JSON for PendingToolCall.AwaitMeta.
func EncodeAwaitMeta(meta AwaitMeta) (jsontext.Value, error) {
	normIDs, err := NormalizeEventIDs(meta.EventIDs)
	if err != nil {
		return nil, err
	}
	meta.EventIDs = normIDs
	meta.Message = strings.TrimSpace(meta.Message)
	raw, err := json.Marshal(meta)
	if err != nil {
		return nil, fmt.Errorf("agentcore: encode await_meta: %w", err)
	}
	return jsontext.Value(raw), nil
}

// DecodeAwaitMeta decodes structured await metadata from PendingToolCall.AwaitMeta.
// Empty or JSON-null input returns a zero AwaitMeta without error.
func DecodeAwaitMeta(raw jsontext.Value) (AwaitMeta, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return AwaitMeta{}, nil
	}
	var meta AwaitMeta
	if err := json.Unmarshal(trimmed, &meta); err != nil {
		return AwaitMeta{}, fmt.Errorf("%w: decode await_meta: %w", ErrInvalidAwaitArgs, err)
	}
	normIDs, err := NormalizeEventIDs(meta.EventIDs)
	if err != nil {
		return AwaitMeta{}, fmt.Errorf("%w: %w", ErrInvalidAwaitArgs, err)
	}
	meta.EventIDs = normIDs
	meta.Message = strings.TrimSpace(meta.Message)
	return meta, nil
}

// ExtractAwaitMeta resolves normalized AwaitMeta from a PendingToolCall, preferring AwaitMeta
// and falling back to Arguments when AwaitMeta is absent.
func ExtractAwaitMeta(call PendingToolCall) (AwaitMeta, error) {
	if hasNonNullJSON(call.AwaitMeta) {
		return DecodeAwaitMeta(call.AwaitMeta)
	}
	if hasNonNullJSON(call.Arguments) {
		args, err := ParseAwaitEventArgs(call.Arguments)
		if err != nil {
			return AwaitMeta{}, err
		}
		return AwaitMeta{EventIDs: args.EventIDs(), Message: args.Message}, nil
	}
	return AwaitMeta{}, nil
}

// DefaultAuthorizeAwaitEvent enforces fail-closed listener authorization by typed DynamicEventID
// without guessing ownership from ad-hoc string slicing:
//   - KindAskAnswered: permitted only for the calling session itself.
//   - KindTerminalExited: denied by default until a workspace ownership resolver is injected.
//   - KindSessionCompleted: denied by default until an explicit session relationship resolver is injected.
func DefaultAuthorizeAwaitEvent(session public.SessionID, ev eventbuspub.DynamicEventID) error {
	if session.IsZero() {
		return newAwaitAuthError("", "Calling session_id must not be zero.")
	}
	if err := ev.Validate(); err != nil {
		return newAwaitAuthError("", "Event identifier is not canonical.")
	}
	switch ev.Kind() {
	case eventbuspub.KindAskAnswered:
		targetSession, ok := ev.SessionID()
		if ok && targetSession == session {
			return nil
		}
		return newAwaitAuthError("", "Session is not authorized to watch another session's ask event.")
	case eventbuspub.KindTerminalExited:
		return newAwaitAuthError("", "Terminal exit event authorization requires a configured workspace ownership resolver.")
	case eventbuspub.KindSessionCompleted:
		return newAwaitAuthError("", "Session completion event authorization requires an explicit session relationship.")
	default:
		return newAwaitAuthError("", "Unsupported dynamic event kind.")
	}
}

// DefaultAuthorizeAwaitEvents checks DefaultAuthorizeAwaitEvent for every event in events,
// reporting the first unauthorized element's field index ("events[n]").
func DefaultAuthorizeAwaitEvents(session public.SessionID, events []eventbuspub.DynamicEventID) error {
	for i, ev := range events {
		if err := DefaultAuthorizeAwaitEvent(session, ev); err != nil {
			field := "events[" + strconv.Itoa(i) + "]"
			if ae, ok := errors.AsType[*AwaitValidationError](err); ok {
				return newAwaitAuthError(field, ae.Message)
			}
			return newAwaitAuthError(field, "Session is not authorized to watch this event.")
		}
	}
	return nil
}

// IsDynamicAwait identifies a pending subscription, not a timer or an ordinary
// tool carrying rejected await arguments. The owner still checks authorization.
func (c PendingToolCall) IsDynamicAwait() bool {
	if c.Kind != PendingCallKindAwaitEvent || c.TimeoutAt == nil || c.TimeoutAt.IsZero() || c.HasImmediateOutcome() {
		return false
	}
	meta, err := ExtractAwaitMeta(c)
	return err == nil && len(meta.EventIDs) > 0
}

// EarliestAwaitTimeout returns the earliest non-zero UTC TimeoutAt across all pending await calls,
// or nil when no pending await call carries a valid TimeoutAt.
func EarliestAwaitTimeout(calls []PendingToolCall) *time.Time {
	var earliest *time.Time
	for _, call := range calls {
		if !call.IsAwaitCall() || call.TimeoutAt == nil || call.TimeoutAt.IsZero() {
			continue
		}
		candidate := call.TimeoutAt.UTC()
		if earliest == nil || candidate.Before(*earliest) {
			t := candidate
			earliest = &t
		}
	}
	return earliest
}

func (r awaitResult) toolResult() ToolResult {
	out, err := json.Marshal(r)
	if err != nil {
		return AwaitStructuredErrorResult(AwaitErrCodeInvalidArguments, "", "Invalid wait result.")
	}
	return ToolResult{Output: out}
}

// AwaitEventOccurredResult keeps the occurrence time distinct from the settlement time.
func AwaitEventOccurredResult(meta AwaitMeta, event DynamicEvent, now time.Time) ToolResult {
	return awaitResult{
		Status: "event_occurred", Timestamp: now.UTC(), Events: meta.EventIDs,
		EventID: event.EventID, OccurredAt: event.OccurredAt, Payload: event.Payload,
	}.toolResult()
}

// AwaitTimedOutResult reports a deadline reached without an event.
func AwaitTimedOutResult(meta AwaitMeta, now time.Time) ToolResult {
	return awaitResult{Status: "timed_out", Timestamp: now.UTC(), Events: meta.EventIDs, Message: meta.Message}.toolResult()
}

// AwaitInterruptedByUserResult reports a wait displaced by a new message.
func AwaitInterruptedByUserResult(meta AwaitMeta, now time.Time) ToolResult {
	return awaitResult{
		Status: string(SettlementInterrupted), Timestamp: now.UTC(), Events: meta.EventIDs,
		Reason: "user_input", Message: "Wait interrupted by new user message.",
	}.toolResult()
}

// ExecutionAwaitInterruptedByUserResult reports an execution wait displaced by a new user message
// while preserving the allocated execution_id so the running script is never orphaned.
func ExecutionAwaitInterruptedByUserResult(executionID string, now time.Time) ToolResult {
	return awaitResult{
		Status:      string(SettlementInterrupted),
		ExecutionID: executionID,
		Timestamp:   now.UTC(),
		Reason:      "user_input",
		Message:     "Wait interrupted by new user message. The script may still be running in the background.",
	}.toolResult()
}

// CancelledExecutionResult records a cancelled execution start or wait while preserving
// an already-allocated execution_id so the model and user can still track or stop it.
func CancelledExecutionResult(executionID string) ToolResult {
	if executionID == "" {
		return ToolResult{IsError: true, Output: []byte(`"Tool execution cancelled."`)}
	}
	out, err := json.Marshal(struct {
		ExecutionID string `json:"execution_id"`
		Error       string `json:"error"`
	}{
		ExecutionID: executionID,
		Error:       "Tool execution cancelled. The script may still be running in the background.",
	})
	if err != nil {
		return ToolResult{IsError: true, Output: []byte(`"Tool execution cancelled."`)}
	}
	return ToolResult{IsError: true, Output: out}
}

// AwaitInterruptedBySiblingResult reports a wait displaced by another call's event.
func AwaitInterruptedBySiblingResult(meta AwaitMeta, now time.Time) ToolResult {
	return awaitResult{
		Status: string(SettlementInterrupted), Timestamp: now.UTC(), Events: meta.EventIDs,
		Reason: "sibling_event_triggered", Message: "Another wait in this batch received an event.",
	}.toolResult()
}

// AwaitInterruptedByExecutionResult reports a wait displaced by a background execution completion.
func AwaitInterruptedByExecutionResult(meta AwaitMeta, now time.Time) ToolResult {
	return awaitResult{
		Status: string(SettlementInterrupted), Timestamp: now.UTC(), Events: meta.EventIDs,
		Reason: "execution_updated", Message: "Wait interrupted by background script completion.",
	}.toolResult()
}

// AwaitValidationErrorResult converts an await validation or authorization error into a deterministic
// structured error ToolResult without leaking Go, JSON decoder, or database error strings.
func AwaitValidationErrorResult(err error) ToolResult {
	if ae, ok := errors.AsType[*AwaitValidationError](err); ok && ae != nil {
		return AwaitStructuredErrorResult(ae.Code, ae.Field, ae.Message)
	}
	if errors.Is(err, ErrUnauthorizedAwaitEvent) {
		return AwaitStructuredErrorResult(AwaitErrCodeEventNotAuthorized, awaitFieldEvents, "Session is not authorized to watch the requested event.")
	}
	return AwaitStructuredErrorResult(AwaitErrCodeInvalidArguments, "", "Invalid await_event arguments.")
}

// AwaitStructuredErrorResult builds a deterministic field-level error ToolResult preserving the
// top-level "error" string alongside structured "status", "code", and optional "field" properties.
func AwaitStructuredErrorResult(code, field, message string) ToolResult {
	out, err := json.Marshal(struct {
		Status string `json:"status"`
		Code   string `json:"code"`
		Field  string `json:"field,omitzero"`
		Error  string `json:"error"`
	}{
		Status: "error",
		Code:   strings.TrimSpace(code),
		Field:  strings.TrimSpace(field),
		Error:  strings.TrimSpace(message),
	})
	if err != nil {
		return ToolResult{IsError: true, Output: jsontext.Value(`{"status":"error","code":"invalid_arguments","error":"invalid await_event request"}`)}
	}
	return ToolResult{IsError: true, Output: jsontext.Value(out)}
}

func newAwaitArgError(code, field, message string) *AwaitValidationError {
	return &AwaitValidationError{
		Code:    code,
		Field:   field,
		Message: message,
		cause:   ErrInvalidAwaitArgs,
	}
}

func newAwaitAuthError(field, message string) *AwaitValidationError {
	return &AwaitValidationError{
		Code:    AwaitErrCodeEventNotAuthorized,
		Field:   field,
		Message: message,
		cause:   ErrUnauthorizedAwaitEvent,
	}
}

// NewAwaitAuthFieldError constructs a deterministic event_not_authorized error pinned to field.
func NewAwaitAuthFieldError(field, message string) error {
	return newAwaitAuthError(field, message)
}
