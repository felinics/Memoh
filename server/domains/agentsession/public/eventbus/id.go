// Package eventbus defines canonical dynamic event identifiers and the narrow
// producer-facing publishing contract for AgentSession asynchronous event waits.
package eventbus

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
)

const (
	// MaxDynamicEventIDBytes caps the UTF-8 byte length of any canonical dynamic event identifier.
	MaxDynamicEventIDBytes = 256

	// KindTerminalExited identifies a background terminal process exit event ("terminal:<id>:exited").
	KindTerminalExited Kind = "terminal_exited"
	// KindAskAnswered identifies a user answer event for a session ask form ("ask:<session_id>:<ask_id>:answered").
	KindAskAnswered Kind = "ask_answered"
	// KindSessionCompleted identifies a session lifecycle completion event ("session:<session_id>:complete").
	KindSessionCompleted Kind = "session_completed"

	terminalPrefix = "terminal"
	terminalAction = "exited"
	askPrefix      = "ask"
	askAction      = "answered"
	sessionPrefix  = "session"
	sessionAction  = "complete"
)

// ErrInvalidEventID reports a malformed, non-canonical, oversized, or unsupported dynamic event identifier.
var ErrInvalidEventID = errors.New("eventbus: invalid dynamic event id")

// Kind classifies a canonical DynamicEventID.
type Kind string

// DynamicEventID is an immutable, strongly typed dynamic event address with a unique
// canonical string representation and strict round-trip bijection under ParseDynamicEventID.
type DynamicEventID struct {
	kind       Kind
	sessionID  public.SessionID
	terminalID string
	askID      int64
}

// TerminalExited constructs a canonical terminal exit event identifier ("terminal:<id>:exited").
// The opaque terminal identifier must be non-empty and contain no colons, whitespace, or control characters.
func TerminalExited(id string) (DynamicEventID, error) {
	if err := validateTerminalSegment(id); err != nil {
		return DynamicEventID{}, err
	}
	ev := DynamicEventID{
		kind:       KindTerminalExited,
		terminalID: id,
	}
	if len(ev.String()) > MaxDynamicEventIDBytes {
		return DynamicEventID{}, fmt.Errorf("%w: length %d exceeds maximum %d bytes", ErrInvalidEventID, len(ev.String()), MaxDynamicEventIDBytes)
	}
	return ev, nil
}

// AskAnswered constructs a canonical ask-answered event identifier ("ask:<session_id>:<ask_id>:answered").
// The session identifier must be non-zero and askID must be a positive integer.
func AskAnswered(session public.SessionID, askID int64) (DynamicEventID, error) {
	if session.IsZero() {
		return DynamicEventID{}, fmt.Errorf("%w: ask session_id must not be zero", ErrInvalidEventID)
	}
	if askID <= 0 {
		return DynamicEventID{}, fmt.Errorf("%w: ask_id must be positive", ErrInvalidEventID)
	}
	ev := DynamicEventID{
		kind:      KindAskAnswered,
		sessionID: session,
		askID:     askID,
	}
	if len(ev.String()) > MaxDynamicEventIDBytes {
		return DynamicEventID{}, fmt.Errorf("%w: length %d exceeds maximum %d bytes", ErrInvalidEventID, len(ev.String()), MaxDynamicEventIDBytes)
	}
	return ev, nil
}

// SessionCompleted constructs a canonical session completion event identifier ("session:<session_id>:complete").
// The session identifier must be non-zero.
func SessionCompleted(session public.SessionID) (DynamicEventID, error) {
	if session.IsZero() {
		return DynamicEventID{}, fmt.Errorf("%w: session_id must not be zero", ErrInvalidEventID)
	}
	ev := DynamicEventID{
		kind:      KindSessionCompleted,
		sessionID: session,
	}
	if len(ev.String()) > MaxDynamicEventIDBytes {
		return DynamicEventID{}, fmt.Errorf("%w: length %d exceeds maximum %d bytes", ErrInvalidEventID, len(ev.String()), MaxDynamicEventIDBytes)
	}
	return ev, nil
}

