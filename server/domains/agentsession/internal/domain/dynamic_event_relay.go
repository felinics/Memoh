package domain

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"time"
	"uuid"

	"github.com/felinics/memoh/v2/server/domains/agentsession/public"
	eventbuspub "github.com/felinics/memoh/v2/server/domains/agentsession/public/eventbus"
	op "github.com/felinics/memoh/v2/server/domains/agentsession/public/sessionoperator"
)

const (
	// DynamicEventRelayJobKind is the canonical River job kind that relays committed primary-DB
	// dynamic event intents (ask_answered, terminal_exited) to AgentEventBus and owner sessions.
	DynamicEventRelayJobKind = "agentcore.dynamic_event.relay"
	// DefaultDynamicEventRelayMaxAttempts is the retry attempt budget for fast dynamic event relay jobs.
	DefaultDynamicEventRelayMaxAttempts = 25
)

// DynamicEventRelayRequest identifies one tenant-scoped dynamic event intent to process.
type DynamicEventRelayRequest struct {
	TenantID uuid.UUID
	EventID  string
}

// DynamicEventRelayHandler processes one durable dynamic event intent.
type DynamicEventRelayHandler func(ctx context.Context, req DynamicEventRelayRequest) error

// TurnStopPayload records only the outcome at closure, never model or tool data.
type TurnStopPayload struct {
	Status    string    `json:"status"`
	StoppedAt time.Time `json:"stopped_at"`
}

// AskAnsweredEventPayload is the sanitized public payload published to pending_events
// for canonical ask:<session_id>:<ask_id>:answered (revision 0) and
// ask:<session_id>:<revert_clock>:<ask_id>:answered (positive revision) dynamic events.
type AskAnsweredEventPayload struct {
	SessionID   public.SessionID `json:"session_id"`
	AskID       int64            `json:"ask_id"`
	RevertClock int64            `json:"revert_clock"`
	AnsweredAt  time.Time        `json:"answered_at"`
	Response    *op.AskResponse  `json:"response,omitzero"`
}

// TerminalExitedEventPayload is the public occurrence payload published to pending_events
// for canonical terminal:<execution_id>:exited dynamic events.
type TerminalExitedEventPayload struct {
	WorkspaceID string `json:"workspace_id"`
	ExecutionID string `json:"execution_id"`
	EventID     string `json:"event_id,omitzero"`
	Name        string `json:"name,omitzero"`
}

// Validate checks that TenantID is nonzero and EventID is a valid external dynamic event ID.
func (r DynamicEventRelayRequest) Validate() error {
	if r.TenantID == uuid.Nil() {
		return errors.New("agentcore: dynamic event relay tenant_id must not be nil")
	}
	ev, err := eventbuspub.ParseDynamicEventID(r.EventID)
	if err != nil {
		return err
	}
	if ev.IsCompletion() {
		return errors.New("agentcore: session completion events use completion relay")
	}
	return nil
}

// BuildAskAnsweredEventPayload builds the sanitized JSON payload for an ask_answered
// dynamic event, redacting answers to secret questions.
func BuildAskAnsweredEventPayload(
	sessionID public.SessionID,
	revertClock int64,
	answeredAt time.Time,
	answered AskUserAnsweredPayload,
) (jsontext.Value, error) {
	ev := AskAnsweredEventPayload{
		SessionID:   sessionID,
		AskID:       answered.AskID,
		RevertClock: revertClock,
		AnsweredAt:  answeredAt.UTC(),
	}
	if redacted, ok := answered.HistoryAnswer(""); ok {
		ev.Response = &redacted.Response
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	return NormalizeEventPayload(raw)
}