// ParseDynamicEventID strictly parses a canonical dynamic event identifier string.
// It rejects empty input, leading/trailing or embedded whitespace, control characters,
// oversized inputs (>256 UTF-8 bytes), leading zeros on ask IDs, and unknown event kinds or actions.
func ParseDynamicEventID(raw string) (DynamicEventID, error) {
	if raw == "" {
		return DynamicEventID{}, fmt.Errorf("%w: must not be empty", ErrInvalidEventID)
	}
	if len(raw) > MaxDynamicEventIDBytes {
		return DynamicEventID{}, fmt.Errorf("%w: length %d exceeds maximum %d bytes", ErrInvalidEventID, len(raw), MaxDynamicEventIDBytes)
	}
	if !utf8.ValidString(raw) {
		return DynamicEventID{}, fmt.Errorf("%w: must be valid UTF-8", ErrInvalidEventID)
	}
	if strings.IndexFunc(raw, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 {
		return DynamicEventID{}, fmt.Errorf("%w: must not contain whitespace or control characters", ErrInvalidEventID)
	}

	parts := strings.Split(raw, ":")
	parsed, err := parseDynamicEventParts(parts)
	if err != nil {
		return DynamicEventID{}, err
	}
	if parsed.String() != raw {
		return DynamicEventID{}, fmt.Errorf("%w: non-canonical encoding", ErrInvalidEventID)
	}
	return parsed, nil
}

func parseDynamicEventParts(parts []string) (DynamicEventID, error) {
	switch parts[0] {
	case terminalPrefix:
		if len(parts) != 3 || parts[2] != terminalAction {
			return DynamicEventID{}, fmt.Errorf("%w: expected terminal:<id>:exited", ErrInvalidEventID)
		}
		return TerminalExited(parts[1])
	case askPrefix:
		if len(parts) != 4 || parts[3] != askAction {
			return DynamicEventID{}, fmt.Errorf("%w: expected ask:<session_id>:<ask_id>:answered", ErrInvalidEventID)
		}
		return parseAskAnsweredParts(parts[1], parts[2])
	case sessionPrefix:
		return parseSessionCompletedParts(parts)
	default:
		return DynamicEventID{}, fmt.Errorf("%w: unsupported event prefix %q", ErrInvalidEventID, parts[0])
	}
}

func parseSessionCompletedParts(parts []string) (DynamicEventID, error) {
	if len(parts) != 3 || parts[2] != sessionAction {
		return DynamicEventID{}, fmt.Errorf("%w: expected session:<session_id>:complete", ErrInvalidEventID)
	}
	sess, err := public.ParseSessionID(parts[1])
	if err != nil {
		return DynamicEventID{}, fmt.Errorf("%w: invalid session_id: %w", ErrInvalidEventID, err)
	}
	return SessionCompleted(sess)
}

// IsZero reports whether id is the uninitialized zero DynamicEventID value.
func (id DynamicEventID) IsZero() bool {
	return id.kind == ""
}

// Kind returns the typed event kind of id.
func (id DynamicEventID) Kind() Kind {
	return id.kind
}

// IsCompletion reports whether id addresses a session completion lifecycle event.
func (id DynamicEventID) IsCompletion() bool {
	return id.kind == KindSessionCompleted
}

// SessionID returns the target session identifier for KindAskAnswered and KindSessionCompleted events.
func (id DynamicEventID) SessionID() (public.SessionID, bool) {
	if (id.kind == KindAskAnswered || id.kind == KindSessionCompleted) && !id.sessionID.IsZero() {
		return id.sessionID, true
	}
	return public.SessionID{}, false
}

// TerminalID returns the opaque terminal identifier for KindTerminalExited events.
func (id DynamicEventID) TerminalID() (string, bool) {
	if id.kind == KindTerminalExited && id.terminalID != "" {
		return id.terminalID, true
	}
	return "", false
}

// AskID returns the positive ask form identifier for KindAskAnswered events.
func (id DynamicEventID) AskID() (int64, bool) {
	if id.kind == KindAskAnswered && id.askID > 0 {
		return id.askID, true
	}
	return 0, false
}

// String formats id into its unique canonical string address, or returns "" for the zero value.
func (id DynamicEventID) String() string {
	switch id.kind {
	case KindTerminalExited:
		if id.terminalID == "" {
			return ""
		}
		return terminalPrefix + ":" + id.terminalID + ":" + terminalAction
	case KindAskAnswered:
		if id.sessionID.IsZero() || id.askID <= 0 {
			return ""
		}
		return askPrefix + ":" + id.sessionID.String() + ":" + strconv.FormatInt(id.askID, 10) + ":" + askAction
	case KindSessionCompleted:
		if id.sessionID.IsZero() {
			return ""
		}
		return sessionPrefix + ":" + id.sessionID.String() + ":" + sessionAction
	default:
		return ""
	}
}

// Validate verifies that id is a fully formed, canonical, byte-bounded DynamicEventID.
func (id DynamicEventID) Validate() error {
	switch id.kind {
	case KindTerminalExited:
		if err := validateTerminalSegment(id.terminalID); err != nil {
			return err
		}
	case KindAskAnswered:
		if id.sessionID.IsZero() {
			return fmt.Errorf("%w: ask session_id must not be zero", ErrInvalidEventID)
		}
		if id.askID <= 0 {
			return fmt.Errorf("%w: ask_id must be positive", ErrInvalidEventID)
		}
	case KindSessionCompleted:
		if id.sessionID.IsZero() {
			return fmt.Errorf("%w: session_id must not be zero", ErrInvalidEventID)
		}
	default:
		return fmt.Errorf("%w: unknown or empty kind", ErrInvalidEventID)
	}
	if len(id.String()) > MaxDynamicEventIDBytes {
		return fmt.Errorf("%w: length exceeds maximum %d bytes", ErrInvalidEventID, MaxDynamicEventIDBytes)
	}
	return nil
}

// MarshalText encodes id as its canonical UTF-8 identifier string.
func (id DynamicEventID) MarshalText() ([]byte, error) {
	if err := id.Validate(); err != nil {
		return nil, err
	}
	return []byte(id.String()), nil
}

// UnmarshalText decodes a canonical dynamic event identifier string into id.
func (id *DynamicEventID) UnmarshalText(text []byte) error {
	parsed, err := ParseDynamicEventID(string(text))
	if err != nil {
		return err
	}
	*id = parsed
	return nil
}

func validateTerminalSegment(segment string) error {
	if segment == "" {
		return fmt.Errorf("%w: terminal id must not be empty", ErrInvalidEventID)
	}
	if !utf8.ValidString(segment) {
		return fmt.Errorf("%w: terminal id must be valid UTF-8", ErrInvalidEventID)
	}
	if strings.ContainsRune(segment, ':') {
		return fmt.Errorf("%w: terminal id must be a single opaque segment without colons", ErrInvalidEventID)
	}
	if strings.IndexFunc(segment, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 {
		return fmt.Errorf("%w: terminal id must not contain whitespace or control characters", ErrInvalidEventID)
	}
	return nil
}

func parseAskAnsweredParts(rawSession, rawAskID string) (DynamicEventID, error) {
	sess, err := public.ParseSessionID(rawSession)
	if err != nil {
		return DynamicEventID{}, fmt.Errorf("%w: invalid session_id: %w", ErrInvalidEventID, err)
	}
	if rawAskID == "" || rawAskID[0] < '1' || rawAskID[0] > '9' {
		return DynamicEventID{}, fmt.Errorf("%w: ask_id must be a positive base-10 integer without leading zeros", ErrInvalidEventID)
	}
	for i := 1; i < len(rawAskID); i++ {
		if rawAskID[i] < '0' || rawAskID[i] > '9' {
			return DynamicEventID{}, fmt.Errorf("%w: ask_id must contain only ASCII digits", ErrInvalidEventID)
		}
	}
	askID, err := strconv.ParseInt(rawAskID, 10, 64)
	if err != nil || askID <= 0 {
		return DynamicEventID{}, fmt.Errorf("%w: ask_id out of range", ErrInvalidEventID)
	}
	return AskAnswered(sess, askID)
}
